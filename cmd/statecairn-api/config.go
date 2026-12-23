package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/configfile"
	"github.com/jackc/pgx/v5"
)

// The configuration file sets the projects' and workspaces' settings and
// roles. config-plan prints what it
// would change; config-apply makes the changes, in one transaction, and
// audits each as the command that makes it does, with "source": "config".
// Variables are compared and set by config-vars, through the API.

// configFlags parses -f and -prune.
func configFlags(name string, args []string, stderr io.Writer) (*configfile.File, configfile.Options, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("f", "", "the configuration file (JSON)")
	prune := fs.Bool("prune", false, "also remove the roles, approval policies and notifications that the file leaves out of the projects and workspaces it names")
	if err := flags(fs, args, file); err != nil {
		return nil, configfile.Options{}, err
	}
	f, err := readConfigFile(*file)
	return f, configfile.Options{Prune: *prune}, err
}

func runConfigPlan(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f, opts, err := configFlags("config-plan", args, stderr)
	if err != nil {
		return err
	}
	return withConn(ctx, func(conn *pgx.Conn) error {
		plan, err := configfile.Compute(ctx, conn, f, opts)
		if err != nil {
			return err
		}
		printWarnings(stderr, plan)
		printPlan(stdout, plan, "changes")
		for _, s := range plan.RunnerScopes {
			fmt.Fprintf(stderr, "note: %s's runners will need the service accounts of scope %s; config-apply prints their names\n", s.WorkspaceID, s.Scope)
		}
		printDestinations(stderr, plan)
		return nil
	})
}

// runConfigApply makes the changes config-plan prints. It compares the
// file with the database again, so it applies what the database holds
// when it runs; run config-plan first to review.
func runConfigApply(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	f, opts, err := configFlags("config-apply", args, stderr)
	if err != nil {
		return err
	}
	return withConn(ctx, func(conn *pgx.Conn) error {
		plan, err := configfile.Apply(ctx, conn, f, opts)
		if err != nil {
			return err
		}
		printWarnings(stderr, plan)
		printPlan(stdout, plan, "changes applied")
		// As set-runner-scope: the service accounts (and their roles)
		// the runners now need.
		for _, s := range plan.RunnerScopes {
			fmt.Fprintf(stdout, "service accounts for %s (scope %s):\n", s.WorkspaceID, s.Scope)
			printServiceAccounts(stdout, s.Scope, s.ProjectID, s.WorkspaceID)
		}
		printDestinations(stderr, plan)
		return nil
	})
}

// runConfigVars compares the variables of the workspaces whose
// "variables" the file sets with the API's, and with -apply makes the
// changes through the API. It needs no
// database: it runs where the API is reachable, such as CI, with the
// token of a team that holds maintain on the workspaces. It never prints
// a value.
func runConfigVars(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("config-vars", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("f", "", "the configuration file (JSON)")
	address := fs.String("address", "", "the API's URL, like https://statecairn.example.com")
	tokenFile := fs.String("token-file", "", "a file holding the token of a team with maintain on the workspaces")
	apply := fs.Bool("apply", false, "make the changes; without it, only print them")
	prune := fs.Bool("prune", false, "also delete the variables that the file leaves out of the workspaces whose variables it sets")
	if err := flags(fs, args, file, address, tokenFile); err != nil {
		return err
	}
	f, err := readConfigFile(*file)
	if err != nil {
		return err
	}
	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		return err
	}
	c, err := configfile.NewClient(*address, strings.TrimSpace(string(token)))
	if err != nil {
		return err
	}
	plan, err := configfile.PlanVars(ctx, c, f, configfile.Options{Prune: *prune}, os.LookupEnv)
	if err != nil {
		return err
	}
	last := ""
	for _, ch := range plan.Changes {
		if ch.WorkspaceID != last {
			fmt.Fprintf(stdout, "workspace %s (%s)\n", ch.Workspace, ch.WorkspaceID)
			last = ch.WorkspaceID
		}
		line := fmt.Sprintf("  %s %s %s", ch.Op, ch.Category, ch.Key)
		if ch.Summary != "" {
			line += ": " + ch.Summary
		}
		fmt.Fprintln(stdout, line)
	}
	if len(plan.Changes) == 0 {
		fmt.Fprintln(stdout, "No changes to variables.")
		return nil
	}
	if !*apply {
		fmt.Fprintf(stdout, "%d changes to variables; run with -apply to make them.\n", len(plan.Changes))
		return nil
	}
	n, err := configfile.ApplyVars(ctx, c, plan)
	fmt.Fprintf(stdout, "%d of %d changes to variables made.\n", n, len(plan.Changes))
	return err
}

func readConfigFile(name string) (*configfile.File, error) {
	r, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := configfile.Parse(r)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return f, nil
}

// printDestinations notes, as set-notification does, that the
// destinations the plan subscribes to must be in the API's file.
func printDestinations(w io.Writer, p *configfile.Plan) {
	for _, d := range p.Destinations {
		fmt.Fprintf(w, "note: %s must be in the API's %s; send a test with: statecairn-api test-notification -destination %s\n", d, envSlackWebhooksFile, d)
	}
}

func printWarnings(w io.Writer, p *configfile.Plan) {
	for _, s := range p.Warnings {
		fmt.Fprintln(w, "warning:", s)
	}
}

// printPlan prints the changes grouped by target, in the plan's order:
// "+" adds, "~" changes and "-" removes.
func printPlan(w io.Writer, p *configfile.Plan, done string) {
	last := ""
	for _, c := range p.Changes {
		if c.TargetID != last {
			fmt.Fprintf(w, "%s %s (%s)\n", c.TargetType, c.Target, c.TargetID)
			last = c.TargetID
		}
		item := c.Setting
		if c.Key != "" {
			item += " " + c.Key
		}
		switch {
		case c.From == "":
			fmt.Fprintf(w, "  + %s: %s\n", item, c.To)
		case c.To == "" && c.Widens != "":
			fmt.Fprintf(w, "  - %s: %s (widens access: %s)\n", item, c.From, c.Widens)
		case c.To == "":
			fmt.Fprintf(w, "  - %s: %s\n", item, c.From)
		default:
			fmt.Fprintf(w, "  ~ %s: %s -> %s\n", item, c.From, c.To)
		}
	}
	if len(p.Changes) == 0 {
		fmt.Fprintln(w, "No changes to settings and roles.")
	} else {
		fmt.Fprintf(w, "%d %s to settings and roles.\n", len(p.Changes), done)
	}
	if p.Variables > 0 {
		fmt.Fprintf(w, "The file sets the variables of %d workspaces; config-plan and config-apply do not compare variables.\n", p.Variables)
	}
}

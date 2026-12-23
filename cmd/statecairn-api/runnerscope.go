package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runs/kubeexec"
	"github.com/jackc/pgx/v5"
)

// runSetRunnerScope sets whether a workspace's runner Jobs use its
// project's ServiceAccounts or its own.
// Only the organization's owners run administrative commands, so
// this is the owners' setting (docs/security/threat-model.md T6).
func runSetRunnerScope(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-runner-scope", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	scope := fs.String("scope", "", "project or workspace")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ws == "" || (*scope != "project" && *scope != "workspace") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var orgID, projectID, old string
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT organization_id, project_id, runner_scope FROM workspaces WHERE id = $1 FOR UPDATE`, *ws).Scan(&orgID, &projectID, &old)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no workspace %s", *ws)
		} else if err != nil {
			return err
		}
		if old == *scope {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET runner_scope = $2, updated_at = now() WHERE id = $1`, *ws, *scope); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "workspace.runner_scope",
			TargetType: "workspace", TargetID: *ws, Outcome: audit.Success, Details: map[string]any{"from": old, "to": *scope, "source": "cli"}})
	})
	if err != nil {
		return err
	}
	printServiceAccounts(stdout, *scope, projectID, *ws)
	return nil
}

// runRunnerServiceAccounts prints the ServiceAccounts a workspace's runner
// Jobs use, for the operators who create them with their IAM roles; with
// -organization, those of all its workspaces at once, so that a project
// added later shows up as a missing role in the operators' Terraform plan.
func runRunnerServiceAccounts(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("runner-service-accounts", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	org := fs.String("organization", "", "name of the organization, for all its workspaces")
	asJSON := fs.Bool("json", false, "with -organization: print a JSON object by ServiceAccount pair, for a Terraform for_each")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*ws == "") == (*org == "") || (*asJSON && *org == "") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if *org != "" {
		return printAllServiceAccounts(ctx, conn, stdout, *org, *asJSON)
	}
	var projectID, scope string
	err = conn.QueryRow(ctx, `SELECT project_id, runner_scope FROM workspaces WHERE id = $1`, *ws).Scan(&projectID, &scope)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no workspace %s", *ws)
	} else if err != nil {
		return err
	}
	printServiceAccounts(stdout, scope, projectID, *ws)
	return nil
}

// serviceAccountPair is a pair of ServiceAccounts in the JSON output, by
// their common prefix (sc-p-… or sc-w-…): what one runner-roles module
// call makes roles for.
type serviceAccountPair struct {
	Project    string   `json:"project"`
	Scope      string   `json:"scope"`
	Plan       string   `json:"plan"`
	Apply      string   `json:"apply"`
	Workspaces []string `json:"workspaces"`
}

// printAllServiceAccounts prints the ServiceAccounts of every workspace of
// the organization: a line per workspace and phase, or with asJSON one
// object keyed by pair. It reads only.
func printAllServiceAccounts(ctx context.Context, conn *pgx.Conn, w io.Writer, org string, asJSON bool) error {
	var orgID string
	err := conn.QueryRow(ctx, `SELECT id FROM organizations WHERE name = $1`, org).Scan(&orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no organization %s", org)
	} else if err != nil {
		return err
	}
	rows, err := conn.Query(ctx, `SELECT w.id, w.name, w.project_id, p.name, w.runner_scope FROM workspaces w JOIN projects p ON p.id = w.project_id
WHERE w.organization_id = $1 ORDER BY p.name, w.name`, orgID)
	if err != nil {
		return err
	}
	type workspace struct{ id, name, projectID, project, scope string }
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (workspace, error) {
		var x workspace
		return x, row.Scan(&x.id, &x.name, &x.projectID, &x.project, &x.scope)
	})
	if err != nil {
		return err
	}
	if !asJSON {
		for _, x := range all {
			printServiceAccounts(w, x.scope, x.projectID, x.id)
		}
		return nil
	}
	pairs := map[string]*serviceAccountPair{}
	for _, x := range all {
		plan := kubeexec.ServiceAccount(x.scope, x.projectID, x.id, runs.PlanPhase)
		key := strings.TrimSuffix(plan, "-"+string(runs.PlanPhase))
		p, ok := pairs[key]
		if !ok {
			p = &serviceAccountPair{Project: x.project, Scope: x.scope, Plan: plan,
				Apply: kubeexec.ServiceAccount(x.scope, x.projectID, x.id, runs.ApplyPhase), Workspaces: []string{}}
			pairs[key] = p
		}
		p.Workspaces = append(p.Workspaces, x.name)
	}
	// encoding/json writes a map's keys in order.
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(pairs)
}

func printServiceAccounts(w io.Writer, scope, projectID, workspaceID string) {
	for _, p := range []runs.Phase{runs.PlanPhase, runs.ApplyPhase} {
		fmt.Fprintf(w, "%s %s %s\n", workspaceID, p, kubeexec.ServiceAccount(scope, projectID, workspaceID, p))
	}
}

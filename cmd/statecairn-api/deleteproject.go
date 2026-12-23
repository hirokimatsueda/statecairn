package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runs/kubeexec"
	"github.com/jackc/pgx/v5"
)

// projectSettings are what goes with a project when it is deleted (their
// foreign keys cascade), in the order they are reported.
var projectSettings = []struct{ name, query string }{
	{"team roles", `SELECT count(*) FROM project_team_roles WHERE project_id = $1`},
	{"approval policies", `SELECT count(*) FROM approval_policies WHERE project_id = $1`},
	{"Google Cloud credentials", `SELECT count(*) FROM gcp_credentials WHERE project_id = $1`},
	{"notification subscriptions", `SELECT count(*) FROM notification_subscriptions WHERE project_id = $1`},
	{"GitHub App assignments", `SELECT count(*) FROM project_github_apps WHERE project_id = $1`},
}

// errDryRun rolls back a dry run of delete-project.
var errDryRun = errors.New("dry run")

// runDeleteProject deletes a project that has no workspace, with its
// settings. The organization's default project is
// kept: a workspace created without a project goes there. Its runners'
// ServiceAccounts and IAM roles are outside statecairn; the output names
// them for the operators to remove.
func runDeleteProject(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("delete-project", flag.ContinueOnError)
	fs.SetOutput(stderr)
	prj := fs.String("project", "", "ID of the project (prj-…)")
	dryRun := fs.Bool("dry-run", false, "print what would be deleted, and delete nothing")
	if err := flags(fs, args, prj); err != nil {
		return err
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var name string
	counts := map[string]int{}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		// The lock orders this against workspaces created in the project,
		// whose foreign key takes a share lock on the row.
		var orgID string
		var isDefault bool
		err := tx.QueryRow(ctx, `SELECT organization_id, name, is_default FROM projects WHERE id = $1 FOR UPDATE`, *prj).Scan(&orgID, &name, &isDefault)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no project %s", *prj)
		} else if err != nil {
			return err
		}
		if isDefault {
			return fmt.Errorf("project %s (%s) is the organization's default project, where workspaces created without a project go; it is not deleted", *prj, name)
		}
		var workspaces int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE project_id = $1`, *prj).Scan(&workspaces); err != nil {
			return err
		}
		if workspaces > 0 {
			return fmt.Errorf("project %s (%s) has %d workspaces; delete them first", *prj, name, workspaces)
		}
		details := map[string]any{"name": name, "source": "cli"}
		for _, s := range projectSettings {
			var n int
			if err := tx.QueryRow(ctx, s.query, *prj).Scan(&n); err != nil {
				return err
			}
			counts[s.name] = n
			details[s.name] = n
		}
		if *dryRun {
			return errDryRun
		}
		if _, err := tx.Exec(ctx, `DELETE FROM projects WHERE id = $1`, *prj); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "project.delete",
			TargetType: "project", TargetID: *prj, Outcome: audit.Success, Details: details})
	})
	if err != nil && !errors.Is(err, errDryRun) {
		return err
	}
	verb := "deleted"
	if *dryRun {
		verb = "would delete"
	}
	fmt.Fprintf(stdout, "%s project %s (%s) with:\n", verb, *prj, name)
	for _, s := range projectSettings {
		fmt.Fprintf(stdout, "  %d %s\n", counts[s.name], s.name)
	}
	fmt.Fprintf(stdout, "Remove its runners' ServiceAccounts and IAM roles from your infrastructure code: %s, %s.\n",
		kubeexec.ServiceAccount("project", *prj, "", runs.PlanPhase), kubeexec.ServiceAccount("project", *prj, "", runs.ApplyPhase))
	fmt.Fprintln(stdout, "If a settings file (config-plan) names the project, remove it from the file.")
	return nil
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/server"
	"github.com/jackc/pgx/v5"
)

// Which GitHub App a project links its workspaces with decides which
// repositories its administrators may link,
// so only the owners set it, with these commands, and every change is
// audited. The Apps' secrets are in the API's file, which these commands
// cannot read: the API logs, when it starts, the Apps the database names
// but the file lacks.

// runSetProjectGitHubApp assigns a project App to a project, or removes the
// assignment. While workspaces of the project are linked through the
// project's App, the App can be neither changed nor removed: their
// links would stop making runs without anyone being told.
func runSetProjectGitHubApp(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-project-github-app", flag.ContinueOnError)
	fs.SetOutput(stderr)
	prj := fs.String("project", "", "ID of the project (prj-…)")
	app := fs.String("app", "", "name of the App in the API's "+server.EnvGitHubProjectAppsFile)
	none := fs.Bool("none", false, "remove the project's App")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *prj == "" || (*app == "") == !*none || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	if *app != "" && !githubapp.ValidProjectAppName(*app) {
		return errors.New("-app must be a name of lower case letters, digits and \"-\" (at most 32), as in the project Apps file")
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	changed := false
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var orgID string
		err := tx.QueryRow(ctx, `SELECT organization_id FROM projects WHERE id = $1 FOR UPDATE`, *prj).Scan(&orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no project %s", *prj)
		} else if err != nil {
			return err
		}
		var old string
		err = tx.QueryRow(ctx, `SELECT app FROM project_github_apps WHERE project_id = $1`, *prj).Scan(&old)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if *none {
				return fmt.Errorf("project %s has no GitHub App", *prj)
			}
		case err != nil:
			return err
		case old == *app:
			return nil
		default:
			// Links are made under the project's row lock, so none can be
			// added while this counts.
			var n int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_vcs v JOIN workspaces w ON w.id = v.workspace_id
JOIN github_installations i ON i.installation_id = v.installation_id WHERE w.project_id = $1 AND i.app = $2`, *prj, old).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("%d workspaces of project %s are linked through the App %q; unlink them first (statecairn-api unlink-github-repo)", n, *prj, old)
			}
		}
		entry := audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, TargetType: "project", TargetID: *prj, Outcome: audit.Success,
			Details: map[string]any{"source": "cli"}}
		if old != "" {
			entry.Details["from"] = old
		}
		if *none {
			if _, err := tx.Exec(ctx, `DELETE FROM project_github_apps WHERE project_id = $1`, *prj); err != nil {
				return err
			}
			entry.Action = "project.github_app_removed"
		} else {
			if _, err := tx.Exec(ctx, `INSERT INTO project_github_apps (project_id, app) VALUES ($1, $2)
ON CONFLICT (project_id) DO UPDATE SET app = EXCLUDED.app, updated_at = now()`, *prj, *app); err != nil {
				return err
			}
			entry.Action, entry.Details["app"] = "project.github_app_set", *app
		}
		changed = true
		return audit.Record(ctx, tx, entry)
	})
	if err == nil && !changed {
		fmt.Fprintf(stderr, "project %s already has the App %q\n", *prj, *app)
	}
	if err == nil && *app != "" {
		fmt.Fprintf(stderr, "note: %s must be in the API's %s; the API logs the Apps it lacks when it starts\n", *app, server.EnvGitHubProjectAppsFile)
	}
	return err
}

// runListGitHubApps lists the projects of an organization that have an
// App, with how many of their workspaces are linked through it, and the
// installations recorded for those Apps.
func runListGitHubApps(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-github-apps", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT p.id, p.name, a.app,
  (SELECT count(*) FROM workspace_vcs v JOIN workspaces w ON w.id = v.workspace_id
     JOIN github_installations i ON i.installation_id = v.installation_id WHERE w.project_id = p.id AND i.app = a.app)
FROM project_github_apps a JOIN projects p ON p.id = a.project_id JOIN organizations o ON o.id = p.organization_id
WHERE o.name = $1 ORDER BY p.name`, *org)
	if err != nil {
		return err
	}
	type assignment struct {
		id, name, app string
		linked        int
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (assignment, error) {
		var a assignment
		return a, row.Scan(&a.id, &a.name, &a.app, &a.linked)
	})
	if err != nil {
		return err
	}
	apps := []string{}
	for _, a := range list {
		fmt.Fprintf(stdout, "%s %s app=%s linked-workspaces=%d\n", a.id, a.name, a.app, a.linked)
		apps = append(apps, a.app)
	}
	rows, err = conn.Query(ctx, `SELECT installation_id, account_login, app FROM github_installations WHERE app = ANY($1) ORDER BY app, installation_id`, apps)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var inst int64
		var account, app string
		if err := rows.Scan(&inst, &account, &app); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "installation %d account=%s app=%s\n", inst, account, app)
	}
	return rows.Err()
}

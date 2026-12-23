package main

import (
	"context"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

// The owners assign a project App to a project, change and remove it, and
// list the assignments; every change is audited, and an App that links
// workspaces of the project stays until they are unlinked.
func TestProjectGitHubAppCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	// As the application role, as the operators connect.
	t.Setenv(envDatabaseURL, dbURL(admin.Config())+"&options="+strings.ReplaceAll(url.QueryEscape("-c role="+dbtest.AppRole), "+", "%20"))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	prj := boot.ProjectID
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ok := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		if err := run(ctx, args, &out, io.Discard); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		return out.String()
	}
	fails := func(want string, args ...string) {
		t.Helper()
		if err := run(ctx, args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error with %q", args, err, want)
		}
	}
	audited := func(action string) int {
		return count(`SELECT count(*) FROM audit_log WHERE action = $1 AND target_id = $2`, action, prj)
	}

	ok("set-project-github-app", "-project", prj, "-app", "team-a")
	if count(`SELECT count(*) FROM project_github_apps WHERE project_id = $1 AND app = 'team-a'`, prj) != 1 || audited("project.github_app_set") != 1 {
		t.Fatal("the App is not assigned and audited")
	}
	ok("set-project-github-app", "-project", prj, "-app", "team-a")
	if audited("project.github_app_set") != 1 {
		t.Error("an unchanged assignment is audited")
	}
	fails("invalid arguments", "set-project-github-app", "-project", prj)
	fails("invalid arguments", "set-project-github-app", "-project", prj, "-app", "team-b", "-none")
	fails("lower case", "set-project-github-app", "-project", prj, "-app", "Team_B")
	fails("no project", "set-project-github-app", "-project", "prj-missing", "-app", "team-b")

	// A workspace linked through the App's installation keeps the App.
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`,
		ws, boot.OrganizationID, prj); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO github_installations (installation_id, account_login, account_id, app) VALUES (77, 'example-org', 1001, 'team-a'),
  (78, 'example-org', 1001, NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ($1, 77, 555, 'example-org/infra', 'main')`, ws); err != nil {
		t.Fatal(err)
	}
	out := ok("list-github-apps", "-organization", "example-org")
	if !strings.Contains(out, prj+" Default Project app=team-a linked-workspaces=1\n") || !strings.Contains(out, "installation 77 account=example-org app=team-a\n") ||
		strings.Contains(out, "installation 78") {
		t.Errorf("list:\n%s", out)
	}
	fails("unlink them first", "set-project-github-app", "-project", prj, "-app", "team-b")
	fails("unlink them first", "set-project-github-app", "-project", prj, "-none")

	// A link through the main App's installation does not hold the App.
	if _, err := admin.Exec(ctx, `UPDATE workspace_vcs SET installation_id = 78 WHERE workspace_id = $1`, ws); err != nil {
		t.Fatal(err)
	}
	ok("set-project-github-app", "-project", prj, "-app", "team-b")
	if count(`SELECT count(*) FROM audit_log WHERE action = 'project.github_app_set' AND details->>'app' = 'team-b' AND details->>'from' = 'team-a'`) != 1 {
		t.Error("the change is not audited with the App it replaced")
	}
	ok("set-project-github-app", "-project", prj, "-none")
	if count(`SELECT count(*) FROM project_github_apps`) != 0 || audited("project.github_app_removed") != 1 {
		t.Error("the App is not removed and audited")
	}
	fails("has no GitHub App", "set-project-github-app", "-project", prj, "-none")
	if out := ok("list-github-apps", "-organization", "example-org"); out != "" {
		t.Errorf("list after removal:\n%s", out)
	}
}

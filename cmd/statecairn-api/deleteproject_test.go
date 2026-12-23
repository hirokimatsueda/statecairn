package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

// A project without workspaces is deleted with its settings, and audited;
// one with workspaces and the default project are kept.
func TestDeleteProject(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	org := boot.OrganizationID
	exec(`INSERT INTO projects (id, organization_id, name) VALUES ('prj-empty', $1, 'empty'), ('prj-used', $1, 'used')`, org)
	exec(`INSERT INTO teams (id, organization_id, name) VALUES ('team-a', $1, 'team-a')`, org)
	exec(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ('prj-empty', 'team-a', 'write')`)
	exec(`INSERT INTO approval_policies (id, organization_id, project_id, approver_team_id) VALUES ('ap-1', $1, 'prj-empty', 'team-a')`, org)
	exec(`INSERT INTO notification_subscriptions (id, organization_id, project_id, destination, events, created_by) VALUES ('nsub-1', $1, 'prj-empty', 'team-a', '{errored}', 'system')`, org)
	exec(`INSERT INTO project_github_apps (project_id, app) VALUES ('prj-empty', 'team-a')`)
	exec(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', $1, 'prj-used', 'w', '1.17.1')`, org)

	var out strings.Builder
	if err := run(ctx, []string{"delete-project", "-project", "prj-empty", "-dry-run"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "would delete project prj-empty (empty)") || !strings.Contains(got, "  1 team roles\n") ||
		!strings.Contains(got, "  0 Google Cloud credentials\n") {
		t.Errorf("dry run:\n%s", got)
	}
	if n := count(`SELECT count(*) FROM projects WHERE id = 'prj-empty'`); n != 1 {
		t.Fatal("the dry run deleted the project")
	}

	out.Reset()
	if err := run(ctx, []string{"delete-project", "-project", "prj-empty"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "deleted project prj-empty") || !strings.Contains(got, "sc-p-") || !strings.Contains(got, "-apply.") {
		t.Errorf("delete:\n%s", got)
	}
	if n := count(`SELECT (SELECT count(*) FROM projects WHERE id = 'prj-empty') + (SELECT count(*) FROM project_team_roles) +
  (SELECT count(*) FROM approval_policies) + (SELECT count(*) FROM notification_subscriptions) + (SELECT count(*) FROM project_github_apps)`); n != 0 {
		t.Errorf("%d rows are left", n)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'project.delete' AND target_id = 'prj-empty' AND organization_id = $1
  AND details->>'name' = 'empty' AND (details->>'team roles')::int = 1 AND (details->>'GitHub App assignments')::int = 1`, org); n != 1 {
		t.Errorf("%d audit entries", n)
	}

	for _, args := range [][]string{
		{"delete-project", "-project", "prj-used"},
		{"delete-project", "-project", boot.ProjectID},
		{"delete-project", "-project", "prj-missing"},
		{"delete-project"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	if n := count(`SELECT count(*) FROM projects`); n != 2 {
		t.Errorf("%d projects left", n)
	}
}

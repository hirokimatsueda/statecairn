//go:build compat

package compattest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

const tagsConfig = `
terraform {
  cloud {
    hostname     = "HOSTNAME"
    organization = "example-org"
    workspaces {
      project = "Default Project"
      tags    = { env = "dev", team = "" }
    }
  }
}
`

func (e *env) run(args ...string) result {
	e.t.Helper()
	res := e.terraform(append(args, "-no-color")...)
	if res.exitCode != 0 {
		e.t.Fatalf("terraform %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), res.exitCode, res.stdout, res.stderr)
	}
	return res
}

// seedWorkspace inserts a workspace of the default project with tags.
func (e *env) seedWorkspace(name string, tags map[string]string) string {
	e.t.Helper()
	ctx := context.Background()
	wsID := id.New("ws")
	if _, err := e.admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, $4, $5)`,
		wsID, e.boot.OrganizationID, e.boot.ProjectID, name, terraformVersion); err != nil {
		e.t.Fatal(err)
	}
	for k, v := range tags {
		if _, err := e.admin.Exec(ctx, `INSERT INTO workspace_tags (workspace_id, key, value) VALUES ($1, $2, $3)`, wsID, k, v); err != nil {
			e.t.Fatal(err)
		}
	}
	return wsID
}

func (e *env) tags(workspace string) map[string]string {
	e.t.Helper()
	rows, err := e.admin.Query(context.Background(), `SELECT t.key, t.value FROM workspace_tags t JOIN workspaces w ON w.id = t.workspace_id WHERE w.name = $1`, workspace)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			e.t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

// The workspace commands with the tags strategy: init selects the only
// workspace with the tags, workspace new creates one with the tags (W-3)
// and the CLI's version (W-4), list and select filter by tags (W-2), and
// delete uses safe delete (W-8), or force delete (W-7) with -force.
//
// A key-only tag in the configuration (team) matches a workspace that has
// the key with any value, and the CLI leaves that value alone.
//
// workspace delete locks the workspace first (S-1); the caller's own lock
// does not stop the deletion.
func TestWorkspaceCommandsWithTags(t *testing.T) {
	e := newEnv(t)
	e.seedWorkspace("ws-a", map[string]string{"env": "dev", "team": "platform"})
	e.seedWorkspace("ws-other", map[string]string{"env": "prod"})
	e.writeConfig(tagsConfig)

	e.run("init", "-input=false")
	e.run("workspace", "new", "ws-b")
	if got := e.run("workspace", "list").stdout; got != "  ws-a\n* ws-b\n\n" {
		t.Errorf("workspace list after new:\n%q", got)
	}
	e.run("workspace", "select", "ws-a")
	e.run("workspace", "delete", "ws-b")
	e.run("workspace", "new", "ws-c")
	e.run("workspace", "select", "ws-a")
	e.run("workspace", "delete", "-force", "ws-c")
	if got := e.run("workspace", "list").stdout; got != "* ws-a\n\n" {
		t.Errorf("workspace list after delete:\n%q", got)
	}
	e.checkGolden("workspace_commands_with_tags")

	if got := e.tags("ws-a"); len(got) != 2 || got["team"] != "platform" {
		t.Errorf("tags of ws-a = %v, want them unchanged", got)
	}
	var n int
	if err := e.admin.QueryRow(context.Background(), `SELECT count(*) FROM workspaces WHERE name IN ('ws-b', 'ws-c')`).Scan(&n); err != nil || n != 0 {
		t.Errorf("deleted workspaces remain: %d, %v", n, err)
	}
	if err := e.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'workspace.delete' AND outcome = 'success'`).Scan(&n); err != nil || n != 2 {
		t.Errorf("workspace.delete audit entries: %d, %v; want 2", n, err)
	}
}

// Roles decide what the workspace commands may do: maintain may create a
// workspace but not delete it (admin), and read may not create one.
func TestWorkspaceCommandsByRole(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.seedWorkspace("ws-a", map[string]string{"env": "dev", "team": ""})
	token := func(team, role string) string {
		t.Helper()
		if _, err := e.admin.Exec(ctx, "INSERT INTO teams (id, organization_id, name) VALUES ($1, $2, $1)", team, e.boot.OrganizationID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.admin.Exec(ctx, "INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, $2, $3)", e.boot.ProjectID, team, role); err != nil {
			t.Fatal(err)
		}
		tok, _, _, err := auth.IssueToken(ctx, e.app, auth.Team, team, "system", "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	maintainer, reader := token("maintainers", "maintain"), token("readers", "read")
	e.writeConfig(tagsConfig)

	e.useToken(maintainer)
	e.run("init", "-input=false")
	e.run("workspace", "new", "ws-m")
	e.run("workspace", "select", "ws-a")
	res := e.terraform("workspace", "delete", "-lock=false", "-no-color", "ws-m")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "error deleting workspace ws-m") {
		t.Errorf("maintainer deleted a workspace: exit %d\n%s", res.exitCode, res.stderr)
	}

	e.useToken(reader)
	res = e.terraform("workspace", "new", "-no-color", "ws-r")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "error creating workspace ws-r") {
		t.Errorf("reader created a workspace: exit %d\n%s", res.exitCode, res.stderr)
	}
	e.checkGolden("workspace_commands_by_role")

	var denied int
	if err := e.admin.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE outcome = 'denied' AND action IN ('workspace.admin', 'project.create_workspace')`).Scan(&denied); err != nil || denied != 2 {
		t.Errorf("denied audit entries: %d, %v; want 2", denied, err)
	}
}

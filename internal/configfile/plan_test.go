package configfile

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/teams"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	t      *testing.T
	admin  *pgx.Conn
	app    *pgxpool.Pool
	boot   *bootstrap.Result
	teams  map[string]string
	prj    string
	ws     string
	other  string // a workspace of the default project
	linked string // a workspace linked to a repository
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, admin: admin, app: app, boot: boot, teams: map[string]string{"owners": boot.TeamID}}
	for _, name := range []string{"team-a-dev", "platform", "contractors"} {
		if f.teams[name], err = teams.Create(ctx, app, "example-org", name); err != nil {
			t.Fatal(err)
		}
	}
	f.prj, f.ws, f.other, f.linked = id.New("prj"), id.New("ws"), id.New("ws"), id.New("ws")
	f.exec(`INSERT INTO projects (id, organization_id, name) VALUES ($1, $2, 'team-a')`, f.prj, boot.OrganizationID)
	for _, w := range []struct{ id, prj, name string }{{f.ws, f.prj, "network"}, {f.linked, f.prj, "app"}, {f.other, boot.ProjectID, "elsewhere"}} {
		f.exec(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, $4, '1.17.1')`, w.id, boot.OrganizationID, w.prj, w.name)
	}
	f.exec(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (9, 'example-org', 1001)`)
	f.exec(`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ($1, 9, 555, 'example-org/infra', 'main')`, f.linked)
	return f
}

func (f *fixture) plan(file string) (*Plan, error) {
	f.t.Helper()
	parsed, err := Parse(strings.NewReader(file))
	if err != nil {
		f.t.Fatal(err)
	}
	return Compute(context.Background(), f.admin, parsed, Options{})
}

func show(p *Plan) string {
	var b strings.Builder
	if p == nil {
		return "(no plan)"
	}
	for _, c := range p.Changes {
		fmt.Fprintf(&b, "%s %s %s %s: %q -> %q\n", c.TargetType, c.Target, c.Setting, c.Key, c.From, c.To)
	}
	return b.String()
}

const planFile = `{
  "organization": "example-org",
  "projects": {
    "team-a": {
      "roles": { "team-a-dev": "write", "platform": "admin" },
      "approval_policy": { "approver_team": "platform", "required": 2 },
      "notifications": { "team-a-alerts": ["needs_attention", "errored"] },
      "workspaces": {
        "network": {
          "provider_lock_required": false,
          "runner_scope": "workspace",
          "roles": { "contractors": "none" },
          "variables": { "terraform": { "region": { "value": "ap-northeast-1" } } }
        },
        "app": { "drift_check_interval": "24h", "notifications": { "team-a-alerts": ["applied"] } }
      }
    }
  }
}`

func TestPlan(t *testing.T) {
	f := newFixture(t)
	p, err := f.plan(planFile)
	if err != nil {
		t.Fatal(err)
	}
	want := `project team-a role platform: "" -> "admin"
project team-a role team-a-dev: "" -> "write"
project team-a approval_policy : "" -> "approver_team=platform required=2 allow_self_approval=false allow_auto_apply=false"
project team-a notification team-a-alerts: "" -> "needs_attention,errored"
workspace team-a/app drift_check_interval : "" -> "24h0m0s"
workspace team-a/app notification team-a-alerts: "" -> "applied"
workspace team-a/network provider_lock_required : "true" -> "false"
workspace team-a/network runner_scope : "project" -> "workspace"
workspace team-a/network role contractors: "" -> "none"
`
	if got := show(p); got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
	if p.Variables != 1 || p.OrganizationID != f.boot.OrganizationID || len(p.Warnings) != 0 {
		t.Errorf("plan %+v", p)
	}
	// What the commands note.
	if len(p.RunnerScopes) != 1 || p.RunnerScopes[0] != (RunnerScope{WorkspaceID: f.ws, ProjectID: f.prj, Scope: "workspace"}) {
		t.Errorf("runner scopes %+v", p.RunnerScopes)
	}
	if strings.Join(p.Destinations, ",") != "team-a-alerts" {
		t.Errorf("destinations %q", p.Destinations)
	}
	for _, c := range p.Changes {
		if want := map[string]string{"project": f.prj, "workspace": map[string]string{"team-a/app": f.linked, "team-a/network": f.ws}[c.Target]}[c.TargetType]; c.TargetID != want {
			t.Errorf("%s: target %s, want %s", c.Target, c.TargetID, want)
		}
	}

	// Once the database holds the same, nothing changes.
	f.exec(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, $2, 'admin'), ($1, $3, 'write')`, f.prj, f.teams["platform"], f.teams["team-a-dev"])
	f.exec(`INSERT INTO workspace_team_roles (workspace_id, team_id, role) VALUES ($1, $2, 'none')`, f.ws, f.teams["contractors"])
	f.exec(`INSERT INTO approval_policies (id, organization_id, project_id, approver_team_id, required_approvals) VALUES ($1, $2, $3, $4, 2)`,
		id.New("ap"), f.boot.OrganizationID, f.prj, f.teams["platform"])
	f.exec(`INSERT INTO notification_subscriptions (id, organization_id, project_id, destination, events, created_by) VALUES ($1, $2, $3, 'team-a-alerts', '{needs_attention,errored}', 'system')`,
		id.New("nsub"), f.boot.OrganizationID, f.prj)
	f.exec(`INSERT INTO notification_subscriptions (id, organization_id, workspace_id, destination, events, created_by) VALUES ($1, $2, $3, 'team-a-alerts', '{applied}', 'system')`,
		id.New("nsub"), f.boot.OrganizationID, f.linked)
	f.exec(`UPDATE workspaces SET provider_lock_required = false, runner_scope = 'workspace' WHERE id = $1`, f.ws)
	f.exec(`INSERT INTO workspace_drift_checks (workspace_id, interval_seconds, next_at) VALUES ($1, 86400, now())`, f.linked)
	if p, err := f.plan(planFile); err != nil || len(p.Changes) != 0 {
		t.Errorf("plan %s, %v", show(p), err)
	}

	// Changes, and what the file leaves out is kept: a role of another
	// team, the network workspace's settings.
	f.exec(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, $2, 'read')`, f.prj, f.teams["contractors"])
	f.exec(`INSERT INTO api_tokens (id, token_sha256, owner_kind, owner_id, expires_at, created_by) VALUES ($1, sha256('t'::bytea), 'team', $2, now() + interval '1 hour', 'system')`,
		id.New("at"), f.teams["team-a-dev"])
	p, err = f.plan(`{
  "organization": "example-org",
  "projects": {
    "team-a": {
      "roles": { "team-a-dev": "maintain" },
      "approval_policy": { "approver_team": "team-a-dev", "required": 2 },
      "notifications": { "team-a-alerts": ["errored", "needs_attention", "drifted"] },
      "workspaces": { "app": { "drift_check_interval": "off" }, "network": {} }
    }
  }
}`)
	if err != nil {
		t.Fatal(err)
	}
	want = `project team-a role team-a-dev: "write" -> "maintain"
project team-a approval_policy : "approver_team=platform required=2 allow_self_approval=false allow_auto_apply=false" -> "approver_team=team-a-dev required=2 allow_self_approval=false allow_auto_apply=false"
project team-a notification team-a-alerts: "needs_attention,errored" -> "needs_attention,errored,drifted"
workspace team-a/app drift_check_interval : "24h0m0s" -> ""
`
	if got := show(p); got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "team-a-dev has 1 active tokens") {
		t.Errorf("warnings %q", p.Warnings)
	}
}

func TestPlanRefuses(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct{ name, file, want string }{
		{"organization", `{"organization": "other-org"}`, `no organization "other-org"`},
		{"project", `{"organization": "example-org", "projects": {"team-b": {}}}`, `no such project`},
		{"project by case", `{"organization": "example-org", "projects": {"Team-A": {}}}`, `no such project`},
		{"workspace", `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"nowhere": {}}}}}`, `no such workspace`},
		{"workspace of another project", `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"elsewhere": {}}}}}`, `in another project`},
		{"team", `{"organization": "example-org", "projects": {"team-a": {"roles": {"nobody": "read"}}}}`, `no team "nobody"`},
		{"approver", `{"organization": "example-org", "projects": {"team-a": {"approval_policy": {"approver_team": "nobody"}}}}`, `no team "nobody"`},
		{"owner on a project", `{"organization": "example-org", "projects": {"team-a": {"roles": {"owners": "read"}}}}`, `owns the organization`},
		{"owner on a workspace", `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {"roles": {"owners": "none"}}}}}}`, `owns the organization`},
		{"drift unlinked", `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {"drift_check_interval": "24h"}}}}}`, `linked to a repository`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := f.plan(c.file); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want %q", err, c.want)
			}
		})
	}
	// Turning off a check that is not there changes nothing.
	if p, err := f.plan(`{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {"drift_check_interval": "off"}}}}}`); err != nil || len(p.Changes) != 0 {
		t.Errorf("plan %+v, %v", p, err)
	}
}

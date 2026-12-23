package configfile

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/id"
)

func (f *fixture) apply(file string, opts Options) (*Plan, error) {
	f.t.Helper()
	parsed, err := Parse(strings.NewReader(file))
	if err != nil {
		f.t.Fatal(err)
	}
	// As the app role, as the commands connect: its grants must be
	// enough.
	return Apply(context.Background(), f.app, parsed, opts)
}

func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// audited returns the actions recorded with Source, oldest first, and the
// details of each as text.
func (f *fixture) audited() (actions, details []string) {
	f.t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT action, details::text FROM audit_log WHERE details->>'source' = 'config' ORDER BY id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a, d string
		if err := rows.Scan(&a, &d); err != nil {
			f.t.Fatal(err)
		}
		actions, details = append(actions, a), append(details, d)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return actions, details
}

func TestApply(t *testing.T) {
	f := newFixture(t)
	p, err := f.apply(planFile, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Changes) != 9 {
		t.Errorf("applied %s", show(p))
	}
	// What the plan showed is now in the database, and audited once each.
	for _, c := range []struct {
		query string
		args  []any
	}{
		{`SELECT count(*) FROM project_team_roles WHERE project_id = $1 AND team_id = $2 AND role = 'admin'`, []any{f.prj, f.teams["platform"]}},
		{`SELECT count(*) FROM project_team_roles WHERE project_id = $1 AND team_id = $2 AND role = 'write'`, []any{f.prj, f.teams["team-a-dev"]}},
		{`SELECT count(*) FROM approval_policies WHERE project_id = $1 AND approver_team_id = $2 AND required_approvals = 2`, []any{f.prj, f.teams["platform"]}},
		{`SELECT count(*) FROM notification_subscriptions WHERE project_id = $1 AND events = '{needs_attention,errored}'`, []any{f.prj}},
		{`SELECT count(*) FROM workspaces WHERE id = $1 AND NOT provider_lock_required AND runner_scope = 'workspace'`, []any{f.ws}},
		{`SELECT count(*) FROM workspace_team_roles WHERE workspace_id = $1 AND team_id = $2 AND role = 'none'`, []any{f.ws, f.teams["contractors"]}},
	} {
		if got := f.count(c.query, c.args...); got != 1 {
			t.Errorf("%s: %d, want 1", c.query, got)
		}
	}
	if got := f.count(`SELECT count(*) FROM workspace_drift_checks WHERE workspace_id = $1 AND interval_seconds = 86400 AND next_at <= now() + interval '1 day'`, f.linked); got != 1 {
		t.Errorf("%d drift checks", got)
	}
	if got := f.count(`SELECT count(*) FROM notification_subscriptions WHERE workspace_id = $1 AND events = '{applied}' AND created_by = 'system'`, f.linked); got != 1 {
		t.Errorf("%d workspace subscriptions", got)
	}
	actions, details := f.audited()
	want := []string{"project_role.set", "project_role.set", "approval_policy.set", "notification.subscription_set",
		"workspace.drift_check_set", "notification.subscription_set", "workspace.update", "workspace.runner_scope", "workspace_role.set"}
	if strings.Join(actions, " ") != strings.Join(want, " ") {
		t.Errorf("audited %q, want %q", actions, want)
	}
	if len(details) == len(want) {
		// The same details as the commands record, with the source.
		if d := details[6]; d != `{"to": false, "from": true, "source": "config", "setting": "provider_lock_required"}` {
			t.Errorf("provider lock details %s", d)
		}
		if d := details[8]; d != `{"to": "none", "source": "config", "team_id": "`+f.teams["contractors"]+`"}` {
			t.Errorf("workspace role details %s", d)
		}
		if d := details[2]; !strings.Contains(d, `"to": {"allow_auto_apply": false, "approver_team_id": "`+f.teams["platform"]+`", "required_approvals": 2, "allow_self_approval": false}`) ||
			!strings.Contains(d, `"target_id": "`+f.prj+`"`) {
			t.Errorf("policy details %s", d)
		}
	}

	// Applying again changes and audits nothing.
	if p, err := f.apply(planFile, Options{}); err != nil || len(p.Changes) != 0 {
		t.Errorf("applied again %s, %v", show(p), err)
	}
	if again, _ := f.audited(); len(again) != len(actions) {
		t.Errorf("audited %d, then %d", len(actions), len(again))
	}

	// Changes and removals.
	p, err = f.apply(`{
  "organization": "example-org",
  "projects": {
    "team-a": {
      "roles": { "team-a-dev": "maintain", "platform": "admin" },
      "approval_policy": { "approver_team": "team-a-dev", "required": 1, "allow_self_approval": true },
      "notifications": { "team-a-alerts": ["errored"] },
      "workspaces": { "app": { "drift_check_interval": "off" } }
    }
  }
}`, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Changes) != 4 {
		t.Errorf("applied %s", show(p))
	}
	if got := f.count(`SELECT count(*) FROM workspace_drift_checks WHERE workspace_id = $1`, f.linked); got != 0 {
		t.Errorf("drift check kept")
	}
	if got := f.count(`SELECT count(*) FROM approval_policies WHERE project_id = $1 AND approver_team_id = $2 AND required_approvals = 1 AND allow_self_approval`, f.prj, f.teams["team-a-dev"]); got != 1 {
		t.Errorf("policy not changed")
	}
	if got := f.count(`SELECT count(*) FROM project_team_roles WHERE project_id = $1 AND team_id = $2 AND role = 'maintain'`, f.prj, f.teams["team-a-dev"]); got != 1 {
		t.Errorf("role not changed")
	}
	actions, details = f.audited()
	if n := len(actions); n < 4 || actions[n-1] != "workspace.drift_check_unset" || !strings.Contains(details[n-4], `"from": "write"`) {
		t.Errorf("audited %q %q", actions, details)
	}
}

func TestApplyPrune(t *testing.T) {
	f := newFixture(t)
	if _, err := f.apply(planFile, Options{}); err != nil {
		t.Fatal(err)
	}
	// A file that names the project and its network workspace, but none of
	// their roles, policy or subscriptions; the app workspace is left out.
	file := `{"organization": "example-org", "projects": {"team-a": {"roles": {"platform": "admin"}, "workspaces": {"network": {}}}}}`
	parsed, err := Parse(strings.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	// Without -prune, nothing.
	if p, err := Compute(context.Background(), f.admin, parsed, Options{}); err != nil || len(p.Changes) != 0 {
		t.Errorf("plan %s, %v", show(p), err)
	}
	p, err := Compute(context.Background(), f.admin, parsed, Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	want := `project team-a role team-a-dev: "write" -> ""
project team-a approval_policy : "approver_team=platform required=2 allow_self_approval=false allow_auto_apply=false" -> ""
project team-a notification team-a-alerts: "needs_attention,errored" -> ""
workspace team-a/network role contractors: "none" -> ""
`
	if got := show(p); got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
	if _, err := f.apply(file, Options{Prune: true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		query string
		want  int
	}{
		{`SELECT count(*) FROM project_team_roles WHERE project_id = $1`, 1},
		{`SELECT count(*) FROM approval_policies WHERE project_id = $1`, 0},
		{`SELECT count(*) FROM notification_subscriptions WHERE project_id = $1`, 0},
		{`SELECT count(*) FROM workspace_team_roles r JOIN workspaces w ON w.id = r.workspace_id WHERE w.project_id = $1`, 0},
		// The workspace the file leaves out keeps its settings.
		{`SELECT count(*) FROM notification_subscriptions s JOIN workspaces w ON w.id = s.workspace_id WHERE w.project_id = $1`, 1},
		{`SELECT count(*) FROM workspace_drift_checks d JOIN workspaces w ON w.id = d.workspace_id WHERE w.project_id = $1`, 1},
	} {
		if got := f.count(c.query, f.prj); got != c.want {
			t.Errorf("%s: %d, want %d", c.query, got, c.want)
		}
	}
	actions, details := f.audited()
	n := len(actions)
	if got := strings.Join(actions[n-4:], " "); got != "project_role.remove approval_policy.delete notification.subscription_removed workspace_role.remove" {
		t.Errorf("audited %s", got)
	}
	if d := details[n-1]; d != `{"from": "none", "source": "config", "team_id": "`+f.teams["contractors"]+`"}` {
		t.Errorf("details %s", d)
	}
}

// A removal (-prune) that widens access is marked: a workspace's role
// below the project's, and an approval policy. The owner
// teams' roles are not removed.
func TestApplyPruneWidens(t *testing.T) {
	f := newFixture(t)
	f.exec(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, $2, 'write'), ($1, $3, 'read')`, f.prj, f.teams["contractors"], f.teams["platform"])
	f.exec(`INSERT INTO workspace_team_roles (workspace_id, team_id, role) VALUES ($1, $2, 'none'), ($1, $3, 'maintain'), ($1, $4, 'read'), ($5, $2, 'plan')`,
		f.ws, f.teams["contractors"], f.teams["platform"], f.teams["owners"], f.linked)
	f.exec(`INSERT INTO workspace_team_roles (workspace_id, team_id, role) VALUES ($1, $2, 'none')`, f.linked, f.teams["team-a-dev"])
	for _, w := range []string{f.ws, f.linked} {
		f.exec(`INSERT INTO approval_policies (id, organization_id, workspace_id, approver_team_id) VALUES ($1, $2, $3, $4)`,
			id.New("ap"), f.boot.OrganizationID, w, f.teams["platform"])
	}
	// The file keeps contractors' project role, removes platform's, and
	// leaves out the workspaces' roles and policies.
	file := `{"organization": "example-org", "projects": {"team-a": {"roles": {"contractors": "write"},
  "approval_policy": {"approver_team": "platform"}, "workspaces": {"network": {}, "app": {}}}}}`
	parsed, err := Parse(strings.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Compute(context.Background(), f.admin, parsed, Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for _, c := range p.Changes {
		if c.To == "" {
			got.WriteString(c.Target + " " + c.Setting + " " + c.Key + ": " + c.Widens + "\n")
		}
	}
	// contractors: none below write widens, and plan below write too;
	// team-a-dev has no project role, so none to nothing does not; nor
	// does maintain to nothing (platform's project role is removed).
	want := `team-a role platform: 
team-a/app approval_policy : the project's approval policy applies instead
team-a/app role contractors: the team gets its role on the project, write
team-a/app role team-a-dev: 
team-a/network approval_policy : the project's approval policy applies instead
team-a/network role contractors: the team gets its role on the project, write
team-a/network role platform: 
`
	if got.String() != want {
		t.Errorf("removals:\n%s\nwant:\n%s", got.String(), want)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "4 removals widen access") {
		t.Errorf("warnings %q", p.Warnings)
	}
	if _, err := Apply(context.Background(), f.app, parsed, Options{Prune: true}); err != nil {
		t.Fatal(err)
	}
	if got := f.count(`SELECT count(*) FROM workspace_team_roles WHERE team_id = $1`, f.teams["owners"]); got != 1 {
		t.Errorf("the owner team's role: %d rows", got)
	}

	// Without a project policy, removing a workspace's means no approval;
	// removing the project's, none for its workspaces without their own.
	f.exec(`INSERT INTO approval_policies (id, organization_id, workspace_id, approver_team_id) VALUES ($1, $2, $3, $4)`,
		id.New("ap"), f.boot.OrganizationID, f.ws, f.teams["platform"])
	parsed, err = Parse(strings.NewReader(`{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	p, err = Compute(context.Background(), f.admin, parsed, Options{Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	got.Reset()
	for _, c := range p.Changes {
		if c.Setting == "approval_policy" {
			got.WriteString(c.Target + ": " + c.Widens + "\n")
		}
	}
	if want := "team-a: the project's workspaces without their own policy need no approval\nteam-a/network: the workspace's runs need no approval\n"; got.String() != want {
		t.Errorf("policies:\n%s\nwant:\n%s", got.String(), want)
	}
}

// A serialization failure or a deadlock is ErrConcurrent: nothing was
// applied, and config-apply may be run again.
func TestApplyConcurrent(t *testing.T) {
	for _, code := range []string{"40001", "40P01"} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t)
			f.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'conflict' USING ERRCODE = '` + code + `'; END $$`)
			f.exec(`CREATE TRIGGER refuse BEFORE INSERT ON workspace_team_roles FOR EACH ROW EXECUTE FUNCTION refuse()`)
			if _, err := f.apply(planFile, Options{}); !errors.Is(err, ErrConcurrent) {
				t.Errorf("error %v", err)
			}
			if got := f.count(`SELECT count(*) FROM project_team_roles`); got != 0 {
				t.Errorf("%d roles", got)
			}
		})
	}
}

// One change that fails leaves everything as it was.
func TestApplyAllOrNothing(t *testing.T) {
	f := newFixture(t)
	f.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	f.exec(`CREATE TRIGGER refuse BEFORE INSERT ON workspace_team_roles FOR EACH ROW EXECUTE FUNCTION refuse()`)
	before := f.count(`SELECT count(*) FROM audit_log`)
	if _, err := f.apply(planFile, Options{}); err == nil || !strings.Contains(err.Error(), "refused") || !strings.Contains(err.Error(), "team-a/network") {
		t.Errorf("error %v", err)
	}
	for _, table := range []string{"project_team_roles", "approval_policies", "notification_subscriptions", "workspace_drift_checks"} {
		if got := f.count(`SELECT count(*) FROM ` + table); got != 0 {
			t.Errorf("%s: %d rows", table, got)
		}
	}
	if got := f.count(`SELECT count(*) FROM workspaces WHERE NOT provider_lock_required OR runner_scope <> 'project'`); got != 0 {
		t.Errorf("%d workspaces changed", got)
	}
	if after := f.count(`SELECT count(*) FROM audit_log`); after != before {
		t.Errorf("audit log grew from %d to %d", before, after)
	}
}

// A row the plan read that is gone when the change is made stops the
// apply rather than changing nothing silently.
func TestExecNeedsOneRow(t *testing.T) {
	f := newFixture(t)
	tx, err := f.admin.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := exec(context.Background(), tx, `DELETE FROM approval_policies WHERE id = $1`, id.New("ap")); err == nil {
		t.Error("no row changed, no error")
	}
}

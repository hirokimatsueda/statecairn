package teams_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/teams"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	t     *testing.T
	ctx   context.Context
	admin *pgx.Conn
	app   *pgxpool.Pool
	boot  *bootstrap.Result
	ws    string
}

// newFixture bootstraps example-org with a workspace in its default
// project. The package's functions run with the application role, as the
// operator's commands do, so the tests also check the grants.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, ctx: ctx, admin: admin, app: app, boot: boot, ws: id.New("ws")}
	f.exec(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'network', '1.17.1')`,
		f.ws, boot.OrganizationID, boot.ProjectID)
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *fixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(f.ctx, sql, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// role is the role a token of the team has on the workspace, as
// internal/auth decides it.
func (f *fixture) role(teamID string) auth.Role {
	f.t.Helper()
	r, found, err := auth.WorkspaceRole(f.ctx, f.app, &auth.Principal{Kind: auth.Team, ID: teamID}, f.ws)
	if err != nil || !found {
		f.t.Fatalf("WorkspaceRole: %v, %v", found, err)
	}
	return r
}

func TestTeamsAndRoles(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx

	team, err := teams.Create(ctx, f.app, "example-org", "network")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(team, "team-") {
		t.Errorf("team ID %q", team)
	}
	if f.role(team) != auth.RoleNone {
		t.Error("a new team has a role")
	}

	if err := teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, team, "write"); err != nil {
		t.Fatal(err)
	}
	if got := f.role(team); got != auth.RoleWrite {
		t.Errorf("after the project role: %v", got)
	}
	// The workspace override wins, in either direction.
	if err := teams.SetWorkspaceRole(ctx, f.app, f.ws, team, "read"); err != nil {
		t.Fatal(err)
	}
	if got := f.role(team); got != auth.RoleRead {
		t.Errorf("after the override: %v", got)
	}
	if err := teams.SetWorkspaceRole(ctx, f.app, f.ws, team, "none"); err != nil {
		t.Fatal(err)
	}
	if got := f.role(team); got != auth.RoleNone {
		t.Errorf("after none: %v", got)
	}
	if err := teams.RemoveWorkspaceRole(ctx, f.app, f.ws, team); err != nil {
		t.Fatal(err)
	}
	if got := f.role(team); got != auth.RoleWrite {
		t.Errorf("after removing the override: %v", got)
	}

	// Setting the same role again changes and records nothing; a change
	// records from and to.
	if err := teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, team, "write"); err != nil {
		t.Fatal(err)
	}
	if err := teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, team, "maintain"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'project_role.set' AND principal_id = 'system' AND details->>'source' = 'cli'`); n != 2 {
		t.Errorf("%d project role changes audited, want 2", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'project_role.set' AND details->>'from' = 'write' AND details->>'to' = 'maintain' AND details->>'team_id' = $1`, team); n != 1 {
		t.Error("the change is not audited with from and to")
	}
	for _, action := range []string{"team.create", "workspace_role.set", "workspace_role.remove"} {
		if n := f.count(`SELECT count(*) FROM audit_log WHERE action = $1`, action); n == 0 {
			t.Errorf("%s not audited", action)
		}
	}

	list, err := teams.List(ctx, f.app, "example-org")
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if list[0].Name != "network" || list[0].Owner || list[1].Name != "owners" || !list[1].Owner {
		t.Errorf("List = %+v", list)
	}
	if err := teams.SetWorkspaceRole(ctx, f.app, f.ws, team, "plan"); err != nil {
		t.Fatal(err)
	}
	roles, err := teams.Roles(ctx, f.app, "example-org", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []teams.Role{
		{Kind: "project", TargetID: f.boot.ProjectID, TargetName: bootstrap.DefaultProjectName, TeamID: team, TeamName: "network", Role: "maintain"},
		{Kind: "workspace", TargetID: f.ws, TargetName: bootstrap.DefaultProjectName + "/network", TeamID: team, TeamName: "network", Role: "plan"},
	}
	if len(roles) != len(want) || roles[0] != want[0] || roles[1] != want[1] {
		t.Errorf("Roles = %+v\nwant %+v", roles, want)
	}
	if roles, err := teams.Roles(ctx, f.app, "example-org", f.boot.TeamID); err != nil || len(roles) != 0 {
		t.Errorf("Roles of the owners = %+v, %v", roles, err)
	}

	if err := teams.RemoveProjectRole(ctx, f.app, f.boot.ProjectID, team); err != nil {
		t.Fatal(err)
	}
	if err := teams.RemoveProjectRole(ctx, f.app, f.boot.ProjectID, team); !errors.Is(err, teams.ErrNotFound) {
		t.Errorf("removing twice: %v", err)
	}
}

func TestRefusals(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	other, err := bootstrap.Run(ctx, f.app, bootstrap.Options{Organization: "other-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	team, err := teams.Create(ctx, f.app, "example-org", "network")
	if err != nil {
		t.Fatal(err)
	}
	otherTeam, err := teams.Create(ctx, f.app, "other-org", "network")
	if err != nil {
		t.Fatalf("the same name in another organization: %v", err)
	}

	for name, err := range map[string]error{
		"duplicate name":         second(teams.Create(ctx, f.app, "example-org", "network")),
		"invalid name":           second(teams.Create(ctx, f.app, "example-org", "a b")),
		"unknown organization":   second(teams.Create(ctx, f.app, "missing-org", "x")),
		"unknown role":           teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, team, "owner"),
		"none on a project":      teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, team, "none"),
		"unknown project":        teams.SetProjectRole(ctx, f.app, "prj-missing", team, "read"),
		"unknown team":           teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, "team-missing", "read"),
		"another organization":   teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, otherTeam, "read"),
		"another org workspace":  teams.SetWorkspaceRole(ctx, f.app, f.ws, otherTeam, "read"),
		"owner team":             teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, f.boot.TeamID, "read"),
		"owner team on a ws":     teams.SetWorkspaceRole(ctx, f.app, f.ws, f.boot.TeamID, "none"),
		"delete an owner team":   second(teams.Delete(ctx, f.app, other.TeamID)),
		"delete an unknown team": second(teams.Delete(ctx, f.app, "team-missing")),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if n := f.count(`SELECT count(*) FROM project_team_roles`) + f.count(`SELECT count(*) FROM workspace_team_roles`); n != 0 {
		t.Errorf("%d roles stored by refused calls", n)
	}
}

func second[T any](_ T, err error) error { return err }

func TestDelete(t *testing.T) {
	f := newFixture(t)
	ctx := f.ctx
	team, err := teams.Create(ctx, f.app, "example-org", "ci")
	if err != nil {
		t.Fatal(err)
	}
	if err := teams.SetProjectRole(ctx, f.app, f.boot.ProjectID, team, "write"); err != nil {
		t.Fatal(err)
	}
	if err := teams.SetWorkspaceRole(ctx, f.app, f.ws, team, "read"); err != nil {
		t.Fatal(err)
	}
	token, tokenID, _, err := auth.IssueToken(ctx, f.app, auth.Team, team, "system", "ci", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// An approver team of a policy cannot be deleted.
	f.exec(`INSERT INTO approval_policies (id, organization_id, workspace_id, approver_team_id, required_approvals, allow_self_approval, allow_auto_apply)
VALUES ('ap-1', $1, $2, $3, 1, false, false)`, f.boot.OrganizationID, f.ws, team)
	if _, err := teams.Delete(ctx, f.app, team); err == nil || !strings.Contains(err.Error(), "approval policies") {
		t.Errorf("deleted an approver team: %v", err)
	}
	f.exec(`DELETE FROM approval_policies`)
	// Nor one that an unfinished run waits for.
	f.exec(`INSERT INTO configuration_versions (id, workspace_id, created_by) VALUES ('cv-1', $1, 'system')`, f.ws)
	f.exec(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by, approvals_required, approver_team_id, allow_self_approval)
VALUES ('run-1', $1, 'cv-1', 'planned', '1.17.1', 'system', 1, $2, false)`, f.ws, team)
	if _, err := teams.Delete(ctx, f.app, team); err == nil || !strings.Contains(err.Error(), "run-1") {
		t.Errorf("deleted the approver team of an unfinished run: %v", err)
	}
	f.exec(`UPDATE runs SET status = 'discarded'`)

	revoked, err := teams.Delete(ctx, f.app, team)
	if err != nil || revoked != 1 {
		t.Fatalf("Delete = %d, %v", revoked, err)
	}
	if n := f.count(`SELECT count(*) FROM teams WHERE id = $1`, team) + f.count(`SELECT count(*) FROM project_team_roles`) + f.count(`SELECT count(*) FROM workspace_team_roles`); n != 0 {
		t.Errorf("%d rows left", n)
	}
	// The token stays, revoked, for the audit log.
	if n := f.count(`SELECT count(*) FROM api_tokens WHERE id = $1 AND revoked_at IS NOT NULL`, tokenID); n != 1 {
		t.Error("the team's token is not revoked")
	}
	if _, err := auth.Authenticate(ctx, f.app, "Bearer "+token); err == nil {
		t.Error("the deleted team's token still authenticates")
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'team.delete' AND target_id = $1 AND (details->>'tokens_revoked')::int = 1`, team); n != 1 {
		t.Error("deletion not audited")
	}
}

package auth_test

import (
	"errors"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
)

// The fixture:
//
//	org-1 owned by team-owner
//	  prj-1: team-dev write, team-ro read, team-plan plan, team-x2 (of org-2) admin
//	    ws-1: no overrides
//	    ws-2: team-dev overridden to read, team-ro overridden to maintain
//	    ws-3: team-dev overridden to none
//	  prj-2: no roles
//	    ws-4
//	org-2 with team-x2
//
// user-1 belongs to team-ro and team-plan; user-2 to no team.
func TestAuthorize(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	for _, sql := range []string{
		"INSERT INTO organizations (id, name) VALUES ('org-1', 'org-one'), ('org-2', 'org-two')",
		"INSERT INTO teams (id, organization_id, name) VALUES ('team-owner', 'org-1', 'owners'), ('team-dev', 'org-1', 'dev'), ('team-ro', 'org-1', 'ro'), ('team-plan', 'org-1', 'plan'), ('team-x2', 'org-2', 'x2')",
		"INSERT INTO org_owners VALUES ('org-1', 'team-owner')",
		// A row that wrongly links a team to another organization must not count.
		"INSERT INTO org_owners VALUES ('org-1', 'team-x2')",
		"INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, 'u1'), ('user-2', 2, 'u2')",
		"INSERT INTO team_members (team_id, user_id) VALUES ('team-ro', 'user-1'), ('team-plan', 'user-1')",
		"INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'one'), ('prj-2', 'org-1', 'two')",
		"INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', 'w1', '1.17.1'), ('ws-2', 'org-1', 'prj-1', 'w2', '1.17.1'), ('ws-3', 'org-1', 'prj-1', 'w3', '1.17.1'), ('ws-4', 'org-1', 'prj-2', 'w4', '1.17.1')",
		"INSERT INTO project_team_roles VALUES ('prj-1', 'team-dev', 'write'), ('prj-1', 'team-ro', 'read'), ('prj-1', 'team-plan', 'plan'), ('prj-1', 'team-x2', 'admin')",
		"INSERT INTO workspace_team_roles VALUES ('ws-2', 'team-dev', 'read'), ('ws-2', 'team-ro', 'maintain'), ('ws-3', 'team-dev', 'none')",
	} {
		mustExec(t, admin, sql)
	}

	team := func(id string) *auth.Principal { return &auth.Principal{Kind: auth.Team, ID: id, TokenID: "at-" + id} }
	user := func(id string) *auth.Principal { return &auth.Principal{Kind: auth.User, ID: id, TokenID: "at-" + id} }

	cases := []struct {
		p        *auth.Principal
		perm     auth.Permission
		resource string
		allowed  bool
	}{
		// Owners are admin everywhere, including projects without roles.
		{team("team-owner"), auth.ManageOrganization, "org-1", true},
		{team("team-owner"), auth.AdminWorkspace, "ws-4", true},
		{team("team-owner"), auth.AdminProject, "prj-2", true},
		{team("team-owner"), auth.AdminWorkspace, "ws-3", true},

		// The project role applies to workspaces without an override.
		{team("team-dev"), auth.QueueApply, "ws-1", true},
		{team("team-dev"), auth.ReadSensitive, "ws-1", true},
		{team("team-dev"), auth.UpdateVariables, "ws-1", false},
		{team("team-dev"), auth.CreateWorkspace, "prj-1", false},
		{team("team-dev"), auth.ReadProject, "prj-1", true},
		{team("team-dev"), auth.ManageOrganization, "org-1", false},
		// An override can weaken the role ...
		{team("team-dev"), auth.ReadWorkspace, "ws-2", true},
		{team("team-dev"), auth.QueueApply, "ws-2", false},
		{team("team-dev"), auth.ReadWorkspace, "ws-3", false},
		// ... and the project role does not reach other projects.
		{team("team-dev"), auth.ReadWorkspace, "ws-4", false},
		{team("team-dev"), auth.ReadProject, "prj-2", false},

		// plan may queue speculative plans and read State (A5, revised
		// 2026-12-11), but not apply; read may do neither.
		{team("team-plan"), auth.QueuePlan, "ws-1", true},
		{team("team-plan"), auth.QueueApply, "ws-1", false},
		{team("team-plan"), auth.ReadSensitive, "ws-1", true},
		{team("team-plan"), auth.LockWorkspace, "ws-1", false},
		{team("team-ro"), auth.QueuePlan, "ws-1", false},
		{team("team-ro"), auth.ReadSensitive, "ws-1", false},

		// A user gets the strongest role of their teams.
		{user("user-1"), auth.QueuePlan, "ws-1", true},       // plan via team-plan
		{user("user-1"), auth.QueueApply, "ws-1", false},     // neither team has write
		{user("user-1"), auth.UpdateVariables, "ws-2", true}, // maintain via the override of team-ro
		{user("user-1"), auth.AdminWorkspace, "ws-2", false},
		{user("user-2"), auth.ReadWorkspace, "ws-1", false},

		// Teams of another organization have no role here, even when
		// assigned one.
		{team("team-x2"), auth.ReadWorkspace, "ws-1", false},
		{team("team-x2"), auth.ManageOrganization, "org-1", false},
	}
	for _, c := range cases {
		err := auth.Authorize(ctx, app, c.p, c.perm, c.resource)
		if c.allowed && err != nil {
			t.Errorf("%s %s on %s: err = %v, want allowed", c.p.ID, c.perm, c.resource, err)
		}
		if !c.allowed && !errors.Is(err, jsonapi.ErrNotFound) {
			t.Errorf("%s %s on %s: err = %v, want not found", c.p.ID, c.perm, c.resource, err)
		}
	}

	// Every denial is in the audit log; allowed operations are recorded by
	// their handlers instead.
	var denied int
	for _, c := range cases {
		if !c.allowed {
			denied++
		}
	}
	got := auditRows(t, admin)
	if len(got) != denied {
		t.Fatalf("%d audit entries, want %d", len(got), denied)
	}
	if want := (auditRow{"org-1", "team-dev", "workspace.update_variables", "workspace", "ws-1", "denied", `{"role": "write", "token_id": "at-team-dev"}`}); got[0] != want {
		t.Errorf("first entry = %+v, want %+v", got[0], want)
	}

	// A resource that does not exist gets the same error, without an
	// audit entry.
	before := len(got)
	for _, c := range []struct {
		perm auth.Permission
		id   string
	}{{auth.ReadWorkspace, "ws-missing"}, {auth.ReadProject, "prj-missing"}, {auth.ManageOrganization, "org-missing"}} {
		if err := auth.Authorize(ctx, app, team("team-owner"), c.perm, c.id); !errors.Is(err, jsonapi.ErrNotFound) {
			t.Errorf("%s: err = %v, want not found", c.id, err)
		}
	}
	if n := len(auditRows(t, admin)); n != before {
		t.Errorf("missing resources wrote %d audit entries", n-before)
	}

	if err := auth.Authorize(ctx, app, team("team-owner"), "workspace.fly", "ws-1"); err == nil || errors.Is(err, jsonapi.ErrNotFound) {
		t.Errorf("unknown permission: err = %v", err)
	}
}

// WorkspaceRoles must agree with Authorize: it lists the workspaces a
// caller may read, with the same role.
func TestWorkspaceRolesAgreesWithAuthorize(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	for _, sql := range []string{
		"INSERT INTO organizations (id, name) VALUES ('org-1', 'org-one'), ('org-2', 'org-two')",
		"INSERT INTO teams (id, organization_id, name) VALUES ('team-owner', 'org-1', 'owners'), ('team-a', 'org-1', 'a'), ('team-b', 'org-1', 'b'), ('team-x', 'org-2', 'x')",
		"INSERT INTO org_owners VALUES ('org-1', 'team-owner')",
		"INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, 'u1')",
		"INSERT INTO team_members (team_id, user_id) VALUES ('team-a', 'user-1'), ('team-b', 'user-1')",
		"INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'one'), ('prj-2', 'org-1', 'two')",
		"INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', 'w1', 'v'), ('ws-2', 'org-1', 'prj-1', 'w2', 'v'), ('ws-3', 'org-1', 'prj-2', 'w3', 'v'), ('ws-4', 'org-1', 'prj-2', 'w4', 'v')",
		"INSERT INTO project_team_roles VALUES ('prj-1', 'team-a', 'read'), ('prj-1', 'team-b', 'write'), ('prj-1', 'team-x', 'admin')",
		"INSERT INTO workspace_team_roles VALUES ('ws-2', 'team-b', 'none'), ('ws-3', 'team-a', 'maintain'), ('ws-4', 'team-a', 'none')",
	} {
		mustExec(t, admin, sql)
	}
	for _, p := range []*auth.Principal{
		{Kind: auth.Team, ID: "team-owner"}, {Kind: auth.Team, ID: "team-a"}, {Kind: auth.Team, ID: "team-b"},
		{Kind: auth.Team, ID: "team-x"}, {Kind: auth.User, ID: "user-1"},
	} {
		owner, roles, err := auth.WorkspaceRoles(ctx, app, p, "org-1")
		if err != nil {
			t.Fatal(err)
		}
		for _, ws := range []string{"ws-1", "ws-2", "ws-3", "ws-4"} {
			want, _, err := auth.WorkspaceRole(ctx, app, p, ws)
			if err != nil {
				t.Fatal(err)
			}
			got, listed := roles[ws]
			if owner {
				got, listed = auth.RoleAdmin, true
			}
			if listed != (want >= auth.RoleRead) || (listed && got != want) {
				t.Errorf("%s on %s: listed=%v role=%s, Authorize role=%s", p.ID, ws, listed, got, want)
			}
		}
	}
}

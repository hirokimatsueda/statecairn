package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/teams"
)

// The commands are thin: internal/teams has the detailed tests. These
// check the flags and the output.
func TestTeamCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'network', '1.17.1')`,
		ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := run(ctx, []string{"create-team", "-organization", "example-org", "-name", "ci"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	team := strings.TrimSpace(out.String())
	if !strings.HasPrefix(team, "team-") {
		t.Fatalf("create-team printed %q", out.String())
	}
	for _, args := range [][]string{
		{"set-project-role", "-project", boot.ProjectID, "-team", team, "-role", "write"},
		{"set-workspace-role", "-workspace", ws, "-team", team, "-role", "none"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
	}

	out.Reset()
	if err := run(ctx, []string{"list-teams", "-organization", "example-org"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), team+" ci members=0 active-tokens=0") || !strings.Contains(out.String(), boot.TeamID+" owners members=0 active-tokens=1 owner") {
		t.Errorf("list-teams:\n%s", out.String())
	}
	out.Reset()
	if err := run(ctx, []string{"list-roles", "-organization", "example-org", "-team", team}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := "project " + boot.ProjectID + " (" + bootstrap.DefaultProjectName + ") " + team + " (ci) write\n" +
		"workspace " + ws + " (" + bootstrap.DefaultProjectName + "/network) " + team + " (ci) none\n"
	if out.String() != want {
		t.Errorf("list-roles:\n%s\nwant\n%s", out.String(), want)
	}

	for _, args := range [][]string{
		{"remove-workspace-role", "-workspace", ws, "-team", team},
		{"remove-project-role", "-project", boot.ProjectID, "-team", team},
		{"delete-team", "-team", team},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
	}

	for _, args := range [][]string{
		{"create-team", "-organization", "example-org"},
		{"set-project-role", "-project", boot.ProjectID, "-team", team},
		{"remove-project-role", "-project", boot.ProjectID, "-team", team, "-role", "read"},
		{"set-workspace-role", "-workspace", ws, "-role", "read"},
		{"list-roles"},
		{"delete-team", "-team", team, "extra"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}

func TestCreateTeamToken(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	team, err := teams.Create(ctx, app, "example-org", "ci")
	if err != nil {
		t.Fatal(err)
	}
	if err := teams.SetProjectRole(ctx, app, boot.ProjectID, team, "write"); err != nil {
		t.Fatal(err)
	}

	var out, errOut strings.Builder
	if err := run(ctx, []string{"create-team-token", "-team", team, "-ttl", "2160h", "-description", "network CI"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(out.String())
	p, err := auth.Authenticate(ctx, app, "Bearer "+token)
	if err != nil || p.Kind != auth.Team || p.ID != team {
		t.Fatalf("Authenticate = %+v, %v", p, err)
	}
	// Its permissions are the team's roles.
	if err := auth.Authorize(ctx, app, p, auth.ReadProject, boot.ProjectID); err != nil {
		t.Errorf("read the project: %v", err)
	}
	if err := auth.Authorize(ctx, app, p, auth.CreateWorkspace, boot.ProjectID); err == nil {
		t.Error("write may create workspaces")
	}
	if strings.Contains(errOut.String(), "warning") {
		t.Errorf("warned for a team that does not own: %s", errOut.String())
	}
	var n int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM api_tokens WHERE owner_id = $1 AND description = 'network CI'
  AND expires_at BETWEEN now() + interval '89 days' AND now() + interval '91 days'`, team).Scan(&n); err != nil || n != 1 {
		t.Errorf("stored tokens: %d, %v", n, err)
	}
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'api_token.create' AND principal_id = 'system'
  AND details->>'owner_id' = $1 AND details->>'source' = 'cli'`, team).Scan(&n); err != nil || n != 1 {
		t.Errorf("audited: %d, %v", n, err)
	}

	// An owner team's token is an organization administrator: warn.
	errOut.Reset()
	if err := run(ctx, []string{"create-team-token", "-team", boot.TeamID}, io.Discard, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "administrator of the whole organization") {
		t.Errorf("no warning for an owner team: %s", errOut.String())
	}

	// Making a team with tokens an approver team warns too.
	errOut.Reset()
	if err := run(ctx, []string{"set-approval-policy", "-project", boot.ProjectID, "-approver-team", team}, io.Discard, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "has 1 active tokens") {
		t.Errorf("no warning for an approver team with tokens: %s", errOut.String())
	}

	for _, args := range [][]string{
		{"create-team-token"},
		{"create-team-token", "-team", "team-missing"},
		{"create-team-token", "-team", team, "-ttl", "8761h"},
		{"create-team-token", "-team", team, "-ttl", "0s"},
		{"create-team-token", "-team", team, "-description", "two\nlines"},
		{"create-team-token", "-team", team, "-description", strings.Repeat("x", 101)},
	} {
		out.Reset()
		if err := run(ctx, args, &out, io.Discard); err == nil || out.Len() != 0 {
			t.Errorf("%q: err = %v, printed %q", args, err, out.String())
		}
	}
}

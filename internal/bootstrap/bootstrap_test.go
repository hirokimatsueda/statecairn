package bootstrap_test

import (
	"context"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

func TestRun(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()

	res, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	// The token works and makes its holder an owner of the organization.
	p, err := auth.Authenticate(ctx, app, "Bearer "+res.Token)
	if err != nil {
		t.Fatal(err)
	}
	if p.Kind != auth.Team || p.ID != res.TeamID || p.TokenID != res.TokenID {
		t.Errorf("principal = %+v, want team %s", p, res.TeamID)
	}
	if err := auth.Authorize(ctx, app, p, auth.ManageOrganization, res.OrganizationID); err != nil {
		t.Errorf("owner team cannot manage the organization: %v", err)
	}

	rows, err := admin.Query(ctx, "SELECT organization_id, principal_id, action, target_id FROM audit_log ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var got [][4]string
	for rows.Next() {
		var r [4]string
		if err := rows.Scan(&r[0], &r[1], &r[2], &r[3]); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	org := res.OrganizationID
	want := [][4]string{
		{org, "system", "organization.create", org},
		{org, "system", "team.create", res.TeamID},
		{org, "system", "organization.add_owner", org},
		{org, "system", "project.create", res.ProjectID},
		{org, "system", "api_token.create", res.TokenID},
	}
	if len(got) != len(want) {
		t.Fatalf("audit log = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("audit entry %d = %v, want %v", i, got[i], want[i])
		}
	}

	// The default project exists and is the only one.
	var name string
	if err := admin.QueryRow(ctx, "SELECT name FROM projects WHERE organization_id = $1 AND is_default", org).Scan(&name); err != nil || name != bootstrap.DefaultProjectName {
		t.Errorf("default project = %q, %v", name, err)
	}

	// A second run for the same organization fails and leaves nothing
	// behind.
	if _, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "other", TokenTTL: time.Hour}); err == nil {
		t.Error("second bootstrap succeeded")
	}
	var teams, tokens, entries int
	if err := admin.QueryRow(ctx, "SELECT (SELECT count(*) FROM teams), (SELECT count(*) FROM api_tokens), (SELECT count(*) FROM audit_log)").Scan(&teams, &tokens, &entries); err != nil {
		t.Fatal(err)
	}
	if teams != 1 || tokens != 1 || entries != len(want) {
		t.Errorf("after the failed run: %d teams, %d tokens, %d audit entries", teams, tokens, entries)
	}
}

func TestRunRejects(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()
	for _, o := range []bootstrap.Options{
		{Organization: "", Team: "owners", TokenTTL: time.Hour},
		{Organization: "bad name", Team: "owners", TokenTTL: time.Hour},
		{Organization: "example-org", Team: "own/ers", TokenTTL: time.Hour},
		// A token lifetime beyond the team maximum rolls everything back.
		{Organization: "example-org", Team: "owners", TokenTTL: auth.MaxTeamTokenTTL + time.Hour},
	} {
		if _, err := bootstrap.Run(ctx, app, o); err == nil {
			t.Errorf("%+v: succeeded", o)
		}
	}
	var orgs int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM organizations").Scan(&orgs); err != nil || orgs != 0 {
		t.Errorf("organizations = %d, %v; want none", orgs, err)
	}
}

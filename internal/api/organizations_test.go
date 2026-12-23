package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fixture is an organization made by the bootstrap command, plus:
//
//   - team dev of the same organization, with the read role on project
//     "dev-project" only
//   - team outsider of another organization
type fixture struct {
	t        *testing.T
	admin    *pgx.Conn
	app      *pgxpool.Pool
	handler  http.Handler
	boot     *bootstrap.Result
	owner    string // tokens
	dev      string
	outsider string
	devProj  string // ID of dev-project
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	other, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "other-org", Team: "outsider", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	dbtest.SeedTerraformVersions(t, admin, "1.17.1", "1.17.0")
	f := &fixture{t: t, admin: admin, app: app, handler: NewHandler(app, Options{}), boot: boot, owner: boot.Token, outsider: other.Token, devProj: "prj-dev"}
	for _, sql := range []string{
		"INSERT INTO teams (id, organization_id, name) VALUES ('team-dev', '" + boot.OrganizationID + "', 'dev')",
		"INSERT INTO projects (id, organization_id, name) VALUES ('prj-dev', '" + boot.OrganizationID + "', 'dev-project'), ('prj-hidden', '" + boot.OrganizationID + "', 'hidden')",
		"INSERT INTO project_team_roles VALUES ('prj-dev', 'team-dev', 'read')",
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if f.dev, _, _, err = auth.IssueToken(ctx, app, auth.Team, "team-dev", "system", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) do(method, path, token, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/vnd.api+json")
	}
	r.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	return rec
}

// deniedCount returns the number of denied audit entries for action.
func (f *fixture) deniedCount(action string) int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM audit_log WHERE outcome = 'denied' AND action = $1", action).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

const notFound = `{"errors":[{"status":"404","title":"not found"}]}`

func TestEntitlementSet(t *testing.T) {
	f := newFixture(t)
	const path = "/api/v2/organizations/example-org/entitlement-set"

	want := `{"data":{"type":"entitlement-sets","id":"` + f.boot.OrganizationID + `","attributes":{"operations":true,"state-storage":true,"teams":true}}}`
	for _, tok := range []string{f.owner, f.dev} {
		rec := f.do(http.MethodGet, path, tok, "")
		if rec.Code != http.StatusOK || trimmed(rec) != want {
			t.Errorf("status %d body %s, want 200 %s", rec.Code, rec.Body, want)
		}
	}

	// Another organization's team and a missing organization get the same
	// 404; only the first is audited.
	for _, c := range []struct{ path, token string }{
		{path, f.outsider},
		{"/api/v2/organizations/no-such-org/entitlement-set", f.owner},
		// Names are matched exactly.
		{"/api/v2/organizations/EXAMPLE-ORG/entitlement-set", f.owner},
	} {
		rec := f.do(http.MethodGet, c.path, c.token, "")
		if rec.Code != http.StatusNotFound || trimmed(rec) != notFound {
			t.Errorf("%s: status %d body %s, want 404", c.path, rec.Code, rec.Body)
		}
	}
	if n := f.deniedCount("organization.read"); n != 1 {
		t.Errorf("%d denied organization.read entries, want 1", n)
	}
}

func (f *fixture) appPool() *pgxpool.Pool { return f.app }

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
)

// fakeGitHub answers the App endpoints link-team uses.
func fakeGitHub(t *testing.T) *githubapp.App {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/example-org/installation":
			_, _ = io.WriteString(w, `{"id": 7, "account": {"login": "example-org", "id": 1001}}`)
		case "/app/installations/7/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_x", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		case "/orgs/example-org/teams/platform":
			_, _ = io.WriteString(w, `{"id": 77, "slug": "platform", "name": "Platform"}`)
		case "/orgs/example-org/teams/security":
			_, _ = io.WriteString(w, `{"id": 78, "slug": "security", "name": "Security"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app, err := githubapp.New(githubapp.Config{ClientID: "Iv1.x", BaseURL: srv.URL,
		PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func TestLinkAndUnlinkTeam(t *testing.T) {
	admin, _ := dbtest.Migrated(t)
	ctx := context.Background()
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	for _, sql := range []string{
		"INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')",
		"INSERT INTO teams (id, organization_id, name) VALUES ('team-1', 'org-1', 'platform')",
		"INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, 'octocat')",
		"INSERT INTO team_members (team_id, user_id) VALUES ('team-1', 'user-1')",
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	app := fakeGitHub(t)
	org := githubapp.Org{Login: "example-org", ID: 1001}
	members := func() int {
		var n int
		if err := admin.QueryRow(ctx, "SELECT count(*) FROM team_members WHERE team_id = 'team-1'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A new link removes the members, who are added back at sign-in.
	gt, removed, err := linkTeam(ctx, admin, app, "team-1", org, "platform")
	if err != nil || gt.ID != 77 || removed != 1 || members() != 0 {
		t.Fatalf("link: %+v, removed %d, %v; members %d", gt, removed, err, members())
	}
	var orgID, teamID int64
	var slug string
	if err := admin.QueryRow(ctx, "SELECT github_org_id, github_team_id, github_team_slug FROM teams WHERE id = 'team-1'").Scan(&orgID, &teamID, &slug); err != nil || orgID != 1001 || teamID != 77 || slug != "platform" {
		t.Errorf("link stored %d %d %q, %v", orgID, teamID, slug, err)
	}

	// Linking again to the same GitHub team keeps the members.
	if _, err := admin.Exec(ctx, "INSERT INTO team_members (team_id, user_id) VALUES ('team-1', 'user-1')"); err != nil {
		t.Fatal(err)
	}
	if _, removed, err := linkTeam(ctx, admin, app, "team-1", org, "platform"); err != nil || removed != 0 || members() != 1 {
		t.Errorf("relink: removed %d, %v; members %d", removed, err, members())
	}
	// Another GitHub team removes them.
	if _, removed, err := linkTeam(ctx, admin, app, "team-1", org, "security"); err != nil || removed != 1 {
		t.Errorf("link to another team: removed %d, %v", removed, err)
	}

	if _, _, err := linkTeam(ctx, admin, app, "team-1", org, "missing"); err == nil {
		t.Error("linked a missing GitHub team")
	}
	if _, _, err := linkTeam(ctx, admin, app, "team-missing", org, "platform"); err == nil {
		t.Error("linked a missing statecairn team")
	}
	if _, _, err := linkTeam(ctx, admin, app, "team-1", githubapp.Org{Login: "example-org", ID: 9}, "platform"); err == nil {
		t.Error("linked through an installation of another account")
	}

	if _, err := admin.Exec(ctx, "INSERT INTO team_members (team_id, user_id) VALUES ('team-1', 'user-1')"); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"unlink-team", "-team", "team-1"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	var linked bool
	if err := admin.QueryRow(ctx, "SELECT github_org IS NOT NULL OR github_team_id IS NOT NULL FROM teams WHERE id = 'team-1'").Scan(&linked); err != nil || linked || members() != 0 {
		t.Errorf("after unlink: linked %v, members %d, %v", linked, members(), err)
	}
	var entries int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE action IN ('team.link', 'team.unlink') AND details->>'source' = 'cli'").Scan(&entries); err != nil || entries != 4 {
		t.Errorf("audit entries %d, %v", entries, err)
	}
	if err := run(ctx, []string{"unlink-team", "-team", "team-missing"}, io.Discard, io.Discard); err == nil {
		t.Error("unlinked a missing team")
	}
}

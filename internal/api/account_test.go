package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
)

func TestAccountDetails(t *testing.T) {
	f := newFixture(t)
	f.exec("INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, 'octocat')")
	token, _, _, err := auth.IssueToken(context.Background(), f.appPool(), auth.User, "user-1", "system", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	rec := f.do(http.MethodGet, "/api/v2/account/details", token, "")
	want := `{"data":{"type":"users","id":"user-1","attributes":{"username":"octocat"}}}`
	if rec.Code != http.StatusOK || trimmed(rec) != want {
		t.Errorf("user: %d %s, want %s", rec.Code, rec.Body, want)
	}

	// Team tokens cannot log in; the reason reaches the CLI user.
	rec = f.do(http.MethodGet, "/api/v2/account/details", f.owner, "")
	if rec.Code != http.StatusForbidden || trimmed(rec) != `{"errors":[{"status":"403","title":"forbidden","detail":"team tokens cannot be used for terraform login; write a team token to the CLI configuration instead"}]}` {
		t.Errorf("team: %d %s", rec.Code, rec.Body)
	}
}

func TestListOrganizations(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.exec("INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, 'octocat'), ('user-2', 2, 'loner')")
	// user-1 belongs to two teams of example-org and one of other-org.
	f.exec("INSERT INTO teams (id, organization_id, name) SELECT 'team-o2', id, 'o2' FROM organizations WHERE name = 'other-org'")
	f.exec("INSERT INTO team_members (team_id, user_id) VALUES ('team-dev', 'user-1'), ($1, 'user-1'), ('team-o2', 'user-1')", f.boot.TeamID)

	list := func(token, query string) (int, []string, map[string]any) {
		rec := f.do(http.MethodGet, "/api/v2/organizations"+query, token, "")
		var d struct {
			Data []struct {
				Type       string         `json:"type"`
				ID         string         `json:"id"`
				Attributes map[string]any `json:"attributes"`
			} `json:"data"`
			Meta struct {
				Pagination map[string]any `json:"pagination"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, o := range d.Data {
			if o.Type != "organizations" || o.ID != o.Attributes["name"] || o.Attributes["max-ttl-enabled"] != false {
				t.Errorf("organization = %+v", o)
			}
			names = append(names, o.ID)
		}
		return rec.Code, names, d.Meta.Pagination
	}

	tokens := map[string]string{}
	for _, u := range []string{"user-1", "user-2"} {
		tok, _, _, err := auth.IssueToken(ctx, f.appPool(), auth.User, u, "system", "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		tokens[u] = tok
	}
	cases := []struct {
		token string
		want  []string
	}{
		{tokens["user-1"], []string{"example-org", "other-org"}},
		{tokens["user-2"], nil},
		{f.owner, []string{"example-org"}},
		{f.outsider, []string{"other-org"}},
	}
	for _, c := range cases {
		code, got, _ := list(c.token, "")
		if code != http.StatusOK || !slices.Equal(got, c.want) {
			t.Errorf("%d %q, want %q", code, got, c.want)
		}
	}
	// The CLI asks for 100 per page and stops when next-page is absent.
	if code, got, p := list(tokens["user-1"], "?page%5Bsize%5D=1"); code != http.StatusOK || len(got) != 1 || p["next-page"] != 2.0 {
		t.Errorf("page 1: %d %q %v", code, got, p)
	}
}

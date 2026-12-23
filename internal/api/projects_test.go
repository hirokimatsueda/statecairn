package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
)

type listedProjects struct {
	Data []struct {
		Type       string `json:"type"`
		ID         string `json:"id"`
		Attributes struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		} `json:"attributes"`
		Relationships struct {
			Organization struct {
				Data struct{ Type, ID string } `json:"data"`
			} `json:"organization"`
		} `json:"relationships"`
	} `json:"data"`
	Meta struct {
		Pagination map[string]any `json:"pagination"`
	} `json:"meta"`
}

func (f *fixture) listProjects(token, query string) (int, listedProjects) {
	f.t.Helper()
	rec := f.do(http.MethodGet, "/api/v2/organizations/example-org/projects?"+query, token, "")
	var out listedProjects
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			f.t.Fatal(err)
		}
	}
	return rec.Code, out
}

func names(l listedProjects) []string {
	var out []string
	for _, p := range l.Data {
		out = append(out, p.Attributes.Name)
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestListProjects(t *testing.T) {
	f := newFixture(t)

	cases := []struct {
		token, query string
		want         []string
	}{
		// Owners see every project, sorted by name without regard to case.
		{f.owner, "", []string{"Default Project", "dev-project", "hidden"}},
		// filter[names] is a comma-separated list matched without regard to
		// case; the CLI sends the name from the cloud block.
		{f.owner, "filter%5Bnames%5D=DEV-PROJECT", []string{"dev-project"}},
		{f.owner, "filter[names]=hidden,default+project", []string{"Default Project", "hidden"}},
		{f.owner, "filter[names]=missing", nil},
		// Other teams see the projects they have a role on.
		{f.dev, "", []string{"dev-project"}},
		{f.dev, "filter[names]=hidden", nil},
	}
	for _, c := range cases {
		code, got := f.listProjects(c.token, c.query)
		if code != http.StatusOK || !equal(names(got), c.want) {
			t.Errorf("%q: status %d, names %q; want %q", c.query, code, names(got), c.want)
		}
		if got.Meta.Pagination["total-count"] != float64(len(c.want)) {
			t.Errorf("%q: pagination = %v", c.query, got.Meta.Pagination)
		}
	}

	_, got := f.listProjects(f.owner, "filter[names]=dev-project")
	p := got.Data[0]
	if p.Type != "projects" || p.ID != f.devProj || p.Relationships.Organization.Data.Type != "organizations" || p.Relationships.Organization.Data.ID != "example-org" {
		t.Errorf("project = %+v", p)
	}

	// Pages.
	code, got := f.listProjects(f.owner, url.Values{"page[size]": {"2"}, "page[number]": {"2"}}.Encode())
	if code != http.StatusOK || !equal(names(got), []string{"hidden"}) || got.Meta.Pagination["total-pages"] != 2.0 {
		t.Errorf("page 2: %d %q %v", code, names(got), got.Meta.Pagination)
	}
	if code, _ := f.listProjects(f.owner, "page[size]=0"); code != http.StatusBadRequest {
		t.Errorf("page[size]=0: status %d, want 400", code)
	}

	if code, _ := f.listProjects(f.outsider, ""); code != http.StatusNotFound {
		t.Errorf("outsider: status %d, want 404", code)
	}
}

func TestCreateProject(t *testing.T) {
	f := newFixture(t)
	const path = "/api/v2/organizations/example-org/projects"
	body := func(name string) string {
		b, _ := json.Marshal(map[string]any{"data": map[string]any{"type": "projects", "attributes": map[string]any{"name": name}}})
		return string(b)
	}

	rec := f.do(http.MethodPost, path, f.owner, body("team-a"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	var created struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Data.Attributes.Name != "team-a" {
		t.Fatalf("body %s: %v", rec.Body, err)
	}
	var auditCount int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM audit_log WHERE action = 'project.create' AND outcome = 'success' AND target_id = $1 AND principal_id = $2",
		created.Data.ID, f.boot.TeamID).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Errorf("audit entries for the new project: %d, %v", auditCount, err)
	}
	if code, got := f.listProjects(f.owner, "filter[names]=team-a"); code != http.StatusOK || len(got.Data) != 1 || got.Data[0].ID != created.Data.ID {
		t.Errorf("new project not listed: %d %+v", code, got)
	}

	cases := []struct {
		name, token, body string
		want              int
	}{
		{"same name in other case", f.owner, body("TEAM-A"), http.StatusConflict},
		{"name too short", f.owner, body("ab"), http.StatusUnprocessableEntity},
		{"leading space", f.owner, body(" abc"), http.StatusUnprocessableEntity},
		{"slash", f.owner, body("a/b/c"), http.StatusUnprocessableEntity},
		{"wrong type", f.owner, `{"data":{"type":"workspaces","attributes":{"name":"abc"}}}`, http.StatusConflict},
		// A member that is not an owner gets 403 rather than 404: the CLI
		// would read a 404 as "no project" and go on.
		{"not an owner", f.dev, body("team-b"), http.StatusForbidden},
		{"other organization", f.outsider, body("team-c"), http.StatusNotFound},
	}
	for _, c := range cases {
		rec := f.do(http.MethodPost, path, c.token, c.body)
		if rec.Code != c.want {
			t.Errorf("%s: status %d body %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
	if n := f.deniedCount("organization.manage"); n != 1 {
		t.Errorf("%d denied organization.manage entries, want 1", n)
	}
	var count int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM projects").Scan(&count); err != nil || count != 5 {
		// example-org: Default Project, dev-project, hidden, team-a; other-org: Default Project.
		t.Errorf("projects = %d, %v; want 5", count, err)
	}
}

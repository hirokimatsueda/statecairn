package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type wsDoc struct {
	Data struct {
		ID         string `json:"id"`
		Attributes struct {
			Name             string          `json:"name"`
			TerraformVersion string          `json:"terraform-version"`
			ExecutionMode    string          `json:"execution-mode"`
			Locked           bool            `json:"locked"`
			TagNames         []string        `json:"tag-names"`
			VCSRepo          json.RawMessage `json:"vcs-repo"`
			Permissions      map[string]bool `json:"permissions"`
		} `json:"attributes"`
		Relationships map[string]struct {
			Data json.RawMessage `json:"data"`
		} `json:"relationships"`
	} `json:"data"`
}

func wsBody(name string, extra string) string {
	return `{"data":{"type":"workspaces","attributes":{"name":"` + name + `"}` + extra + `}}`
}

// createWS creates a workspace as the owner and returns its ID.
func (f *fixture) createWS(body string) string {
	f.t.Helper()
	rec := f.do(http.MethodPost, "/api/v2/organizations/example-org/workspaces", f.owner, body)
	if rec.Code != http.StatusCreated {
		f.t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var d wsDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		f.t.Fatal(err)
	}
	return d.Data.ID
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func TestCreateAndReadWorkspace(t *testing.T) {
	f := newFixture(t)
	tags := `,"relationships":{"tag-bindings":{"data":[{"type":"tag-bindings","attributes":{"key":"env","value":"dev"}},{"type":"tag-bindings","attributes":{"key":"team"}}]}}`
	wsID := f.createWS(wsBody("ws-1", tags))

	rec := f.do(http.MethodGet, "/api/v2/organizations/example-org/workspaces/ws-1", f.owner, "")
	var d wsDoc
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &d) != nil {
		t.Fatalf("read: %d %s", rec.Code, rec.Body)
	}
	a := d.Data.Attributes
	// The default is the first version offered; no project means the
	// default project.
	if d.Data.ID != wsID || a.TerraformVersion != "1.17.1" || a.ExecutionMode != "remote" || string(a.VCSRepo) != "null" {
		t.Errorf("attributes = %+v", a)
	}
	if !slices.Equal(a.TagNames, []string{"env", "team"}) {
		t.Errorf("tag-names = %q, want every key", a.TagNames)
	}
	if want := `{"type":"projects","id":"` + f.boot.ProjectID + `"}`; string(d.Data.Relationships["project"].Data) != want {
		t.Errorf("project = %s, want %s", d.Data.Relationships["project"].Data, want)
	}
	if string(d.Data.Relationships["current-run"].Data) != "null" {
		t.Errorf("current-run = %s", d.Data.Relationships["current-run"].Data)
	}
	for k, v := range a.Permissions {
		if !v {
			t.Errorf("owner lacks %s", k)
		}
	}

	// Members without a role on the workspace and other organizations get
	// the same 404 as a missing workspace.
	for _, c := range []struct{ path, token string }{
		{"/api/v2/organizations/example-org/workspaces/ws-1", f.dev},
		{"/api/v2/organizations/example-org/workspaces/ws-1", f.outsider},
		{"/api/v2/organizations/example-org/workspaces/missing", f.owner},
		{"/api/v2/organizations/other-org/workspaces/ws-1", f.owner},
	} {
		if rec := f.do(http.MethodGet, c.path, c.token, ""); rec.Code != http.StatusNotFound || trimmed(rec) != notFound {
			t.Errorf("%s: %d %s", c.path, rec.Code, rec.Body)
		}
	}
}

func TestWorkspacePermissionsByRole(t *testing.T) {
	f := newFixture(t)
	f.createWS(wsBody("ws-dev", `,"relationships":{"project":{"data":{"type":"projects","id":"prj-dev"}}}`))
	for _, c := range []struct {
		role string
		want map[string]bool
	}{
		{"read", map[string]bool{}},
		{"plan", map[string]bool{"can-queue-run": true}},
		{"write", map[string]bool{"can-queue-run": true, "can-queue-apply": true, "can-lock": true, "can-unlock": true}},
		{"maintain", map[string]bool{"can-queue-run": true, "can-queue-apply": true, "can-lock": true, "can-unlock": true, "can-update": true}},
		{"admin", map[string]bool{"can-queue-run": true, "can-queue-apply": true, "can-lock": true, "can-unlock": true, "can-update": true, "can-force-unlock": true, "can-force-delete": true}},
	} {
		f.exec("UPDATE project_team_roles SET role = $1 WHERE team_id = 'team-dev'", c.role)
		rec := f.do(http.MethodGet, "/api/v2/organizations/example-org/workspaces/ws-dev", f.dev, "")
		var d wsDoc
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &d) != nil {
			t.Fatalf("%s: %d %s", c.role, rec.Code, rec.Body)
		}
		if len(d.Data.Attributes.Permissions) != 7 {
			t.Errorf("%s: permissions = %v, want all 7 present", c.role, d.Data.Attributes.Permissions)
		}
		for k, v := range d.Data.Attributes.Permissions {
			if v != c.want[k] {
				t.Errorf("%s: %s = %v", c.role, k, v)
			}
		}
	}
}

func TestCreateWorkspaceRejects(t *testing.T) {
	f := newFixture(t)
	f.createWS(wsBody("taken", ""))
	f.exec("UPDATE project_team_roles SET role = 'maintain' WHERE team_id = 'team-dev'")
	const path = "/api/v2/organizations/example-org/workspaces"
	project := func(id string) string {
		return `,"relationships":{"project":{"data":{"type":"projects","id":"` + id + `"}}}`
	}
	other, err := json.Marshal(map[string]any{"data": map[string]any{"type": "workspaces", "attributes": map[string]any{"name": "x", "execution-mode": "agent"}}})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, token, body string
		want              int
	}{
		{"maintain on the project", f.dev, wsBody("ws-ok", project("prj-dev")), http.StatusCreated},
		{"no role on the default project", f.dev, wsBody("ws-x", ""), http.StatusForbidden},
		{"no role on the project", f.dev, wsBody("ws-x", project("prj-hidden")), http.StatusForbidden},
		{"project of another organization", f.owner, wsBody("ws-x", project(f.otherProject())), http.StatusNotFound},
		{"other organization", f.outsider, wsBody("ws-x", ""), http.StatusNotFound},
		{"name taken", f.owner, wsBody("taken", ""), http.StatusConflict},
		{"bad name", f.owner, wsBody("a b", ""), http.StatusUnprocessableEntity},
		{"no name", f.owner, `{"data":{"type":"workspaces","attributes":{}}}`, http.StatusUnprocessableEntity},
		{"agent mode", f.owner, string(other), http.StatusUnprocessableEntity},
		{"version not offered", f.owner, `{"data":{"type":"workspaces","attributes":{"name":"x","terraform-version":"1.5.0"}}}`, http.StatusUnprocessableEntity},
		{"bad tag key", f.owner, wsBody("ws-x", `,"relationships":{"tag-bindings":{"data":[{"type":"tag-bindings","attributes":{"key":"a b"}}]}}`), http.StatusUnprocessableEntity},
		{"wrong tag type", f.owner, wsBody("ws-x", `,"relationships":{"tag-bindings":{"data":[{"type":"tags","attributes":{"key":"a"}}]}}`), http.StatusConflict},
	}
	for _, c := range cases {
		if rec := f.do(http.MethodPost, path, c.token, c.body); rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
	if n := f.deniedCount("project.create_workspace"); n != 2 {
		t.Errorf("denied project.create_workspace entries = %d, want 2", n)
	}
}

// otherProject returns the default project of other-org.
func (f *fixture) otherProject() string {
	var id string
	if err := f.admin.QueryRow(context.Background(), "SELECT p.id FROM projects p JOIN organizations o ON o.id = p.organization_id WHERE o.name = 'other-org'").Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) listNames(token, query string) (int, []string) {
	f.t.Helper()
	rec := f.do(http.MethodGet, "/api/v2/organizations/example-org/workspaces?"+query, token, "")
	if rec.Code != http.StatusOK {
		return rec.Code, nil
	}
	var d struct {
		Data []struct {
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, w := range d.Data {
		names = append(names, w.Attributes.Name)
	}
	return rec.Code, names
}

func TestListWorkspaces(t *testing.T) {
	f := newFixture(t)
	tag := func(kv ...string) string {
		var items []string
		for i := 0; i < len(kv); i += 2 {
			items = append(items, `{"type":"tag-bindings","attributes":{"key":"`+kv[i]+`","value":"`+kv[i+1]+`"}}`)
		}
		return `,"relationships":{"tag-bindings":{"data":[` + join(items) + `]}`
	}
	f.createWS(wsBody("a-dev", tag("env", "dev", "team", "")+`}`))
	f.createWS(wsBody("b-dev-x", tag("env", "dev", "team", "x")+`}`))
	f.createWS(wsBody("c-prod", tag("env", "prod")+`}`))
	f.createWS(wsBody("d-in-dev-project", tag("env", "dev")+`,"project":{"data":{"type":"projects","id":"prj-dev"}}}`))
	hidden := f.createWS(wsBody("e-hidden-override", `,"relationships":{"project":{"data":{"type":"projects","id":"prj-dev"}}}`))
	f.exec("INSERT INTO workspace_team_roles VALUES ($1, 'team-dev', 'none')", hidden)

	tagged := func(i int, k, v string) string {
		return "filter%5Btagged%5D%5B" + string(rune('0'+i)) + "%5D%5Bkey%5D=" + k + "&filter%5Btagged%5D%5B" + string(rune('0'+i)) + "%5D%5Bvalue%5D=" + v
	}
	cases := []struct {
		token, query string
		want         []string
	}{
		{f.owner, "", []string{"a-dev", "b-dev-x", "c-prod", "d-in-dev-project", "e-hidden-override"}},
		// Tag filters are combined with AND; an empty value matches any value.
		{f.owner, tagged(0, "env", "dev"), []string{"a-dev", "b-dev-x", "d-in-dev-project"}},
		{f.owner, tagged(0, "env", "dev") + "&" + tagged(1, "team", ""), []string{"a-dev", "b-dev-x"}},
		{f.owner, tagged(0, "team", "x"), []string{"b-dev-x"}},
		{f.owner, "filter%5Bproject%5D%5Bid%5D=prj-dev", []string{"d-in-dev-project", "e-hidden-override"}},
		// Unknown parameters, like the CLI's TagBindings, are ignored.
		{f.owner, "TagBindings=%7B+env+dev%7D&" + tagged(0, "env", "prod"), []string{"c-prod"}},
		// Others see what their roles allow; an override of none hides one.
		{f.dev, "", []string{"d-in-dev-project"}},
		{f.owner, "page%5Bsize%5D=2&page%5Bnumber%5D=3", []string{"e-hidden-override"}},
	}
	for _, c := range cases {
		code, got := f.listNames(c.token, c.query)
		if code != http.StatusOK || !slices.Equal(got, c.want) {
			t.Errorf("%q: %d %q, want %q", c.query, code, got, c.want)
		}
	}
	for _, q := range []string{"search%5Btags%5D=env", "search%5Bname%5D=a", "filter%5Btagged%5D%5B0%5D%5Bvalue%5D=dev"} {
		if code, _ := f.listNames(f.owner, q); code != http.StatusBadRequest {
			t.Errorf("%q: %d, want 400", q, code)
		}
	}
	if code, _ := f.listNames(f.outsider, ""); code != http.StatusNotFound {
		t.Errorf("outsider: %d, want 404", code)
	}
}

func join(items []string) string {
	out := ""
	for i, s := range items {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

func TestUpdateWorkspace(t *testing.T) {
	f := newFixture(t)
	wsID := f.createWS(wsBody("ws", `,"relationships":{"project":{"data":{"type":"projects","id":"prj-dev"}}}`))
	path := "/api/v2/workspaces/" + wsID
	version := func(v string) string {
		return `{"data":{"type":"workspaces","attributes":{"terraform-version":"` + v + `"}}}`
	}

	rec := f.do(http.MethodPatch, path, f.owner, version("1.17.0"))
	var d wsDoc
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &d) != nil || d.Data.Attributes.TerraformVersion != "1.17.0" {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	// Setting the same version again changes nothing and is not audited.
	f.do(http.MethodPatch, path, f.owner, version("1.17.0"))
	var updates int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM audit_log WHERE action = 'workspace.update' AND target_id = $1", wsID).Scan(&updates); err != nil || updates != 1 {
		t.Errorf("workspace.update entries = %d, %v; want 1", updates, err)
	}

	cases := []struct {
		name, token, body string
		want              int
	}{
		{"version not offered", f.owner, version("1.5.0"), http.StatusUnprocessableEntity},
		{"other attribute", f.owner, `{"data":{"type":"workspaces","attributes":{"name":"renamed"}}}`, http.StatusUnprocessableEntity},
		{"relationship", f.owner, `{"data":{"type":"workspaces","relationships":{"project":{"data":{"type":"projects","id":"` + f.boot.ProjectID + `"}}}}}`, http.StatusUnprocessableEntity},
		{"read role", f.dev, version("1.17.1"), http.StatusForbidden},
		{"other organization", f.outsider, version("1.17.1"), http.StatusNotFound},
	}
	for _, c := range cases {
		if rec := f.do(http.MethodPatch, path, c.token, c.body); rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
	if rec := f.do(http.MethodPatch, "/api/v2/workspaces/ws-missing", f.owner, version("1.17.1")); rec.Code != http.StatusNotFound {
		t.Errorf("missing workspace: %d", rec.Code)
	}
}

func TestTagBindings(t *testing.T) {
	f := newFixture(t)
	wsID := f.createWS(wsBody("ws", `,"relationships":{"project":{"data":{"type":"projects","id":"prj-dev"}},"tag-bindings":{"data":[{"type":"tag-bindings","attributes":{"key":"env","value":"dev"}},{"type":"tag-bindings","attributes":{"key":"keep","value":"me"}}]}}`))
	path := "/api/v2/workspaces/" + wsID + "/tag-bindings"
	list := func(token string) (int, map[string]string) {
		rec := f.do(http.MethodGet, path, token, "")
		var d struct {
			Data []struct {
				Type       string                      `json:"type"`
				Attributes struct{ Key, Value string } `json:"attributes"`
			} `json:"data"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &d) != nil {
			return rec.Code, nil
		}
		out := map[string]string{}
		for _, b := range d.Data {
			if b.Type != "tag-bindings" {
				t.Errorf("type = %q", b.Type)
			}
			out[b.Attributes.Key] = b.Attributes.Value
		}
		return rec.Code, out
	}
	if code, got := list(f.dev); code != http.StatusOK || len(got) != 2 || got["env"] != "dev" {
		t.Fatalf("list: %d %v", code, got)
	}

	// PATCH adds and changes; other tags stay.
	rec := f.do(http.MethodPatch, path, f.owner, `{"data":[{"type":"tag-bindings","attributes":{"key":"env","value":"prod"}},{"type":"tag-bindings","attributes":{"key":"team"}}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	if _, got := list(f.owner); len(got) != 3 || got["env"] != "prod" || got["team"] != "" || got["keep"] != "me" {
		t.Errorf("after patch: %v", got)
	}

	many := `{"data":[`
	for i := range maxTags {
		if i > 0 {
			many += ","
		}
		many += `{"type":"tag-bindings","attributes":{"key":"k` + string(rune('A'+i/26)) + string(rune('a'+i%26)) + `"}}`
	}
	many += `]}`
	cases := []struct {
		name, token, body string
		want              int
	}{
		{"read role", f.dev, `{"data":[]}`, http.StatusForbidden},
		{"other organization", f.outsider, `{"data":[]}`, http.StatusNotFound},
		{"bad key", f.owner, `{"data":[{"type":"tag-bindings","attributes":{"key":"a/b"}}]}`, http.StatusUnprocessableEntity},
		{"value too long", f.owner, `{"data":[{"type":"tag-bindings","attributes":{"key":"a","value":"` + longString(257) + `"}}]}`, http.StatusUnprocessableEntity},
		{"wrong type", f.owner, `{"data":[{"type":"workspaces","attributes":{"key":"a"}}]}`, http.StatusConflict},
		{"not a list", f.owner, `{"data":{"type":"tag-bindings","attributes":{"key":"a"}}}`, http.StatusBadRequest},
		{"too many tags", f.owner, many, http.StatusUnprocessableEntity},
	}
	for _, c := range cases {
		if rec := f.do(http.MethodPatch, path, c.token, c.body); rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
	// Failed requests change nothing.
	if _, got := list(f.owner); len(got) != 3 {
		t.Errorf("after failed patches: %v", got)
	}
	if code, _ := list(f.outsider); code != http.StatusNotFound {
		t.Errorf("outsider list: %d", code)
	}
}

func longString(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a'
	}
	return string(b)
}

func TestDeleteWorkspace(t *testing.T) {
	f := newFixture(t)
	f.handler = NewHandler(f.app, Options{Notifications: true})
	project := `,"relationships":{"project":{"data":{"type":"projects","id":"prj-dev"}}}`
	for _, name := range []string{"safe", "force", "locked", "kept"} {
		f.createWS(wsBody(name, project))
	}
	f.exec("UPDATE workspaces SET locked_by_kind = 'principal', locked_by_id = 'user-x', locked_at = now() WHERE name = 'locked'")
	f.exec("UPDATE project_team_roles SET role = 'maintain' WHERE team_id = 'team-dev'")
	// The project's channel hears of deletions.
	f.exec(`INSERT INTO notification_subscriptions (id, organization_id, project_id, destination, events, created_by)
SELECT 'nsub-1', organization_id, id, 'team-dev', '{workspace_deleted}', 'system' FROM projects WHERE id = 'prj-dev'`)
	base := "/api/v2/organizations/example-org/workspaces/"

	cases := []struct {
		name, method, path, token string
		want                      int
	}{
		{"maintain may not delete", http.MethodPost, base + "kept/actions/safe-delete", f.dev, http.StatusForbidden},
		{"maintain may not force delete", http.MethodDelete, base + "kept", f.dev, http.StatusForbidden},
		{"other organization", http.MethodDelete, base + "kept", f.outsider, http.StatusNotFound},
		{"missing", http.MethodDelete, base + "missing", f.owner, http.StatusNotFound},
		{"locked", http.MethodPost, base + "locked/actions/safe-delete", f.owner, http.StatusConflict},
		{"safe delete", http.MethodPost, base + "safe/actions/safe-delete", f.owner, http.StatusNoContent},
		{"force delete", http.MethodDelete, base + "force", f.owner, http.StatusNoContent},
		{"already deleted", http.MethodDelete, base + "force", f.owner, http.StatusNotFound},
	}
	for _, c := range cases {
		if rec := f.do(c.method, c.path, c.token, ""); rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
	var names []string
	rows, err := f.admin.Query(context.Background(), "SELECT name FROM workspaces ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	if !slices.Equal(names, []string{"kept", "locked"}) {
		t.Errorf("workspaces = %q", names)
	}
	var deletes, denied int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FILTER (WHERE action = 'workspace.delete'), count(*) FILTER (WHERE action = 'workspace.admin' AND outcome = 'denied') FROM audit_log").Scan(&deletes, &denied); err != nil || deletes != 2 || denied != 3 {
		// Denied: the maintainer twice, and the other organization's team once
		// (its request still names an existing workspace).
		t.Errorf("audit: %d deletes, %d denials, %v", deletes, denied, err)
	}
	// One message per deleted workspace; refused deletions queue none.
	var queued int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM notification_deliveries WHERE destination = 'team-dev' AND event = 'workspace_deleted' AND status = 'pending'").Scan(&queued); err != nil || queued != 2 {
		t.Errorf("notifications: %d, %v", queued, err)
	}

	// Without the destinations file, a deletion queues none.
	f.handler = NewHandler(f.app, Options{})
	if rec := f.do(http.MethodDelete, base+"kept", f.owner, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete without notifications: %d %s", rec.Code, rec.Body)
	}
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM notification_deliveries").Scan(&queued); err != nil || queued != 2 {
		t.Errorf("notifications without the file: %d, %v", queued, err)
	}
}

// Limits checked before any write (R-9).
func TestWorkspaceLimitsBeforeWrites(t *testing.T) {
	f := newFixture(t)
	wsID := f.createWS(wsBody("ws", ""))

	many := make([]string, 0, maxTags+1)
	for i := range maxTags + 1 {
		many = append(many, `{"type":"tag-bindings","attributes":{"key":"k`+strconv.Itoa(i)+`"}}`)
	}
	rec := f.do(http.MethodPatch, "/api/v2/workspaces/"+wsID+"/tag-bindings", f.owner, `{"data":[`+strings.Join(many, ",")+`]}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("65 tags: %d", rec.Code)
	}
	var tags int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM workspace_tags").Scan(&tags); err != nil || tags != 0 {
		t.Errorf("tags written: %d, %v", tags, err)
	}

	long := strings.Repeat("a", maxDescription+1)
	if rec := f.do(http.MethodPost, "/api/v2/organizations/example-org/workspaces", f.owner,
		`{"data":{"type":"workspaces","attributes":{"name":"long","description":"`+long+`"}}}`); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("long description: %d", rec.Code)
	}
	if _, err := f.admin.Exec(context.Background(), "UPDATE workspaces SET description = $1", long); err == nil {
		t.Error("the table accepted a long description")
	}
}

// The default version and the versions a workspace may use come from the
// registered tool versions.
func TestWorkspaceVersionsAreRegistered(t *testing.T) {
	f := newFixture(t)
	wsID := f.createWS(wsBody("ws", ""))
	path := "/api/v2/workspaces/" + wsID
	version := func(v string) string {
		return `{"data":{"type":"workspaces","attributes":{"terraform-version":"` + v + `"}}}`
	}
	// A disabled version cannot be chosen.
	f.exec(`UPDATE tool_versions SET enabled = false WHERE version = '1.17.0'`)
	if rec := f.do(http.MethodPatch, path, f.owner, version("1.17.0")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("disabled version: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPost, "/api/v2/organizations/example-org/workspaces", f.owner,
		`{"data":{"type":"workspaces","attributes":{"name":"other","terraform-version":"1.17.0"}}}`); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("create with a disabled version: %d %s", rec.Code, rec.Body)
	}
	// Without a default, a workspace that names no version cannot be made.
	f.exec(`DELETE FROM tool_default_versions`)
	if rec := f.do(http.MethodPost, "/api/v2/organizations/example-org/workspaces", f.owner, wsBody("third", "")); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no default: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPost, "/api/v2/organizations/example-org/workspaces", f.owner,
		`{"data":{"type":"workspaces","attributes":{"name":"fourth","terraform-version":"1.17.1"}}}`); rec.Code != http.StatusCreated {
		t.Errorf("no default, version named: %d %s", rec.Code, rec.Body)
	}
}

// A workspace linked to GitHub shows vcs-repo, which makes the CLI refuse
// remote applies; the server refuses them too, and allows only speculative
// configurations and plan-only runs.
func TestLinkedWorkspace(t *testing.T) {
	f := newFixture(t)
	f.withCreateLimits(CreateLimits{})
	wsID, base := f.stateWorkspace("write")
	f.exec(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (42, 'example-org', 1001)`)
	f.exec(`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ($1, 42, 555, 'example-org/infra', 'main')`, wsID)

	rec := f.do(http.MethodGet, "/api/v2/organizations/example-org/workspaces/ws-dev", f.dev, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"vcs-repo":{"identifier":"example-org/infra","display-identifier":"example-org/infra","branch":"main"}`) {
		t.Errorf("workspace: %d %s", rec.Code, rec.Body)
	}
	for _, attrs := range []string{cvApply, cvProvisional} {
		if rec := f.do(http.MethodPost, base+"/configuration-versions", f.dev, cvBody(attrs)); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "linked to GitHub") {
			t.Errorf("configuration version %s: %d %s", attrs, rec.Code, rec.Body)
		}
	}
	if rec := f.do(http.MethodPost, base+"/configuration-versions", f.dev, cvBody(cvSpeculative)); rec.Code != http.StatusCreated {
		t.Errorf("speculative configuration version: %d %s", rec.Code, rec.Body)
	}
	if rec := f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), cliApply); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("run: %d %s", rec.Code, rec.Body)
	}
	if rec := f.createRun(f.dev, wsID, f.uploadedCV(wsID, true, false), `"refresh":true`); rec.Code != http.StatusCreated {
		t.Errorf("plan-only run: %d %s", rec.Code, rec.Body)
	}
	// An unlinked workspace has a null vcs-repo.
	f.exec(`DELETE FROM workspace_vcs`)
	if rec := f.do(http.MethodGet, "/api/v2/organizations/example-org/workspaces/ws-dev", f.dev, ""); !strings.Contains(rec.Body.String(), `"vcs-repo":null`) {
		t.Errorf("unlinked: %s", rec.Body)
	}
}

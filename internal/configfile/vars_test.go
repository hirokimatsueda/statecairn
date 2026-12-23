package configfile

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/api"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/teams"
	"github.com/hirokimatsueda/statecairn/internal/wsvars"
)

// varsFixture is the plan fixture with the real API in front of it, and a
// token of team ci, which holds maintain on project team-a.
type varsFixture struct {
	*fixture
	client *Client
	env    map[string]string
}

func newVarsFixture(t *testing.T) *varsFixture {
	f := newFixture(t)
	ctx := context.Background()
	secrets, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	app := f.app
	srv := httptest.NewServer(api.NewHandler(app, api.Options{PublicURL: "https://statecairn.example.com", Secrets: secrets}))
	t.Cleanup(srv.Close)
	ci, err := teams.Create(ctx, app, "example-org", "ci")
	if err != nil {
		t.Fatal(err)
	}
	f.teams["ci"] = ci
	f.exec(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, $2, 'maintain')`, f.prj, ci)
	token, _, _, err := auth.IssueToken(ctx, app, auth.Team, ci, "system", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	return &varsFixture{fixture: f, client: c, env: map[string]string{}}
}

func (f *varsFixture) getenv(name string) (string, bool) {
	v, ok := f.env[name]
	return v, ok
}

func (f *varsFixture) plan(file string, opts Options) (*VarPlan, error) {
	f.t.Helper()
	parsed, err := Parse(strings.NewReader(file))
	if err != nil {
		f.t.Fatal(err)
	}
	return PlanVars(context.Background(), f.client, parsed, opts, f.getenv)
}

// run plans and applies file, and returns the plan as text.
func (f *varsFixture) run(file string, opts Options) string {
	f.t.Helper()
	p, err := f.plan(file, opts)
	if err != nil {
		f.t.Fatal(err)
	}
	if n, err := ApplyVars(context.Background(), f.client, p); err != nil || n != len(p.Changes) {
		f.t.Fatalf("applied %d of %d: %v", n, len(p.Changes), err)
	}
	return showVars(p)
}

func showVars(p *VarPlan) string {
	if p == nil {
		return "(no plan)"
	}
	var b strings.Builder
	for _, c := range p.Changes {
		b.WriteString(c.Workspace + " " + c.Op + " " + c.Category + " " + c.Key)
		if c.Summary != "" {
			b.WriteString(": " + c.Summary)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// vars returns the workspace's variables as key=sensitive,version,value_version.
func (f *varsFixture) stored(wsID string) map[string]string {
	f.t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT category || ' ' || key, description, hcl, sensitive, version, coalesce(value_version, 0) FROM variables WHERE workspace_id = $1`, wsID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, desc string
		var hcl, sensitive bool
		var version, valueVersion int
		if err := rows.Scan(&key, &desc, &hcl, &sensitive, &version, &valueVersion); err != nil {
			f.t.Fatal(err)
		}
		out[key] = strings.Join([]string{desc, map[bool]string{true: "hcl", false: ""}[hcl], map[bool]string{true: "sensitive", false: ""}[sensitive],
			"v" + strconv.Itoa(version), "vv" + strconv.Itoa(valueVersion)}, ",")
	}
	return out
}

const varsFile = `{
  "organization": "example-org",
  "projects": {
    "team-a": {
      "workspaces": {
        "network": {
          "variables": {
            "terraform": {
              "region": { "value": "ap-northeast-1" },
              "tags": { "value": "{ team = \"a\" }", "hcl": true, "description": "tags" }
            },
            "env": {
              "DB_PASSWORD": { "sensitive": true, "value_env": "TEAM_A_DB_PASSWORD", "version": 1 },
              "API_KEY": { "sensitive": true, "value_env": "TEAM_A_API_KEY" }
            }
          }
        },
        "app": { "provider_lock_required": true }
      }
    }
  }
}`

func TestVars(t *testing.T) {
	f := newVarsFixture(t)
	f.env["TEAM_A_DB_PASSWORD"] = "secret-db-1"
	f.env["TEAM_A_API_KEY"] = "secret-api-1"
	got := f.run(varsFile, Options{})
	want := `team-a/network + terraform region
team-a/network + terraform tags
team-a/network + env API_KEY: sensitive
team-a/network + env DB_PASSWORD: sensitive
`
	if got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
	if got := f.stored(f.ws); got["env DB_PASSWORD"] != ",,sensitive,v1,vv1" || got["env API_KEY"] != ",,sensitive,v1,vv0" || got["terraform tags"] != "tags,hcl,,v1,vv0" {
		t.Errorf("stored %q", got)
	}
	// Nothing changes the second time, even with another value for a
	// sensitive variable whose version is the same, or that has none.
	f.env["TEAM_A_DB_PASSWORD"] = "secret-db-2"
	f.env["TEAM_A_API_KEY"] = "secret-api-2"
	if got := f.run(varsFile, Options{}); got != "" {
		t.Errorf("second plan:\n%s", got)
	}

	// A new version writes the value again; a value changed outside the
	// file loses its version, so the file's is written back.
	file := strings.Replace(varsFile, `"version": 1`, `"version": 2`, 1)
	file = strings.Replace(file, `"ap-northeast-1"`, `"us-east-1"`, 1)
	if got, want := f.run(file, Options{}), "team-a/network ~ terraform region: value\nteam-a/network ~ env DB_PASSWORD: value (version 1 -> 2)\n"; got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
	if got := f.stored(f.ws)["env DB_PASSWORD"]; got != ",,sensitive,v2,vv2" {
		t.Errorf("stored %s", got)
	}
	var varID string
	if err := f.admin.QueryRow(context.Background(), `SELECT id FROM variables WHERE key = 'DB_PASSWORD'`).Scan(&varID); err != nil {
		t.Fatal(err)
	}
	if err := f.client.updateVar(context.Background(), f.ws, varID, varAttrs{Value: new(string)}); err != nil {
		t.Fatal(err)
	}
	if got, want := f.run(file, Options{}), "team-a/network ~ env DB_PASSWORD: value (version none -> 2)\n"; got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}

	// Another attribute of a sensitive variable: deleted and created again.
	changed := strings.Replace(file, `"value_env": "TEAM_A_API_KEY"`, `"value_env": "TEAM_A_API_KEY", "description": "the API key"`, 1)
	if got, want := f.run(changed, Options{}), "team-a/network -/+ env API_KEY: description\n"; got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
	if got := f.stored(f.ws)["env API_KEY"]; got != "the API key,,sensitive,v1,vv0" {
		t.Errorf("stored %s", got)
	}
	// Made sensitive: its value is written with it.
	sensitive := strings.Replace(changed, `"region": { "value": "us-east-1" }`, `"region": { "sensitive": true, "value_env": "REGION", "version": 1 }`, 1)
	f.env["REGION"] = "eu-west-1"
	if got, want := f.run(sensitive, Options{}), "team-a/network ~ terraform region: sensitive, value\n"; got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}

	// Prune deletes what the file leaves out, of this workspace only.
	f.exec(`INSERT INTO variables (id, workspace_id, key, category, value_ciphertext) VALUES ('var-other', $1, 'kept', 'terraform', '\x00')`, f.linked)
	pruned := strings.Replace(sensitive, `"tags": { "value": "{ team = \"a\" }", "hcl": true, "description": "tags" }`, `"zone": { "value": "a" }`, 1)
	p, err := f.plan(pruned, Options{})
	if err != nil || showVars(p) != "team-a/network + terraform zone\n" {
		t.Errorf("without -prune: %s %v", showVars(p), err)
	}
	if got, want := f.run(pruned, Options{Prune: true}), "team-a/network - terraform tags\nteam-a/network + terraform zone\n"; got != want {
		t.Errorf("plan:\n%s\nwant:\n%s", got, want)
	}
	if got := f.stored(f.linked); len(got) != 1 {
		t.Errorf("the app workspace's variables: %q", got)
	}
	// The audit log has the team's token on every change.
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action LIKE 'variable.%' AND outcome = 'success' AND principal_id <> $1`, f.teams["ci"]).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d changes by another principal, %v", n, err)
	}
}

// An empty value is written when the file says so, with "value": "".
func TestVarsEmptyValue(t *testing.T) {
	f := newVarsFixture(t)
	file := `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {"variables": {"env": {"K": {"value": ""}}}}}}}}`
	if got := f.run(file, Options{}); got != "team-a/network + env K\n" {
		t.Errorf("plan %s", got)
	}
}

// A variable made sensitive gets the file's value, even when the API
// already holds the file's version for it.
func TestVarsMadeSensitive(t *testing.T) {
	f := newVarsFixture(t)
	key, category, old, version := "token", "terraform", "plain-old", 1
	if err := f.client.createVar(context.Background(), f.ws, varAttrs{Key: &key, Category: &category, Value: &old, ValueVersion: &version}); err != nil {
		t.Fatal(err)
	}
	f.env["TOKEN"] = "secret-new"
	file := `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {"variables": {"terraform": {"token": {"sensitive": true, "value_env": "TOKEN", "version": 1}}}}}}}}`
	if got := f.run(file, Options{}); got != "team-a/network ~ terraform token: sensitive, value\n" {
		t.Errorf("plan %s", got)
	}
}

// Environment variables' keys match without regard to case, as the API
// keeps them unique; the file's case is written.
func TestVarsEnvKeyCase(t *testing.T) {
	f := newVarsFixture(t)
	f.run(`{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {"variables": {"env": {"region": {"value": "a"}}}}}}}}`, Options{})
	if got := f.run(`{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {"variables": {"env": {"REGION": {"value": "a"}}}}}}}}`, Options{Prune: true}); got != "team-a/network ~ env REGION: key\n" {
		t.Errorf("plan %s", got)
	}
	if got := f.stored(f.ws); len(got) != 1 || got["env REGION"] == "" {
		t.Errorf("stored %q", got)
	}
}

// A workspace at its limit of variables takes the file's new ones when
// -prune deletes others: deletions come first.
func TestVarsPruneAtLimit(t *testing.T) {
	f := newVarsFixture(t)
	for i := range wsvars.MaxVars {
		f.exec(`INSERT INTO variables (id, workspace_id, key, category, value_ciphertext, sensitive) VALUES ($1, $2, $3, 'terraform', '\x00', true)`,
			"var-"+strconv.Itoa(i), f.ws, "old_"+strconv.Itoa(i))
	}
	file := `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"network": {"variables": {"terraform": {"region": {"value": "a"}}}}}}}}`
	f.run(file, Options{Prune: true})
	if got := f.stored(f.ws); len(got) != 1 || got["terraform region"] == "" {
		t.Errorf("stored %d variables", len(got))
	}
}

func TestVarsRefuses(t *testing.T) {
	f := newVarsFixture(t)
	ws := func(name, vars string) string {
		return `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"` + name + `": {"variables": ` + vars + `}}}}}`
	}
	for _, c := range []struct{ name, file, want string }{
		{"no value", ws("network", `{"env": {"K": {}}}`), "needs a value"},
		{"unset value_env", ws("network", `{"env": {"K": {"value_env": "UNSET"}}}`), "UNSET of value_env is not set"},
		{"empty value_env", ws("network", `{"env": {"K": {"sensitive": true, "value_env": "EMPTY"}}}`), "EMPTY of value_env is empty"},
		{"no workspace", ws("nowhere", `{}`), "404"},
		{"workspace of another project", `{"organization": "example-org", "projects": {"team-a": {"workspaces": {"elsewhere": {"variables": {}}}}}}`, "404"},
		{"project", `{"organization": "example-org", "projects": {"Default Project": {"workspaces": {"elsewhere": {"variables": {}}}}}}`, "404"},
		{"hcl from the environment", ws("network", `{"terraform": {"x": {"value_env": "BROKEN", "hcl": true}}}`), "not one HCL expression"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.env["BROKEN"] = "{ secret-value"
			f.env["EMPTY"] = ""
			p, err := f.plan(c.file, Options{})
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret-value") {
				t.Errorf("plan %s, error %v, want %q", showVars(p), err, c.want)
			}
		})
	}
	// The ci team cannot see the default project: its workspace is not
	// found. An owner's token finds it in another project.
	owner, err := NewClient("http://"+f.client.base.Host, f.boot.Token)
	if err != nil {
		t.Fatal(err)
	}
	parsed, _ := Parse(strings.NewReader(`{"organization": "example-org", "projects": {"team-a": {"workspaces": {"elsewhere": {"variables": {}}}}}}`))
	if _, err := PlanVars(context.Background(), owner, parsed, Options{}, f.getenv); err == nil || !strings.Contains(err.Error(), "in another project") {
		t.Errorf("another project: %v", err)
	}
	// Changing a sensitive variable's description needs its value.
	f.env["V"] = "secret-value"
	f.run(ws("network", `{"env": {"K": {"sensitive": true, "value_env": "V"}}}`), Options{})
	if _, err := f.plan(ws("network", `{"env": {"K": {"sensitive": true, "description": "d"}}}`), Options{}); err == nil || !strings.Contains(err.Error(), "give value_env") {
		t.Errorf("description of a sensitive variable without its value: %v", err)
	}
	// The API's refusals are reported with its words, and stop the apply.
	f.exec(`UPDATE project_team_roles SET role = 'write' WHERE team_id = $1`, f.teams["ci"])
	p, err := f.plan(ws("network", `{"env": {"K2": {"value": "v"}}}`), Options{})
	if err != nil {
		t.Fatal(err)
	}
	n, err := ApplyVars(context.Background(), f.client, p)
	var apiErr *APIError
	if n != 0 || !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Errorf("applied %d, %v", n, err)
	}
}

func TestNewClient(t *testing.T) {
	for _, c := range []struct {
		address, token string
		ok             bool
	}{
		{"https://statecairn.example.com", "t", true},
		{"https://statecairn.example.com/", "t", true},
		{"http://127.0.0.1:8080", "t", true},
		{"http://localhost:8080", "t", true},
		{"http://statecairn.example.com", "t", false},
		{"https://statecairn.example.com/api", "t", false},
		{"https://user@statecairn.example.com", "t", false},
		{"https://statecairn.example.com?x=1", "t", false},
		{"statecairn.example.com", "t", false},
		{"https://statecairn.example.com", "", false},
		{"https://statecairn.example.com", "a b", false},
	} {
		if _, err := NewClient(c.address, c.token); (err == nil) != c.ok {
			t.Errorf("%s %q: %v", c.address, c.token, err)
		}
	}
}

// The token goes nowhere but the address: a redirect is not followed.
func TestClientRedirect(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	c, err := NewClient(srv.URL, "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.variables(context.Background(), "ws-1"); err == nil || leaked {
		t.Errorf("error %v, leaked %v", err, leaked)
	}
}

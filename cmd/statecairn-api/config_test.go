package main

import (
	"context"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/api"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/teams"
)

func TestConfigPlan(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := teams.Create(ctx, app, "example-org", "platform"); err != nil {
		t.Fatal(err)
	}
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'network', '1.17.1')`,
		ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(body string) string {
		t.Helper()
		name := filepath.Join(dir, "config.json")
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return name
	}
	plan := func(body string) (string, error) {
		t.Helper()
		var out strings.Builder
		err := run(ctx, []string{"config-plan", "-f", write(body)}, &out, io.Discard)
		return out.String(), err
	}
	countAudit := func() int {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM audit_log`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := countAudit()
	out, err := plan(`{
  "organization": "example-org",
  "projects": {
    "Default Project": {
      "roles": { "platform": "write" },
      "workspaces": { "network": { "provider_lock_required": false, "variables": { "env": { "TOKEN": { "sensitive": true, "value_env": "CI_TOKEN" } } } } }
    }
  }
}`)
	if err != nil {
		t.Fatal(err)
	}
	want := `project Default Project (` + boot.ProjectID + `)
  + role platform: write
workspace Default Project/network (` + ws + `)
  ~ provider_lock_required: true -> false
2 changes to settings and roles.
The file sets the variables of 1 workspaces; config-plan and config-apply do not compare variables.
`
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}
	// The plan changes nothing.
	var role int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM project_team_roles`).Scan(&role); err != nil || role != 0 {
		t.Errorf("%d roles, %v", role, err)
	}
	if after := countAudit(); after != before {
		t.Errorf("audit log grew from %d to %d", before, after)
	}

	if out, err := plan(`{"organization": "example-org"}`); err != nil || out != "No changes to settings and roles.\n" {
		t.Errorf("output %q, %v", out, err)
	}
	if _, err := plan(`{"organization": "example-org", "projects": {"Default Project": {"roles": {"owners": "read"}}}}`); err == nil {
		t.Error("a role for the owner team was planned")
	}
	if _, err := plan(`{"organization": "example-org",}`); err == nil || !strings.Contains(err.Error(), "config.json") {
		t.Errorf("a broken file: %v", err)
	}
	for _, args := range [][]string{{"config-plan"}, {"config-plan", "-f", filepath.Join(dir, "missing.json")}, {"config-plan", "-f", write("{}"), "extra"}} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}

func TestConfigApply(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	// As the app role, as in use: its grants must be enough.
	t.Setenv(envDatabaseURL, dbURL(admin.Config())+"&options="+strings.ReplaceAll(url.QueryEscape("-c role="+dbtest.AppRole), "+", "%20"))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	platform, err := teams.Create(ctx, app, "example-org", "platform")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, $2, 'read')`, boot.ProjectID, platform); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(name, []byte(`{"organization": "example-org", "projects": {"Default Project": {}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run(ctx, []string{"config-apply", "-f", name}, &out, io.Discard); err != nil || out.String() != "No changes to settings and roles.\n" {
		t.Errorf("output %q, %v", out.String(), err)
	}
	out.Reset()
	if err := run(ctx, []string{"config-apply", "-f", name, "-prune"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := "project Default Project (" + boot.ProjectID + ")\n  - role platform: read\n1 changes applied to settings and roles.\n"
	if out.String() != want {
		t.Errorf("output:\n%s\nwant:\n%s", out.String(), want)
	}
	var roles int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM project_team_roles`).Scan(&roles); err != nil || roles != 0 {
		t.Errorf("%d roles, %v", roles, err)
	}
	if err := run(ctx, []string{"config-apply"}, io.Discard, io.Discard); err == nil {
		t.Error("config-apply without -f accepted")
	}

	// A removal that widens access is marked, and the service accounts of
	// a new runner scope are printed.
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'network', '1.17.1')`,
		ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO workspace_team_roles (workspace_id, team_id, role) VALUES ($1, $2, 'none')`, ws, platform); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(`{"organization": "example-org", "projects": {"Default Project": {"roles": {"platform": "write"},
  "notifications": {"team-a-alerts": ["errored"]}, "workspaces": {"network": {"runner_scope": "workspace"}}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	var errOut strings.Builder
	if err := run(ctx, []string{"config-apply", "-f", name, "-prune"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	want = "project Default Project (" + boot.ProjectID + ")\n  + role platform: write\n  + notification team-a-alerts: errored\n" +
		"workspace Default Project/network (" + ws + ")\n  ~ runner_scope: project -> workspace\n" +
		"  - role platform: none (widens access: the team gets its role on the project, write)\n4 changes applied to settings and roles.\n" +
		"service accounts for " + ws + " (scope workspace):\n" + ws + " plan "
	if !strings.HasPrefix(out.String(), want) {
		t.Errorf("output:\n%s\nwant it to start with:\n%s", out.String(), want)
	}
	for _, s := range []string{"1 removals widen access", "team-a-alerts must be in the API's"} {
		if !strings.Contains(errOut.String(), s) {
			t.Errorf("stderr %q, want %q", errOut.String(), s)
		}
	}
}

// config-vars needs no database, and prints no value.
func TestConfigVars(t *testing.T) {
	ctx := context.Background()
	_, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api.NewHandler(app, api.Options{PublicURL: "https://statecairn.example.com", Secrets: secrets}))
	defer srv.Close()
	if _, err := app.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'network', '1.17.1')`,
		id.New("ws"), boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file, tokenFile := filepath.Join(dir, "config.json"), filepath.Join(dir, "token")
	if err := os.WriteFile(file, []byte(`{"organization": "example-org", "projects": {"Default Project": {"workspaces": {"network": {"variables": {
  "terraform": {"region": {"value": "plain-value-1"}},
  "env": {"TOKEN": {"sensitive": true, "value_env": "CONFIG_VARS_TEST_TOKEN", "version": 1}}}}}}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte(boot.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_VARS_TEST_TOKEN", "secret-value-1")
	// No database: the command must not need one.
	t.Setenv(envDatabaseURL, "")
	args := []string{"config-vars", "-f", file, "-address", srv.URL, "-token-file", tokenFile}
	var out, errOut, printed strings.Builder
	if err := run(ctx, args, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	printed.WriteString(out.String())
	if want := "  + terraform region\n  + env TOKEN: sensitive\n2 changes to variables; run with -apply to make them.\n"; !strings.HasSuffix(out.String(), want) {
		t.Errorf("output:\n%s\nwant it to end with:\n%s", out.String(), want)
	}
	out.Reset()
	if err := run(ctx, append(args, "-apply"), &out, &errOut); err != nil || !strings.HasSuffix(out.String(), "2 of 2 changes to variables made.\n") {
		t.Errorf("apply: %v\n%s", err, out.String())
	}
	printed.WriteString(out.String())
	out.Reset()
	if err := run(ctx, args, &out, &errOut); err != nil || out.String() != "No changes to variables.\n" {
		t.Errorf("again: %v\n%s", err, out.String())
	}
	// Every run's output: none printed a value or the token.
	printed.WriteString(out.String())
	for _, s := range []string{printed.String(), errOut.String()} {
		if strings.Contains(s, "value-1") || strings.Contains(s, boot.Token) {
			t.Errorf("printed a value or the token: %s", s)
		}
	}
	for _, a := range [][]string{
		{"config-vars", "-f", file, "-address", srv.URL},
		{"config-vars", "-f", file, "-address", "http://statecairn.example.com", "-token-file", tokenFile},
		{"config-vars", "-f", file, "-address", srv.URL, "-token-file", filepath.Join(dir, "missing")},
	} {
		if err := run(ctx, a, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
}

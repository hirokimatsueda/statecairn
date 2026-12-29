//go:build compat

package compattest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
)

// loginInput answers the CLI's two prompts: the consent to store a token,
// then the token itself (manual token flow, because discovery does not
// advertise login.v1: docs/reference/compat-matrix.md D-1, D-4).
func loginInput(token string) []answer {
	return []answer{{"Enter a value:", "yes"}, {"Token for", token}}
}

// userToken creates the user octocat, a member of a team of example-org,
// and returns a token for them.
func (e *env) userToken() string {
	e.t.Helper()
	ctx := context.Background()
	for _, sql := range []string{
		"INSERT INTO users (id, github_id, github_login) VALUES ('user-octocat', 1, 'octocat')",
		"INSERT INTO teams (id, organization_id, name) VALUES ('team-devs', '" + e.boot.OrganizationID + "', 'devs')",
		"INSERT INTO team_members (team_id, user_id) VALUES ('team-devs', 'user-octocat')",
	} {
		if _, err := e.admin.Exec(ctx, sql); err != nil {
			e.t.Fatal(err)
		}
	}
	token, _, _, err := auth.IssueToken(ctx, e.app, auth.User, "user-octocat", "system", "", time.Hour)
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

// withoutConfiguredCredentials stops using the test's CLI configuration
// file, so that login stores the token in credentials.tfrc.json under HOME
// and later commands read it from there. The CLI does not read that
// directory while TF_CLI_CONFIG_FILE is set
// (tf:internal/command/cliconfig/cliconfig.go, LoadConfig).
func (e *env) withoutConfiguredCredentials() {
	e.t.Helper()
	e.cliEnv = slices.DeleteFunc(e.cliEnv, func(kv string) bool { return strings.HasPrefix(kv, "TF_CLI_CONFIG_FILE=") })
	// terraform login writes credentials.tfrc.json here but does not
	// create the directory.
	if err := os.MkdirAll(filepath.Dir(e.credentialsFile()), 0o700); err != nil {
		e.t.Fatal(err)
	}
	e.recorder.mu.Lock()
	e.recorder.token = ""
	e.recorder.mu.Unlock()
}

func (e *env) credentialsFile() string {
	return filepath.Join(e.home, ".terraform.d", "credentials.tfrc.json")
}

// terraform login with a user's token: discovery, then account/details
// (D-3) to show who logged in, then organizations (D-5) to look for an
// organization that limits token lifetimes. logout only removes the
// stored token and sends nothing.
func TestLoginAndLogout(t *testing.T) {
	e := newEnv(t)
	token := e.userToken()
	e.withoutConfiguredCredentials()
	e.recorder.mu.Lock()
	e.recorder.token = token
	e.recorder.mu.Unlock()

	res := e.terraformInput(loginInput(token), []string{"TF_INPUT=1"}, "login", "-no-color", e.host)
	if res.exitCode != 0 {
		t.Fatalf("login: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stdout, "Retrieved token for user octocat") {
		t.Errorf("stdout does not name the user:\n%s", res.stdout)
	}
	if !strings.Contains(res.stdout, "/app/settings/tokens?source=terraform-login") {
		t.Errorf("stdout does not point at the token page:\n%s", res.stdout)
	}
	saved, err := os.ReadFile(e.credentialsFile())
	if err != nil || !strings.Contains(string(saved), token) {
		t.Fatalf("token not saved: %v", err)
	}

	// The saved token works for the cloud block: init reads an existing
	// workspace the user's team may read.
	e.seedWorkspace("example-ws", nil)
	if _, err := e.admin.Exec(context.Background(), "INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, 'team-devs', 'read')", e.boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(strings.ReplaceAll(nameConfig, "ORG", "example-org"))
	e.run("init", "-input=false")

	res = e.terraformInput(nil, nil, "logout", "-no-color", e.host)
	if res.exitCode != 0 {
		t.Fatalf("logout: exit %d\n%s", res.exitCode, res.stderr)
	}
	if saved, _ := os.ReadFile(e.credentialsFile()); strings.Contains(string(saved), token) {
		t.Errorf("logout left the token in place\nstdout:\n%s\nfile:\n%s", res.stdout, strings.ReplaceAll(string(saved), token, "<token>"))
	}
	e.checkGolden("login_and_logout")
}

// A team token cannot be used for terraform login: account/details answers
// 403 with a reason that the CLI shows, and no token is stored.
func TestLoginWithTeamToken(t *testing.T) {
	e := newEnv(t)
	token := e.boot.Token
	e.withoutConfiguredCredentials()
	e.recorder.mu.Lock()
	e.recorder.token = token
	e.recorder.mu.Unlock()

	res := e.terraformInput(loginInput(token), []string{"TF_INPUT=1"}, "login", "-no-color", e.host)
	if res.exitCode == 0 {
		t.Fatalf("login with a team token succeeded\nstdout:\n%s", res.stdout)
	}
	if !strings.Contains(res.stderr, "team tokens cannot be used for terraform login") {
		t.Errorf("stderr does not explain the failure:\n%s", res.stderr)
	}
	if _, err := os.Stat(e.credentialsFile()); err == nil {
		saved, _ := os.ReadFile(e.credentialsFile())
		if strings.Contains(string(saved), token) {
			t.Error("the team token was stored")
		}
	}
	e.checkGolden("login_with_team_token")
}

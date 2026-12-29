//go:build compat

package compattest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
)

const nameConfig = `
terraform {
  cloud {
    hostname     = "HOSTNAME"
    organization = "ORG"
    workspaces {
      name = "example-ws"
    }
  }
}
`

const projectConfig = `
terraform {
  cloud {
    hostname     = "HOSTNAME"
    organization = "example-org"
    workspaces {
      name    = "example-ws"
      project = "team-a"
    }
  }
}
`

func (e *env) initSucceeds() {
	e.t.Helper()
	if res := e.terraform("init", "-input=false", "-no-color"); res.exitCode != 0 {
		e.t.Fatalf("terraform init failed (exit %d)\nstderr:\n%s", res.exitCode, res.stderr)
	}
}

func (e *env) initFails(wantStderr string) {
	e.t.Helper()
	res := e.terraform("init", "-input=false", "-no-color")
	if res.exitCode == 0 {
		e.t.Fatalf("terraform init succeeded, want failure\nstdout:\n%s", res.stdout)
	}
	if !strings.Contains(res.stderr, wantStderr) {
		e.t.Errorf("stderr does not contain %q:\n%s", wantStderr, res.stderr)
	}
}

// The CLI checks the organization with O-1 after discovery and ping, and
// stops on a 404 (docs/reference/compat-matrix.md §6).
func TestInitUnknownOrganization(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(strings.ReplaceAll(nameConfig, "ORG", "missing-org"))
	e.initFails(`organization "missing-org" at host`)
	e.checkGolden("init_unknown_organization")
}

// A token the server does not know is rejected with 401 on O-1. Discovery
// and ping do not need a token.
func TestInitInvalidToken(t *testing.T) {
	e := newEnv(t)
	e.useToken("sc1_" + strings.Repeat("A", 43))
	e.writeConfig(strings.ReplaceAll(nameConfig, "ORG", "example-org"))
	e.initFails("unauthorized")
	e.checkGolden("init_invalid_token")
}

// When the workspace does not exist and the configured project does not
// either, the CLI looks the project up (P-1), creates it (P-2), creates
// the workspace (W-3) and sets its Terraform version to its own (W-4). A
// second init finds the workspace and creates nothing.
func TestInitCreatesProject(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(projectConfig)
	e.initSucceeds()
	e.initSucceeds()
	e.checkGolden("init_creates_project")

	var project, version string
	if err := e.admin.QueryRow(context.Background(), `SELECT p.name, w.terraform_version FROM workspaces w JOIN projects p ON p.id = w.project_id WHERE w.name = 'example-ws'`).Scan(&project, &version); err != nil || project != "team-a" || version != terraformVersion {
		t.Errorf("workspace example-ws: project %q, version %q, %v; want team-a, %s", project, version, err, terraformVersion)
	}

	var n int
	err := e.admin.QueryRow(context.Background(), `SELECT count(*) FROM projects p
JOIN audit_log a ON a.target_id = p.id AND a.action = 'project.create' AND a.outcome = 'success' AND a.principal_id = $2
WHERE p.organization_id = $1 AND p.name = 'team-a'`, e.boot.OrganizationID, e.boot.TeamID).Scan(&n)
	if err != nil || n != 1 {
		t.Errorf("project team-a created and audited %d times (%v), want once", n, err)
	}
}

// A member that may not create projects gets a 403 on P-2, and the CLI
// stops there instead of creating the workspace elsewhere.
func TestInitProjectCreationDenied(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// admin of the default project, but not an owner of the organization.
	if _, err := e.admin.Exec(ctx, "INSERT INTO teams (id, organization_id, name) VALUES ('team-dev', $1, 'dev')", e.boot.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.Exec(ctx, "INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, 'team-dev', 'admin')", e.boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	token, _, _, err := auth.IssueToken(ctx, e.app, auth.Team, "team-dev", "system", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e.useToken(token)
	e.writeConfig(projectConfig)
	e.initFails("failed to create project team-a")
	e.checkGolden("init_project_creation_denied")

	var n int
	if err := e.admin.QueryRow(ctx, "SELECT count(*) FROM projects WHERE name = 'team-a'").Scan(&n); err != nil || n != 0 {
		t.Errorf("projects named team-a: %d, %v", n, err)
	}
}

// When the server does not offer the CLI's version, W-4 fails with 422.
// init still succeeds: the CLI only warns that the workspace keeps the
// server's default (tf:internal/cloud/backend.go:838-860).
func TestInitVersionNotOffered(t *testing.T) {
	e := newEnvVersions(t, []string{"1.17.0"})
	e.writeConfig(strings.ReplaceAll(nameConfig, "ORG", "example-org"))
	res := e.run("init", "-input=false")
	if !strings.Contains(res.stdout, "The new workspace will use 1.17.0") {
		t.Errorf("stdout does not warn about the version:\n%s", res.stdout)
	}
	e.checkGolden("init_version_not_offered")

	var version string
	if err := e.admin.QueryRow(context.Background(), `SELECT terraform_version FROM workspaces WHERE name = 'example-ws'`).Scan(&version); err != nil || version != "1.17.0" {
		t.Errorf("terraform_version = %q, %v; want 1.17.0", version, err)
	}
}

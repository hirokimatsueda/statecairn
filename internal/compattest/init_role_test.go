//go:build compat

package compattest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/teams"
)

// What terraform init does for each role.
// The roles are given with the operator's functions (internal/teams).

// defaultProjectConfig names the workspace and the bootstrap's project.
const defaultProjectConfig = `
terraform {
  cloud {
    hostname     = "HOSTNAME"
    organization = "example-org"
    workspaces {
      name    = "example-ws"
      project = "Default Project"
    }
  }
}
`

// teamToken creates a team, lets give give it its roles, and returns a
// token of the team.
func (e *env) teamToken(give func(team string) error) string {
	e.t.Helper()
	ctx := context.Background()
	team, err := teams.Create(ctx, e.app, "example-org", "members")
	if err != nil {
		e.t.Fatal(err)
	}
	if err := give(team); err != nil {
		e.t.Fatal(err)
	}
	token, _, _, err := auth.IssueToken(ctx, e.app, auth.Team, team, "system", "", time.Hour)
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

// useProjectRole switches the CLI to a team with role on the bootstrap's
// project.
func (e *env) useProjectRole(role string) {
	e.t.Helper()
	e.useToken(e.teamToken(func(team string) error {
		return teams.SetProjectRole(context.Background(), e.app, e.boot.ProjectID, team, role)
	}))
}

// recorded tells whether the requests recorded so far include line, as
// the recorder writes its first line ("METHOD path -> status").
func (e *env) recorded(line string) bool {
	return strings.Contains(e.recorder.String(), line+"\n")
}

// maintain creates a missing workspace (W-3); write gets a 403 there and
// init stops.
func TestInitCreatesWorkspaceByRole(t *testing.T) {
	e := newEnv(t)
	e.useProjectRole("maintain")
	e.writeConfig(defaultProjectConfig)
	e.initSucceeds()
	if !e.recorded("POST /api/v2/organizations/example-org/workspaces -> 201") {
		t.Errorf("maintain did not create the workspace:\n%s", e.recorder)
	}

	e = newEnv(t)
	e.useProjectRole("write")
	e.writeConfig(defaultProjectConfig)
	e.initFails("error creating workspace example-ws: forbidden")
	if !e.recorded("POST /api/v2/organizations/example-org/workspaces -> 403") {
		t.Errorf("write:\n%s", e.recorder)
	}
}

// On a workspace without State, init only reads: every role that sees the
// workspace may run it, including a team whose only role is an override
// on the workspace (P-1 then finds no project, and the CLI goes on).
func TestInitExistingWorkspaceByRole(t *testing.T) {
	for _, role := range []string{"write", "plan", "read", "override"} {
		t.Run(role, func(t *testing.T) {
			e := newEnv(t)
			ws := e.seedWorkspace("example-ws", nil)
			if role == "override" {
				e.useToken(e.teamToken(func(team string) error {
					return teams.SetWorkspaceRole(context.Background(), e.app, ws, team, "write")
				}))
			} else {
				e.useProjectRole(role)
			}
			e.writeConfig(defaultProjectConfig)
			e.initSucceeds()
			if !e.recorded("GET /api/v2/workspaces/<ws-1>/current-state-version -> 404") {
				t.Errorf("requests:\n%s", e.recorder)
			}
		})
	}
}

// init downloads the workspace's State (S-4, then its download URL), and
// plan and above may read State (A5, revised 2026-12-11). For read the
// server gives no download URL, and init fails, in local and remote
// execution alike.
func TestInitStateByRole(t *testing.T) {
	for _, c := range []struct {
		role, mode string
		ok         bool
	}{
		{"write", "remote", true},
		{"plan", "remote", true},
		{"read", "remote", false},
		{"read", "local", false},
	} {
		t.Run(c.role+"-"+c.mode, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			ws := e.seedLocalWorkspace("ws-local")
			e.writeConfig(localConfig)
			e.run("init", "-input=false")
			e.run("apply", "-input=false", "-auto-approve")
			if _, err := e.admin.Exec(ctx, `UPDATE workspaces SET execution_mode = $2 WHERE id = $1`, ws, c.mode); err != nil {
				t.Fatal(err)
			}
			e.useProjectRole(c.role)
			if err := os.RemoveAll(filepath.Join(e.dir, ".terraform")); err != nil {
				t.Fatal(err)
			}
			if c.ok {
				e.initSucceeds()
				if c.mode == "remote" {
					// A fresh directory can start a speculative plan.
					e.run("plan", "-input=false")
				}
			} else {
				e.initFails("error downloading state: resource not found")
			}
		})
	}
}

// A name taken by a workspace the caller cannot see gets a 409 on W-3: the
// name is unique in the organization, so the name is not hidden.
func TestInitHiddenWorkspaceName(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	prj := id.New("prj")
	if _, err := e.admin.Exec(ctx, `INSERT INTO projects (id, organization_id, name) VALUES ($1, $2, 'other')`, prj, e.boot.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'example-ws', $4)`,
		id.New("ws"), e.boot.OrganizationID, prj, terraformVersion); err != nil {
		t.Fatal(err)
	}
	e.useProjectRole("maintain")
	e.writeConfig(defaultProjectConfig)
	e.initFails("error creating workspace example-ws: conflict")
	if !e.recorded("GET /api/v2/organizations/example-org/workspaces/example-ws -> 404") {
		t.Errorf("requests:\n%s", e.recorder)
	}
}

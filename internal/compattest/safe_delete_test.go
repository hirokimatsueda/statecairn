//go:build compat

package compattest

import (
	"context"
	"strings"
	"testing"
)

// taggedStateConfig selects workspaces by tags, so that workspace delete
// is available, and manages one built-in resource.
const taggedStateConfig = `
terraform {
  cloud {
    hostname     = "HOSTNAME"
    organization = "example-org"
    workspaces {
      project = "Default Project"
      tags    = { env = "dev" }
    }
  }
}

resource "terraform_data" "a" {
  input = "x"
}
`

// workspace delete refuses a workspace whose State manages resources. The
// CLI checks the downloaded State itself first ("Workspace is not empty")
// and does not call safe delete (W-8) then; the server's own check, from
// the JSON State, guards other API callers and is covered by the API's
// unit tests. After destroy the JSON State counts 0 resources and the
// delete goes through W-8.
func TestSafeDeleteChecksResources(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	wsA := e.seedLocalWorkspace("ws-a")
	if _, err := e.admin.Exec(ctx, `INSERT INTO workspace_tags (workspace_id, key, value) VALUES ($1, 'env', 'dev')`, wsA); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(taggedStateConfig)

	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")
	var managed *int
	if err := e.admin.QueryRow(ctx, `SELECT sv.managed_resources FROM workspaces w JOIN state_versions sv ON sv.id = w.current_state_version_id WHERE w.id = $1`, wsA).Scan(&managed); err != nil || managed == nil || *managed != 1 {
		t.Fatalf("managed resources after apply: %v, %v", managed, err)
	}

	// Leave ws-a for a new workspace, then try to delete ws-a.
	e.run("workspace", "new", "ws-b")
	if _, err := e.admin.Exec(ctx, `UPDATE workspaces SET execution_mode = 'local' WHERE name = 'ws-b'`); err != nil {
		t.Fatal(err)
	}
	res := e.terraform("workspace", "delete", "-no-color", "ws-a")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "Workspace is not empty") {
		t.Fatalf("delete of a workspace with resources: exit %d\n%s", res.exitCode, res.stderr)
	}
	if strings.Contains(e.recorder.String(), "/workspaces/ws-a/actions/safe-delete") {
		t.Errorf("the CLI called safe delete for a workspace with resources")
	}
	if h := e.lockHolder(wsA); h != "" {
		t.Errorf("ws-a left locked by %s", h)
	}

	// After destroy, the JSON State has no resources and delete succeeds.
	e.run("workspace", "select", "ws-a")
	e.run("apply", "-input=false", "-auto-approve", "-destroy")
	if err := e.admin.QueryRow(ctx, `SELECT sv.managed_resources FROM workspaces w JOIN state_versions sv ON sv.id = w.current_state_version_id WHERE w.id = $1`, wsA).Scan(&managed); err != nil || managed == nil || *managed != 0 {
		t.Fatalf("managed resources after destroy: %v, %v", managed, err)
	}
	e.run("workspace", "select", "ws-b")
	e.run("workspace", "delete", "ws-a")
	e.checkGolden("safe_delete_checks_resources")

	var n int
	if err := e.admin.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE id = $1`, wsA).Scan(&n); err != nil || n != 0 {
		t.Errorf("ws-a remains: %d %v", n, err)
	}
}

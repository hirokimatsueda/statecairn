//go:build compat

package compattest

import (
	"context"
	"strings"
	"testing"
)

// localConfig selects one workspace by name. The workspace is set to local
// execution, so plan runs on the CLI's machine and only uses the state
// API: the lock (S-1), the current state version (S-4) and the unlock
// (S-2). The configuration has an output and no resources, so no provider
// is downloaded.
const localConfig = `
terraform {
  cloud {
    hostname     = "HOSTNAME"
    organization = "example-org"
    workspaces {
      name = "ws-local"
    }
  }
}

output "greeting" {
  value = "hello"
}
`

func (e *env) seedLocalWorkspace(name string) string {
	e.t.Helper()
	wsID := e.seedWorkspace(name, nil)
	if _, err := e.admin.Exec(context.Background(), `UPDATE workspaces SET execution_mode = 'local' WHERE id = $1`, wsID); err != nil {
		e.t.Fatal(err)
	}
	return wsID
}

// lockHolder returns who holds the workspace's lock, or "" if nobody.
func (e *env) lockHolder(wsID string) string {
	e.t.Helper()
	var holder *string
	if err := e.admin.QueryRow(context.Background(), `SELECT locked_by_id FROM workspaces WHERE id = $1`, wsID).Scan(&holder); err != nil {
		e.t.Fatal(err)
	}
	if holder == nil {
		return ""
	}
	return *holder
}

func (e *env) auditCount(action string) int {
	e.t.Helper()
	var n int
	if err := e.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = $1 AND outcome = 'success'`, action).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// A local plan locks the workspace for the caller and unlocks it at the
// end.
func TestLocalPlanLocksAndUnlocks(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-local")
	e.writeConfig(localConfig)

	e.run("init", "-input=false")
	res := e.run("plan", "-input=false")
	if !strings.Contains(res.stdout, "greeting") {
		t.Errorf("plan output:\n%s", res.stdout)
	}
	e.checkGolden("local_plan_locks")

	if h := e.lockHolder(wsID); h != "" {
		t.Errorf("workspace still locked by %s", h)
	}
	if e.auditCount("workspace.lock") != 1 || e.auditCount("workspace.unlock") != 1 {
		t.Errorf("audit: lock %d, unlock %d; want 1 each", e.auditCount("workspace.lock"), e.auditCount("workspace.unlock"))
	}
}

// A workspace locked by someone else cannot be planned on. An admin
// releases the lock with force-unlock, which the CLI calls with the lock
// ID "<organization>/<workspace>".
func TestLockConflictAndForceUnlock(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-local")
	if _, err := e.admin.Exec(context.Background(), `UPDATE workspaces
SET locked_by_kind = 'principal', locked_by_id = 'user-someone-else', locked_reason = 'Locked by Terraform', locked_at = now()
WHERE id = $1`, wsID); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(localConfig)

	e.run("init", "-input=false")
	res := e.terraform("plan", "-input=false", "-no-color")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "Error acquiring the state lock") {
		t.Fatalf("plan on a locked workspace: exit %d\n%s", res.exitCode, res.stderr)
	}
	if h := e.lockHolder(wsID); h != "user-someone-else" {
		t.Fatalf("lock holder = %q, want it unchanged", h)
	}

	e.run("force-unlock", "-force", "example-org/ws-local")
	if h := e.lockHolder(wsID); h != "" {
		t.Fatalf("still locked by %s after force-unlock", h)
	}
	var prev string
	if err := e.admin.QueryRow(context.Background(), `SELECT details->>'previous_holder_id' FROM audit_log WHERE action = 'workspace.force_unlock'`).Scan(&prev); err != nil || prev != "user-someone-else" {
		t.Errorf("force_unlock audit: previous holder %q, %v", prev, err)
	}

	e.run("plan", "-input=false")
	e.checkGolden("lock_conflict_and_force_unlock")
}

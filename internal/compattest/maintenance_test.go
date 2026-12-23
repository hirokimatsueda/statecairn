//go:build compat

package compattest

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setMaintenance turns maintenance mode on or off as set-maintenance does.
func (e *env) setMaintenance(on bool) {
	e.t.Helper()
	q := `UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`
	if on {
		q = `UPDATE maintenance SET enabled = true, reason = 'incident 42', since = now()`
	}
	if _, err := e.admin.Exec(context.Background(), q); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) deniedInMaintenance() int {
	e.t.Helper()
	var n int
	if err := e.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'maintenance.denied' AND outcome = 'denied'`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// refused runs terraform and checks that it failed at once with the
// maintenance error, and without the operator's reason. With 503
// the CLI tried again for minutes; the time limit catches a return to
// that.
func (e *env) refused(args ...string) result {
	e.t.Helper()
	start := time.Now()
	res := e.terraform(append(args, "-no-color")...)
	if d := time.Since(start); d > 30*time.Second {
		e.t.Errorf("terraform %s took %s", strings.Join(args, " "), d)
	}
	out := strings.Join(strings.Fields(res.stdout+res.stderr), " ")
	if res.exitCode == 0 || !strings.Contains(out, "statecairn is in maintenance mode: changes are not accepted for now.") {
		e.t.Fatalf("terraform %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), res.exitCode, res.stdout, res.stderr)
	}
	if strings.Contains(out, "incident 42") {
		e.t.Errorf("terraform %s shows the reason:\n%s", strings.Join(args, " "), out)
	}
	return res
}

// A remote plan or apply is refused when it creates its configuration
// version: no run is made.
func TestMaintenanceRefusesRemoteRuns(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.setMaintenance(true)

	e.refused("plan", "-input=false")
	e.refused("apply", "-input=false", "-auto-approve")
	e.checkGolden("maintenance_remote")
	if runs := e.runs(wsID); len(runs) != 0 {
		t.Errorf("runs = %+v", runs)
	}
	if n := e.deniedInMaintenance(); n != 2 {
		t.Errorf("%d refusals audited, want 2", n)
	}
}

// With local execution the lock is refused, and the CLI says why rather
// than reporting another user's lock (it does so for 409). Reading the
// State goes on: init, output and state pull.
func TestMaintenanceRefusesLocalChanges(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-local")
	e.writeConfig(stateConfig)
	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")
	e.setMaintenance(true)
	e.recorder.mu.Lock()
	e.recorder.lines = nil
	e.recorder.mu.Unlock()

	if err := os.RemoveAll(filepath.Join(e.dir, ".terraform")); err != nil {
		t.Fatal(err)
	}
	e.run("init", "-input=false")
	if out := e.run("output", "-raw", "value").stdout; out != "one" {
		t.Errorf("output = %q", out)
	}
	e.run("state", "pull")
	res := e.refused("plan", "-input=false")
	if strings.Contains(res.stderr, "already locked") {
		t.Errorf("the refusal reads as another user's lock:\n%s", res.stderr)
	}
	e.refused("apply", "-input=false", "-auto-approve", "-var", "value=two")
	e.checkGolden("maintenance_local")
	if h := e.lockHolder(wsID); h != "" {
		t.Errorf("workspace locked by %s", h)
	}
	if n := len(e.stateVersions(wsID)); n != 1 {
		t.Errorf("%d state versions, want 1", n)
	}
}

// init does not create a workspace in maintenance mode.
func TestMaintenanceRefusesWorkspaceCreation(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(strings.Replace(stateConfig, `name = "ws-local"`, `name = "ws-new"`, 1))
	e.setMaintenance(true)
	e.refused("init", "-input=false")
	var n int
	if err := e.admin.QueryRow(context.Background(), `SELECT count(*) FROM workspaces WHERE name = 'ws-new'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d workspaces ws-new, %v", n, err)
	}
}

// A local apply that is under way when maintenance mode is turned on
// cannot save its State: the CLI writes errored.tfstate and keeps the
// lock. Once the mode is off, the user releases the lock and pushes the
// file (docs/operations/incident-response.md §2).
func TestMaintenanceStateOfLocalApply(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-local")
	e.writeConfig(stateConfig)
	e.run("init", "-input=false")
	next := e.recorder.next
	e.recorder.next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/state-versions") {
			e.setMaintenance(true)
		}
		next.ServeHTTP(w, r)
	})

	res := e.refused("apply", "-input=false", "-auto-approve")
	if !strings.Contains(res.stderr, "errored.tfstate") {
		t.Errorf("stderr:\n%s", res.stderr)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "errored.tfstate")); err != nil {
		t.Fatal(err)
	}
	if h := e.lockHolder(wsID); h == "" {
		t.Error("the CLI released the lock")
	}

	e.recorder.next = next
	e.setMaintenance(false)
	e.run("force-unlock", "-force", "example-org/ws-local")
	e.run("state", "push", "errored.tfstate")
	if n := len(e.stateVersions(wsID)); n != 1 {
		t.Errorf("%d state versions, want 1", n)
	}
	if h := e.lockHolder(wsID); h != "" {
		t.Errorf("workspace locked by %s", h)
	}
}

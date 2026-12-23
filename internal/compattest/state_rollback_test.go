//go:build compat

package compattest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/staterollback"
)

// rollbackState rolls the workspace back to target as rollback-state and
// the API's worker would, and returns
// the new version.
func (e *env) rollbackState(wsID, target string) staterollback.Result {
	e.t.Helper()
	ctx := context.Background()
	reqID, err := staterollback.Request(ctx, e.app, wsID, target, "compat test")
	if err != nil {
		e.t.Fatal(err)
	}
	w := &staterollback.Worker{DB: e.app, Store: e.opts.States}
	if did, err := w.Next(ctx); !did || err != nil {
		e.t.Fatalf("worker: %v, %v", did, err)
	}
	res, err := staterollback.Lookup(ctx, e.app, reqID)
	if err != nil || res.Status != staterollback.Succeeded {
		e.t.Fatalf("rollback: %+v, %v", res, err)
	}
	return res
}

// pulledSerial is the serial of the State terraform state pull prints.
func (e *env) pulledSerial() int64 {
	e.t.Helper()
	var st struct {
		Serial int64 `json:"serial"`
	}
	if err := json.Unmarshal([]byte(e.run("state", "pull").stdout), &st); err != nil {
		e.t.Fatal(err)
	}
	return st.Serial
}

// After a rollback the CLI reads the older State with the new serial, and
// its next write (read serial + 1, tf:internal/cloud/state.go) passes the
// serial check. The rollback changes the State only: the plan shows
// the difference from the configuration.
func TestStateRollbackLocal(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-local")
	e.writeConfig(stateConfig)
	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")
	e.run("apply", "-input=false", "-auto-approve", "-var", "value=two")
	if got := e.run("output", "-raw", "value").stdout; got != "two" {
		t.Fatalf("output before the rollback = %q", got)
	}
	before := e.stateVersions(wsID)
	if len(before) != 2 {
		t.Fatalf("state versions = %+v", before)
	}

	res := e.rollbackState(wsID, before[0].id)
	if res.Serial != before[1].serial+1 || e.currentStateVersion(wsID) != res.NewVersion {
		t.Fatalf("rollback %+v, versions %+v", res, before)
	}
	if got := e.run("output", "-raw", "value").stdout; got != "one" {
		t.Errorf("output after the rollback = %q", got)
	}
	if got := e.pulledSerial(); got != res.Serial {
		t.Errorf("state pull serial %d, want %d", got, res.Serial)
	}
	plan := e.terraform("plan", "-input=false", "-no-color", "-detailed-exitcode", "-var", "value=two")
	if plan.exitCode != 2 || !strings.Contains(plan.stdout, "terraform_data.a") {
		t.Errorf("plan after the rollback: exit %d\n%s\n%s", plan.exitCode, plan.stdout, plan.stderr)
	}

	e.run("apply", "-input=false", "-auto-approve", "-var", "value=two")
	after := e.stateVersions(wsID)
	if len(after) != 4 || after[3].serial != res.Serial+1 || e.currentStateVersion(wsID) != after[3].id {
		t.Errorf("state versions after the next apply = %+v", after)
	}
	if got := e.run("output", "-raw", "value").stdout; got != "two" {
		t.Errorf("output after the next apply = %q", got)
	}
}

// A remote run after a rollback plans from the rolled-back State and
// writes the next version from the runner.
func TestStateRollbackRemote(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.remoteApply("Apply complete! Resources: 1 added", "apply")
	e.remoteApply("Apply complete!", "apply", "-var", "value=two")
	before := e.stateVersions(wsID)
	if len(before) != 2 {
		t.Fatalf("state versions = %+v", before)
	}

	res := e.rollbackState(wsID, before[0].id)
	if got := e.run("output", "-raw", "value").stdout; got != "one" {
		t.Errorf("output after the rollback = %q", got)
	}
	out := e.remoteApply("Apply complete!", "apply", "-var", "value=two")
	if strings.Contains(out, "Resources: 0 added, 0 changed, 0 destroyed") {
		t.Errorf("the run did not plan from the rolled-back State:\n%s", out)
	}
	// A remote apply moves the serial by more than one (2 to 4 before the
	// rollback here); what matters is that the runner's write was accepted.
	after := e.stateVersions(wsID)
	if len(after) != 4 || after[3].serial <= res.Serial || e.currentStateVersion(wsID) != after[3].id {
		t.Errorf("state versions after the next apply = %+v", after)
	}
	if runID, _ := e.stateVersionRun(after[3].id); runID == "" {
		t.Errorf("the last version was not written by a run")
	}
	if got := e.run("output", "-raw", "value").stdout; got != "two" {
		t.Errorf("output after the next apply = %q", got)
	}
}

//go:build compat

package compattest

import (
	"strings"
	"testing"
)

// answerAt types line at terraform's prompt.
func answerAt(line string) []answer {
	return []answer{{prompt: "Enter a value:", line: line}}
}

// apply with yes: after a plan with changes the CLI asks, confirms the run
// (R-12) and shows the apply's log without its first three lines.
func TestRemoteApplyYes(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.planChanges()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraformInput(answerAt("yes"), []string{"TF_INPUT=1"}, "apply", "-no-color")
	if res.exitCode != 0 || !strings.Contains(res.stdout, "Do you want to perform these actions") ||
		!strings.Contains(res.stdout, testApplyLog[3]) || strings.Contains(res.stdout, testApplyLog[0]) {
		t.Fatalf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	runs := e.runs(wsID)
	if len(runs) != 1 || runs[0].status != "applied" || e.lockHolder(wsID) != "" {
		t.Errorf("runs = %+v, lock %q", runs, e.lockHolder(wsID))
	}
	if !e.requested("POST /api/v2/runs/<run-1>/actions/apply -> 202") || !e.requested("GET /api/v2/applies/<apply-1> -> 200") {
		t.Errorf("requests:\n%s", e.recorder.String())
	}
	if e.auditCount("run.apply") != 1 {
		t.Errorf("run.apply audited %d times", e.auditCount("run.apply"))
	}
}

// apply with no: the CLI discards the run (R-14) and fails.
func TestRemoteApplyNo(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.planChanges()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraformInput(answerAt("no"), []string{"TF_INPUT=1"}, "apply", "-no-color")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "Apply discarded.") {
		t.Fatalf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if runs := e.runs(wsID); len(runs) != 1 || runs[0].status != "discarded" || e.lockHolder(wsID) != "" {
		t.Errorf("runs = %+v", runs)
	}
	if !e.requested("POST /api/v2/runs/<run-1>/actions/discard -> 202") {
		t.Errorf("requests:\n%s", e.recorder.String())
	}
}

// -auto-approve: the server goes on to the apply by itself; the CLI does
// not confirm.
func TestRemoteApplyAutoApprove(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.planChanges()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraform("apply", "-input=false", "-no-color", "-auto-approve")
	if res.exitCode != 0 || !strings.Contains(res.stdout, testApplyLog[3]) {
		t.Fatalf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if runs := e.runs(wsID); len(runs) != 1 || runs[0].status != "applied" {
		t.Errorf("runs = %+v", runs)
	}
	if e.requested("/actions/apply") {
		t.Errorf("the CLI confirmed:\n%s", e.recorder.String())
	}
}

// Ctrl-C during the apply cancels the run (R-15). The executor is asked to
// stop and ends the phase; the run is canceled.
func TestRemoteApplyCancel(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.planChanges()
	e.holdApplies()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	apply := e.startTerraform("apply", "-input=false", "-no-color", "-auto-approve")
	e.waitForRun(wsID, 1, "applying")
	apply.interrupt()
	// The CLI says the remote operation was canceled and ends with 0 (observed;
	// a cancel from the API made it end with 1 in another observation).
	if code, out := apply.wait(); code != 0 || !strings.Contains(out, "The remote operation was successfully cancelled.") {
		t.Errorf("apply: exit %d\n%s", code, out)
	}
	if runs := e.runs(wsID); runs[0].status != "canceled" || e.lockHolder(wsID) != "" {
		t.Errorf("runs = %+v, lock %q", runs, e.lockHolder(wsID))
	}
	if !e.requested("POST /api/v2/runs/<run-1>/actions/cancel -> 202") {
		t.Errorf("requests:\n%s", e.recorder.String())
	}
}

// plan -out saves a plan; apply <file> confirms it without asking (R-5 with
// include=workspace, then R-12) and applies it. The plan cannot be applied
// twice.
func TestRemoteSavedPlan(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.planChanges()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	e.run("plan", "-input=false", "-out=tfplan")
	if runs := e.runs(wsID); len(runs) != 1 || runs[0].status != "planned_and_saved" || runs[0].holds {
		t.Fatalf("runs = %+v", runs)
	}
	res := e.terraform("apply", "-input=false", "-no-color", "tfplan")
	if res.exitCode != 0 || !strings.Contains(res.stdout, testApplyLog[3]) {
		t.Fatalf("apply tfplan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if runs := e.runs(wsID); runs[0].status != "applied" || e.lockHolder(wsID) != "" {
		t.Errorf("runs = %+v", runs)
	}
	if !e.requested("GET /api/v2/runs/<run-1>?include=workspace -> 200") || !e.requested("POST /api/v2/runs/<run-1>/actions/apply -> 202") {
		t.Errorf("requests:\n%s", e.recorder.String())
	}
	if again := e.terraform("apply", "-input=false", "-no-color", "tfplan"); again.exitCode == 0 {
		t.Errorf("the saved plan was applied twice:\n%s", again.stdout)
	}
}

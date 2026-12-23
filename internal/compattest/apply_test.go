//go:build compat

package compattest

import (
	"context"
	"strings"
	"testing"
)

// stateVersionRun is the run that wrote a state version, and how many
// managed resources it counted.
func (e *env) stateVersionRun(svID string) (runID string, managed int) {
	e.t.Helper()
	var r *string
	var m *int
	if err := e.admin.QueryRow(context.Background(), `SELECT run_id, managed_resources FROM state_versions WHERE id = $1`, svID).Scan(&r, &m); err != nil {
		e.t.Fatal(err)
	}
	if r == nil || m == nil {
		e.t.Fatalf("state version %s: run %v, managed resources %v", svID, r, m)
	}
	return *r, *m
}

// remoteApply runs a remote apply with -auto-approve that must succeed and
// returns its output without colors.
func (e *env) remoteApply(want, command string, args ...string) string {
	e.t.Helper()
	args = append([]string{command, "-input=false", "-no-color", "-auto-approve"}, args...)
	res := e.terraform(args...)
	if res.exitCode != 0 || !strings.Contains(res.stdout, want) || strings.Contains(res.stdout, "statecairn: applying run") {
		e.t.Fatalf("terraform %v: exit %d\nstdout:\n%s\nstderr:\n%s", args, res.exitCode, res.stdout, res.stderr)
	}
	return res.stdout
}

// A remote apply runs terraform apply on the plan file of the run's plan
// and writes the State as a state version of the run.
// The CLI shows the apply's log from its fourth line, and
// terraform output reads the new State's outputs.
func TestRemoteApplyCreatesState(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.fixTimes()

	out := e.terraform("apply", "-input=false", "-no-color", "-auto-approve")
	if out.exitCode != 0 || !strings.Contains(out.stdout, "Apply complete! Resources: 1 added, 0 changed, 0 destroyed.") || strings.Contains(out.stdout, "statecairn: applying run") {
		t.Fatalf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", out.exitCode, out.stdout, out.stderr)
	}
	e.checkGolden("remote_apply_creates_state")
	runs := e.runs(wsID)
	if len(runs) != 1 || runs[0].status != "applied" || e.lockHolder(wsID) != "" {
		t.Fatalf("runs = %+v, lock %q", runs, e.lockHolder(wsID))
	}
	versions := e.stateVersions(wsID)
	if len(versions) != 1 || versions[0].status != "finalized" || !versions[0].hasJSON || e.currentStateVersion(wsID) != versions[0].id {
		t.Fatalf("state versions = %+v", versions)
	}
	if runID, managed := e.stateVersionRun(versions[0].id); runID != runs[0].id || managed != 1 {
		t.Errorf("state version written by %s with %d resources", runID, managed)
	}
	var principal string
	if err := e.admin.QueryRow(context.Background(), `SELECT principal_id FROM audit_log WHERE action = 'state_version.create'`).Scan(&principal); err != nil || principal != "system" {
		t.Errorf("state_version.create by %q, %v", principal, err)
	}

	if got := e.run("output", "-raw", "value").stdout; got != "one" {
		t.Errorf("output value = %q", got)
	}
	if got := e.run("state", "list").stdout; got != "terraform_data.a\n" {
		t.Errorf("state list = %q", got)
	}
}

// destroy plans with -destroy and applies it: the new State manages
// nothing.
func TestRemoteDestroy(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.remoteApply("Apply complete! Resources: 1 added", "apply")

	e.remoteApply("Apply complete! Resources: 0 added, 0 changed, 1 destroyed.", "destroy")
	versions := e.stateVersions(wsID)
	if len(versions) != 2 || versions[1].serial <= versions[0].serial || e.currentStateVersion(wsID) != versions[1].id {
		t.Fatalf("state versions = %+v", versions)
	}
	if _, managed := e.stateVersionRun(versions[1].id); managed != 0 {
		t.Errorf("%d managed resources after destroy", managed)
	}
	if got := e.run("state", "list").stdout; got != "" {
		t.Errorf("state list = %q", got)
	}
	if runs := e.runs(wsID); len(runs) != 2 || runs[1].status != "applied" {
		t.Errorf("runs = %+v", runs)
	}
}

// apply -refresh-only applies a refresh-only plan. An output added to the
// configuration is the change it has to apply.
func TestRemoteRefreshOnly(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.remoteApply("Apply complete! Resources: 1 added", "apply")

	e.writeConfig(remoteConfig + "\noutput \"extra\" {\n  value = \"two\"\n}\n")
	out := e.remoteApply("Apply complete!", "apply", "-refresh-only")
	t.Logf("apply -refresh-only:\n%s", out)
	if runs := e.runs(wsID); len(runs) != 2 || runs[1].status != "applied" {
		t.Fatalf("runs = %+v", runs)
	}
	if versions := e.stateVersions(wsID); len(versions) != 2 {
		t.Fatalf("state versions = %+v", versions)
	}
	if got := e.run("output", "-raw", "extra").stdout; got != "two" {
		t.Errorf("output extra = %q", got)
	}
	if got := e.run("state", "list").stdout; got != "terraform_data.a\n" {
		t.Errorf("state list = %q", got)
	}
}

// A saved plan applied after another run changed the State is refused
// before its apply starts: the run errors with stale_state and the
// State stays as the other run left it.
func TestRemoteSavedPlanStale(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.run("plan", "-input=false", "-out=tfplan")
	e.remoteApply("Apply complete! Resources: 1 added", "apply")

	res := e.terraform("apply", "-input=false", "-no-color", "tfplan")
	t.Logf("apply tfplan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	// The CLI reads the apply's log, which says why, and fails.
	if res.exitCode == 0 || !strings.Contains(res.stdout, "Error: The workspace's state changed after this run's plan was made") || strings.Contains(res.stdout, "stale state") {
		t.Fatal("the stale plan was not refused as expected")
	}
	runs := e.runs(wsID)
	if len(runs) != 2 || runs[0].status != "errored" || runs[1].status != "applied" || e.lockHolder(wsID) != "" {
		t.Fatalf("runs = %+v, lock %q", runs, e.lockHolder(wsID))
	}
	var reason string
	if err := e.admin.QueryRow(context.Background(), `SELECT details->>'reason' FROM audit_log WHERE action = 'run.ended' AND target_id = $1`, runs[0].id).Scan(&reason); err != nil || reason != "stale_state" {
		t.Errorf("run.ended reason %q, %v", reason, err)
	}
	if versions := e.stateVersions(wsID); len(versions) != 1 {
		t.Errorf("state versions = %+v", versions)
	}
}

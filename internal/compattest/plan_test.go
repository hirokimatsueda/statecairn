//go:build compat

package compattest

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

// ansi matches the color sequences terraform writes into the remote log.
var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

func stripANSI(s string) string { return ansi.ReplaceAllString(s, "") }

// A remote plan runs terraform (in this process) on the uploaded
// configuration. The CLI shows terraform's plan from the log and ends
// with 0.
func TestRemotePlanShowsLogs(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.fixTimes()

	res := e.terraform("plan", "-input=false")
	out := stripANSI(res.stdout)
	if res.exitCode != 0 || !strings.Contains(out, "Plan: 1 to add, 0 to change, 0 to destroy.") || !strings.Contains(out, "terraform_data.a will be created") {
		t.Fatalf("plan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, out, res.stderr)
	}
	if !strings.Contains(res.stdout, "\x1b[") {
		t.Error("the log has no colors (LG5)")
	}
	e.checkGolden("remote_plan_shows_logs")
	if runs := e.runs(wsID); len(runs) != 1 || runs[0].status != "planned_and_finished" {
		t.Errorf("runs = %+v", runs)
	}
	var hasChanges bool
	if err := e.admin.QueryRow(context.Background(), `SELECT has_changes FROM plans WHERE run_id = (SELECT id FROM runs WHERE workspace_id = $1)`, wsID).Scan(&hasChanges); err != nil || !hasChanges {
		t.Errorf("plan has_changes = %v, %v", hasChanges, err)
	}
}

// The executor plans against the workspace's current State: after a local
// apply stores it, a remote plan of the same configuration has nothing to
// do.
func TestRemotePlanNoChanges(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-remote")
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")
	if _, err := e.admin.Exec(context.Background(), `UPDATE workspaces SET execution_mode = 'remote' WHERE id = $1`, wsID); err != nil {
		t.Fatal(err)
	}

	res := e.terraform("plan", "-input=false")
	out := stripANSI(res.stdout)
	if res.exitCode != 0 || !strings.Contains(out, "No changes. Your infrastructure matches the configuration.") {
		t.Fatalf("plan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, out, res.stderr)
	}
}

// A configuration terraform rejects fails the run; the CLI shows
// terraform's error from the log and fails.
func TestRemotePlanFails(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig + "\noutput \"broken\" {\n  value = var.undeclared\n}\n")
	e.run("init", "-input=false")

	res := e.terraform("plan", "-input=false")
	out := stripANSI(res.stdout + res.stderr)
	if res.exitCode == 0 || !strings.Contains(out, "Reference to undeclared input variable") {
		t.Fatalf("plan: exit %d\n%s", res.exitCode, out)
	}
	if runs := e.runs(wsID); len(runs) != 1 || runs[0].status != "errored" {
		t.Errorf("runs = %+v", runs)
	}
}

// apply plans, shows the plan and stops without asking: the run is not
// confirmed. The run keeps the workspace in planned.
func TestRemoteApplyStopsAfterPlan(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraform("apply", "-input=false")
	out := stripANSI(res.stdout)
	if !strings.Contains(out, "Plan: 1 to add") || strings.Contains(out, "Do you want to perform these actions") || strings.Contains(out, "Apply complete") {
		t.Fatalf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, out, res.stderr)
	}
	runs := e.runs(wsID)
	if len(runs) != 1 || runs[0].status != "planned" || !runs[0].holds {
		t.Errorf("runs = %+v", runs)
	}
	t.Logf("apply ended with %d", res.exitCode)
}

//go:build compat

package compattest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Terraform applies override files in the lexical order of their names,
// the later winning, also for the backend (the
// runner's check relies on it). Checked with terraform alone.
func TestOverrideFilesApplyInNameOrder(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"main.tf":       "resource \"terraform_data\" \"a\" {\n  input = \"x\"\n}\n",
		"b_override.tf": "terraform {\n  backend \"local\" {\n    path = \"b.tfstate\"\n  }\n}\n",
		"a_override.tf": "terraform {\n  backend \"local\" {\n    path = \"a.tfstate\"\n  }\n}\n",
	}
	for name, body := range files {
		writeFile(t, filepath.Join(dir, name), []byte(body))
	}
	for _, args := range [][]string{{"init", "-input=false"}, {"apply", "-input=false", "-auto-approve"}} {
		cmd := exec.Command(terraformBin, args...)
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + t.TempDir(), "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("terraform %v: %v\n%s", args, err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "b.tfstate")); err != nil {
		t.Errorf("the later override file's backend was not used: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.tfstate")); err == nil {
		t.Error("the earlier override file's backend was used")
	}
}

// A configuration with an override file that sorts after statecairn's is
// refused before terraform runs; the CLI shows why.
func TestRemotePlanRefusesLaterOverride(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	writeFile(t, filepath.Join(e.dir, "zzzzzz_override.tf"), []byte("# empty\n"))
	e.run("init", "-input=false")

	res := e.terraform("plan", "-input=false", "-no-color")
	if res.exitCode == 0 || !strings.Contains(res.stdout, "zzzzzz_override.tf would be applied after") {
		t.Fatalf("plan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if runs := e.runs(wsID); len(runs) != 1 || runs[0].status != "errored" {
		t.Errorf("runs = %+v", runs)
	}
}

// A terraform release whose SHA-256 is not the registered one is not run.
func TestRemotePlanChecksumMismatch(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	if _, err := e.admin.Exec(context.Background(), `UPDATE tool_versions SET sha256 = decode(repeat('00', 32), 'hex') WHERE version = $1`, terraformVersion); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraform("plan", "-input=false", "-no-color")
	if res.exitCode == 0 || !strings.Contains(res.stdout, "does not match the registered one") {
		t.Fatalf("plan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	var reason string
	if err := e.admin.QueryRow(context.Background(), `SELECT details->>'reason' FROM audit_log WHERE action = 'run.phase_finished' AND target_id = $1`, e.runs(wsID)[0].id).Scan(&reason); err != nil || reason != "terraform_checksum_mismatch" {
		t.Errorf("reason %q, %v", reason, err)
	}
}

// slowConfig's resource takes a minute to create, so that an apply can be
// interrupted.
var slowConfig = remoteConfig + `
resource "terraform_data" "slow" {
  provisioner "local-exec" {
    command = "sleep 60"
  }
}
`

// Ctrl-C during a real apply cancels the run: the runner gets SIGTERM,
// stops terraform with SIGINT and still sends the State terraform left.
func TestRemoteApplyCancelKeepsState(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(slowConfig)
	e.run("init", "-input=false")

	apply := e.startTerraform("apply", "-input=false", "-no-color", "-auto-approve")
	runs := e.waitForRun(wsID, 1, "applying")
	// Wait until the CLI shows the apply's log: a Ctrl-C while it still
	// shows the plan stops the CLI without canceling the run (observed on
	// CI: the run went on to applied).
	apply.waitFor("Provisioning with 'local-exec'")
	apply.interrupt()
	if code, out := apply.wait(); code != 0 || !strings.Contains(out, "The remote operation was successfully cancelled.") {
		t.Errorf("apply: exit %d\n%s", code, out)
	}
	e.waitForRun(wsID, 1, "canceled")
	versions := e.stateVersions(wsID)
	if len(versions) == 0 {
		t.Fatal("the canceled apply left no State")
	}
	if runID, _ := e.stateVersionRun(versions[len(versions)-1].id); runID != runs[0].id {
		t.Errorf("state version written by %s", runID)
	}
	// terraform_data.a was created before the interrupt.
	if got := e.run("state", "list").stdout; !strings.Contains(got, "terraform_data.a") {
		t.Errorf("state list = %q", got)
	}
}

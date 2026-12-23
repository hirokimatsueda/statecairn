//go:build compat

package compattest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/api"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

// background is a terraform process running while the test acts.
type background struct {
	e      *env
	args   []string
	cmd    *exec.Cmd
	out    *syncBuffer
	cancel context.CancelFunc
	done   chan error
}

// startTerraform starts terraform in the background; it is killed when the
// test ends if it is still running.
func (e *env) startTerraform(args ...string) *background {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	cmd := exec.CommandContext(ctx, terraformBin, args...)
	cmd.Dir = e.dir
	cmd.Env = slices.Clone(e.cliEnv)
	b := &background{e: e, args: args, cmd: cmd, out: &syncBuffer{}, cancel: cancel, done: make(chan error, 1)}
	cmd.Stdout, cmd.Stderr = b.out, b.out
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	go func() { b.done <- cmd.Wait() }()
	e.t.Cleanup(func() {
		cancel()
		<-b.done
	})
	return b
}

// waitFor waits until want appears in the output.
func (b *background) waitFor(want string) {
	b.e.t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !strings.Contains(b.out.String(), want) {
		if time.Now().After(deadline) {
			b.e.t.Fatalf("terraform %s did not print %q:\n%s", strings.Join(b.args, " "), want, b.out.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// wait waits for the process to end and returns its exit code and output.
func (b *background) wait() (int, string) {
	b.e.t.Helper()
	select {
	case err := <-b.done:
		b.done <- err // for the cleanup
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			b.e.t.Fatalf("terraform %s: %v", strings.Join(b.args, " "), err)
		}
		return b.cmd.ProcessState.ExitCode(), b.out.String()
	case <-time.After(time.Minute):
		b.e.t.Fatalf("terraform %s did not end:\n%s", strings.Join(b.args, " "), b.out.String())
		return 0, ""
	}
}

type runInfo struct {
	id, status         string
	planOnly, savePlan bool
	holds              bool
}

func (e *env) runs(wsID string) []runInfo {
	e.t.Helper()
	rows, err := e.admin.Query(context.Background(), `SELECT id, status, plan_only, save_plan, holds_workspace FROM runs WHERE workspace_id = $1 ORDER BY created_at`, wsID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []runInfo
	for rows.Next() {
		var r runInfo
		if err := rows.Scan(&r.id, &r.status, &r.planOnly, &r.savePlan, &r.holds); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (e *env) requested(prefix string) bool {
	e.t.Helper()
	return strings.Contains(e.recorder.String(), prefix)
}

// A remote plan creates a plan-only run (R-4) that does not hold the
// workspace, reads its warnings (R-6) and task stages (R-5) and waits for
// it (R-5). The dispatcher starts the plan; the test executor writes its
// log and finishes it. The CLI reads the plan (R-10), the log from STX to
// ETX (R-11) and the run again (R-5), shows the log and ends with 0.
func TestRemotePlanCreatesRun(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.fixTimes()

	res := e.terraform("plan", "-input=false", "-no-color")
	if res.exitCode != 0 || !strings.Contains(res.stdout, testLog[0]) || !strings.Contains(res.stdout, testLog[1]) {
		t.Fatalf("plan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	e.checkGolden("remote_plan_creates_run")
	runs := e.runs(wsID)
	if len(runs) != 1 || runs[0].status != "planned_and_finished" || !runs[0].planOnly || runs[0].holds {
		t.Fatalf("runs = %+v", runs)
	}
	if e.auditCount("run.create") != 1 || e.auditCount("run.phase_finished") != 1 {
		t.Errorf("audit: %d run.create, %d run.phase_finished", e.auditCount("run.create"), e.auditCount("run.phase_finished"))
	}
}

// waitForRun waits until the workspace has n runs and the last is in
// status.
func (e *env) waitForRun(wsID string, n int, status string) []runInfo {
	e.t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		runs := e.runs(wsID)
		if len(runs) == n && runs[n-1].status == status {
			return runs
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("runs = %+v, want %d with the last %s", runs, n, status)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// An apply's run takes the workspace. A second apply waits behind it: the
// CLI reads the workspace (W-1) and its runs (R-7), counts the first run
// ahead of its own, and says so. When the first run ends, the workspace is
// released (current-run empty), the dispatcher gives it to the second run,
// and the CLI goes on. Both end after a plan without changes.
func TestRemoteApplyWaitsInQueue(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.holdPhases()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	first := e.startTerraform("apply", "-input=false", "-no-color")
	runs1 := e.waitForRun(wsID, 1, "planning")
	if !runs1[0].holds || e.lockHolder(wsID) != runs1[0].id {
		t.Fatalf("runs = %+v, lock %q", runs1, e.lockHolder(wsID))
	}

	second := e.startTerraform("apply", "-input=false", "-no-color")
	second.waitFor("Waiting for 1 run(s) to finish before being queued...")
	if runs := e.runs(wsID); len(runs) != 2 || runs[1].status != "pending" || runs[1].holds {
		t.Fatalf("runs = %+v", runs)
	}
	if !e.requested("GET /api/v2/workspaces/<ws-1>/runs -> 200") || e.requested("/runs/queue") {
		t.Errorf("requests:\n%s", e.recorder.String())
	}

	e.finishPhase(runs1[0].id, runs.PlanPhase)
	if code, out := first.wait(); code != 0 || !strings.Contains(out, testLog[1]) {
		t.Errorf("first apply: exit %d\n%s", code, out)
	}
	runs2 := e.waitForRun(wsID, 2, "planning")
	if runs2[0].status != "planned_and_finished" || !runs2[1].holds || e.lockHolder(wsID) != runs2[1].id {
		t.Errorf("runs = %+v, lock %q", runs2, e.lockHolder(wsID))
	}
	e.finishPhase(runs2[1].id, runs.PlanPhase)
	if code, out := second.wait(); code != 0 || !strings.Contains(out, testLog[1]) {
		t.Errorf("second apply: exit %d\n%s", code, out)
	}
	if e.lockHolder(wsID) != "" {
		t.Errorf("workspace still locked by %s", e.lockHolder(wsID))
	}
}

// Under a user's lock a run waits as pending. The CLI finds nothing ahead
// of it in the workspace, asks for the organization's queue (R-8), which
// is always empty, and waits for the plan to start. When the user unlocks,
// the dispatcher starts the run.
func TestRemotePlanWithUserLock(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.holdPhases()
	if _, err := e.admin.Exec(context.Background(), `UPDATE workspaces SET locked_by_kind = 'principal', locked_by_id = 'usr-somebody' WHERE id = $1`, wsID); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	apply := e.startTerraform("apply", "-input=false", "-no-color")
	apply.waitFor("Waiting for the plan to start...")
	if runs := e.runs(wsID); len(runs) != 1 || runs[0].status != "pending" {
		t.Fatalf("runs = %+v", runs)
	}
	if !e.requested("GET /api/v2/organizations/example-org/runs/queue -> 200") {
		t.Errorf("requests:\n%s", e.recorder.String())
	}
	if _, err := e.admin.Exec(context.Background(), `UPDATE workspaces SET locked_by_kind = NULL, locked_by_id = NULL WHERE id = $1`, wsID); err != nil {
		t.Fatal(err)
	}
	started := e.waitForRun(wsID, 1, "planning")
	e.finishPhase(started[0].id, runs.PlanPhase)
	if code, out := apply.wait(); code != 0 || !strings.Contains(out, testLog[1]) {
		t.Errorf("apply: exit %d\n%s", code, out)
	}
}

// interrupt sends SIGINT to the process, as Ctrl-C does.
func (b *background) interrupt() {
	b.e.t.Helper()
	if err := b.cmd.Process.Signal(os.Interrupt); err != nil {
		b.e.t.Fatal(err)
	}
}

// A run refused by the creation rate limit is answered
// with 429 and X-RateLimit-Reset. go-tfe retries a 429 after waiting that
// many seconds (tfe:tfe.go:698), so the CLI goes on once a place frees
// instead of failing. The first run is made 55 seconds old, so the
// second waits about 5 seconds.
func TestRemotePlanWaitsForRateLimit(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.withOptions(func(o *api.Options) { o.CreateLimits = api.CreateLimits{Runs: 1} })
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")
	e.fixTimes()

	if res := e.terraform("plan", "-input=false", "-no-color"); res.exitCode != 0 {
		t.Fatalf("first plan: exit %d\nstderr:\n%s", res.exitCode, res.stderr)
	}
	if _, err := e.admin.Exec(context.Background(), `UPDATE runs SET created_at = now() - interval '55 seconds' WHERE workspace_id = $1`, wsID); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res := e.terraform("plan", "-input=false", "-no-color")
	waited := time.Since(start)
	t.Logf("second plan after %v\nstdout:\n%s\nstderr:\n%s", waited, res.stdout, res.stderr)
	if res.exitCode != 0 || !strings.Contains(res.stdout, testLog[0]) {
		t.Fatalf("second plan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if waited < 4*time.Second {
		t.Errorf("the second plan took %v; it should have waited for the limit", waited)
	}
	e.checkGolden("remote_plan_waits_for_rate_limit")
	if runs := e.runs(wsID); len(runs) != 2 {
		t.Fatalf("runs = %+v", runs)
	}
	var denied int
	if err := e.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.create' AND outcome = 'denied'`).Scan(&denied); err != nil || denied == 0 {
		t.Errorf("%d denied run.create entries, %v; want at least one", denied, err)
	}
}

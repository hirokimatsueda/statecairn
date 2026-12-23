package queue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/runs"
)

// The heartbeat is counted from the start of the apply, not from the
// plan's last heartbeat: a run confirmed long after its plan is not lost
// as soon as its apply starts.
func TestHeartbeatCountsFromPhaseStart(t *testing.T) {
	f := newFixture(t, Config{HeartbeatTimeout: 2 * time.Minute})
	ws := f.workspace()
	r := f.run(ws, holding)
	f.dispatch()
	f.sql(`UPDATE runs SET last_heartbeat_at = now() - interval '10 minutes' WHERE id = $1`, r)
	f.finish(r, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	if err := f.q.Confirm(context.Background(), r, f.actor(), ""); err != nil {
		t.Fatal(err)
	}
	f.dispatch()
	f.want(r, "applying")
	f.reconcile()
	f.want(r, "applying")
}

func (f *fixture) cancelRequested(runID string) bool {
	f.t.Helper()
	var requested bool
	if err := f.admin.QueryRow(context.Background(), `SELECT cancel_requested_at IS NOT NULL FROM runs WHERE id = $1`, runID).Scan(&requested); err != nil {
		f.t.Fatal(err)
	}
	return requested
}

// An apply that runs out of time or stops reporting is asked to stop with
// the grace, so that the runner can still send its State; a plan fails at
// once.
func TestApplyIsStoppedGracefully(t *testing.T) {
	for _, c := range []struct {
		name   string
		cfg    Config
		setup  func(f *fixture, r string)
		reason string
	}{
		{"heartbeat", Config{HeartbeatTimeout: 2 * time.Minute}, func(f *fixture, r string) {
			f.sql(`UPDATE runs SET last_heartbeat_at = now() - interval '3 minutes' WHERE id = $1`, r)
		}, "heartbeat_lost"},
		{"deadline", Config{ApplyDeadline: time.Hour}, func(f *fixture, r string) { f.age(r, 2*time.Hour) }, "deadline_exceeded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.cfg)
			r := f.planned(f.workspace(), autoApply)
			f.dispatch()
			f.want(r, "applying")
			c.setup(f, r)
			f.reconcile()
			f.want(r, "applying")
			if !f.cancelRequested(r) || !slices.Contains(f.exec.Cancels(), JobName(r, runs.ApplyPhase)) {
				t.Fatalf("not asked to stop: cancels %v", f.exec.Cancels())
			}
			var reason string
			if err := f.admin.QueryRow(context.Background(), `SELECT details->>'reason' FROM audit_log WHERE action = 'run.stop_requested' AND target_id = $1`, r).Scan(&reason); err != nil || reason != c.reason {
				t.Errorf("stop audited with %q, %v", reason, err)
			}
			// Asked once only.
			f.reconcile()
			if n := len(f.exec.Cancels()); n != 1 {
				t.Errorf("Cancel called %d times", n)
			}
			// The runner reports after stopping: the run is canceled.
			f.finish(r, runs.ApplyPhase, Result{Reason: "canceled"})
			f.want(r, "canceled")
		})
	}
	// A plan fails at once.
	f := newFixture(t, Config{HeartbeatTimeout: 2 * time.Minute})
	r := f.run(f.workspace(), holding)
	f.dispatch()
	f.sql(`UPDATE runs SET last_heartbeat_at = now() - interval '3 minutes' WHERE id = $1`, r)
	f.reconcile()
	f.want(r, "errored")
}

// After the grace, the run is force canceled and its workspace given back
// only once the job is deleted.
func TestForceCancelWaitsForDeletion(t *testing.T) {
	f := newFixture(t, Config{ApplyCancelGrace: time.Minute})
	ws := f.workspace()
	r := f.planned(ws, autoApply)
	f.dispatch()
	f.want(r, "applying")
	f.sql(`UPDATE runs SET cancel_requested_at = now() - interval '2 minutes' WHERE id = $1`, r)
	f.exec.FailDeletes(errors.New("kubernetes unavailable"))
	if _, err := f.q.Reconcile(context.Background()); err == nil {
		t.Error("the failed deletion was not reported")
	}
	f.want(r, "applying")
	if f.holder(ws) != r {
		t.Errorf("workspace given back while the job may still run")
	}
	f.exec.FailDeletes(nil)
	f.reconcile()
	f.want(r, "force_canceled")
	if f.holder(ws) != "" {
		t.Errorf("workspace kept by %q", f.holder(ws))
	}
}

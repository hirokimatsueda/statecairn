package queue

import (
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/runs"
)

// In maintenance mode no phase starts: waiting runs wait, and an auto
// apply does not begin after its plan. A phase already running still
// finishes. Once the mode is off the runs go on.
func TestMaintenanceStartsNothing(t *testing.T) {
	f := newFixture(t, Config{})
	ws1, ws2 := f.workspace(), f.workspace()
	auto := f.run(ws1, autoApply)
	f.dispatch()
	f.want(auto, "planning")

	f.sql(`UPDATE maintenance SET enabled = true, reason = 'x', since = now()`)
	waiting, speculative := f.run(ws2, holding), f.run(ws2, planOnly)
	f.finish(auto, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	f.dispatch()
	f.want(auto, "apply_queued")
	f.want(waiting, "pending")
	f.want(speculative, "plan_queued")
	if n := len(f.exec.Starts()); n != 1 {
		t.Errorf("starts %v", f.exec.Starts())
	}
	// startOne checks again, for a dispatch that passed the first check.
	if job, more, err := f.q.startOne(t.Context()); job != nil || more || err != nil {
		t.Errorf("startOne = %v, %v, %v", job, more, err)
	}

	f.sql(`UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`)
	f.dispatch()
	f.want(auto, "applying")
	f.want(waiting, "planning")
	f.want(speculative, "planning")
}

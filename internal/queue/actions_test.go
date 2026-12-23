package queue

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/logs"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

var actor = Actor{PrincipalID: "team-x", TokenID: "at-x"}

func (f *fixture) planned(ws string, k kind) string {
	f.t.Helper()
	r := f.run(ws, k)
	f.dispatch()
	f.finish(r, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	return r
}

func (f *fixture) actor() Actor {
	a := actor
	a.OrganizationID = f.org
	return a
}

func TestConfirm(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	r := f.planned(ws, holding)
	f.want(r, "planned")
	if err := f.q.Confirm(context.Background(), r, f.actor(), "ship it"); err != nil {
		t.Fatal(err)
	}
	f.want(r, "apply_queued")
	if f.holder(ws) != r {
		t.Error("the confirmed run lost its workspace")
	}
	if err := f.q.Confirm(context.Background(), r, f.actor(), ""); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("second confirm: %v", err)
	}
	f.dispatch()
	f.want(r, "applying")
	var comment, by string
	if err := f.admin.QueryRow(context.Background(), `SELECT details->>'comment', (SELECT confirmed_by FROM runs WHERE id = $1) FROM audit_log WHERE action = 'run.apply' AND target_id = $1`, r).Scan(&comment, &by); err != nil || comment != "ship it" || by != "team-x" {
		t.Errorf("audit comment %q, confirmed_by %q, %v", comment, by, err)
	}
}

// A confirmed saved plan waits for its workspace with the pending runs, in
// creation order.
func TestConfirmSavedPlan(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	saved := f.planned(ws, savePlan)
	f.want(saved, "planned_and_saved")
	busy := f.run(ws, holding) // created after the saved plan, takes the workspace first
	f.dispatch()
	f.want(busy, "planning")
	if err := f.q.Confirm(context.Background(), saved, f.actor(), ""); err != nil {
		t.Fatal(err)
	}
	f.dispatch()
	f.want(saved, "confirmed")
	f.finish(busy, runs.PlanPhase, Result{Succeeded: true})
	f.dispatch()
	f.want(saved, "applying")
	if f.holder(ws) != saved {
		t.Errorf("holder %s", f.holder(ws))
	}
}

// A saved plan applied after the State changed is refused.
func TestStaleSavedPlan(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	saved := f.planned(ws, savePlan)
	// Another write of the State since the plan.
	svID := id.New("sv")
	f.sql(`INSERT INTO state_versions (id, workspace_id, serial, md5, status, created_by, finalized_at)
VALUES ($1, $2, 1, decode(repeat('00', 16), 'hex'), 'finalized', 'system', now())`, svID, ws)
	f.sql(`UPDATE workspaces SET current_state_version_id = $2 WHERE id = $1`, ws, svID)
	if err := f.q.Confirm(context.Background(), saved, f.actor(), ""); err != nil {
		t.Fatal(err)
	}
	f.dispatch()
	f.want(saved, "errored")
	if f.exec.Starts()[JobName(saved, runs.ApplyPhase)] != 0 || f.holder(ws) != "" {
		t.Errorf("starts %v, holder %q", f.exec.Starts(), f.holder(ws))
	}
	var reason string
	if err := f.admin.QueryRow(context.Background(), `SELECT details->>'reason' FROM audit_log WHERE action = 'run.ended' AND target_id = $1`, saved).Scan(&reason); err != nil || reason != "stale_state" {
		t.Errorf("reason %q, %v", reason, err)
	}
	// The apply's log says why (after the three lines the CLI skips).
	var applyID string
	if err := f.admin.QueryRow(context.Background(), `SELECT id FROM applies WHERE run_id = $1`, saved).Scan(&applyID); err != nil {
		t.Fatal(err)
	}
	if log, err := logs.Read(context.Background(), f.app, applyID, 0, 1<<20); err != nil || !strings.Contains(string(log), staleLog) {
		t.Errorf("apply log %q, %v", log, err)
	}
	// A saved plan with an unchanged State applies.
	ok := f.planned(ws, savePlan)
	if err := f.q.Confirm(context.Background(), ok, f.actor(), ""); err != nil {
		t.Fatal(err)
	}
	f.dispatch()
	f.want(ok, "applying")
}

func TestDiscard(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	r := f.planned(ws, holding)
	if err := f.q.Discard(context.Background(), r, f.actor()); err != nil {
		t.Fatal(err)
	}
	f.want(r, "discarded")
	if f.holder(ws) != "" {
		t.Error("discarded run kept its workspace")
	}
	if err := f.q.Discard(context.Background(), r, f.actor()); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("second discard: %v", err)
	}
	q := f.run(f.workspace(), holding)
	if err := f.q.Discard(context.Background(), q, f.actor()); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("discarding a pending run: %v", err)
	}
}

func TestCancelOutsideAPhase(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	first := f.run(ws, holding)
	waiting := f.run(ws, holding)
	f.dispatch()
	if err := f.q.Cancel(context.Background(), waiting, f.actor()); err != nil {
		t.Fatal(err)
	}
	f.want(waiting, "canceled")
	if f.holder(ws) != first {
		t.Error("canceling a waiting run moved the workspace")
	}
	if err := f.q.Cancel(context.Background(), waiting, f.actor()); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("canceling a canceled run: %v", err)
	}
	if err := f.q.Cancel(context.Background(), f.planned(f.workspace(), holding), f.actor()); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("canceling a planned run (discard it instead): %v", err)
	}
}

// A run in a phase is asked to stop; its result ends it canceled. An
// apply that succeeded before stopping is applied.
func TestCancelInAPhase(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	r := f.run(ws, autoApply)
	f.dispatch()
	if err := f.q.Cancel(context.Background(), r, f.actor()); err != nil {
		t.Fatal(err)
	}
	f.want(r, "planning")
	if got := f.exec.Cancels(); len(got) != 1 || got[0] != JobName(r, runs.PlanPhase) {
		t.Fatalf("executor cancels: %v", got)
	}
	// Asking again does not ask the executor again.
	if err := f.q.Cancel(context.Background(), r, f.actor()); err != nil || len(f.exec.Cancels()) != 1 {
		t.Errorf("second cancel: %v, %v", err, f.exec.Cancels())
	}
	// Even a successful plan ends canceled, so that the auto-apply stops.
	f.finish(r, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	f.want(r, "canceled")
	if f.holder(ws) != "" {
		t.Error("canceled run kept its workspace")
	}

	applied := f.run(f.workspace(), autoApply)
	f.dispatch()
	f.finish(applied, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	f.dispatch()
	if err := f.q.Cancel(context.Background(), applied, f.actor()); err != nil {
		t.Fatal(err)
	}
	f.finish(applied, runs.ApplyPhase, Result{Succeeded: true})
	f.want(applied, "applied")

	failed := f.run(f.workspace(), autoApply)
	f.dispatch()
	f.finish(failed, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	f.dispatch()
	if err := f.q.Cancel(context.Background(), failed, f.actor()); err != nil {
		t.Fatal(err)
	}
	f.finish(failed, runs.ApplyPhase, Result{Reason: "terraform_failed"})
	f.want(failed, "canceled")
}

// A phase that does not stop within the grace period is force-canceled
// and its job removed.
func TestCancelGrace(t *testing.T) {
	f := newFixture(t, Config{PlanCancelGrace: time.Minute})
	ws := f.workspace()
	r := f.run(ws, holding)
	f.dispatch()
	if err := f.q.Cancel(context.Background(), r, f.actor()); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.want(r, "planning") // within the grace period
	f.sql(`UPDATE runs SET cancel_requested_at = now() - interval '2 minutes' WHERE id = $1`, r)
	f.reconcile()
	f.want(r, "force_canceled")
	if f.exec.Has(JobName(r, runs.PlanPhase)) || f.holder(ws) != "" {
		t.Errorf("job kept %v, holder %q", f.exec.Has(JobName(r, runs.PlanPhase)), f.holder(ws))
	}
}

// A canceled run's job is deleted on purpose (the Kubernetes executor
// deletes the Job so that the runner gets SIGTERM): its absence is not a
// lost job. The run ends by its result, or by the force cancel after the
// grace (kubernetes.md §4).
func TestCanceledJobNotLost(t *testing.T) {
	f := newFixture(t, Config{PlanCancelGrace: 5 * time.Minute})
	ws := f.workspace()
	r := f.run(ws, holding)
	f.dispatch()
	if err := f.q.Cancel(context.Background(), r, f.actor()); err != nil {
		t.Fatal(err)
	}
	f.exec.Forget(JobName(r, runs.PlanPhase))
	f.age(r, 10*time.Minute)
	f.reconcile()
	f.want(r, "planning")
	f.finish(r, runs.PlanPhase, Result{Reason: "canceled"})
	f.want(r, "canceled")
	// Without a cancel, a missing job is lost.
	r2 := f.run(f.workspace(), holding)
	f.dispatch()
	f.exec.Forget(JobName(r2, runs.PlanPhase))
	f.age(r2, 10*time.Minute)
	f.reconcile()
	f.want(r2, "errored")
}

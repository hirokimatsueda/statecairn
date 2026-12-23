package queue

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	t     *testing.T
	admin *pgx.Conn
	app   *pgxpool.Pool
	org   string
	prj   string
	exec  *runstest.Executor
	q     *Queue
}

func newFixture(t *testing.T, cfg Config) *fixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(context.Background(), app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, admin: admin, app: app, org: boot.OrganizationID, prj: boot.ProjectID, exec: runstest.NewExecutor()}
	cfg.Executor = f.exec
	if f.q, err = New(app, cfg); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) workspace() string {
	f.t.Helper()
	wsID := id.New("ws")
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, $4, '1.17.1')`, wsID, f.org, f.prj, "w"+wsID[3:])
	return wsID
}

type kind int

const (
	holding kind = iota
	planOnly
	savePlan
	autoApply
)

// run inserts a run as R-4 leaves it: pending for a run that needs its
// workspace (the dispatcher promotes it), plan_queued for the others.
func (f *fixture) run(wsID string, k kind) string {
	f.t.Helper()
	cvID, runID := id.New("cv"), id.New("run")
	f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, speculative, provisional, object_key, size_bytes, sha256, created_by)
VALUES ($1, $2, 'uploaded', $3, $4, 'k', 1, decode(repeat('00', 32), 'hex'), 'system')`, cvID, wsID, k == planOnly, k == savePlan)
	status := "pending"
	if k == planOnly || k == savePlan {
		status = "plan_queued"
	}
	f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, plan_only, save_plan, auto_apply_requested, auto_apply_effective,
  terraform_version, created_by, queued_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $7, '1.17.1', 'system', CASE WHEN $4 = 'plan_queued' THEN now() END)`,
		runID, wsID, cvID, status, k == planOnly, k == savePlan, k == autoApply)
	f.sql(`INSERT INTO plans (id, run_id) VALUES ($1, $2)`, id.New("plan"), runID)
	f.sql(`INSERT INTO applies (id, run_id) VALUES ($1, $2)`, id.New("apply"), runID)
	// Creation times must order the runs.
	time.Sleep(2 * time.Millisecond)
	return runID
}

func (f *fixture) status(runID string) string {
	f.t.Helper()
	var s string
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM runs WHERE id = $1`, runID).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) holder(wsID string) string {
	f.t.Helper()
	var cur, lock *string
	if err := f.admin.QueryRow(context.Background(), `SELECT current_run_id, CASE WHEN locked_by_kind = 'run' THEN locked_by_id END FROM workspaces WHERE id = $1`, wsID).Scan(&cur, &lock); err != nil {
		f.t.Fatal(err)
	}
	if (cur == nil) != (lock == nil) || (cur != nil && *cur != *lock) {
		f.t.Fatalf("current run %v and run lock %v differ", cur, lock)
	}
	if cur == nil {
		return ""
	}
	return *cur
}

func (f *fixture) dispatch() {
	f.t.Helper()
	if err := f.q.Dispatch(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) finish(runID string, phase runs.Phase, res Result) {
	f.t.Helper()
	if err := f.q.Finish(context.Background(), runID, phase, res); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) want(runID, status string) {
	f.t.Helper()
	if got := f.status(runID); got != status {
		f.t.Errorf("%s is %s, want %s", runID, got, status)
	}
}

// Runs of one workspace go one at a time, oldest first; each takes the
// workspace and gives it back at the end.
func TestSerialPerWorkspace(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	a, b, c := f.run(ws, holding), f.run(ws, holding), f.run(ws, holding)
	f.dispatch()
	f.want(a, "planning")
	f.want(b, "pending")
	f.want(c, "pending")
	if f.holder(ws) != a || f.exec.Starts()[JobName(a, runs.PlanPhase)] != 1 {
		t.Fatalf("holder %s, starts %v", f.holder(ws), f.exec.Starts())
	}
	f.dispatch() // nothing more to do
	f.want(b, "pending")

	f.finish(a, runs.PlanPhase, Result{Succeeded: true})
	f.want(a, "planned_and_finished")
	if f.holder(ws) != "" {
		t.Fatalf("workspace still held by %s", f.holder(ws))
	}
	f.dispatch()
	f.want(b, "planning")
	f.want(c, "pending")
}

func TestUserLockKeepsRunsWaiting(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	f.sql(`UPDATE workspaces SET locked_by_kind = 'principal', locked_by_id = 'usr-x' WHERE id = $1`, ws)
	r := f.run(ws, holding)
	f.dispatch()
	f.want(r, "pending")
	f.sql(`UPDATE workspaces SET locked_by_kind = NULL, locked_by_id = NULL WHERE id = $1`, ws)
	f.dispatch()
	f.want(r, "planning")
}

func TestOutcomes(t *testing.T) {
	f := newFixture(t, Config{})
	for _, c := range []struct {
		k       kind
		res     Result
		want    string
		holds   bool
		release bool
	}{
		{holding, Result{Succeeded: true, HasChanges: true}, "planned", true, false},
		{holding, Result{Succeeded: true}, "planned_and_finished", true, true},
		{holding, Result{Reason: "job_failed"}, "errored", true, true},
		{planOnly, Result{Succeeded: true, HasChanges: true}, "planned_and_finished", false, false},
		{savePlan, Result{Succeeded: true, HasChanges: true}, "planned_and_saved", false, false},
		{autoApply, Result{Succeeded: true, HasChanges: true}, "apply_queued", true, false},
	} {
		ws := f.workspace()
		r := f.run(ws, c.k)
		f.dispatch()
		f.want(r, "planning")
		if held := f.holder(ws) == r; held != c.holds {
			t.Errorf("kind %d holds the workspace: %v", c.k, held)
		}
		f.finish(r, runs.PlanPhase, c.res)
		f.want(r, c.want)
		if released := c.holds && f.holder(ws) == ""; released != c.release {
			t.Errorf("kind %d, %+v: released %v", c.k, c.res, released)
		}
		var hasChanges *bool
		if err := f.admin.QueryRow(context.Background(), `SELECT has_changes FROM runs WHERE id = $1`, r).Scan(&hasChanges); err != nil ||
			(c.res.Succeeded && (hasChanges == nil || *hasChanges != c.res.HasChanges)) {
			t.Errorf("has_changes = %v, %v", hasChanges, err)
		}
		// A result for another phase, or a second result, is refused.
		if err := f.q.Finish(context.Background(), r, runs.PlanPhase, Result{Succeeded: true}); !errors.Is(err, ErrWrongPhase) {
			t.Errorf("second result: %v", err)
		}
	}
}

// -auto-approve: the apply is queued after a plan with changes and runs
// under the same hold of the workspace.
func TestAutoApply(t *testing.T) {
	f := newFixture(t, Config{})
	ws := f.workspace()
	r := f.run(ws, autoApply)
	f.dispatch()
	f.finish(r, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	f.dispatch()
	f.want(r, "applying")
	if f.holder(ws) != r || f.exec.Starts()[JobName(r, runs.ApplyPhase)] != 1 {
		t.Fatalf("holder %s, starts %v", f.holder(ws), f.exec.Starts())
	}
	if err := f.q.Finish(context.Background(), r, runs.PlanPhase, Result{Succeeded: true}); !errors.Is(err, ErrWrongPhase) {
		t.Errorf("plan result during the apply: %v", err)
	}
	f.finish(r, runs.ApplyPhase, Result{Succeeded: true})
	f.want(r, "applied")
	if f.holder(ws) != "" {
		t.Error("workspace still held after the apply")
	}
	var plan, apply string
	if err := f.admin.QueryRow(context.Background(), `SELECT p.status, a.status FROM plans p JOIN applies a USING (run_id) WHERE run_id = $1`, r).Scan(&plan, &apply); err != nil || plan != "finished" || apply != "finished" {
		t.Errorf("plan %s, apply %s, %v", plan, apply, err)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.phase_finished' AND target_id = $1 AND principal_id = 'system'`, r).Scan(&n); err != nil || n != 2 {
		t.Errorf("audit entries: %d, %v", n, err)
	}
}

// Runs that hold their workspace and plans that do not have separate
// limits.
func TestLimits(t *testing.T) {
	f := newFixture(t, Config{MaxRuns: 2, MaxSpeculative: 1})
	var held, spec []string
	for range 3 {
		held = append(held, f.run(f.workspace(), holding))
		spec = append(spec, f.run(f.workspace(), planOnly))
	}
	f.dispatch()
	count := func(ids []string) (n int) {
		for _, r := range ids {
			if f.status(r) == "planning" {
				n++
			}
		}
		return n
	}
	if count(held) != 2 || count(spec) != 1 {
		t.Fatalf("planning: %d holding (limit 2), %d plan-only (limit 1)", count(held), count(spec))
	}
	f.finish(spec[0], runs.PlanPhase, Result{Succeeded: true})
	f.dispatch()
	if count(spec) != 1 || f.status(spec[1]) != "planning" {
		t.Errorf("the next plan-only run did not start")
	}
}

// A project at its limit waits while another project's later runs start;
// phases in both pools count, and lowering the limit stops nothing that
// runs.
func TestProjectLimit(t *testing.T) {
	f := newFixture(t, Config{MaxRuns: 10, MaxSpeculative: 10})
	f.sql(`UPDATE projects SET max_concurrent_runs = 2 WHERE id = $1`, f.prj)
	// One phase in each pool fills the project.
	held := f.run(f.workspace(), holding)
	f.dispatch()
	spec := f.run(f.workspace(), planOnly)
	f.dispatch()
	f.want(held, "planning")
	f.want(spec, "planning")
	spec2 := f.run(f.workspace(), planOnly)
	held2 := f.run(f.workspace(), holding)
	other := id.New("prj")
	f.sql(`INSERT INTO projects (id, organization_id, name) VALUES ($1, $2, 'other')`, other, f.org)
	ws := id.New("ws")
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'other', '1.17.1')`, ws, f.org, other)
	later := f.run(ws, holding)
	f.dispatch()
	f.want(spec2, "plan_queued")
	f.want(held2, "plan_queued")
	f.want(later, "planning")

	// A finished phase frees one slot of its own project.
	f.finish(spec, runs.PlanPhase, Result{Succeeded: true})
	f.dispatch()
	f.want(spec2, "planning")
	f.want(held2, "plan_queued")

	// Lowering the limit stops nothing; the next phase waits until the
	// project is under it.
	f.sql(`UPDATE projects SET max_concurrent_runs = 1 WHERE id = $1`, f.prj)
	f.dispatch()
	f.want(held, "planning")
	f.want(spec2, "planning")
	f.finish(held, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	f.dispatch()
	f.want(held2, "plan_queued")
	f.finish(spec2, runs.PlanPhase, Result{Succeeded: true})
	f.dispatch()
	f.want(held2, "planning")
}

// Two processes dispatching at once start every phase once and keep to the
// limit together.
func TestTwoProcesses(t *testing.T) {
	f := newFixture(t, Config{MaxRuns: 8, MaxSpeculative: 100})
	f.sql(`UPDATE projects SET max_concurrent_runs = 100 WHERE id = $1`, f.prj)
	other, err := New(f.app, Config{Executor: f.exec, MaxRuns: 8, MaxSpeculative: 100})
	if err != nil {
		t.Fatal(err)
	}

	for range 12 {
		ws := f.workspace()
		f.run(ws, holding)
		f.run(ws, holding)
		f.run(ws, planOnly)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		q := f.q
		if i%2 == 1 {
			q = other
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- q.Dispatch(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, n := range f.exec.Starts() {
		if n != 1 {
			t.Errorf("%s started %d times", name, n)
		}
	}
	var holdingPlans, specPlans, holders int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE status = 'planning' AND holds_workspace),
  count(*) FILTER (WHERE status = 'planning' AND plan_only), count(*) FILTER (WHERE holds_workspace) FROM runs`).Scan(&holdingPlans, &specPlans, &holders); err != nil {
		t.Fatal(err)
	}
	if holdingPlans != 8 || specPlans != 12 || holders != 12 || len(f.exec.Starts()) != 20 {
		t.Errorf("planning: %d holding (limit 8), %d plan-only; %d workspaces held; %d jobs", holdingPlans, specPlans, holders, len(f.exec.Starts()))
	}
}

func (f *fixture) age(runID string, d time.Duration) {
	f.sql(`UPDATE runs SET started_at = now() - make_interval(secs => $2) WHERE id = $1`, runID, d.Seconds())
}

func (f *fixture) reconcile() {
	f.t.Helper()
	ran, err := f.q.Reconcile(context.Background())
	if err != nil || !ran {
		f.t.Fatalf("Reconcile = %v, %v", ran, err)
	}
}

func (f *fixture) reason(runID string) string {
	f.t.Helper()
	var r string
	if err := f.admin.QueryRow(context.Background(), `SELECT coalesce(details->>'reason', '') FROM audit_log WHERE action = 'run.phase_finished' AND target_id = $1`, runID).Scan(&r); err != nil {
		f.t.Fatal(err)
	}
	return r
}

func TestReconcile(t *testing.T) {
	f := newFixture(t, Config{PlanDeadline: time.Hour})
	f.sql(`UPDATE projects SET max_concurrent_runs = 100 WHERE id = $1`, f.prj)
	start := func() (string, string) {
		ws := f.workspace()
		r := f.run(ws, holding)
		f.dispatch()
		f.want(r, "planning")
		return r, ws
	}
	failed, failedWS := start()
	f.exec.SetState(JobName(failed, runs.PlanPhase), runs.JobFailed)
	ended, _ := start()
	f.exec.SetState(JobName(ended, runs.PlanPhase), runs.JobSucceeded)
	lost, _ := start()
	f.exec.Forget(JobName(lost, runs.PlanPhase))
	f.age(lost, 2*time.Minute)
	young, _ := start()
	f.exec.Forget(JobName(young, runs.PlanPhase))
	late, _ := start()
	f.age(late, 2*time.Hour)
	fine, _ := start()
	done, _ := start()
	f.finish(done, runs.PlanPhase, Result{Succeeded: true}) // its job is left over

	f.reconcile()
	for r, reason := range map[string]string{failed: "job_failed", ended: "no_result", lost: "job_lost", late: "deadline_exceeded"} {
		f.want(r, "errored")
		if got := f.reason(r); got != reason {
			t.Errorf("%s: reason %q, want %q", r, got, reason)
		}
	}
	f.want(young, "planning") // missing for less than a minute
	f.want(fine, "planning")
	if f.holder(failedWS) != "" {
		t.Error("a failed run kept its workspace")
	}
	for _, r := range []string{late, done} {
		if f.exec.Has(JobName(r, runs.PlanPhase)) {
			t.Errorf("job of %s was not deleted", r)
		}
	}
	if !f.exec.Has(JobName(fine, runs.PlanPhase)) {
		t.Error("a running job was deleted")
	}
}

// A job the executor failed to create is found missing and fails its run.
func TestStartFailure(t *testing.T) {
	f := newFixture(t, Config{})
	r := f.run(f.workspace(), holding)
	f.exec.FailStarts(errors.New("forbidden"))
	f.dispatch()
	f.want(r, "planning")
	f.age(r, 2*time.Minute)
	f.reconcile()
	f.want(r, "errored")
}

// Only the process holding the reconciler's lock reconciles.
func TestOneReconciler(t *testing.T) {
	f := newFixture(t, Config{})
	f.sql(`SELECT pg_advisory_lock($1)`, reconcileLockKey)
	if ran, err := f.q.Reconcile(context.Background()); ran || err != nil {
		t.Fatalf("Reconcile under another process's lock = %v, %v", ran, err)
	}
	f.sql(`SELECT pg_advisory_unlock($1)`, reconcileLockKey)
	f.reconcile()
	// The lock is released after each pass.
	f.reconcile()
}

func TestJobName(t *testing.T) {
	a, b := JobName("run-AbCdEfGhIjKlMnOp", runs.PlanPhase), JobName("run-abcdefghijklmnop", runs.PlanPhase)
	if a == b || len(a) > 63 || a != fmt.Sprintf("sc-%x-plan", "AbCdEfGhIjKlMnOp") {
		t.Errorf("JobName: %s, %s", a, b)
	}
}

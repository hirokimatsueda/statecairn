// Package queue moves runs through their phases:
// the dispatcher gives waiting runs their
// workspace and hands queued phases to an executor within the concurrency
// limits; the reconciler compares the executor's jobs with the runs in a
// phase and fails runs whose job failed, vanished or ran out of time;
// Finish takes a phase's result.
//
// The dispatcher runs in every API process: rows are taken with FOR UPDATE
// SKIP LOCKED, and starting phases is serialized by a transaction-level
// advisory lock so that two processes cannot both fill the last free slot.
// The reconciler runs in one process at a time, the one holding a
// session-level advisory lock.
package queue

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/logs"
	"github.com/hirokimatsueda/statecairn/internal/maintenance"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Advisory lock keys. Like migrate's, they must not be reused for another
// purpose.
const (
	startLockKey     int64 = 0x5c_0002
	reconcileLockKey int64 = 0x5c_0003
)

// Defaults.
const (
	DefaultMaxRuns        = 10
	DefaultMaxSpeculative = 5
	DefaultPlanDeadline   = time.Hour
	DefaultApplyDeadline  = 2 * time.Hour
	DefaultLogRetention   = 90 * 24 * time.Hour
	// DefaultConfigRetention is how old a configuration version must be
	// before it may be archived.
	DefaultConfigRetention = 30 * 24 * time.Hour
	// DefaultKeepApplied is how many of a workspace's newest configuration
	// versions that an applied run used are kept whatever their age, as a
	// record of the code behind the State.
	DefaultKeepApplied = 10
	// expiredLogBatch bounds the log chunks removed per reconcile pass.
	expiredLogBatch = 10000
	// lostAfter is how long a job may be missing from the executor's list
	// after its phase started, before the run is failed.
	lostAfter         = time.Minute
	dispatchInterval  = time.Second
	reconcileInterval = 10 * time.Second
)

// Config configures a Queue. Zero values take the defaults.
type Config struct {
	Executor       runs.Executor
	MaxRuns        int // plans and applies of runs that hold their workspace
	MaxSpeculative int // plans of plan-only and save-plan runs
	PlanDeadline   time.Duration
	ApplyDeadline  time.Duration
	// LogRetention is how long logs are kept after their run finished
	// (90 days).
	LogRetention time.Duration
	// ConfigRetention is how old a configuration version must be before
	// the reconciler archives it, deleting its archive from Artifacts.
	ConfigRetention time.Duration
	// KeepApplied is how many of a workspace's newest configuration
	// versions used by an applied run are never archived. Zero takes
	// DefaultKeepApplied; negative keeps none.
	KeepApplied int
	// PlanCancelGrace and ApplyCancelGrace are how long a phase may take
	// to stop after a cancel request (60 s, 600 s).
	PlanCancelGrace, ApplyCancelGrace time.Duration
	// HeartbeatTimeout fails a run in a phase whose runner has not reported
	// for that long (120 s). Zero disables it, for
	// executors without a runner that sends heartbeats.
	HeartbeatTimeout time.Duration
	// Artifacts keeps plan artifacts and configuration
	// archives. When set, the reconciler deletes a plan file and a JSON
	// plan once their run has ended, and archives old configuration
	// versions (ConfigRetention).
	Artifacts *statestore.Store
	Logger    *slog.Logger
}

// Queue dispatches and reconciles runs.
type Queue struct {
	db   *pgxpool.Pool
	cfg  Config
	kick chan struct{}
}

// New returns a Queue on db, which must have the application role's
// privileges.
func New(db *pgxpool.Pool, cfg Config) (*Queue, error) {
	if db == nil || cfg.Executor == nil {
		return nil, errors.New("queue: a database and an executor are required")
	}
	if cfg.MaxRuns <= 0 {
		cfg.MaxRuns = DefaultMaxRuns
	}
	if cfg.MaxSpeculative <= 0 {
		cfg.MaxSpeculative = DefaultMaxSpeculative
	}
	if cfg.PlanDeadline <= 0 {
		cfg.PlanDeadline = DefaultPlanDeadline
	}
	if cfg.ApplyDeadline <= 0 {
		cfg.ApplyDeadline = DefaultApplyDeadline
	}
	if cfg.LogRetention <= 0 {
		cfg.LogRetention = DefaultLogRetention
	}
	if cfg.ConfigRetention <= 0 {
		cfg.ConfigRetention = DefaultConfigRetention
	}
	if cfg.KeepApplied == 0 {
		cfg.KeepApplied = DefaultKeepApplied
	} else if cfg.KeepApplied < 0 {
		cfg.KeepApplied = 0
	}
	if cfg.PlanCancelGrace <= 0 {
		cfg.PlanCancelGrace = time.Minute
	}
	if cfg.ApplyCancelGrace <= 0 {
		cfg.ApplyCancelGrace = 10 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Queue{db: db, cfg: cfg, kick: make(chan struct{}, 1)}, nil
}

// Kick asks the dispatcher to run now rather than at its next tick.
func (q *Queue) Kick() {
	select {
	case q.kick <- struct{}{}:
	default:
	}
}

// Run dispatches every second and when kicked, and reconciles every ten
// seconds, until ctx is done.
func (q *Queue) Run(ctx context.Context) {
	go func() {
		t := time.NewTicker(reconcileInterval)
		defer t.Stop()
		for {
			if _, err := q.Reconcile(ctx); err != nil && ctx.Err() == nil {
				q.cfg.Logger.ErrorContext(ctx, "reconciling runs failed", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	t := time.NewTicker(dispatchInterval)
	defer t.Stop()
	for {
		if err := q.Dispatch(ctx); err != nil && ctx.Err() == nil {
			q.cfg.Logger.ErrorContext(ctx, "dispatching runs failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-q.kick:
		}
	}
}

// JobName is the executor's name for a phase of a run: a valid Kubernetes
// name, and the same for the same run and phase, so that a job handed
// twice is created once. The run ID's random part
// is hex-encoded because run IDs are mixed case.
func JobName(runID string, phase runs.Phase) string {
	return "sc-" + hex.EncodeToString([]byte(strings.TrimPrefix(runID, "run-"))) + "-" + string(phase)
}

// Dispatch makes one pass: give free workspaces to waiting runs, then
// start queued phases while there is room. In maintenance mode it does
// nothing: waiting runs wait, and go on once the mode is off.
func (q *Queue) Dispatch(ctx context.Context) error {
	if on, err := maintenance.Enabled(ctx, q.db); err != nil || on {
		return err
	}
	if err := q.promote(ctx); err != nil {
		return err
	}
	for {
		job, more, err := q.startOne(ctx)
		if err != nil || !more {
			return err
		}
		if job == nil {
			continue // a run was refused instead of started (stale_state)
		}
		// The phase is committed as started before the executor hears of
		// it. If Start fails, the reconciler finds the job missing and
		// fails the run.
		if err := q.cfg.Executor.Start(ctx, *job); err != nil {
			q.cfg.Logger.ErrorContext(ctx, "starting a job failed", "job", job.Name, "err", err)
		}
	}
}

// waiting matches the runs waiting for their workspace: pending runs, and
// confirmed saved plans.
const waiting = Waiting

// Waiting matches, for a runs row aliased r, the runs that wait for their
// workspace. The API uses it too, when it decides whether a new run may
// take a free workspace at once.
const Waiting = `(r.status = 'pending' OR (r.status = 'confirmed' AND NOT r.holds_workspace))`

// promote gives each free workspace to its oldest waiting run (pending →
// plan_queued, or confirmed → apply_queued).
func (q *Queue) promote(ctx context.Context) error {
	for {
		n := 0
		err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT w.id FROM workspaces w
WHERE w.current_run_id IS NULL AND w.locked_by_kind IS NULL
  AND EXISTS (SELECT 1 FROM runs r WHERE r.workspace_id = w.id AND `+waiting+`)
FOR UPDATE OF w SKIP LOCKED LIMIT 10`)
			if err != nil {
				return err
			}
			wsIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			for _, wsID := range wsIDs {
				var runID, status string
				err := tx.QueryRow(ctx, `SELECT r.id, r.status FROM runs r
WHERE r.workspace_id = $1 AND `+waiting+` ORDER BY r.created_at, r.id LIMIT 1 FOR UPDATE OF r`, wsID).Scan(&runID, &status)
				if err != nil {
					return err
				}
				next, err := runs.Next(runs.Status(status), runs.Acquire, runs.Kind{}, runs.Outcome{})
				if err != nil {
					return err
				}
				table := "plans"
				if next == runs.ApplyQueued {
					table = "applies"
				}
				if _, err := tx.Exec(ctx, `UPDATE runs SET status = $2, holds_workspace = true, queued_at = now(), updated_at = now()
WHERE id = $1`, runID, string(next)); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE `+table+` SET status = 'queued', updated_at = now() WHERE run_id = $1`, runID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE workspaces SET current_run_id = $2, locked_by_kind = 'run', locked_by_id = $2, locked_at = now(), updated_at = now()
WHERE id = $1`, wsID, runID); err != nil {
					return err
				}
				n++
			}
			return nil
		})
		if err != nil || n < 10 {
			return err
		}
	}
}

// startOne starts the oldest queued phase that fits the limits: the two
// pools overall and its project's. It returns
// the job to start; nil with more set when it refused a run instead; more
// false when nothing is left to do.
//
// A plan records the workspace's current State version. An apply whose
// workspace has another one now is refused as stale: it happens to a
// saved plan applied after another run changed the State.
func (q *Queue) startOne(ctx context.Context) (job *runs.Job, more bool, err error) {
	err = pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		// Counting and starting under one lock keeps two processes from
		// both taking the last free slot.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, startLockKey); err != nil {
			return err
		}
		// Checked again under a share lock, so that set-maintenance -on
		// waits for this transaction and no phase starts once it has
		// returned.
		if on, err := maintenance.EnabledShared(ctx, tx); err != nil || on {
			return err
		}
		// A plan of a run that does not hold its workspace counts against
		// the speculative limit; every other phase against the main one.
		var running, speculative int
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE holds_workspace OR status = 'applying'),
  count(*) FILTER (WHERE NOT holds_workspace AND status = 'planning')
FROM runs WHERE status IN ('planning', 'applying')`).Scan(&running, &speculative); err != nil {
			return err
		}
		// Runs of a project that has as many phases running as its limit
		// are passed over, so that the next project's runs go first.
		// Phases in both pools count. Drift checks
		// wait behind the other runs of their pool, so that a backlog of
		// them never delays a plan someone waits for.
		var runID, status string
		var planOnly, savePlan, autoApply, stale bool
		err := tx.QueryRow(ctx, `WITH busy AS (
  SELECT w.project_id, count(*) AS n FROM runs r JOIN workspaces w ON w.id = r.workspace_id
  WHERE r.status IN ('planning', 'applying') GROUP BY w.project_id)
SELECT r.id, r.status, r.plan_only, r.save_plan, r.auto_apply_effective,
  r.input_state_version_id IS DISTINCT FROM w.current_state_version_id
FROM runs r JOIN workspaces w ON w.id = r.workspace_id JOIN projects p ON p.id = w.project_id
  LEFT JOIN busy b ON b.project_id = w.project_id
WHERE r.status IN ('plan_queued', 'apply_queued')
  AND (($1 AND (r.holds_workspace OR r.status = 'apply_queued')) OR ($2 AND NOT r.holds_workspace AND r.status = 'plan_queued'))
  AND coalesce(b.n, 0) < p.max_concurrent_runs
ORDER BY r.source = 'drift', r.queued_at, r.id LIMIT 1 FOR UPDATE OF r SKIP LOCKED`, running < q.cfg.MaxRuns, speculative < q.cfg.MaxSpeculative).
			Scan(&runID, &status, &planOnly, &savePlan, &autoApply, &stale)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		more = true
		kind := runs.Kind{PlanOnly: planOnly, SavePlan: savePlan, AutoApply: autoApply}
		phase, event, table := runs.PlanPhase, runs.StartPlan, "plans"
		if status == string(runs.ApplyQueued) {
			phase, event, table = runs.ApplyPhase, runs.StartApply, "applies"
			if stale {
				// The CLI reads the apply's log of the run it waits for; say
				// why there is no apply, after the three lines it skips.
				var applyID string
				if err := tx.QueryRow(ctx, `SELECT id FROM applies WHERE run_id = $1`, runID).Scan(&applyID); err != nil {
					return err
				}
				if err := logs.Append(ctx, tx, applyID, 0, []byte(staleLog)); err != nil {
					return err
				}
				return q.end(ctx, tx, runID, runs.Errored, runs.ApplyPhase, "stale_state", audit.System)
			}
		}
		next, err := runs.Next(runs.Status(status), event, kind, runs.Outcome{})
		if err != nil {
			return err
		}
		name := JobName(runID, phase)
		// The heartbeat is counted from the start of this phase: the plan's
		// last one may be long past by the time the apply starts.
		if _, err := tx.Exec(ctx, `UPDATE runs r SET status = $2, job_name = $3, started_at = now(), updated_at = now(),
  last_heartbeat_at = NULL,
  input_state_version_id = CASE WHEN $4 THEN (SELECT current_state_version_id FROM workspaces WHERE id = r.workspace_id) ELSE input_state_version_id END
WHERE id = $1`, runID, string(next), name, phase == runs.PlanPhase); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE `+table+` SET status = 'running', updated_at = now() WHERE run_id = $1`, runID); err != nil {
			return err
		}
		job = &runs.Job{Name: name, RunID: runID, Phase: phase}
		return nil
	})
	return job, more, err
}

// staleLog is the apply log of a run refused as stale.
const staleLog = "statecairn: the apply did not start\nstatecairn: stale state\n\n" +
	"Error: The workspace's state changed after this run's plan was made, so the plan cannot be applied. Create a new plan.\n"

// end moves a run to a final status outside a phase result (stale State,
// discard, cancel, force cancel), closes its open plan or apply, gives its
// workspace back, and audits it as done by actor with reason. The caller
// holds the run's row lock.
func (q *Queue) end(ctx context.Context, tx pgx.Tx, runID string, status runs.Status, phase runs.Phase, reason, actor string) error {
	var wsID, orgID string
	var holds bool
	if err := tx.QueryRow(ctx, `SELECT r.workspace_id, w.organization_id, r.holds_workspace FROM runs r JOIN workspaces w ON w.id = r.workspace_id WHERE r.id = $1`, runID).
		Scan(&wsID, &orgID, &holds); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET status = $2, holds_workspace = false, finished_at = now(), updated_at = now() WHERE id = $1`, runID, string(status)); err != nil {
		return err
	}
	sub := "canceled"
	if status == runs.Errored {
		sub = "errored"
	}
	for _, t := range []string{"plans", "applies"} {
		if _, err := tx.Exec(ctx, `UPDATE `+t+` SET status = $2, updated_at = now() WHERE run_id = $1 AND status IN ('pending', 'queued', 'running')`, runID, sub); err != nil {
			return err
		}
	}
	if holds {
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL, locked_at = NULL, updated_at = now()
WHERE id = $1 AND current_run_id = $2`, wsID, runID); err != nil {
			return err
		}
	}
	outcome := audit.Success
	if status == runs.Errored {
		outcome = audit.Error
	}
	details := map[string]any{"status": string(status), "reason": reason}
	if phase != "" {
		details["phase"] = string(phase)
	}
	return audit.Record(ctx, tx, audit.Entry{
		OrganizationID: orgID, PrincipalID: actor, Action: "run.ended", TargetType: "run", TargetID: runID,
		Outcome: outcome, Details: details,
	})
}

// Result is what a phase reports.
type Result struct {
	Succeeded  bool
	HasChanges bool // plans only
	// Reason says why a phase failed, for the audit log: an ID-like word
	// such as "job_failed", never output of the run.
	Reason string
}

// ErrWrongPhase is returned by Finish for a run that is not in the phase
// the result is for.
var ErrWrongPhase = errors.New("queue: the run is not in this phase")

// Finish records the result of phase for a run and moves it on: a plan to
// planned, planned_and_saved, planned_and_finished or, with auto-apply,
// apply_queued; an apply to applied; a failure to errored. A run that
// reaches the end (or a saved plan) gives its workspace back. The runner
// API and the reconciler call it.
func (q *Queue) Finish(ctx context.Context, runID string, phase runs.Phase, res Result) error {
	err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		var wsID, orgID, status string
		var holds, planOnly, savePlan, autoApply, canceling bool
		var approvals *int
		err := tx.QueryRow(ctx, `SELECT r.workspace_id, w.organization_id, r.status, r.holds_workspace, r.plan_only, r.save_plan, r.auto_apply_effective,
  r.cancel_requested_at IS NOT NULL, r.approvals_required
FROM runs r JOIN workspaces w ON w.id = r.workspace_id WHERE r.id = $1 FOR UPDATE OF r`, runID).
			Scan(&wsID, &orgID, &status, &holds, &planOnly, &savePlan, &autoApply, &canceling, &approvals)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWrongPhase
		} else if err != nil {
			return err
		}
		want, table := runs.Planning, "plans"
		if phase == runs.ApplyPhase {
			want, table = runs.Applying, "applies"
		}
		if runs.Status(status) != want {
			return ErrWrongPhase
		}
		// After a cancel request, a plan ends canceled however it ended
		// (so that an auto-apply does not go on), and so does an apply that
		// failed; an apply that succeeded before it stopped is applied.
		event, sub := runs.Failed, "errored"
		switch {
		case canceling && (phase == runs.PlanPhase || !res.Succeeded):
			event, sub = runs.CanceledInPhase, "canceled"
		case res.Succeeded && phase == runs.PlanPhase:
			event, sub = runs.PlanSucceeded, "finished"
		case res.Succeeded:
			event, sub = runs.ApplySucceeded, "finished"
		}
		next, err := runs.Next(runs.Status(status), event, runs.Kind{PlanOnly: planOnly, SavePlan: savePlan, AutoApply: autoApply}, runs.Outcome{HasChanges: res.HasChanges})
		if err != nil {
			return err
		}
		// A run that waits for approvals says so at the end of its plan's
		// log, while the log is still open: the CLI ends after the plan
		// without asking.
		if approvals != nil && (next == runs.Planned || next == runs.PlannedAndSaved) {
			var planID string
			var seq int
			if err := tx.QueryRow(ctx, `SELECT id, log_next_seq FROM plans WHERE run_id = $1`, runID).Scan(&planID, &seq); err != nil {
				return err
			}
			if err := logs.Append(ctx, tx, planID, seq, []byte(approval.PlanNotice(*approvals, next == runs.PlannedAndSaved))); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE `+table+` SET status = $2, updated_at = now() WHERE run_id = $1`, runID, sub); err != nil {
			return err
		}
		if phase == runs.PlanPhase && res.Succeeded {
			if _, err := tx.Exec(ctx, `UPDATE plans SET has_changes = $2 WHERE run_id = $1`, runID, res.HasChanges); err != nil {
				return err
			}
		}
		release := holds && next.Releases()
		if _, err := tx.Exec(ctx, `UPDATE runs SET status = $2, updated_at = now(),
  has_changes = CASE WHEN $3 THEN $4 ELSE has_changes END,
  queued_at = CASE WHEN $2 = 'apply_queued' THEN now() ELSE queued_at END,
  finished_at = CASE WHEN $5 THEN now() ELSE finished_at END,
  holds_workspace = holds_workspace AND NOT $6
WHERE id = $1`, runID, string(next), phase == runs.PlanPhase && res.Succeeded, res.HasChanges, next.Final(), release); err != nil {
			return err
		}
		if next == runs.ApplyQueued {
			if _, err := tx.Exec(ctx, `UPDATE applies SET status = 'queued', updated_at = now() WHERE run_id = $1`, runID); err != nil {
				return err
			}
		}
		if release {
			if _, err := tx.Exec(ctx, `UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL, locked_at = NULL, updated_at = now()
WHERE id = $1 AND current_run_id = $2`, wsID, runID); err != nil {
				return err
			}
		}
		details := map[string]any{"phase": string(phase), "status": string(next)}
		if res.Reason != "" {
			details["reason"] = res.Reason
		}
		outcome := audit.Success
		if !res.Succeeded {
			outcome = audit.Error
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: audit.System, Action: "run.phase_finished", TargetType: "run", TargetID: runID,
			Outcome: outcome, Details: details,
		})
	})
	if err == nil {
		q.Kick()
	}
	return err
}

// Reconcile makes one pass if this process holds the reconciler's lock,
// and reports whether it did. It fails runs whose job failed, ended
// without a result, vanished, or ran out of time, and removes jobs whose
// run is no longer in a phase.
func (q *Queue) Reconcile(ctx context.Context) (bool, error) {
	conn, err := q.db.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, reconcileLockKey).Scan(&got); err != nil {
		return false, err
	}
	if !got {
		return false, nil
	}
	defer func() {
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, reconcileLockKey); err != nil {
			// A connection that may still hold the lock is not reused.
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()
	return true, q.reconcile(ctx)
}

type inPhase struct {
	runID, job string
	phase      runs.Phase
	age        time.Duration
	canceling  *time.Duration // since the cancel request, if any
	silent     time.Duration  // since the last heartbeat (or the start)
}

func (q *Queue) reconcile(ctx context.Context) error {
	// The jobs are listed before the runs are read. A job is created only
	// after its run's phase is committed, so every listed job's run is
	// visible below and a job is never taken for one without a run. A run
	// started in between is read without its job, which counts as missing
	// only after lostAfter.
	jobs, err := q.cfg.Executor.List(ctx)
	if err != nil {
		return err
	}
	rows, err := q.db.Query(ctx, `SELECT id, job_name, status, extract(epoch FROM now() - started_at)::float8,
  extract(epoch FROM now() - cancel_requested_at)::float8,
  extract(epoch FROM now() - coalesce(last_heartbeat_at, started_at))::float8
FROM runs WHERE status IN ('planning', 'applying')`)
	if err != nil {
		return err
	}
	active, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (inPhase, error) {
		var r inPhase
		var status string
		var secs, silentSecs float64
		var cancelSecs *float64
		err := row.Scan(&r.runID, &r.job, &status, &secs, &cancelSecs, &silentSecs)
		r.silent = time.Duration(silentSecs * float64(time.Second))
		r.phase = runs.PlanPhase
		if status == string(runs.Applying) {
			r.phase = runs.ApplyPhase
		}
		r.age = time.Duration(secs * float64(time.Second))
		if cancelSecs != nil {
			d := time.Duration(*cancelSecs * float64(time.Second))
			r.canceling = &d
		}
		return r, err
	})
	if err != nil {
		return err
	}
	byName := map[string]runs.JobState{}
	for _, j := range jobs {
		byName[j.Name] = j.State
	}
	var errs []error
	fail := func(r inPhase, reason string) {
		if err := q.Finish(ctx, r.runID, r.phase, Result{Reason: reason}); err != nil && !errors.Is(err, ErrWrongPhase) {
			errs = append(errs, err)
		}
	}
	for _, r := range active {
		state, known := byName[r.job]
		delete(byName, r.job)
		deadline, grace := q.cfg.PlanDeadline, q.cfg.PlanCancelGrace
		if r.phase == runs.ApplyPhase {
			deadline, grace = q.cfg.ApplyDeadline, q.cfg.ApplyCancelGrace
		}
		// stopOrFail ends a phase that ran out of time or stopped reporting.
		// A plan changes nothing, so it fails at once. An apply may be
		// changing resources: it is asked to stop with the grace, so that
		// the runner can still send the State terraform leaves, and the
		// force cancel below ends it if it does not.
		stopOrFail := func(r inPhase, reason string) {
			if r.phase == runs.ApplyPhase {
				if r.canceling != nil {
					return // already asked to stop
				}
				if err := q.requestStop(ctx, r.runID, reason); err != nil {
					errs = append(errs, err)
					return
				}
				if known {
					if err := q.cfg.Executor.Cancel(ctx, r.job); err != nil {
						errs = append(errs, err)
					}
				}
				return
			}
			fail(r, reason)
			if known {
				if err := q.cfg.Executor.Delete(ctx, r.job); err != nil {
					errs = append(errs, err)
				}
			}
		}
		switch {
		case r.canceling != nil && *r.canceling > grace:
			// The phase did not stop in time after a cancel request: the
			// job is removed at once. The run ends,
			// and its workspace is given back, only once the job is
			// deleted, so that no next run starts beside it. A failed deletion is tried again next pass.
			if known {
				if err := q.cfg.Executor.Delete(ctx, r.job); err != nil {
					errs = append(errs, err)
					continue
				}
			}
			if err := q.forceCancel(ctx, r.runID, r.phase); err != nil {
				errs = append(errs, err)
			}
		case r.age > deadline:
			stopOrFail(r, "deadline_exceeded")
		case q.cfg.HeartbeatTimeout > 0 && r.silent > q.cfg.HeartbeatTimeout:
			// The runner stopped reporting.
			stopOrFail(r, "heartbeat_lost")
		case !known && r.age > lostAfter && r.canceling == nil:
			// A canceled run's job is deleted on purpose (its Pod gets the
			// grace to report); it ends by its result or by the force cancel
			// above (kubernetes.md §4).
			fail(r, "job_lost")
		case state == runs.JobFailed:
			fail(r, "job_failed")
		case state == runs.JobSucceeded:
			// The runner reports its result before it exits, so a job
			// that ended with its run still in the phase did not.
			fail(r, "no_result")
		}
	}
	// Jobs left over are of runs no longer in a phase.
	for name := range byName {
		if err := q.cfg.Executor.Delete(ctx, name); err != nil {
			errs = append(errs, fmt.Errorf("deleting job %s: %w", name, err))
		}
	}
	// In maintenance mode nothing is deleted on schedule: logs, plans and
	// configurations may be evidence of an incident.
	// They are deleted once the mode is off.
	if on, err := maintenance.Enabled(ctx, q.db); err != nil || on {
		return errors.Join(append(errs, err)...)
	}
	if _, err := logs.DeleteExpired(ctx, q.db, q.cfg.LogRetention, expiredLogBatch); err != nil {
		errs = append(errs, fmt.Errorf("deleting expired logs: %w", err))
	}
	if q.cfg.Artifacts != nil {
		if err := q.deleteArtifacts(ctx); err != nil {
			errs = append(errs, fmt.Errorf("deleting plan artifacts: %w", err))
		}
		if err := q.archiveConfigs(ctx); err != nil {
			errs = append(errs, fmt.Errorf("archiving configuration versions: %w", err))
		}
	}
	return errors.Join(errs...)
}

// artifactBatch bounds the plan artifacts deleted per reconcile pass.
const artifactBatch = 100

// deleteArtifacts deletes the plan files and JSON plans of runs that have
// ended. Both may hold variable and sensitive values, and
// nothing serves them once the run cannot be applied (R-18 is not
// implemented).
func (q *Queue) deleteArtifacts(ctx context.Context) error {
	type artifact struct {
		org, ws, plan string
		kind          statestore.Kind
	}
	rows, err := q.db.Query(ctx, `WITH ended AS (
  SELECT w.organization_id, r.workspace_id, p.id, p.has_plan_file, p.has_plan_json FROM plans p
  JOIN runs r ON r.id = p.run_id JOIN workspaces w ON w.id = r.workspace_id
  WHERE (p.has_plan_file OR p.has_plan_json)
    AND r.status IN `+FinalStatuses+`)
SELECT organization_id, workspace_id, id, 'plan-file' FROM ended WHERE has_plan_file
UNION ALL
SELECT organization_id, workspace_id, id, 'plan-json' FROM ended WHERE has_plan_json
LIMIT $1`, artifactBatch)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (artifact, error) {
		var a artifact
		var kind string
		err := row.Scan(&a.org, &a.ws, &a.plan, &kind)
		a.kind = statestore.Kind(kind)
		return a, err
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		if err := q.cfg.Artifacts.Delete(ctx, statestore.Object{Org: a.org, Workspace: a.ws, ID: a.plan, Kind: a.kind}); err != nil {
			errs = append(errs, err)
			continue
		}
		column := "has_plan_file"
		if a.kind == statestore.PlanJSON {
			column = "has_plan_json"
		}
		if _, err := q.db.Exec(ctx, `UPDATE plans SET `+column+` = false WHERE id = $1`, a.plan); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// FinalStatuses lists, as SQL, the statuses in which runs.Status.Final
// holds (TestFinalStatuses).
const FinalStatuses = `('planned_and_finished', 'applied', 'discarded', 'errored', 'canceled', 'force_canceled')`

// archiveBatch bounds the configuration versions archived, and the
// archives deleted, per reconcile pass.
const archiveBatch = 100

// archiveConfigs archives old configuration versions and deletes their
// archives from S3: those uploaded more than
// ConfigRetention ago whose runs have all ended (a saved plan has not),
// that are not the newest uploaded version of their workspace, and that
// are not among its KeepApplied newest versions used by an applied run,
// nor the latest push to a linked workspace's tracked branch, which runs
// started in the UI and drift checks need however old it is (vcsrun.Latest).
//
// The row stays, with its size and SHA-256.
//
// It goes in two steps, so that a version is never uploaded without its
// archive, and an archive left by a failed deletion is found again: the
// versions are marked archived first, keeping object_key; object_key is
// cleared once the object is gone.
//
// A run being created reads its version FOR SHARE (R-4, a run started in
// the UI), which does not update the row: a statement's own check of the
// runs would keep the snapshot it began with, and miss a run committed
// before the row lock was granted. So the candidates are locked by one
// statement and their runs checked again by the next, which sees what was
// committed meanwhile: the run is
// either seen here or refused there.
func (q *Queue) archiveConfigs(ctx context.Context) error {
	var n int64
	err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT cv.id FROM configuration_versions cv
WHERE cv.status = 'uploaded' AND cv.created_at < now() - make_interval(secs => $1)
  AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.configuration_version_id = cv.id AND r.status NOT IN `+FinalStatuses+`)
  AND cv.id <> (SELECT n.id FROM configuration_versions n WHERE n.workspace_id = cv.workspace_id AND n.status = 'uploaded'
    ORDER BY n.created_at DESC, n.id DESC LIMIT 1)
  AND cv.id NOT IN (SELECT k.id FROM configuration_versions k WHERE k.workspace_id = cv.workspace_id
    AND EXISTS (SELECT 1 FROM runs a WHERE a.configuration_version_id = k.id AND a.status = 'applied')
    ORDER BY k.created_at DESC, k.id DESC LIMIT $3)
  AND NOT EXISTS (SELECT 1 FROM workspace_vcs v WHERE v.workspace_id = cv.workspace_id
    AND cv.id = (SELECT p.id FROM configuration_versions p WHERE p.workspace_id = v.workspace_id
      AND p.source = 'github' AND NOT p.speculative AND p.vcs_pr_number IS NULL ORDER BY p.created_at DESC, p.id DESC LIMIT 1))
ORDER BY cv.created_at LIMIT $2 FOR UPDATE OF cv SKIP LOCKED`, q.cfg.ConfigRetention.Seconds(), archiveBatch, q.cfg.KeepApplied)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(ids) == 0 {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE configuration_versions cv SET status = 'archived', updated_at = now()
WHERE cv.id = ANY($1) AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.configuration_version_id = cv.id AND r.status NOT IN `+FinalStatuses+`)`, ids)
		n = tag.RowsAffected()
		return err
	})
	if err != nil {
		return err
	}
	if n > 0 {
		q.cfg.Logger.InfoContext(ctx, "archived configuration versions", "count", n)
	}

	type archived struct{ org, ws, id string }
	rows, err := q.db.Query(ctx, `SELECT w.organization_id, cv.workspace_id, cv.id FROM configuration_versions cv
JOIN workspaces w ON w.id = cv.workspace_id
WHERE cv.status = 'archived' AND cv.object_key IS NOT NULL LIMIT $1`, archiveBatch)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (archived, error) {
		var a archived
		err := row.Scan(&a.org, &a.ws, &a.id)
		return a, err
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		if err := q.cfg.Artifacts.Delete(ctx, statestore.Object{Org: a.org, Workspace: a.ws, ID: a.id, Kind: statestore.Config}); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := q.db.Exec(ctx, `UPDATE configuration_versions SET object_key = NULL, updated_at = now() WHERE id = $1 AND status = 'archived'`, a.id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

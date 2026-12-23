package vcsrun

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/maintenance"
	"github.com/jackc/pgx/v5"
)

// Drift checks: at the interval an owner set
// for a linked workspace, the system starts a plan-only run on the latest
// push to its tracked branch, as the UI's "Start plan only" would.

// driftLockKey makes one API process at a time create drift checks.
const driftLockKey int64 = 0x5c_0005

// The interval an owner may set, with set-drift-check or the
// configuration file: each check costs a plan.
const (
	MinDriftInterval = time.Hour
	MaxDriftInterval = 30 * 24 * time.Hour
)

const (
	driftEvery = time.Minute
	// driftBatch bounds the runs created per pass.
	driftBatch = 10
	// maxSkip is the longest reason kept for a skipped check.
	maxSkip = 1024
)

// DriftChecks creates the drift checks that are due, at most driftBatch,
// and returns how many runs it created. A check that cannot be made is
// skipped until its next time, with the reason recorded. Nothing is
// done in maintenance mode, and the checks due wait for its end.
func (p *Processor) DriftChecks(ctx context.Context) (int, error) {
	conn, err := p.DB.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, driftLockKey).Scan(&got); err != nil || !got {
		return 0, err
	}
	defer func() {
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, driftLockKey); err != nil {
			conn.Conn().Close(context.WithoutCancel(ctx)) // closing the session releases the lock
		}
	}()

	n := 0
	defer func() {
		if n > 0 && p.Queue != nil {
			p.Queue.Kick()
		}
	}()
	for range driftBatch {
		var done bool
		err := pgx.BeginFunc(ctx, p.DB, func(tx pgx.Tx) error {
			// Under a share lock, so that set-maintenance -on waits for
			// this pass's run, or this pass sees it on.
			if on, err := maintenance.EnabledShared(ctx, tx); err != nil || on {
				done = true
				return err
			}
			// The workspace's row is locked before its check's, in the
			// order of a workspace's deletion, which reaches the check by
			// the cascade. The check
			// is chosen without a lock first: this process alone makes
			// checks (driftLockKey), and the due time is read again.
			var wsID string
			err := tx.QueryRow(ctx, `SELECT workspace_id FROM workspace_drift_checks WHERE next_at <= now()
ORDER BY next_at, workspace_id LIMIT 1`).Scan(&wsID)
			if errors.Is(err, pgx.ErrNoRows) {
				done = true
				return nil
			} else if err != nil {
				return err
			}
			var one int
			err = tx.QueryRow(ctx, `SELECT 1 FROM workspaces WHERE id = $1 FOR UPDATE`, wsID).Scan(&one)
			if err == nil {
				err = tx.QueryRow(ctx, `SELECT 1 FROM workspace_drift_checks WHERE workspace_id = $1 AND next_at <= now() FOR UPDATE`, wsID).Scan(&one)
			}
			if errors.Is(err, pgx.ErrNoRows) {
				return nil // deleted, unset or set again meanwhile: the next one
			} else if err != nil {
				return err
			}
			runID, skip, err := p.driftCheck(ctx, tx, wsID)
			if err != nil {
				return err
			}
			// Never more than one run for the checks missed while
			// statecairn was stopped or paused; the next of a
			// late check is spread again over the second half of an interval, so that the
			// checks made together after a stop are not due together ever
			// after.
			_, err = tx.Exec(ctx, `UPDATE workspace_drift_checks SET
  next_at = CASE WHEN next_at + make_interval(secs => interval_seconds) > now() THEN next_at + make_interval(secs => interval_seconds)
    ELSE now() + make_interval(secs => interval_seconds) * (0.5 + random() / 2) END,
  last_run_id = coalesce($2, last_run_id),
  last_skip = $3, last_skip_at = CASE WHEN $3::text IS NULL THEN NULL ELSE now() END
WHERE workspace_id = $1`, wsID, runID, skip)
			if err == nil && runID != nil {
				n++
			}
			return err
		})
		if err != nil || done {
			return n, err
		}
	}
	return n, nil
}

// driftCheck creates the run of a drift check in a savepoint of tx. It
// returns the run, or the reason it was skipped: a refusal, or an error
// that is logged and must not stop the checks behind it.
func (p *Processor) driftCheck(ctx context.Context, tx pgx.Tx, wsID string) (runID, skip *string, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	id, err := startLatest(ctx, sp, Start{WorkspaceID: wsID, PlanOnly: true, UserID: audit.System}, "drift")
	if err == nil {
		return &id, nil, sp.Commit(ctx)
	}
	if rerr := sp.Rollback(ctx); rerr != nil {
		return nil, nil, rerr
	}
	reason := "The run could not be created; see the server's log."
	var refused *Refused
	switch {
	case errors.As(err, &refused):
		reason = refused.Reason
	case errors.Is(err, ErrNotLinked):
		reason = "The workspace is not linked to a repository."
	case ctx.Err() != nil:
		return nil, nil, err
	default:
		p.logger().ErrorContext(ctx, "vcsrun: creating a drift check failed", "workspace", wsID, "err", err)
	}
	if utf8.RuneCountInString(reason) > maxSkip {
		reason = string([]rune(reason)[:maxSkip])
	}
	p.logger().InfoContext(ctx, "vcsrun: drift check skipped", "workspace", wsID, "reason", reason)
	return nil, &reason, nil
}

// RunDriftChecks creates drift checks until ctx is done.
func (p *Processor) RunDriftChecks(ctx context.Context) {
	t := time.NewTicker(driftEvery)
	defer t.Stop()
	for {
		if _, err := p.DriftChecks(ctx); err != nil && ctx.Err() == nil {
			p.logger().ErrorContext(ctx, "vcsrun: drift checks failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

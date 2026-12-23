package queue

import (
	"context"
	"errors"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
)

// Confirming, discarding and canceling runs.
// The callers check permissions; these check the run's status.

// ErrNotAllowed is returned when the run's status does not allow the
// action (the API answers 409).
var ErrNotAllowed = errors.New("queue: the run's status does not allow this")

// Actor is who asks for an action, for the audit log.
type Actor struct {
	OrganizationID, PrincipalID, TokenID string
}

func (a Actor) record(ctx context.Context, tx pgx.Tx, action, runID string, details map[string]any) error {
	details["token_id"] = a.TokenID
	return audit.Record(ctx, tx, audit.Entry{
		OrganizationID: a.OrganizationID, PrincipalID: a.PrincipalID, Action: action, TargetType: "run", TargetID: runID,
		Outcome: audit.Success, Details: details,
	})
}

// lockRun reads a run's status under its row lock.
func lockRun(ctx context.Context, tx pgx.Tx, runID string) (status runs.Status, holds bool, job string, err error) {
	var s string
	var j *string
	err = tx.QueryRow(ctx, `SELECT status, holds_workspace, job_name FROM runs WHERE id = $1 FOR UPDATE`, runID).Scan(&s, &holds, &j)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, "", ErrNotAllowed
	}
	if j != nil {
		job = *j
	}
	return runs.Status(s), holds, job, err
}

// Confirm serves R-12: a planned run goes on to its apply under the hold
// it has; a saved plan waits in confirmed for its workspace. comment
// is only audited.
//
// A run that needs approvals is confirmed by
// its approvals instead (Approve). Its creator may still confirm it when
// that approval completes them (self-approval), and a saved plan once
// it has them; otherwise ErrApprovalRequired.
func (q *Queue) Confirm(ctx context.Context, runID string, by Actor, comment string) error {
	err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		status, holds, _, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if _, err := runs.Next(status, runs.Confirm, runs.Kind{}, runs.Outcome{}); err != nil {
			return ErrNotAllowed
		}
		req, err := approval.ForRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if req != nil {
			n, err := approval.Approvals(ctx, tx, runID)
			if err != nil {
				return err
			}
			if n < req.Required {
				completes, err := approval.Completes(ctx, tx, runID, *req, by.PrincipalID)
				if err != nil {
					return err
				}
				if !completes {
					return ErrApprovalRequired
				}
				if err := q.decide(ctx, tx, runID, status, holds, *req, by, "approve", comment); err != nil || status != runs.PlannedAndSaved {
					return err
				}
				// A saved plan is confirmed by its apply <file>, which this is.
			}
		}
		return confirmTx(ctx, tx, runID, status, holds, by, map[string]any{"comment": comment})
	})
	if err == nil {
		q.Kick()
	}
	return err
}

// ErrApprovalRequired is returned for a run whose approvals are not
// complete (the API answers 409).
var ErrApprovalRequired = errors.New("queue: the run needs approvals before it is applied")

// confirmTx moves a planned run or a saved plan on to its apply, under the
// caller's row lock, and audits it with details.
func confirmTx(ctx context.Context, tx pgx.Tx, runID string, status runs.Status, holds bool, by Actor, details map[string]any) error {
	next, err := runs.Next(status, runs.Confirm, runs.Kind{}, runs.Outcome{})
	if err != nil {
		return ErrNotAllowed
	}
	if holds {
		if next, err = runs.Next(next, runs.Acquire, runs.Kind{}, runs.Outcome{}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE applies SET status = 'queued', updated_at = now() WHERE run_id = $1`, runID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE runs SET status = $2, confirmed_by = $3, updated_at = now(),
  queued_at = CASE WHEN $2 = 'apply_queued' THEN now() ELSE queued_at END WHERE id = $1`, runID, string(next), by.PrincipalID); err != nil {
		return err
	}
	details["status"] = string(next)
	return by.record(ctx, tx, "run.apply", runID, details)
}

// ErrAlreadyDecided is returned when the approver has already approved
// or rejected the run.
var ErrAlreadyDecided = errors.New("queue: the approver has already decided on this run")

// Approve records by's approval of a run that needs approvals. When the
// approvals are then enough, a planned run is confirmed and goes on to its
// apply; a saved plan waits for its apply <file>. by must be a user
// who may approve (approval.CanApprove), checked here under the row lock.
func (q *Queue) Approve(ctx context.Context, runID string, by Actor, comment string) error {
	return q.decision(ctx, runID, by, "approve", comment)
}

// Reject records by's rejection and discards the run.
func (q *Queue) Reject(ctx context.Context, runID string, by Actor, comment string) error {
	return q.decision(ctx, runID, by, "reject", comment)
}

func (q *Queue) decision(ctx context.Context, runID string, by Actor, decision, comment string) error {
	err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		status, holds, _, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if status != runs.Planned && status != runs.PlannedAndSaved {
			return ErrNotAllowed
		}
		req, err := approval.ForRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if req == nil {
			return ErrNotAllowed
		}
		return q.decide(ctx, tx, runID, status, holds, *req, by, decision, comment)
	})
	if err == nil {
		q.Kick()
	}
	return err
}

// decide records a decision under the run's row lock and acts on it.
func (q *Queue) decide(ctx context.Context, tx pgx.Tx, runID string, status runs.Status, holds bool, req approval.Requirement, by Actor, decision, comment string) error {
	if err := approval.CanApprove(ctx, tx, req, by.PrincipalID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO run_approvals (run_id, principal_id, decision, comment) VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING`, runID, by.PrincipalID, decision, comment)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrAlreadyDecided
	}
	if err := by.record(ctx, tx, "run."+decision, runID, map[string]any{"comment": comment}); err != nil {
		return err
	}
	if decision == "reject" {
		next, err := runs.Next(status, runs.Discard, runs.Kind{}, runs.Outcome{})
		if err != nil {
			return ErrNotAllowed
		}
		return q.end(ctx, tx, runID, next, "", "rejected", by.PrincipalID)
	}
	n, err := approval.Approvals(ctx, tx, runID)
	if err != nil || n < req.Required || status == runs.PlannedAndSaved {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT principal_id FROM run_approvals WHERE run_id = $1 AND decision = 'approve' ORDER BY decided_at, principal_id`, runID)
	if err != nil {
		return err
	}
	approvers, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	return confirmTx(ctx, tx, runID, status, holds, by, map[string]any{"via": "approvals", "approvers": approvers})
}

// Discard serves R-14 for planned runs and saved plans.
func (q *Queue) Discard(ctx context.Context, runID string, by Actor) error {
	err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		status, _, _, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		next, err := runs.Next(status, runs.Discard, runs.Kind{}, runs.Outcome{})
		if err != nil {
			return ErrNotAllowed
		}
		if err := by.record(ctx, tx, "run.discard", runID, map[string]any{}); err != nil {
			return err
		}
		return q.end(ctx, tx, runID, next, "", "discarded", by.PrincipalID)
	})
	if err == nil {
		q.Kick()
	}
	return err
}

// Cancel serves R-15. A run waiting outside a phase ends canceled at once.
// A run in a phase is asked to stop through the executor; the phase's
// result then ends it (Finish), or the reconciler force-cancels it after
// the grace period. Asking again changes nothing.
func (q *Queue) Cancel(ctx context.Context, runID string, by Actor) error {
	var job string
	err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		status, _, j, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		if status == runs.Planning || status == runs.Applying {
			tag, err := tx.Exec(ctx, `UPDATE runs SET cancel_requested_at = now(), updated_at = now() WHERE id = $1 AND cancel_requested_at IS NULL`, runID)
			if err != nil || tag.RowsAffected() == 0 {
				return err
			}
			job = j
			return by.record(ctx, tx, "run.cancel", runID, map[string]any{"status": string(status)})
		}
		next, err := runs.Next(status, runs.Cancel, runs.Kind{}, runs.Outcome{})
		if err != nil {
			return ErrNotAllowed
		}
		if err := by.record(ctx, tx, "run.cancel", runID, map[string]any{"status": string(status)}); err != nil {
			return err
		}
		return q.end(ctx, tx, runID, next, "", "canceled", by.PrincipalID)
	})
	if err != nil {
		return err
	}
	if job != "" {
		// After the commit: if this fails, the reconciler force-cancels
		// the run when the grace period is over.
		if err := q.cfg.Executor.Cancel(ctx, job); err != nil {
			q.cfg.Logger.ErrorContext(ctx, "canceling a job failed", "job", job, "err", err)
		}
	}
	q.Kick()
	return nil
}

// forceCancel ends a run that did not stop within the grace period after a
// cancel request (force_canceled). It does nothing if the run has left the
// phase meanwhile.
func (q *Queue) forceCancel(ctx context.Context, runID string, phase runs.Phase) error {
	return pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		status, _, _, err := lockRun(ctx, tx, runID)
		if err != nil {
			return err
		}
		next, err := runs.Next(status, runs.ForceCancel, runs.Kind{}, runs.Outcome{})
		if err != nil {
			return nil
		}
		return q.end(ctx, tx, runID, next, phase, "cancel_grace_exceeded", audit.System)
	})
}

// requestStop asks an apply to stop as a cancel does, for the reconciler
// (deadline or heartbeat lost): the cancel grace then applies and the run
// ends canceled, or force_canceled after the grace.
func (q *Queue) requestStop(ctx context.Context, runID, reason string) error {
	return pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		var orgID string
		err := tx.QueryRow(ctx, `UPDATE runs r SET cancel_requested_at = now(), updated_at = now()
FROM workspaces w WHERE r.id = $1 AND w.id = r.workspace_id AND r.status = 'applying' AND r.cancel_requested_at IS NULL
RETURNING w.organization_id`, runID).Scan(&orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // ended or already asked meanwhile
		} else if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: audit.System, Action: "run.stop_requested", TargetType: "run", TargetID: runID,
			Outcome: audit.Success, Details: map[string]any{"phase": string(runs.ApplyPhase), "reason": reason},
		})
	})
}

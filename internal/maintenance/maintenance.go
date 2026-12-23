// Package maintenance reads and changes maintenance mode:
// while it is on, the API refuses
// requests that change infrastructure, State or settings, the queue
// starts no new phase and GitHub events are held. Reads go on.
//
// Only the administrative command set-maintenance changes it. The
// command connects as the application role, so this is a way to stop
// users' changes during an incident, not a guard against a compromised
// API server.
package maintenance

import (
	"context"
	"fmt"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// MaxReason bounds the operator's reason, as the table does.
const MaxReason = 256

// ErrReason is returned for a reason that is empty or too long.
var ErrReason = fmt.Errorf("maintenance: the reason must be 1 to %d characters", MaxReason)

// Status is the maintenance row.
type Status struct {
	Enabled bool
	Reason  string    // empty when off
	Since   time.Time // zero when off
}

// Enabled reports whether maintenance mode is on. It reads the row each
// time, without caching, so that every replica follows a change at once.
func Enabled(ctx context.Context, q db.Querier) (bool, error) {
	var on bool
	err := q.QueryRow(ctx, `SELECT enabled FROM maintenance`).Scan(&on)
	return on, err
}

// EnabledShared is Enabled inside tx, holding a share lock on the row
// until tx ends: On and Off wait for tx, and tx waits for a change not yet
// committed. Work done in tx after it reports false therefore commits
// before maintenance mode is turned on. The queue and the GitHub event
// worker use it, so that no phase starts and no event is processed once
// set-maintenance -on has returned.
func EnabledShared(ctx context.Context, tx pgx.Tx) (bool, error) {
	var on bool
	err := tx.QueryRow(ctx, `SELECT enabled FROM maintenance FOR SHARE`).Scan(&on)
	return on, err
}

// Get returns the maintenance row.
func Get(ctx context.Context, q db.Querier) (Status, error) {
	var s Status
	var reason *string
	var since *time.Time
	if err := q.QueryRow(ctx, `SELECT enabled, reason, since FROM maintenance`).Scan(&s.Enabled, &reason, &since); err != nil {
		return Status{}, err
	}
	if reason != nil {
		s.Reason = *reason
	}
	if since != nil {
		s.Since = *since
	}
	return s, nil
}

// Beginner starts transactions; *pgx.Conn and the pool are Beginners.
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// HeldEvents is what Off does with the GitHub events held during
// maintenance mode.
type HeldEvents int

const (
	// Unchosen refuses to turn the mode off while events are held, so
	// that a merge made during an incident is not applied without the
	// operator's decision.
	Unchosen HeldEvents = iota
	// ProcessHeld leaves them to the worker: runs are made from them.
	ProcessHeld
	// DropHeld marks them dropped: no run is made.
	DropHeld
)

// HeldError is returned by Off with Unchosen while events are held.
type HeldError struct{ N int64 }

func (e *HeldError) Error() string {
	return fmt.Sprintf("maintenance: %d GitHub events are held; choose whether to process or drop them", e.N)
}

// Held counts the GitHub events waiting to be processed: in maintenance
// mode, those the worker holds.
func Held(ctx context.Context, q db.Querier) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT count(*) FROM github_events WHERE status = 'pending'`).Scan(&n)
	return n, err
}

// On turns maintenance mode on with the operator's reason, and records it
// in the audit log as done by the system from the command line. It
// reports false, changing nothing, when maintenance mode was on already.
func On(ctx context.Context, b Beginner, reason string) (bool, error) {
	if n := len([]rune(reason)); n < 1 || n > MaxReason {
		return false, ErrReason
	}
	changed := false
	err := pgx.BeginFunc(ctx, b, func(tx pgx.Tx) error {
		was, err := lockRow(ctx, tx)
		if err != nil || was {
			return err
		}
		changed = true
		if _, err := tx.Exec(ctx, `UPDATE maintenance SET enabled = true, reason = $1, since = now()`, reason); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{PrincipalID: audit.System, Action: "maintenance.on",
			TargetType: "instance", TargetID: "maintenance", Outcome: audit.Success,
			Details: map[string]any{"source": "cli", "reason": reason}})
	})
	return changed, err
}

// Off turns maintenance mode off and records it in the audit log, with
// what was done with the held GitHub events and how many there were. It
// reports false, changing nothing, when maintenance mode was off already.
// With Unchosen and events held it changes nothing and returns a
// *HeldError. With DropHeld, every event pending when the update runs
// is dropped, and n is that number.
func Off(ctx context.Context, b Beginner, held HeldEvents) (changed bool, n int64, err error) {
	err = pgx.BeginFunc(ctx, b, func(tx pgx.Tx) error {
		was, err := lockRow(ctx, tx)
		if err != nil || !was {
			return err
		}
		if n, err = Held(ctx, tx); err != nil {
			return err
		}
		details := map[string]any{"source": "cli", "held_events": n}
		switch {
		case n == 0:
		case held == ProcessHeld:
			details["held_events_action"] = "process"
		case held == DropHeld:
			details["held_events_action"] = "drop"
			// The count above and this update read different snapshots, so
			// an event committed in between is dropped too: the number
			// dropped is what the update says.
			tag, err := tx.Exec(ctx, `UPDATE github_events SET status = 'dropped', updated_at = now() WHERE status = 'pending'`)
			if err != nil {
				return err
			}
			n = tag.RowsAffected()
			details["held_events"] = n
		default:
			return &HeldError{N: n}
		}
		changed = true
		if _, err := tx.Exec(ctx, `UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{PrincipalID: audit.System, Action: "maintenance.off",
			TargetType: "instance", TargetID: "maintenance", Outcome: audit.Success, Details: details})
	})
	return changed, n, err
}

// lockRow reads the mode under the row lock. FOR UPDATE waits for the
// transactions holding EnabledShared's share lock, so that the phases and
// events they start commit first.
func lockRow(ctx context.Context, tx pgx.Tx) (bool, error) {
	var on bool
	err := tx.QueryRow(ctx, `SELECT enabled FROM maintenance FOR UPDATE`).Scan(&on)
	return on, err
}

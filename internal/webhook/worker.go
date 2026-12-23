package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/maintenance"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Defaults of the worker.
const (
	// Retention is how long deliveries, and their events, are kept: long
	// enough to take a redelivery once.
	Retention = 7 * 24 * time.Hour
	// A failed event is tried again after RetryBase, then twice as long
	// each time: with 8 attempts and 15 s, about an hour in all, so that a
	// short failure of GitHub does not leave a merge unapplied.
	maxAttempts      = 8
	defaultRetryBase = 15 * time.Second
	pollEvery        = time.Second
	cleanEvery       = time.Hour
)

// Process handles one queued event. An error leaves the event to be tried
// again, up to maxAttempts times; it must not hold a value of the payload
// that should not be logged. e.DeliveryID is the event's delivery.
type Process func(ctx context.Context, event string, e Event) error

// Worker takes queued events one at a time, in every API process: the row
// lock (FOR UPDATE SKIP LOCKED) keeps two processes from taking the same
// event, as the run queue does.
type Worker struct {
	DB      *pgxpool.Pool
	Process Process
	Logger  *slog.Logger
	// RetryBase is the first wait after a failure; zero takes 15 s.
	RetryBase time.Duration
}

// Run processes events and removes old deliveries until ctx is done.
func (w *Worker) Run(ctx context.Context) {
	logger := w.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	poll, clean := time.NewTicker(pollEvery), time.NewTicker(cleanEvery)
	defer poll.Stop()
	defer clean.Stop()
	for {
		for {
			did, err := w.Next(ctx)
			if err != nil && ctx.Err() == nil {
				logger.ErrorContext(ctx, "webhook: processing an event failed", "err", err)
			}
			if !did || err != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		case <-clean.C:
			if n, err := w.Clean(ctx); err != nil && ctx.Err() == nil {
				logger.ErrorContext(ctx, "webhook: removing old deliveries failed", "err", err)
			} else if n > 0 {
				logger.InfoContext(ctx, "webhook: removed old deliveries", "count", n)
			}
		}
	}
}

// Next processes the oldest pending event, if any, and reports whether
// there was one. A failed attempt counts; after maxAttempts the event is
// marked failed.
func (w *Worker) Next(ctx context.Context) (bool, error) {
	did := false
	// A failed attempt is committed (its count) and reported after the
	// transaction, which an error returned inside would roll back.
	var failure *processError
	err := pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		// In maintenance mode events are held, not processed.
		// The share lock keeps
		// set-maintenance -on from returning while an event is processed.
		if on, err := maintenance.EnabledShared(ctx, tx); err != nil || on {
			return err
		}
		var id int64
		var event, delivery string
		var doc []byte
		err := tx.QueryRow(ctx, `SELECT id, event, payload, delivery_id FROM github_events WHERE status = 'pending' AND next_attempt_at <= now()
ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id, &event, &doc, &delivery)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		did = true
		var e Event
		perr := json.Unmarshal(doc, &e)
		if perr == nil {
			e.DeliveryID = delivery
			perr = w.Process(ctx, event, e)
		}
		status := "done"
		if perr != nil {
			status = "pending"
		}
		var attempts int
		base := w.RetryBase
		if base <= 0 {
			base = defaultRetryBase
		}
		if err := tx.QueryRow(ctx, `UPDATE github_events SET attempts = attempts + 1, updated_at = now(),
  status = CASE WHEN $2 = 'pending' AND attempts + 1 >= $3 THEN 'failed' ELSE $2 END,
  next_attempt_at = now() + make_interval(secs => $4 * power(2, attempts))
WHERE id = $1 RETURNING attempts`, id, status, maxAttempts, base.Seconds()).Scan(&attempts); err != nil {
			return err
		}
		if perr != nil {
			failure = &processError{id: id, delivery: delivery, attempts: attempts, final: attempts >= maxAttempts, err: perr}
		}
		return nil
	})
	if err != nil {
		return did, err
	}
	if failure != nil {
		return did, failure
	}
	return did, nil
}

type processError struct {
	id       int64
	delivery string // the delivery ID, for forget-github-delivery
	attempts int
	final    bool // no attempt is left: the event is failed
	err      error
}

func (e *processError) Error() string {
	s := "webhook: event " + strconv.FormatInt(e.id, 10) + " of delivery " + e.delivery + " (attempt " + strconv.Itoa(e.attempts) + "): " + e.err.Error()
	if e.final {
		s += "; giving up: the event is failed and its runs are not made"
	}
	return s
}

func (e *processError) Unwrap() error { return e.err }

// Clean removes deliveries older than Retention, with their events. A
// delivery whose event is still pending is kept: in a maintenance longer
// than Retention, events are held until the operator decides.
// In maintenance mode nothing is removed: the
// deliveries may be evidence of an incident.
func (w *Worker) Clean(ctx context.Context) (int64, error) {
	if on, err := maintenance.Enabled(ctx, w.DB); err != nil || on {
		return 0, err
	}
	tag, err := w.DB.Exec(ctx, `DELETE FROM github_deliveries d WHERE d.received_at < now() - make_interval(secs => $1)
  AND NOT EXISTS (SELECT 1 FROM github_events e WHERE e.delivery_id = d.delivery_id AND e.status = 'pending')`, Retention.Seconds())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

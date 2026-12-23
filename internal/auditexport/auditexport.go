// Package auditexport copies the audit log to S3, into a bucket whose
// Object Lock (compliance mode, default retention set by the operator)
// keeps every object from being overwritten or deleted during retention
// (threat-model T5, T-8).
//
// Each export writes the rows whose transaction ID lies in
// [previous bound, end) as one JSON Lines object, then moves the bound to
// end. end is the xmin of the current snapshot, lowered so that one object
// holds at most MaxRows rows without splitting a transaction's rows.
// Every transaction below xmin has finished, so rows
// committed late are exported by a later run and no row is skipped. The
// bound is updated in the same transaction that reads it under a row lock,
// so the API's replicas export one at a time.
//
// A range without rows is not written and does not move the bound, so the
// keys of the objects follow on from each other without gaps (R-10). A row
// may still be written twice: when the write succeeds but moving the
// bound fails, the next export starts from the same bound with a later
// end, under another key. Readers drop repeated rows by id.
package auditexport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hirokimatsueda/statecairn/internal/db"
)

const (
	// Interval is how often Run exports.
	Interval = 5 * time.Minute
	// MaxRows is the most rows one export writes, unless a single
	// transaction wrote more. It bounds the memory an export uses.
	MaxRows = 10000
	// StallAfter is how long the oldest row not yet exported may wait
	// before an export logs a warning.
	StallAfter = time.Hour
	// startDelay is how long Run waits before its first export, and
	// catchUpDelay how long between exports while MaxRows is reached.
	startDelay   = 30 * time.Second
	catchUpDelay = time.Second
)

// Bucket is where the audit log is exported; *awsapi.S3 implements it.
type Bucket interface {
	// CheckComplianceLock fails unless the bucket keeps objects with
	// Object Lock in compliance mode by default.
	CheckComplianceLock(ctx context.Context) error
	// Put stores one object.
	Put(ctx context.Context, key string, body []byte) error
}

// Exporter exports the audit log to a Bucket.
type Exporter struct {
	db     db.Querier
	out    Bucket
	logger *slog.Logger
	// maxRows, startDelay, interval and catchUp are the constants above;
	// tests change them.
	maxRows                            int
	startDelay, interval, catchUpDelay time.Duration
}

// New returns an Exporter. logger may be nil.
func New(q db.Querier, out Bucket, logger *slog.Logger) *Exporter {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Exporter{db: q, out: out, logger: logger, maxRows: MaxRows,
		startDelay: startDelay, interval: Interval, catchUpDelay: catchUpDelay}
}

// row is one exported line. Its fields are the audit_log columns.
type row struct {
	ID             int64           `json:"id"`
	OccurredAt     time.Time       `json:"occurred_at"`
	OrganizationID *string         `json:"organization_id"`
	PrincipalID    string          `json:"principal_id"`
	Action         string          `json:"action"`
	TargetType     string          `json:"target_type"`
	TargetID       string          `json:"target_id"`
	Outcome        string          `json:"outcome"`
	RequestID      *string         `json:"request_id"`
	SourceIP       *string         `json:"source_ip"`
	Details        json.RawMessage `json:"details"`
	XactID         string          `json:"xact_id"`
}

// Key is where the rows with transaction IDs in [from, to) are written.
// The IDs are zero-padded so that keys sort in order.
func Key(from, to uint64) string {
	return fmt.Sprintf("audit/%020d-%020d.jsonl", from, to)
}

// xid8 values are passed as text: pgx has no Go type for them.
func xid(s string) (uint64, error) {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("auditexport: transaction ID %q", s)
	}
	return v, nil
}

// ExportOnce exports the rows not yet exported whose transactions have
// finished, at most about MaxRows of them, and returns how many it wrote.
// When writing fails, the bound is not moved and the rows are written
// again next time.
func (e *Exporter) ExportOnce(ctx context.Context) (int, error) {
	tx, err := e.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var fromText, toText string
	if err := tx.QueryRow(ctx, `SELECT exported_below::text FROM audit_export FOR UPDATE`).Scan(&fromText); err != nil {
		return 0, fmt.Errorf("auditexport: read bound: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text`).Scan(&toText); err != nil {
		return 0, fmt.Errorf("auditexport: snapshot: %w", err)
	}
	from, err := xid(fromText)
	if err != nil {
		return 0, err
	}
	to, err := xid(toText)
	if err != nil {
		return 0, err
	}
	n := 0
	if to > from {
		if to, err = e.cut(ctx, tx, from, to); err != nil {
			return 0, err
		}
		if n, err = e.write(ctx, tx, from, to); err != nil {
			return 0, err
		}
	}
	if n > 0 {
		if _, err := tx.Exec(ctx, `UPDATE audit_export SET exported_below = $1::text::xid8, exported_at = now()`, fmt.Sprint(to)); err != nil {
			return 0, fmt.Errorf("auditexport: move bound: %w", err)
		}
		from = to
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("auditexport: commit: %w", err)
	}
	// Outside the transaction, so that a failure here cannot undo the
	// move of the bound.
	e.warnIfStalled(ctx, e.db, from)
	return n, nil
}

// cut lowers to so that [from, to) holds at most maxRows rows, keeping the
// rows of each transaction together. When the first transaction alone has
// more, the range is that transaction.
func (e *Exporter) cut(ctx context.Context, q db.Querier, from, to uint64) (uint64, error) {
	var lastText string
	err := q.QueryRow(ctx, `SELECT xact_id::text FROM audit_log WHERE xact_id >= $1::text::xid8 AND xact_id < $2::text::xid8
ORDER BY xact_id OFFSET $3 LIMIT 1`, fmt.Sprint(from), fmt.Sprint(to), e.maxRows).Scan(&lastText)
	if errors.Is(err, pgx.ErrNoRows) {
		return to, nil // at most maxRows rows
	}
	if err != nil {
		return 0, fmt.Errorf("auditexport: count rows: %w", err)
	}
	// The row after the first maxRows belongs to transaction last: end the
	// range before it, unless every row so far is of that transaction.
	last, err := xid(lastText)
	if err != nil {
		return 0, err
	}
	var firstText string
	if err := q.QueryRow(ctx, `SELECT xact_id::text FROM audit_log WHERE xact_id >= $1::text::xid8 ORDER BY xact_id LIMIT 1`, fmt.Sprint(from)).Scan(&firstText); err != nil {
		return 0, fmt.Errorf("auditexport: count rows: %w", err)
	}
	first, err := xid(firstText)
	if err != nil {
		return 0, err
	}
	if first == last {
		return last + 1, nil
	}
	return last, nil
}

// write writes the rows with transaction IDs in [from, to) and returns how
// many there were. It writes nothing when there are none.
func (e *Exporter) write(ctx context.Context, q db.Querier, from, to uint64) (int, error) {
	rows, err := q.Query(ctx, `SELECT id, occurred_at, organization_id, principal_id, action, target_type, target_id, outcome,
  request_id, host(source_ip), details, xact_id::text
FROM audit_log WHERE xact_id >= $1::text::xid8 AND xact_id < $2::text::xid8 ORDER BY id`, fmt.Sprint(from), fmt.Sprint(to))
	if err != nil {
		return 0, fmt.Errorf("auditexport: read rows: %w", err)
	}
	defer rows.Close()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	n := 0
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.ID, &r.OccurredAt, &r.OrganizationID, &r.PrincipalID, &r.Action, &r.TargetType, &r.TargetID, &r.Outcome,
			&r.RequestID, &r.SourceIP, &r.Details, &r.XactID); err != nil {
			return 0, fmt.Errorf("auditexport: read rows: %w", err)
		}
		r.OccurredAt = r.OccurredAt.UTC()
		if err := enc.Encode(r); err != nil {
			return 0, err
		}
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("auditexport: read rows: %w", err)
	}
	if n == 0 {
		return 0, nil
	}
	if err := e.out.Put(ctx, Key(from, to), buf.Bytes()); err != nil {
		return 0, fmt.Errorf("auditexport: write %s: %w", Key(from, to), err)
	}
	return n, nil
}

// warnIfStalled logs a warning when the row of the oldest transaction not
// yet exported was written more than StallAfter ago: a long transaction
// holds xmin back, or the rows come faster than MaxRows per export.
// Failed exports are logged by Run.
func (e *Exporter) warnIfStalled(ctx context.Context, q db.Querier, bound uint64) {
	var oldest time.Time
	err := q.QueryRow(ctx, `SELECT occurred_at FROM audit_log WHERE xact_id >= $1::text::xid8 ORDER BY xact_id LIMIT 1`, fmt.Sprint(bound)).Scan(&oldest)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		e.logger.WarnContext(ctx, "audit log export: could not check for waiting rows", "err", err)
		return
	}
	if wait := time.Since(oldest); wait > StallAfter {
		e.logger.WarnContext(ctx, "audit log rows have waited long to be exported", "oldest", oldest.UTC(), "wait", wait.Round(time.Second).String())
	}
}

// Run exports every Interval until ctx is done, starting after a short
// delay, and sooner while rows are left over from an export that reached
// MaxRows. It exports nothing until the bucket passes CheckComplianceLock,
// which is retried at the same interval. Failures are logged and retried
// on the next tick.
func (e *Exporter) Run(ctx context.Context) {
	t := time.NewTimer(e.startDelay)
	defer t.Stop()
	locked := false
	var failingSince time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		next := e.interval
		var n int
		err := func() error {
			if !locked {
				if err := e.out.CheckComplianceLock(ctx); err != nil {
					return fmt.Errorf("the audit bucket is not usable, nothing is exported: %w", err)
				}
				locked = true
			}
			var err error
			n, err = e.ExportOnce(ctx)
			return err
		}()
		switch {
		case err != nil:
			if failingSince.IsZero() {
				failingSince = time.Now()
			}
			e.logger.ErrorContext(ctx, "audit log export failed", "err", err, "failing_since", failingSince.UTC())
		default:
			failingSince = time.Time{}
			if n > 0 {
				e.logger.InfoContext(ctx, "audit log exported", "rows", n)
			}
			if n >= e.maxRows {
				next = e.catchUpDelay
			}
		}
		t.Reset(next)
	}
}

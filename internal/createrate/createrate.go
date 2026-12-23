// Package createrate limits how many runs and configuration versions each
// principal creates per minute. The CLI's
// API and the UI count the same rows, so that a
// principal's creations through both share one limit.
package createrate

import (
	"context"
	"fmt"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// Default limits per principal and minute.
const (
	DefaultRunsPerMinute           = 30
	DefaultConfigVersionsPerMinute = 60
	window                         = time.Minute
)

// lockClass is the first key of the per-principal advisory lock that
// orders a principal's creations (the two-integer form, a key space apart
// from the single-key locks of migrate and the queue). It must not be
// reused for another purpose.
const lockClass int32 = 0x5c04

// Table names the table whose rows are counted; the name is put into SQL,
// so only these constants may be passed.
type Table string

const (
	Runs           Table = "runs"
	ConfigVersions Table = "configuration_versions"
)

// Limited is returned when a principal has created its limit within the
// window. Retry is how long until a creation would be allowed again.
type Limited struct {
	Limit int
	Retry time.Duration
}

func (e *Limited) Error() string {
	return fmt.Sprintf("at most %d may be created per minute; retry later", e.Limit)
}

// Check counts the rows of table that principalID created in the last
// minute and returns a *Limited if they reach limit. It is called first in
// the creating transaction: the advisory lock it takes is held until that
// transaction ends, so two requests of one principal, in one process or
// two, cannot both take the last place. A negative limit allows all.
func Check(ctx context.Context, tx pgx.Tx, principalID string, table Table, limit int) error {
	if limit < 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, lockClass, principalID); err != nil {
		return err
	}
	return count(ctx, tx, principalID, table, limit)
}

// Peek is Check without the lock: a cheap check before costly work such
// as sealing run variables with KMS, so that a principal over the limit
// cannot spend the KMS quota other teams' States share. Check still
// decides in the creating transaction.
func Peek(ctx context.Context, q db.Querier, principalID string, table Table, limit int) error {
	if limit < 0 {
		return nil
	}
	return count(ctx, q, principalID, table, limit)
}

func count(ctx context.Context, q db.Querier, principalID string, table Table, limit int) error {
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM `+string(table)+` WHERE created_by = $1 AND created_at > now() - make_interval(secs => $2)`,
		principalID, window.Seconds()).Scan(&n); err != nil {
		return err
	}
	if n < limit {
		return nil
	}
	// A place frees when the row n-limit+1 from the oldest leaves the
	// window (more rows than the limit are counted after it was lowered).
	var wait float64
	if err := q.QueryRow(ctx, `SELECT extract(epoch FROM created_at + make_interval(secs => $2) - now())::float8 FROM `+string(table)+`
WHERE created_by = $1 AND created_at > now() - make_interval(secs => $2)
ORDER BY created_at OFFSET $3 LIMIT 1`, principalID, window.Seconds(), n-limit).Scan(&wait); err != nil {
		return err
	}
	return &Limited{Limit: limit, Retry: time.Duration(wait * float64(time.Second))}
}

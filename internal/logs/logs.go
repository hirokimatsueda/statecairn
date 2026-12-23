// Package logs keeps the logs of plans and applies and serves them in the
// stream the CLI reads.
//
// The stream is STX, the log, and ETX once the plan or apply has ended.
// Offsets count STX and ETX as one byte each, as the CLI does
// (tfe:logreader.go). ETX appears only when the phase has ended, which the
// CLI checks after seeing it; nothing is appended after that, so a reader
// that saw ETX has seen the whole log.
package logs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// Limits.
const (
	MaxChunk     = 64 << 10 // one append
	MaxLog       = 50 << 20 // one plan or apply (maxLog may lower it in tests)
	MaxRead      = 1 << 20  // one read
	DefaultRead  = 64 << 10
	stx, etx     = 0x02, 0x03
	truncatedMsg = "\n[statecairn] log truncated: it exceeded 50 MiB\n"
)

// maxLog is MaxLog; tests lower it.
var maxLog int64 = MaxLog

// Errors of Append.
var (
	ErrNotFound = errors.New("logs: no such plan or apply")
	ErrEnded    = errors.New("logs: the plan or apply has ended")
	ErrSequence = errors.New("logs: chunk out of order")
	ErrTooLarge = errors.New("logs: chunk larger than 64 KiB")
)

// table returns the table holding the log's plan or apply.
func table(logID string) (string, error) {
	switch {
	case strings.HasPrefix(logID, "plan-"):
		return "plans", nil
	case strings.HasPrefix(logID, "apply-"):
		return "applies", nil
	}
	return "", ErrNotFound
}

// ended reports whether a plan or apply status is final.
func ended(status string) bool {
	switch status {
	case "finished", "errored", "canceled", "unreachable":
		return true
	}
	return false
}

// Append adds chunk seq of a log. Chunks are numbered from 0; a chunk
// already stored is ignored, so a sender may retry, and a gap is refused.
// Past MaxLog the rest is dropped and a notice added once. After the
// phase has ended nothing is appended.
func Append(ctx context.Context, q db.Querier, logID string, seq int, data []byte) error {
	t, err := table(logID)
	if err != nil {
		return err
	}
	if len(data) > MaxChunk {
		return ErrTooLarge
	}
	return pgx.BeginFunc(ctx, q, func(tx pgx.Tx) error {
		var status string
		var size int64
		var next int
		var truncated bool
		err := tx.QueryRow(ctx, `SELECT status, log_bytes, log_next_seq, log_truncated FROM `+t+` WHERE id = $1 FOR UPDATE`, logID).
			Scan(&status, &size, &next, &truncated)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		switch {
		case ended(status):
			return ErrEnded
		case seq < next:
			return nil
		case seq > next:
			return fmt.Errorf("%w: got %d, want %d", ErrSequence, seq, next)
		}
		if !truncated && int64(len(data)) > maxLog-size {
			data = append(data[:maxLog-size:maxLog-size], truncatedMsg...)
			truncated = true
		} else if truncated {
			data = nil
		}
		if len(data) > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO log_chunks (log_id, seq, byte_offset, data) VALUES ($1, $2, $3, $4)`, logID, seq, size, data); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE `+t+` SET log_bytes = log_bytes + $2, log_next_seq = $3, log_truncated = $4 WHERE id = $1`,
			logID, len(data), seq+1, truncated)
		return err
	})
}

// Read returns the part of the stream from offset, at most limit bytes.
// Past the end it returns nothing.
func Read(ctx context.Context, q db.Querier, logID string, offset, limit int64) ([]byte, error) {
	t, err := table(logID)
	if err != nil {
		return nil, err
	}
	// The status is read before the chunks: once it is final no chunk is
	// added, so the chunks read next are the whole log; before that, ETX
	// is not given and more may come.
	var status string
	var size int64
	err = q.QueryRow(ctx, `SELECT status, log_bytes FROM `+t+` WHERE id = $1`, logID).Scan(&status, &size)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	streamLen := size + 1 // STX
	if ended(status) {
		streamLen++ // ETX
	}
	if offset >= streamLen || limit <= 0 {
		return []byte{}, nil
	}
	end := min(offset+limit, streamLen)
	out := make([]byte, 0, end-offset)
	if offset == 0 {
		out = append(out, stx)
	}
	// The log occupies stream positions 1 to size.
	if out, err = appendRange(ctx, q, out, logID, max(offset, 1)-1, min(end, size+1)-1); err != nil {
		return nil, err
	}
	if end == streamLen && ended(status) {
		out = append(out, etx)
	}
	return out, nil
}

// appendRange appends the log's bytes from to to (positions in the log,
// without STX and ETX) to out.
func appendRange(ctx context.Context, q db.Querier, out []byte, logID string, from, to int64) ([]byte, error) {
	if from >= to {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT byte_offset, data FROM log_chunks
WHERE log_id = $1 AND byte_offset < $3 AND byte_offset + length(data) > $2 ORDER BY byte_offset`, logID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var data []byte
		if err := rows.Scan(&at, &data); err != nil {
			return nil, err
		}
		lo, hi := max(from-at, 0), min(to-at, int64(len(data)))
		out = append(out, data[lo:hi]...)
	}
	return out, rows.Err()
}

// DeleteExpired removes the logs of runs that finished before now minus
// retention, and chunks whose plan or apply no longer exists (its
// workspace was deleted), at most limit chunks at a time. It returns how
// many chunks it removed.
func DeleteExpired(ctx context.Context, q db.Querier, retention time.Duration, limit int) (int64, error) {
	tag, err := q.Exec(ctx, `DELETE FROM log_chunks WHERE (log_id, seq) IN (
  SELECT c.log_id, c.seq FROM log_chunks c
  LEFT JOIN plans p ON p.id = c.log_id LEFT JOIN applies a ON a.id = c.log_id
  LEFT JOIN runs r ON r.id = coalesce(p.run_id, a.run_id)
  WHERE r.id IS NULL OR r.finished_at < now() - make_interval(secs => $1)
  LIMIT $2)`, retention.Seconds(), limit)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

package logs

import (
	"context"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// The UI's reads of a log.
// Offsets are positions in the stored log,
// without the STX and ETX of the CLI's stream. The text is cleaned for a
// browser: escape sequences and control characters other than newline and
// tab are removed, and invalid UTF-8 becomes U+FFFD.

// MaxDiff bounds the log bytes one ReadDiff reads.
const MaxDiff = 64 << 10

// maxEscape bounds an escape sequence; a longer one is not taken as one.
const maxEscape = 256

// ErrOffset is returned for a negative offset.
var ErrOffset = errors.New("logs: negative offset")

// Diff is a part of a log for the UI.
type Diff struct {
	Data       string `json:"data"`
	NextOffset int64  `json:"next_offset"`
	// Complete is true once the phase has ended and Data reaches the end
	// of the log: a reader that saw it has seen the whole log.
	Complete bool `json:"complete"`
	// Truncated tells that the log went past MaxLog and was cut.
	Truncated bool `json:"truncated"`
}

// ReadDiff returns the log from offset, at most MaxDiff bytes of it. The
// part is never cut inside a character or an escape sequence while more
// may follow: NextOffset then points at its start. Past the end it
// returns no data and the end as NextOffset.
func ReadDiff(ctx context.Context, q db.Querier, logID string, offset int64) (Diff, error) {
	if offset < 0 {
		return Diff{}, ErrOffset
	}
	t, err := table(logID)
	if err != nil {
		return Diff{}, err
	}
	// As in Read, the status is read before the chunks.
	var status string
	var size int64
	var d Diff
	err = q.QueryRow(ctx, `SELECT status, log_bytes, log_truncated FROM `+t+` WHERE id = $1`, logID).Scan(&status, &size, &d.Truncated)
	if errors.Is(err, pgx.ErrNoRows) {
		return Diff{}, ErrNotFound
	} else if err != nil {
		return Diff{}, err
	}
	if offset >= size {
		d.NextOffset, d.Complete = size, ended(status)
		return d, nil
	}
	end := min(offset+MaxDiff, size)
	raw, err := appendRange(ctx, q, nil, logID, offset, end)
	if err != nil {
		return Diff{}, err
	}
	final := end == size && ended(status)
	var n int
	d.Data, n = clean(raw, final)
	d.NextOffset = offset + int64(n)
	d.Complete = final && d.NextOffset == size
	return d, nil
}

// textBatch is how many chunks WriteText reads per query.
const textBatch = 16

// WriteText writes the whole log as it is now, cleaned, to w. It reads a
// few chunks at a time, so neither the log nor a database query is held
// while w is slow.
func WriteText(ctx context.Context, q db.Querier, logID string, w io.Writer) error {
	if _, err := table(logID); err != nil {
		return err
	}
	type chunk struct {
		at   int64
		data []byte
	}
	var pending []byte
	for from := int64(0); ; {
		rows, err := q.Query(ctx, `SELECT byte_offset, data FROM log_chunks
WHERE log_id = $1 AND byte_offset >= $2 ORDER BY byte_offset LIMIT $3`, logID, from, textBatch)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (chunk, error) {
			var c chunk
			err := row.Scan(&c.at, &c.data)
			return c, err
		})
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, c := range batch {
			buf := append(pending, c.data...)
			text, n := clean(buf, false)
			if _, err := io.WriteString(w, text); err != nil {
				return err
			}
			pending = append([]byte(nil), buf[n:]...)
			from = c.at + int64(len(c.data))
		}
	}
	text, _ := clean(pending, true)
	_, err := io.WriteString(w, text)
	return err
}

// clean returns b without escape sequences and control characters other
// than newline and tab, with invalid UTF-8 as U+FFFD, and how many bytes
// of b it consumed. Unless final, a character or escape sequence cut off
// at the end of b is left unconsumed, for the next call to complete.
func clean(b []byte, final bool) (string, int) {
	var sb strings.Builder
	sb.Grow(len(b))
	i := 0
	for i < len(b) {
		c := b[i]
		switch {
		case c == 0x1b:
			n, complete := escapeLen(b[i:])
			if !complete {
				switch {
				case len(b)-i >= maxEscape:
					n = 1 // overlong: not a sequence, drop just the ESC
				case !final:
					return sb.String(), i
				default:
					n = len(b) - i // cut off at the end of the log
				}
			}
			i += n
		case c < utf8.RuneSelf:
			if c == '\n' || c == '\t' || (c >= 0x20 && c != 0x7f) {
				sb.WriteByte(c)
			}
			i++
		default:
			if !final && !utf8.FullRune(b[i:]) {
				return sb.String(), i
			}
			r, size := utf8.DecodeRune(b[i:])
			i += size
			if r >= 0x80 && r <= 0x9f {
				continue // C1 control characters
			}
			sb.WriteRune(r) // utf8.RuneError for invalid bytes
		}
	}
	return sb.String(), i
}

// escapeLen returns the length of the escape sequence at the start of b
// (b[0] is ESC) and whether it is complete in b. A malformed sequence ends
// before the byte that breaks it.
func escapeLen(b []byte) (int, bool) {
	if len(b) < 2 {
		return 0, false
	}
	in := func(c, lo, hi byte) bool { return c >= lo && c <= hi }
	switch b[1] {
	case '[': // CSI: parameters, intermediates, a final byte
		j := 2
		for j < len(b) && in(b[j], 0x30, 0x3f) {
			j++
		}
		for j < len(b) && in(b[j], 0x20, 0x2f) {
			j++
		}
		if j == len(b) {
			return 0, false
		}
		if in(b[j], 0x40, 0x7e) {
			return j + 1, true
		}
		return j, true
	case ']': // OSC: up to BEL or ESC \
		for j := 2; j < len(b); j++ {
			if b[j] == 0x07 {
				return j + 1, true
			}
			if b[j] == 0x1b && j+1 < len(b) && b[j+1] == '\\' {
				return j + 2, true
			}
		}
		return 0, false
	}
	j := 1
	for j < len(b) && in(b[j], 0x20, 0x2f) {
		j++
	}
	if j == len(b) {
		return 0, false
	}
	if in(b[j], 0x30, 0x7e) {
		return j + 1, true
	}
	return j, true
}

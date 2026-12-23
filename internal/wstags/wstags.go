// Package wstags holds the rules for workspace tags that the API (W-3,
// W-6) and the UI share, so that both check and store tags alike.
package wstags

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/db"
)

const (
	// MaxValue is the longest value in bytes (workspace_tags.value's CHECK).
	MaxValue = 256
	// Max bounds the tags of one workspace, so that tag-bindings always
	// fit in one page.
	Max = 64
)

// keyPattern is the form of a key (workspace_tags.key's CHECK).
var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

var (
	// ErrInvalid is a key or a value of the wrong form.
	ErrInvalid = errors.New("tag keys must be 1 to 128 letters, digits, '_', '.', ':' or '-', and values at most 256 bytes")
	// ErrTooMany is a workspace that would have more than Max tags.
	ErrTooMany = errors.New("a workspace can have at most 64 tags")
)

// Tag is one tag. Value is "" for a key-only tag.
type Tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// ValidKey tells whether key has the form of a tag's key.
func ValidKey(key string) bool { return keyPattern.MatchString(key) }

// Validate checks the form of every tag.
func Validate(tags []Tag) error {
	for _, t := range tags {
		if !ValidKey(t.Key) || len(t.Value) > MaxValue || !utf8.ValidString(t.Value) {
			return ErrInvalid
		}
	}
	return nil
}

// Upsert adds tags to the workspace and changes the values of existing
// keys, keeping the other tags. It fails with ErrTooMany when the
// workspace would have more than Max tags; run it in a transaction, so
// that nothing is kept then.
func Upsert(ctx context.Context, q db.Querier, wsID string, tags []Tag) error {
	for _, t := range tags {
		if _, err := q.Exec(ctx, `INSERT INTO workspace_tags (workspace_id, key, value) VALUES ($1, $2, $3)
ON CONFLICT (workspace_id, key) DO UPDATE SET value = EXCLUDED.value`, wsID, t.Key, t.Value); err != nil {
			return err
		}
	}
	var n int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM workspace_tags WHERE workspace_id = $1`, wsID).Scan(&n); err != nil {
		return err
	}
	if n > Max {
		return ErrTooMany
	}
	return nil
}

// Remove removes the tag with key from the workspace. It tells whether
// there was one.
func Remove(ctx context.Context, q db.Querier, wsID, key string) (bool, error) {
	tag, err := q.Exec(ctx, `DELETE FROM workspace_tags WHERE workspace_id = $1 AND key = $2`, wsID, key)
	return tag.RowsAffected() > 0, err
}

// Keys are the keys of tags, sorted, for the audit log (values are not
// recorded).
func Keys(tags []Tag) []string {
	keys := make([]string, 0, len(tags))
	for _, t := range tags {
		keys = append(keys, t.Key)
	}
	sort.Strings(keys)
	return keys
}

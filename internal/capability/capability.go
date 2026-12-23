// Package capability issues and redeems the tokens of capability URLs.
//
// The CLI calls some URLs without a Bearer token: the state, JSON state and
// configuration uploads and the log reads (compat S-7, R-2, R-11). For
// those the URL itself is the credential. A token is 32 random bytes,
// stored only as its SHA-256, bound to one kind of use and one target, with
// a short lifetime; upload tokens work once. State downloads also carry a
// Bearer token (compat S-5) and need both.
//
// Every such URL has the path PathPrefix + token, so that the request log
// can hide the token by its prefix alone.
package capability

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// PathPrefix starts the path of every capability URL.
const PathPrefix = "/capability/v1/"

// Kind is what a token may be used for.
type Kind string

// The kinds of token, as in the capability_tokens.kind constraint.
const (
	ConfigUpload    Kind = "cv_upload"
	StateUpload     Kind = "state_upload"
	JSONStateUpload Kind = "json_state_upload"
	LogRead         Kind = "log_read"
	StateDownload   Kind = "state_download"
)

// singleUse tells which kinds work only once. Uploads are single-use; log
// reads are polled many times during a run, and state downloads are also
// authorized by the caller's Bearer token.
var singleUse = map[Kind]bool{
	ConfigUpload:    true,
	StateUpload:     true,
	JSONStateUpload: true,
	LogRead:         false,
	StateDownload:   false,
}

// MaxLifetime bounds the lifetime of any token. The callers choose shorter
// lifetimes for each use.
const MaxLifetime = 24 * time.Hour

// tokenLen is the length of an encoded token: 32 bytes in unpadded
// base64url.
var tokenLen = base64.RawURLEncoding.EncodedLen(32)

// ErrInvalid is returned for a token that does not exist, has expired, was
// already used, or is of another kind. The cases are not told apart, so
// that a caller learns nothing about tokens it does not hold.
var ErrInvalid = errors.New("capability: invalid token")

// Issue creates a token of kind for target, valid for lifetime, and returns
// it. createdFor is the principal it is issued for, kept for audit. Expired
// tokens are removed at the same time.
func Issue(ctx context.Context, q db.Querier, kind Kind, target string, lifetime time.Duration, createdFor string) (string, error) {
	once, ok := singleUse[kind]
	if !ok {
		return "", fmt.Errorf("capability: unknown kind %q", kind)
	}
	if target == "" || createdFor == "" {
		return "", errors.New("capability: target and principal are required")
	}
	if lifetime <= 0 || lifetime > MaxLifetime {
		return "", fmt.Errorf("capability: lifetime must be in (0, %s]", MaxLifetime)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	_, err := q.Exec(ctx, `INSERT INTO capability_tokens
  (token_sha256, kind, target_id, single_use, expires_at, created_for)
VALUES ($1, $2, $3, $4, now() + $5 * interval '1 microsecond', $6)`,
		sum[:], string(kind), target, once, lifetime.Microseconds(), createdFor)
	if err != nil {
		return "", fmt.Errorf("capability: issue: %w", err)
	}
	if _, err := q.Exec(ctx, `DELETE FROM capability_tokens WHERE expires_at <= now()`); err != nil {
		return "", fmt.Errorf("capability: remove expired: %w", err)
	}
	return token, nil
}

// Grant is what a redeemed token allows.
type Grant struct {
	Kind       Kind
	Target     string
	CreatedFor string
}

// Redeem checks token and returns what it grants, if its kind is one of
// kinds. A single-use token is used up in the same statement, so two
// concurrent requests cannot both redeem it. A token of another kind is
// left untouched.
func Redeem(ctx context.Context, q db.Querier, token string, kinds ...Kind) (Grant, error) {
	if len(token) != tokenLen || len(kinds) == 0 {
		return Grant{}, ErrInvalid
	}
	if _, err := base64.RawURLEncoding.DecodeString(token); err != nil {
		return Grant{}, ErrInvalid
	}
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = string(k)
	}
	sum := sha256.Sum256([]byte(token))
	var g Grant
	var kind string
	err := q.QueryRow(ctx, `UPDATE capability_tokens SET used_at = now()
WHERE token_sha256 = $1
  AND kind = ANY($2)
  AND expires_at > now()
  AND (NOT single_use OR used_at IS NULL)
RETURNING kind, target_id, created_for`, sum[:], names).Scan(&kind, &g.Target, &g.CreatedFor)
	if errors.Is(err, pgx.ErrNoRows) {
		return Grant{}, ErrInvalid
	}
	if err != nil {
		return Grant{}, fmt.Errorf("capability: redeem: %w", err)
	}
	g.Kind = Kind(kind)
	return g, nil
}

// Path returns the path of the capability URL for token.
func Path(token string) string { return PathPrefix + token }

// redactPrefix is wider than PathPrefix, so that malformed variants such
// as "/capability//v1/<token>" (which the router only redirects) are hidden
// too.
const redactPrefix = "/capability/"

// RedactPath hides everything after "/capability/" in a path, for logs.
// Other paths are returned unchanged.
func RedactPath(p string) string {
	if strings.HasPrefix(p, redactPrefix) {
		return redactPrefix + "REDACTED"
	}
	return p
}

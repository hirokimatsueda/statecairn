// Package auth authenticates API requests with bearer tokens and decides
// what the caller may do.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5"
)

// Kind is the kind of principal that owns a token.
type Kind string

// Principal kinds that can hold API tokens.
const (
	User Kind = "user"
	Team Kind = "team"
)

// Token lifetimes.
const (
	DefaultTokenTTL = 30 * 24 * time.Hour
	MaxUserTokenTTL = 90 * 24 * time.Hour
	MaxTeamTokenTTL = 365 * 24 * time.Hour
)

// tokenPrefix makes leaked tokens easy for secret scanners to find.
const tokenPrefix = "sc1_"

// A token is the prefix and 32 random bytes in unpadded base64url.
var tokenPattern = regexp.MustCompile(`^sc1_[A-Za-z0-9_-]{43}$`)

// lastUsedInterval limits how often last_used_at is written.
const lastUsedInterval = 5 * time.Minute

// ErrUnauthenticated is returned for a missing, malformed, unknown,
// expired or revoked token, and for a token of a disabled user. The
// response does not say which.
var ErrUnauthenticated = &jsonapi.Error{Status: http.StatusUnauthorized, Title: "unauthorized"}

// Principal is an authenticated caller.
type Principal struct {
	Kind    Kind
	ID      string // user-… or team-…
	TokenID string // at-…
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// IssueToken creates a token for the user or team ownerID that expires
// after ttl, and records it in the audit log as created by createdBy. The
// returned token is not stored anywhere and cannot be shown again.
func IssueToken(ctx context.Context, q db.Querier, kind Kind, ownerID, createdBy, description string, ttl time.Duration) (token, tokenID string, expiresAt time.Time, err error) {
	return IssueTokenWithDetails(ctx, q, kind, ownerID, createdBy, description, ttl, nil)
}

// IssueTokenWithDetails is IssueToken that adds details to the audit
// entry, such as "source": "cli" for the operator's commands.
func IssueTokenWithDetails(ctx context.Context, q db.Querier, kind Kind, ownerID, createdBy, description string, ttl time.Duration, details map[string]any) (token, tokenID string, expiresAt time.Time, err error) {
	limit := MaxUserTokenTTL
	if kind == Team {
		limit = MaxTeamTokenTTL
	} else if kind != User {
		return "", "", time.Time{}, fmt.Errorf("unknown principal kind %q", kind)
	}
	if ttl <= 0 || ttl > limit {
		return "", "", time.Time{}, fmt.Errorf("token lifetime must be between 1s and %s", limit)
	}

	var orgID string
	switch kind {
	case Team:
		err = q.QueryRow(ctx, `SELECT organization_id FROM teams WHERE id = $1`, ownerID).Scan(&orgID)
	case User:
		err = q.QueryRow(ctx, `SELECT '' FROM users WHERE id = $1 AND NOT is_disabled`, ownerID).Scan(&orgID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", time.Time{}, fmt.Errorf("%s %s does not exist", kind, ownerID)
	} else if err != nil {
		return "", "", time.Time{}, err
	}

	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (Go 1.24 and later)
	token = tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	tokenID = id.New("at")
	err = q.QueryRow(ctx, `INSERT INTO api_tokens
  (id, token_sha256, owner_kind, owner_id, description, created_by, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, now() + $7 * interval '1 second')
RETURNING expires_at`,
		tokenID, hashToken(token), string(kind), ownerID, description, createdBy, int64(ttl/time.Second)).Scan(&expiresAt)
	if err != nil {
		return "", "", time.Time{}, err
	}
	d := map[string]any{"owner_kind": string(kind), "owner_id": ownerID, "expires_at": expiresAt.UTC().Format(time.RFC3339)}
	for k, v := range details {
		d[k] = v
	}
	err = audit.Record(ctx, q, audit.Entry{
		OrganizationID: orgID,
		PrincipalID:    createdBy,
		Action:         "api_token.create",
		TargetType:     "api_token",
		TargetID:       tokenID,
		Outcome:        audit.Success,
		Details:        d,
	})
	if err != nil {
		return "", "", time.Time{}, err
	}
	return token, tokenID, expiresAt, nil
}

// Authenticate returns the principal of the bearer token in the
// Authorization header value. Only the Bearer scheme is accepted.
//
// Use of a known token that is expired or revoked, or that belongs to a
// disabled user, is recorded in the audit log; unknown tokens are not, so
// that guessing cannot fill the log.
func Authenticate(ctx context.Context, q db.Querier, authorization string) (*Principal, error) {
	scheme, token, ok := strings.Cut(authorization, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !tokenPattern.MatchString(token) {
		return nil, ErrUnauthenticated
	}

	var (
		p                Principal
		orgID            *string
		expired, revoked bool
		ownerMissing     bool
		disabled         bool
		recentlyUsed     bool
	)
	err := q.QueryRow(ctx, `SELECT t.id, t.owner_kind, t.owner_id,
  t.expires_at <= now(),
  t.revoked_at IS NOT NULL,
  (t.owner_kind = 'user' AND u.id IS NULL) OR (t.owner_kind = 'team' AND tm.id IS NULL),
  COALESCE(u.is_disabled, false),
  tm.organization_id,
  COALESCE(t.last_used_at > now() - $2 * interval '1 second', false)
FROM api_tokens t
LEFT JOIN users u ON t.owner_kind = 'user' AND u.id = t.owner_id
LEFT JOIN teams tm ON t.owner_kind = 'team' AND tm.id = t.owner_id
WHERE t.token_sha256 = $1`, hashToken(token), int64(lastUsedInterval/time.Second)).Scan(
		&p.TokenID, &p.Kind, &p.ID, &expired, &revoked, &ownerMissing, &disabled, &orgID, &recentlyUsed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUnauthenticated
	} else if err != nil {
		return nil, err
	}

	if ownerMissing {
		return nil, ErrUnauthenticated
	}
	var reason string
	switch {
	case revoked:
		reason = "revoked"
	case expired:
		reason = "expired"
	case disabled:
		reason = "user_disabled"
	}
	if reason != "" {
		e := audit.Entry{
			PrincipalID: p.ID,
			Action:      "api_token.use",
			TargetType:  "api_token",
			TargetID:    p.TokenID,
			Outcome:     audit.Denied,
			Details:     map[string]any{"reason": reason},
		}
		if orgID != nil {
			e.OrganizationID = *orgID
		}
		if err := audit.Record(ctx, q, e); err != nil {
			return nil, err
		}
		return nil, ErrUnauthenticated
	}

	if !recentlyUsed {
		if _, err := q.Exec(ctx, `UPDATE api_tokens SET last_used_at = now() WHERE id = $1`, p.TokenID); err != nil {
			return nil, err
		}
	}
	return &p, nil
}

type principalKey struct{}

// FromContext returns the principal set by Middleware.
func FromContext(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(*Principal)
	return p, ok
}

// Middleware authenticates every request with Authenticate and stores the
// principal in the request context. Requests without a valid token get a
// JSON:API 401. Cookies are ignored: the CLI API accepts bearer tokens
// only.
func Middleware(q db.Querier, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The request ID and client address for audit entries are set by
		// the server (internal/api).
		ctx := r.Context()
		p, err := Authenticate(ctx, q, r.Header.Get("Authorization"))
		if err != nil {
			var apiErr *jsonapi.Error
			if !errors.As(err, &apiErr) {
				// The error comes from the database and does not contain
				// the token.
				slog.ErrorContext(ctx, "authenticate request", "err", err)
			}
			jsonapi.WriteError(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, principalKey{}, p)))
	})
}

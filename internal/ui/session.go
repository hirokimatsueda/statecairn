package ui

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// Session lifetimes.
const (
	SessionIdleTimeout = 8 * time.Hour
	SessionMaxLifetime = 24 * time.Hour
)

// SessionCookie is the name of the session cookie. The __Host- prefix
// makes browsers accept it only with Secure, Path=/ and no Domain, so a
// sibling domain cannot set or overwrite it.
const SessionCookie = "__Host-sc_session"

// csrfField is the form field that carries the CSRF token.
const csrfField = "csrf_token"

func hashID(id string) []byte {
	sum := sha256.Sum256([]byte(id))
	return sum[:]
}

func random32() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails (Go 1.24 and later)
	return b
}

// NewSession starts a session for the user and returns the cookie to set.
// Expired sessions are removed at the same time.
func NewSession(ctx context.Context, q db.Querier, userID string) (*http.Cookie, error) {
	id := base64.RawURLEncoding.EncodeToString(random32())
	var expires time.Time
	err := q.QueryRow(ctx, `INSERT INTO sessions (id_sha256, user_id, csrf_secret, expires_at)
VALUES ($1, $2, $3, now() + $4 * interval '1 second') RETURNING expires_at`,
		hashID(id), userID, random32(), int64(SessionMaxLifetime/time.Second)).Scan(&expires)
	if err != nil {
		return nil, err
	}
	if _, err := q.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= now()`); err != nil {
		return nil, err
	}
	return sessionCookie(id, expires), nil
}

func sessionCookie(value string, expires time.Time) *http.Cookie {
	c := &http.Cookie{
		Name:     SessionCookie,
		Value:    value,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		// Lax keeps the cookie on top-level navigation from other sites
		// (links into the UI) but not on their form posts.
		SameSite: http.SameSiteLaxMode,
	}
	if expires.IsZero() {
		c.MaxAge = -1 // delete
	} else {
		c.Expires = expires
	}
	return c
}

// session is a signed-in user.
type session struct {
	idHash     []byte
	userID     string
	login      string
	csrfSecret []byte
}

// csrfToken is the value forms must send back.
func (s *session) csrfToken() string { return base64.RawURLEncoding.EncodeToString(s.csrfSecret) }

// validCSRF compares the form's token with the session's in constant time.
func (s *session) validCSRF(token string) bool {
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.csrfToken())) == 1
}

// lookupSession returns the session of the cookie, or nil when there is
// none, it has expired or been idle too long, or its user is disabled. A
// valid session's last_seen_at is updated.
func lookupSession(ctx context.Context, q db.Querier, r *http.Request) (*session, error) {
	c, err := r.Cookie(SessionCookie)
	if err != nil || len(c.Value) != 43 {
		return nil, nil
	}
	s := &session{idHash: hashID(c.Value)}
	err = q.QueryRow(ctx, `UPDATE sessions s SET last_seen_at = now()
FROM users u
WHERE s.id_sha256 = $1 AND u.id = s.user_id AND NOT u.is_disabled
  AND s.expires_at > now() AND s.last_seen_at > now() - $2 * interval '1 second'
RETURNING s.user_id, u.github_login, s.csrf_secret`, s.idHash, int64(SessionIdleTimeout/time.Second)).Scan(&s.userID, &s.login, &s.csrfSecret)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return s, nil
}

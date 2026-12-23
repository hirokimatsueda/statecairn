package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/createrate"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5"
)

// Creation rate limits: runs and
// configuration versions each principal may create per minute.
const (
	DefaultRunsPerMinute           = createrate.DefaultRunsPerMinute
	DefaultConfigVersionsPerMinute = createrate.DefaultConfigVersionsPerMinute
)

// CreateLimits bounds creations per principal and minute. Zero takes the
// default; a negative value disables the limit (test servers and
// verification environments).
type CreateLimits struct {
	Runs, ConfigVersions int
}

func (l CreateLimits) withDefaults() CreateLimits {
	if l.Runs == 0 {
		l.Runs = DefaultRunsPerMinute
	}
	if l.ConfigVersions == 0 {
		l.ConfigVersions = DefaultConfigVersionsPerMinute
	}
	return l
}

const (
	rateRuns           = createrate.Runs
	rateConfigVersions = createrate.ConfigVersions
)

// rateLimited is returned by checkRate when a principal has created its
// limit within the window. It answers 429, and retry is how long until a
// creation would be allowed again.
type rateLimited struct {
	limit int
	retry time.Duration
}

func (e *rateLimited) Error() string { return e.apiError().Error() }

func (e *rateLimited) Unwrap() error { return e.apiError() }

func (e *rateLimited) apiError() *jsonapi.Error {
	return &jsonapi.Error{Status: http.StatusTooManyRequests, Title: "too many requests",
		Detail: fmt.Sprintf("at most %d may be created per minute; retry later", e.limit)}
}

// setHeaders sets Retry-After (whole seconds) and X-RateLimit-Reset, which
// the CLI's API client waits for before it retries.
// The client stops the process on a value it cannot parse as a
// number, so the value is always formatted here as one.
func (e *rateLimited) setHeaders(h http.Header) {
	secs := max(1, int(math.Ceil(e.retry.Seconds())))
	h.Set("Retry-After", strconv.Itoa(secs))
	h.Set("X-RateLimit-Reset", strconv.FormatFloat(float64(secs), 'f', 3, 64))
}

// checkRate is createrate.Check for p, answering a *rateLimited.
func checkRate(ctx context.Context, tx pgx.Tx, p *auth.Principal, table createrate.Table, limit int) error {
	return asRateLimited(createrate.Check(ctx, tx, p.ID, table, limit))
}

// peekRate is createrate.Peek for p, answering a *rateLimited.
func peekRate(ctx context.Context, q db.Querier, p *auth.Principal, table createrate.Table, limit int) error {
	return asRateLimited(createrate.Peek(ctx, q, p.ID, table, limit))
}

func asRateLimited(err error) error {
	var l *createrate.Limited
	if errors.As(err, &l) {
		return &rateLimited{limit: l.Limit, retry: l.Retry}
	}
	return err
}

// refuseRate answers a creation refused by checkRate and records it as
// denied in the audit log, as refused authorizations are (RR-11). It
// reports false, answering nothing, when err is not a *rateLimited.
func (s *server) refuseRate(w http.ResponseWriter, r *http.Request, err error, action, wsID string) bool {
	var rl *rateLimited
	if !errors.As(err, &rl) {
		return false
	}
	ctx := r.Context()
	p := principal(r)
	var orgID string
	if err := s.db.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1`, wsID).Scan(&orgID); err != nil {
		fail(w, r, err)
		return true
	}
	if err := audit.Record(ctx, s.db, audit.Entry{
		OrganizationID: orgID, PrincipalID: p.ID, Action: action, TargetType: "workspace", TargetID: wsID,
		Outcome: audit.Denied, Details: map[string]any{"reason": "rate_limited", "token_id": p.TokenID},
	}); err != nil {
		fail(w, r, err)
		return true
	}
	rl.setHeaders(w.Header())
	fail(w, r, rl)
	return true
}

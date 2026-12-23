package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5"
)

var ctx = context.Background()

func mustExec(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

type auditRow struct {
	org, principal, action, targetType, targetID, outcome, details string
}

// auditRows returns the audit log in order, read by the admin connection.
func auditRows(t *testing.T, conn *pgx.Conn) []auditRow {
	t.Helper()
	rows, err := conn.Query(ctx, `SELECT COALESCE(organization_id, ''), principal_id, action, target_type, target_id, outcome, details::text
FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var out []auditRow
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.org, &r.principal, &r.action, &r.targetType, &r.targetID, &r.outcome, &r.details); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func seedOrg(t *testing.T, admin *pgx.Conn) {
	t.Helper()
	mustExec(t, admin, "INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')")
	mustExec(t, admin, "INSERT INTO teams (id, organization_id, name) VALUES ('team-a', 'org-1', 'team-a')")
	mustExec(t, admin, "INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, 'octo')")
}

func TestIssueAndAuthenticate(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	seedOrg(t, admin)

	token, tokenID, expires, err := auth.IssueToken(ctx, app, auth.Team, "team-a", "system", "ci", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "sc1_") || len(token) != 47 {
		t.Errorf("token has an unexpected shape (length %d)", len(token))
	}
	if d := time.Until(expires); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("expires in %s, want about 24h", d)
	}

	// Only the hash is stored.
	var n int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM api_tokens WHERE token_sha256 = sha256(convert_to($1, 'UTF8'))", token).Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored hash: n=%d err=%v", n, err)
	}
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM api_tokens WHERE position(convert_to($1, 'UTF8') in token_sha256) > 0 OR description LIKE '%' || $1 || '%'", token).Scan(&n); err != nil || n != 0 {
		t.Errorf("token text stored: n=%d err=%v", n, err)
	}
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE details::text LIKE '%' || $1 || '%'", token).Scan(&n); err != nil || n != 0 {
		t.Errorf("token text in the audit log: n=%d err=%v", n, err)
	}

	for _, header := range []string{"Bearer " + token, "bearer " + token} {
		p, err := auth.Authenticate(ctx, app, header)
		if err != nil {
			t.Fatalf("%q: %v", strings.Fields(header)[0], err)
		}
		if *p != (auth.Principal{Kind: auth.Team, ID: "team-a", TokenID: tokenID}) {
			t.Errorf("principal = %+v", p)
		}
	}
	var used bool
	if err := admin.QueryRow(ctx, "SELECT last_used_at IS NOT NULL FROM api_tokens WHERE id = $1", tokenID).Scan(&used); err != nil || !used {
		t.Errorf("last_used_at not set: %v", err)
	}

	got := auditRows(t, admin)
	if len(got) != 1 || got[0].action != "api_token.create" || got[0].targetID != tokenID || got[0].org != "org-1" || got[0].principal != "system" {
		t.Errorf("audit log = %+v", got)
	}
}

func TestIssueTokenLimits(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	seedOrg(t, admin)
	cases := []struct {
		kind  auth.Kind
		owner string
		ttl   time.Duration
		ok    bool
	}{
		{auth.User, "user-1", 90 * 24 * time.Hour, true},
		{auth.User, "user-1", 91 * 24 * time.Hour, false},
		{auth.Team, "team-a", 365 * 24 * time.Hour, true},
		{auth.Team, "team-a", 366 * 24 * time.Hour, false},
		{auth.Team, "team-a", 0, false},
		{auth.Team, "team-missing", time.Hour, false},
		{auth.User, "user-missing", time.Hour, false},
		{"robot", "team-a", time.Hour, false},
	}
	for _, c := range cases {
		_, _, _, err := auth.IssueToken(ctx, app, c.kind, c.owner, "system", "", c.ttl)
		if (err == nil) != c.ok {
			t.Errorf("%s %s %s: err = %v, want ok=%v", c.kind, c.owner, c.ttl, err, c.ok)
		}
	}
}

func TestAuthenticateRejects(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	seedOrg(t, admin)
	issue := func(kind auth.Kind, owner string) (string, string) {
		token, id, _, err := auth.IssueToken(ctx, app, kind, owner, "system", "", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return token, id
	}
	valid, _ := issue(auth.Team, "team-a")
	before := len(auditRows(t, admin))

	// Malformed and unknown tokens are rejected without an audit entry.
	unknown := "sc1_" + strings.Repeat("A", 43)
	for _, h := range []string{"", "Bearer", "Bearer ", "Basic " + valid, "Token " + valid, valid, "Bearer  " + valid, "Bearer " + valid + " x", "Bearer " + unknown, "Bearer " + valid[:46]} {
		if _, err := auth.Authenticate(ctx, app, h); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("header %q: err = %v, want unauthenticated", strings.ReplaceAll(h, valid, "<token>"), err)
		}
	}
	if n := len(auditRows(t, admin)); n != before {
		t.Errorf("unknown tokens wrote %d audit entries", n-before)
	}

	expired, expiredID := issue(auth.Team, "team-a")
	mustExec(t, admin, "UPDATE api_tokens SET created_at = now() - interval '2 days', expires_at = now() - interval '1 second' WHERE id = $1", expiredID)
	revoked, revokedID := issue(auth.Team, "team-a")
	mustExec(t, admin, "UPDATE api_tokens SET revoked_at = now() WHERE id = $1", revokedID)
	disabled, disabledID := issue(auth.User, "user-1")
	mustExec(t, admin, "UPDATE users SET is_disabled = true WHERE id = 'user-1'")
	orphan, _ := issue(auth.Team, "team-a")
	mustExec(t, admin, "UPDATE api_tokens SET owner_id = 'team-gone' WHERE token_sha256 = sha256(convert_to($1, 'UTF8'))", orphan)
	before = len(auditRows(t, admin))

	for _, tok := range []string{expired, revoked, disabled, orphan} {
		if _, err := auth.Authenticate(ctx, app, "Bearer "+tok); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("err = %v, want unauthenticated", err)
		}
	}

	got := auditRows(t, admin)[before:]
	want := []auditRow{
		{"org-1", "team-a", "api_token.use", "api_token", expiredID, "denied", `{"reason": "expired"}`},
		{"org-1", "team-a", "api_token.use", "api_token", revokedID, "denied", `{"reason": "revoked"}`},
		{"", "user-1", "api_token.use", "api_token", disabledID, "denied", `{"reason": "user_disabled"}`},
	}
	if len(got) != len(want) {
		t.Fatalf("audit log = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("audit entry %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestMiddleware(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	seedOrg(t, admin)
	token, _, _, err := auth.IssueToken(ctx, app, auth.Team, "team-a", "system", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	h := auth.Middleware(app, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.FromContext(r.Context())
		if !ok {
			t.Error("no principal in the context")
			return
		}
		_, _ = w.Write([]byte(p.ID))
	}))

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v2/x", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || rec.Body.String() != "team-a" {
		t.Errorf("valid token: %d %q", rec.Code, rec.Body)
	}

	// The CLI API ignores cookies and tokens anywhere but the header.
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/v2/x", nil),
		httptest.NewRequest(http.MethodGet, "/api/v2/x?token="+token, nil),
		func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/api/v2/x", nil)
			r.AddCookie(&http.Cookie{Name: "__Host-sc_session", Value: token})
			return r
		}(),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", r.URL, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != jsonapi.MediaType {
			t.Errorf("Content-Type = %q", ct)
		}
		if want := `{"errors":[{"status":"401","title":"unauthorized"}]}`; strings.TrimSpace(rec.Body.String()) != want {
			t.Errorf("body = %s, want %s", rec.Body, want)
		}
	}
}

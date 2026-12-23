package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const publicURL = "https://statecairn.example.com"

func TestParseOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://statecairn.example.com":       "https://statecairn.example.com",
		"https://StateCairn.example.com:8443/": "https://statecairn.example.com:8443",
		"http://localhost:8080":                "http://localhost:8080",
		"http://127.0.0.1:8080":                "http://127.0.0.1:8080",
	} {
		if got, _, err := ParseOrigin(in); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "statecairn.example.com", "http://statecairn.example.com", "https://statecairn.example.com/app", "https://user@statecairn.example.com", "https://statecairn.example.com/?x=1", "ftp://statecairn.example.com"} {
		if _, _, err := ParseOrigin(in); err == nil {
			t.Errorf("%q: accepted", in)
		}
	}
}

type fixture struct {
	t      *testing.T
	admin  *pgx.Conn
	app    *pgxpool.Pool
	h      http.Handler
	cookie *http.Cookie
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	h, err := NewHandler(app, Options{PublicURL: publicURL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(context.Background(), `INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, '<b>octocat</b>')`); err != nil {
		t.Fatal(err)
	}
	c, err := NewSession(context.Background(), app, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, admin: admin, app: app, h: h, cookie: c}
}

// request sends a request with the given cookie (nil for none) and headers.
func (f *fixture) request(method, path string, cookie *http.Cookie, form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	var r *http.Request
	if form != nil {
		r = httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	if cookie != nil {
		r.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func TestSessionCookie(t *testing.T) {
	f := newFixture(t)
	c := f.cookie
	if c.Name != "__Host-sc_session" || c.Path != "/" || c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie attributes: %+v", c)
	}
	if d := time.Until(c.Expires); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("cookie expires in %s, want 24h", d)
	}
	// Only the hash of the session ID is stored.
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM sessions WHERE id_sha256 = sha256(convert_to($1, 'UTF8'))`, c.Value).Scan(&n); err != nil || n != 1 {
		t.Errorf("stored sessions with the hash: %d, %v", n, err)
	}
}

// Every page names the favicon, served from the UI's own static files
// (img-src 'self').
func TestFavicon(t *testing.T) {
	f := newFixture(t)
	body := f.request(http.MethodGet, "/app/login", nil, nil, nil).Body.String()
	for _, want := range []string{`<link rel="icon" href="/app/static/favicon.ico"`, `<link rel="apple-touch-icon" href="/app/static/apple-touch-icon.png">`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	rec := f.request(http.MethodGet, "/app/static/favicon.ico", nil, nil, nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "image/") {
		t.Errorf("favicon: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestSecurityHeaders(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{"/app/login", "/app/", "/app/missing", "/app/static/style.css"} {
		rec := f.request(http.MethodGet, path, f.cookie, nil, nil)
		h := rec.Header()
		for k, want := range map[string]string{
			"Content-Security-Policy":   "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
			"X-Frame-Options":           "DENY",
			"X-Content-Type-Options":    "nosniff",
			"Referrer-Policy":           "same-origin",
			"Cache-Control":             "no-store",
			"Strict-Transport-Security": "max-age=31536000",
		} {
			if got := h.Get(k); got != want {
				t.Errorf("%s: %s = %q, want %q", path, k, got, want)
			}
		}
	}
	if rec := f.request(http.MethodGet, "/app/static/style.css", nil, nil, nil); rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Errorf("style.css: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec := f.request(http.MethodGet, "/app/missing", nil, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("missing page: %d", rec.Code)
	}
}

var csrfPattern = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)

func TestHomeNeedsSession(t *testing.T) {
	f := newFixture(t)

	rec := f.request(http.MethodGet, "/app/", f.cookie, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("with session: %d", rec.Code)
	}
	body := rec.Body.String()
	// User-controlled text is escaped.
	if !strings.Contains(body, "&lt;b&gt;octocat&lt;/b&gt;") || strings.Contains(body, "<b>octocat") {
		t.Errorf("login name not escaped:\n%s", body)
	}
	if !csrfPattern.MatchString(body) {
		t.Errorf("no CSRF token in the logout form:\n%s", body)
	}

	// Without a valid session the browser goes to the login page. A
	// bearer token does not sign in to the UI.
	for name, c := range map[string]*http.Cookie{
		"no cookie":      nil,
		"unknown cookie": {Name: SessionCookie, Value: strings.Repeat("A", 43)},
		"malformed":      {Name: SessionCookie, Value: "short"},
	} {
		rec := f.request(http.MethodGet, "/app/", c, nil, map[string]string{"Authorization": "Bearer sc1_" + strings.Repeat("A", 43)})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/app/login?next=%2Fapp%2F" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
}

func TestSessionExpiry(t *testing.T) {
	cases := map[string]string{
		"idle for too long": "UPDATE sessions SET last_seen_at = now() - interval '8 hours 1 minute'",
		"past its lifetime": "UPDATE sessions SET created_at = now() - interval '2 days', expires_at = now() - interval '1 second'",
		"user disabled":     "UPDATE users SET is_disabled = true",
	}
	for name, sql := range cases {
		f := newFixture(t)
		f.exec(sql)
		if rec := f.request(http.MethodGet, "/app/", f.cookie, nil, nil); rec.Code != http.StatusSeeOther {
			t.Errorf("%s: %d, want redirect to login", name, rec.Code)
		}
	}

	// Use moves the idle limit.
	f := newFixture(t)
	f.exec("UPDATE sessions SET last_seen_at = now() - interval '7 hours'")
	f.request(http.MethodGet, "/app/", f.cookie, nil, nil)
	var idleSeconds int64
	if err := f.admin.QueryRow(context.Background(), "SELECT extract(epoch FROM now() - last_seen_at)::bigint FROM sessions").Scan(&idleSeconds); err != nil || idleSeconds > 60 {
		t.Errorf("last_seen_at not refreshed: %ds, %v", idleSeconds, err)
	}
}

func (f *fixture) csrfToken() string {
	f.t.Helper()
	m := csrfPattern.FindStringSubmatch(f.request(http.MethodGet, "/app/", f.cookie, nil, nil).Body.String())
	if m == nil {
		f.t.Fatal("no CSRF token")
	}
	return m[1]
}

func (f *fixture) sessions() int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM sessions").Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestLogoutChecksOriginAndCSRF(t *testing.T) {
	f := newFixture(t)
	token := f.csrfToken()
	good := url.Values{"csrf_token": {token}}
	same := map[string]string{"Origin": publicURL}

	rejected := []struct {
		name    string
		cookie  *http.Cookie
		form    url.Values
		headers map[string]string
	}{
		{"no Origin or Sec-Fetch-Site", f.cookie, good, nil},
		{"other origin", f.cookie, good, map[string]string{"Origin": "https://evil.example.com"}},
		{"null origin", f.cookie, good, map[string]string{"Origin": "null"}},
		{"cross-site fetch", f.cookie, good, map[string]string{"Sec-Fetch-Site": "cross-site"}},
		{"http scheme", f.cookie, good, map[string]string{"Origin": "http://statecairn.example.com"}},
		{"no token", f.cookie, url.Values{}, same},
		{"wrong token", f.cookie, url.Values{"csrf_token": {strings.Repeat("A", 43)}}, same},
		{"no session", nil, good, same},
	}
	for _, c := range rejected {
		if rec := f.request(http.MethodPost, "/app/logout", c.cookie, c.form, c.headers); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", c.name, rec.Code)
		}
	}
	if n := f.sessions(); n != 1 {
		t.Fatalf("a rejected logout ended the session (%d left)", n)
	}

	// A same-origin form post without Origin (older browsers) is accepted
	// by Sec-Fetch-Site.
	rec := f.request(http.MethodPost, "/app/logout", f.cookie, good, map[string]string{"Sec-Fetch-Site": "same-origin"})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/app/login" {
		t.Fatalf("logout: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	cleared := rec.Result().Cookies()
	if len(cleared) != 1 || cleared[0].Name != SessionCookie || cleared[0].MaxAge >= 0 {
		t.Errorf("logout cookie: %+v", cleared)
	}
	if n := f.sessions(); n != 0 {
		t.Errorf("sessions after logout: %d", n)
	}
	var audited int
	if err := f.admin.QueryRow(context.Background(), "SELECT count(*) FROM audit_log WHERE action = 'session.logout' AND principal_id = 'user-1'").Scan(&audited); err != nil || audited != 1 {
		t.Errorf("logout audit entries: %d, %v", audited, err)
	}
	// The old cookie no longer works.
	if rec := f.request(http.MethodGet, "/app/", f.cookie, nil, nil); rec.Code != http.StatusSeeOther {
		t.Errorf("old cookie after logout: %d", rec.Code)
	}
}

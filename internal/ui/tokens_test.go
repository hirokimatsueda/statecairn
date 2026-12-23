package ui

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
)

var newTokenPattern = regexp.MustCompile(`readonly value="(sc1_[A-Za-z0-9_-]{43})"`)

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"/app/settings/tokens?source=terraform-login": "/app/settings/tokens?source=terraform-login",
		"/app/":                    "/app/",
		"":                         "/app/",
		"https://evil.example.com": "/app/",
		"//evil.example.com/app/":  "/app/",
		"/app//evil.example.com":   "/app/",
		`/app/\evil`:               "/app/",
		"/api/v2/organizations":    "/app/",
		"/app/login?next=/app/":    "/app/",
		"javascript:alert(1)":      "/app/",
		"/app/../api/v2":           "/app/",
		"/app/%2e%2e/api/v2":       "/app/",
		"/app/./settings/tokens":   "/app/",
		"/app/settings/tokens/..":  "/app/",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func (f *fixture) postForm(path string, form url.Values) *httptest.ResponseRecorder {
	f.t.Helper()
	form.Set("csrf_token", f.csrfToken())
	return f.request(http.MethodPost, path, f.cookie, form, map[string]string{"Origin": publicURL})
}

func TestCreateToken(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	rec := f.request(http.MethodGet, "/app/settings/tokens?source=terraform-login", f.cookie, nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Opened from terraform login") || !strings.Contains(rec.Body.String(), "You have no tokens yet.") {
		t.Fatalf("token page: %d\n%s", rec.Code, rec.Body)
	}

	rec = f.postForm("/app/settings/tokens", url.Values{"description": {`<script>laptop</script>`}, "days": {"30"}, "source": {"terraform-login"}})
	m := newTokenPattern.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		t.Fatalf("create: %d\n%s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "<script>laptop") {
		t.Error("description not escaped")
	}
	token := m[1]
	p, err := auth.Authenticate(ctx, f.app, "Bearer "+token)
	if err != nil || p.Kind != auth.User || p.ID != "user-1" {
		t.Fatalf("new token: %+v, %v", p, err)
	}
	var days float64
	if err := f.admin.QueryRow(ctx, "SELECT extract(epoch FROM expires_at - created_at) / 86400 FROM api_tokens").Scan(&days); err != nil || days != 30 {
		t.Errorf("lifetime %v days, %v", days, err)
	}
	var audited int
	if err := f.admin.QueryRow(ctx, "SELECT count(*) FROM audit_log WHERE action = 'api_token.create' AND principal_id = 'user-1'").Scan(&audited); err != nil || audited != 1 {
		t.Errorf("audit entries: %d, %v", audited, err)
	}

	// The token is shown once: the list does not show it again.
	page := f.request(http.MethodGet, "/app/settings/tokens", f.cookie, nil, nil).Body.String()
	if strings.Contains(page, token) || !strings.Contains(page, "Active") {
		t.Errorf("token page after creation:\n%s", page)
	}

	for name, form := range map[string]url.Values{
		"too long":     {"days": {"91"}},
		"not offered":  {"days": {"45"}},
		"not a number": {"days": {"x"}},
		"long text":    {"days": {"30"}, "description": {strings.Repeat("あ", 101)}},
		"newline":      {"days": {"30"}, "description": {"a\nb"}},
	} {
		if rec := f.postForm("/app/settings/tokens", form); rec.Code != http.StatusBadRequest || newTokenPattern.MatchString(rec.Body.String()) {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	// Without the CSRF token.
	if rec := f.request(http.MethodPost, "/app/settings/tokens", f.cookie, url.Values{"days": {"30"}}, map[string]string{"Origin": publicURL}); rec.Code != http.StatusForbidden {
		t.Errorf("without CSRF token: %d", rec.Code)
	}
	var n int
	if err := f.admin.QueryRow(ctx, "SELECT count(*) FROM api_tokens").Scan(&n); err != nil || n != 1 {
		t.Errorf("tokens: %d, %v", n, err)
	}
}

func TestRevokeToken(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.exec("INSERT INTO users (id, github_id, github_login) VALUES ('user-2', 2, 'other')")
	mine, mineID, _, err := auth.IssueToken(ctx, f.app, auth.User, "user-1", "user-1", "mine", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, otherID, _, err := auth.IssueToken(ctx, f.app, auth.User, "user-2", "user-2", "theirs", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Other users' tokens are neither listed nor revocable.
	if page := f.request(http.MethodGet, "/app/settings/tokens", f.cookie, nil, nil).Body.String(); strings.Contains(page, "theirs") || !strings.Contains(page, "mine") {
		t.Errorf("token list:\n%s", page)
	}
	if rec := f.postForm("/app/settings/tokens/revoke", url.Values{"token_id": {otherID}}); rec.Code != http.StatusNotFound {
		t.Errorf("revoke another user's token: %d", rec.Code)
	}

	rec := f.postForm("/app/settings/tokens/revoke", url.Values{"token_id": {mineID}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/app/settings/tokens" {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if _, err := auth.Authenticate(ctx, f.app, "Bearer "+mine); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("revoked token still works: %v", err)
	}
	if rec := f.postForm("/app/settings/tokens/revoke", url.Values{"token_id": {mineID}}); rec.Code != http.StatusNotFound {
		t.Errorf("revoke twice: %d", rec.Code)
	}
	var revoked, audited int
	if err := f.admin.QueryRow(ctx, "SELECT (SELECT count(*) FROM api_tokens WHERE revoked_at IS NOT NULL), (SELECT count(*) FROM audit_log WHERE action = 'api_token.revoke' AND principal_id = 'user-1' AND target_id = $1)", mineID).Scan(&revoked, &audited); err != nil || revoked != 1 || audited != 1 {
		t.Errorf("revoked %d, audited %d, %v", revoked, audited, err)
	}
	if page := f.request(http.MethodGet, "/app/settings/tokens", f.cookie, nil, nil).Body.String(); !strings.Contains(page, "Revoked") {
		t.Errorf("list does not show the revoked token")
	}
}

// The URL terraform login prints leads, through sign-in, back to the token
// page with its query.
func TestTerraformLoginURLAfterSignIn(t *testing.T) {
	f := newLoginFixture(t)
	rec := f.serve(httptest.NewRequest(http.MethodGet, "/app/settings/tokens?source=terraform-login", nil))
	want := "/app/login?next=" + url.QueryEscape("/app/settings/tokens?source=terraform-login")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
		t.Fatalf("signed out: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	login := f.serve(httptest.NewRequest(http.MethodGet, want, nil)).Body.String()
	if !strings.Contains(login, `name="next" value="/app/settings/tokens?source=terraform-login"`) {
		t.Fatalf("login page does not carry next:\n%s", login)
	}

	r := httptest.NewRequest(http.MethodPost, "/app/login/github", strings.NewReader(url.Values{"next": {"/app/settings/tokens?source=terraform-login"}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", publicURL)
	start := f.serve(r)
	loc, _ := url.Parse(start.Header().Get("Location"))
	f.gh.mu.Lock()
	f.gh.challenge, f.gh.codeValid = loc.Query().Get("code_challenge"), true
	f.gh.mu.Unlock()
	var oc *http.Cookie
	for _, c := range start.Result().Cookies() {
		if c.Name == oauthCookie {
			oc = c
		}
	}
	rec = f.callback(oc, "code=the-code&state="+url.QueryEscape(loc.Query().Get("state")))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/app/settings/tokens?source=terraform-login" {
		t.Errorf("after sign-in: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// A next outside the UI is replaced.
	r = httptest.NewRequest(http.MethodPost, "/app/login/github", strings.NewReader(url.Values{"next": {"https://evil.example.com/"}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", publicURL)
	start = f.serve(r)
	loc, _ = url.Parse(start.Header().Get("Location"))
	f.gh.mu.Lock()
	f.gh.challenge, f.gh.codeValid = loc.Query().Get("code_challenge"), true
	f.gh.mu.Unlock()
	for _, c := range start.Result().Cookies() {
		if c.Name == oauthCookie {
			oc = c
		}
	}
	if rec := f.callback(oc, "code=the-code&state="+url.QueryEscape(loc.Query().Get("state"))); rec.Header().Get("Location") != "/app/" {
		t.Errorf("foreign next: %s", rec.Header().Get("Location"))
	}
}

// At most maxActiveTokens active tokens per user, all of them always
// listed, and all revocable at once.
func TestActiveTokenLimitAndRevokeAll(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	// Expired and revoked tokens do not count, and many of them do not
	// push active ones off the page.
	for i := range 120 {
		_, id, _, err := auth.IssueToken(ctx, f.app, auth.User, "user-1", "user-1", "old", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			f.exec("UPDATE api_tokens SET revoked_at = now() WHERE id = $1", id)
		} else {
			f.exec("UPDATE api_tokens SET created_at = now() - interval '2 days', expires_at = now() - interval '1 day' WHERE id = $1", id)
		}
	}
	for range maxActiveTokens - 1 {
		if _, _, _, err := auth.IssueToken(ctx, f.app, auth.User, "user-1", "user-1", "active-token", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if rec := f.postForm("/app/settings/tokens", url.Values{"days": {"30"}, "description": {"twentieth"}}); rec.Code != http.StatusOK || !newTokenPattern.MatchString(rec.Body.String()) {
		t.Fatalf("20th token: %d", rec.Code)
	}
	rec := f.postForm("/app/settings/tokens", url.Values{"days": {"30"}, "description": {"twenty-first"}})
	if rec.Code != http.StatusConflict || newTokenPattern.MatchString(rec.Body.String()) {
		t.Errorf("21st token: %d", rec.Code)
	}
	page := f.request(http.MethodGet, "/app/settings/tokens", f.cookie, nil, nil).Body.String()
	if n := strings.Count(page, "<td>Active</td>"); n != maxActiveTokens {
		t.Errorf("active tokens listed: %d, want %d", n, maxActiveTokens)
	}

	rec = f.postForm("/app/settings/tokens/revoke-all", url.Values{})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("revoke all: %d", rec.Code)
	}
	var active, audited int
	if err := f.admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM api_tokens WHERE revoked_at IS NULL AND expires_at > now()),
  (SELECT count(*) FROM audit_log WHERE action = 'api_token.revoke' AND details->>'all' = 'true')`).Scan(&active, &audited); err != nil || active != 0 || audited != maxActiveTokens+60 {
		// The 60 expired tokens were not revoked before, so they are revoked
		// and recorded too.
		t.Errorf("after revoke all: %d active, %d audited, %v", active, audited, err)
	}
	if rec := f.request(http.MethodPost, "/app/settings/tokens/revoke-all", f.cookie, url.Values{}, map[string]string{"Origin": publicURL}); rec.Code != http.StatusForbidden {
		t.Errorf("revoke all without CSRF token: %d", rec.Code)
	}
}

func TestStaticHasNoDirectoryListing(t *testing.T) {
	f := newFixture(t)
	for path, want := range map[string]int{
		"/app/static/style.css":            http.StatusOK,
		"/app/static/favicon.ico":          http.StatusOK,
		"/app/static/apple-touch-icon.png": http.StatusOK,
		"/app/static/":                     http.StatusNotFound,
		"/app/static/missing.css":          http.StatusNotFound,
	} {
		rec := f.request(http.MethodGet, path, nil, nil, nil)
		if rec.Code != want {
			t.Errorf("%s: %d, want %d", path, rec.Code, want)
		}
		if strings.Contains(rec.Body.String(), `<a href="style.css">`) {
			t.Errorf("%s: directory listing", path)
		}
	}
}

// The home and token pages tell of the user's own active tokens that expire
// within 7 days; other pages, team tokens, revoked and expired tokens do
// not count.
func TestExpiringTokensNotice(t *testing.T) {
	o := newOrgFixture(t, "read")
	notice := "of your API tokens expire"
	paths := []string{"/app/", tokensPath}
	for _, p := range paths {
		if _, body := o.get(p); strings.Contains(body, notice) {
			t.Errorf("%s: a notice without tokens", p)
		}
	}
	insert := func(id, kind, owner, expires string, revoked bool) {
		t.Helper()
		rev := "NULL"
		if revoked {
			rev = "now()"
		}
		o.exec(`INSERT INTO api_tokens (id, token_sha256, owner_kind, owner_id, created_by, expires_at, revoked_at, created_at)
VALUES ($1::text, sha256(convert_to($1::text, 'UTF8')), $2, $3, 'user-1', now() + $4::interval, `+rev+`, now() - interval '2 days')`, id, kind, owner, expires)
	}
	insert("at-later", "user", "user-1", "20 days", false)
	insert("at-revoked", "user", "user-1", "1 day", true)
	insert("at-team", "team", "team-devs", "1 day", false)
	insert("at-other", "user", "user-2", "1 day", false)
	insert("at-expired", "user", "user-1", "-1 day", false)
	for _, p := range paths {
		if _, body := o.get(p); strings.Contains(body, "API tokens expire") {
			t.Errorf("%s: a notice for tokens that do not count", p)
		}
	}
	insert("at-soon", "user", "user-1", "2 days", false)
	for _, p := range paths {
		if _, body := o.get(p); !strings.Contains(body, "1 of your API tokens expires within 7 days") {
			t.Errorf("%s: no notice:\n%s", p, body)
		}
	}
	insert("at-soonest", "user", "user-1", "1 hour", false)
	_, body := o.get("/app/")
	if !strings.Contains(body, "2 "+notice+" within 7 days, the first at ") || !strings.Contains(body, `href="/app/settings/tokens"`) {
		t.Errorf("home:\n%s", body)
	}
	if _, body := o.get("/app/orgs/example-org/workspaces"); strings.Contains(body, "API tokens expire") {
		t.Error("the notice is on the workspace list")
	}
}

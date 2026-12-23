package ui

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/jackc/pgx/v5"
)

// fakeGitHub plays github.com and api.github.com as documented for the
// web application flow and the App endpoints. It checks the PKCE verifier
// against the challenge it was given.
type fakeGitHub struct {
	t  *testing.T
	mu sync.Mutex

	challenge   string // from the last authorize redirect
	codeValid   bool
	userID      int64
	login       string
	orgMember   int             // status of the membership check
	activeTeams map[string]bool // GitHub team ID -> active member
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/login/oauth/access_token":
		_ = r.ParseForm()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !f.codeValid || r.PostForm.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge ||
			r.PostForm.Get("client_secret") != "the-secret" || r.PostForm.Get("redirect_uri") != publicURL+"/app/login/callback" {
			_, _ = io.WriteString(w, `{"error":"bad_verification_code"}`)
			return
		}
		f.codeValid = false // codes are used once
		_, _ = io.WriteString(w, `{"access_token":"ghu_user","token_type":"bearer","expires_in":28800}`)
	case r.URL.Path == "/user":
		if r.Header.Get("Authorization") != "Bearer ghu_user" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": f.userID, "login": f.login})
	case r.URL.Path == "/orgs/allowed-org/installation":
		_, _ = io.WriteString(w, `{"id": 7, "account": {"login": "allowed-org", "id": 2002}}`)
	case r.URL.Path == "/app/installations/7/access_tokens":
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_inst", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	case r.URL.Path == "/orgs/allowed-org/members/"+f.login:
		w.WriteHeader(f.orgMember)
	case strings.HasPrefix(r.URL.Path, "/organizations/2002/team/") && strings.HasSuffix(r.URL.Path, "/memberships/"+f.login):
		teamID := strings.Split(r.URL.Path, "/")[4]
		if !f.activeTeams[teamID] {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"state":"active","role":"member"}`)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

type loginFixture struct {
	t     *testing.T
	admin *pgx.Conn
	h     http.Handler
	gh    *fakeGitHub
}

func newLoginFixture(t *testing.T) *loginFixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	gh := &fakeGitHub{t: t, userID: 583231, login: "octocat", orgMember: http.StatusNoContent, activeTeams: map[string]bool{"301": true}}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	oauth, err := githubapp.NewOAuth(githubapp.OAuthConfig{ClientID: "Iv1.id", ClientSecret: "the-secret", WebURL: srv.URL, APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ghApp, err := githubapp.New(githubapp.Config{ClientID: "Iv1.id", BaseURL: srv.URL,
		PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})})
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(app, Options{PublicURL: publicURL, GitHub: &GitHubLogin{OAuth: oauth, App: ghApp, AllowedOrgs: []githubapp.Org{{Login: "allowed-org", ID: 2002}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')",
		// Linked to GitHub teams: platform (the user is active) and
		// security (not a member); local is not linked.
		"INSERT INTO teams (id, organization_id, name, github_org, github_team_slug, github_org_id, github_team_id) VALUES ('team-platform', 'org-1', 'platform', 'allowed-org', 'platform', 2002, 301), ('team-security', 'org-1', 'security', 'allowed-org', 'security', 2002, 302)",
		// Linked by slug only (before link-team): never synchronized.
		"INSERT INTO teams (id, organization_id, name, github_org, github_team_slug) VALUES ('team-slug-only', 'org-1', 'slug-only', 'allowed-org', 'platform')",
		"INSERT INTO teams (id, organization_id, name) VALUES ('team-local', 'org-1', 'local')",
	} {
		if _, err := admin.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	return &loginFixture{t: t, admin: admin, h: h, gh: gh}
}

func (f *loginFixture) serve(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

// start presses the login button and returns the OAuth cookie and the
// state sent to GitHub.
func (f *loginFixture) start() (*http.Cookie, string) {
	f.t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/app/login/github", nil)
	r.Header.Set("Origin", publicURL)
	rec := f.serve(r)
	if rec.Code != http.StatusSeeOther {
		f.t.Fatalf("start: %d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		f.t.Fatal(err)
	}
	q := loc.Query()
	if loc.Path != "/login/oauth/authorize" || q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "Iv1.id" ||
		q.Get("redirect_uri") != publicURL+"/app/login/callback" || len(q.Get("state")) != 43 || len(q.Get("code_challenge")) != 43 {
		f.t.Fatalf("authorize redirect %s", loc)
	}
	var c *http.Cookie
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == oauthCookie {
			c = ck
		}
	}
	if c == nil || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 600 || c.Path != "/" {
		f.t.Fatalf("OAuth cookie %+v", c)
	}
	f.gh.mu.Lock()
	f.gh.challenge, f.gh.codeValid = q.Get("code_challenge"), true
	f.gh.mu.Unlock()
	return c, q.Get("state")
}

func (f *loginFixture) callback(c *http.Cookie, query string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/app/login/callback?"+query, nil)
	if c != nil {
		r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	return f.serve(r)
}

func (f *loginFixture) count(sql string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func sessionCookieOf(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == SessionCookie && c.Value != "" {
			return c
		}
	}
	return nil
}

func TestGitHubLogin(t *testing.T) {
	f := newLoginFixture(t)

	// The login page offers GitHub.
	if body := f.serve(httptest.NewRequest(http.MethodGet, "/app/login", nil)).Body.String(); !strings.Contains(body, `action="/app/login/github"`) {
		t.Errorf("login page has no GitHub button:\n%s", body)
	}

	// The user was a member of team-security before; GitHub says no more.
	f.admin.Exec(context.Background(), "INSERT INTO users (id, github_id, github_login) VALUES ('user-old', 583231, 'old-name')")
	f.admin.Exec(context.Background(), "INSERT INTO team_members (team_id, user_id) VALUES ('team-security', 'user-old'), ('team-local', 'user-old')")

	c, state := f.start()
	rec := f.callback(c, "code=the-code&state="+url.QueryEscape(state))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/app/" {
		t.Fatalf("callback: %d %s\n%s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	session := sessionCookieOf(rec)
	if session == nil {
		t.Fatal("no session cookie")
	}
	// The session works and shows the current login name.
	home := httptest.NewRequest(http.MethodGet, "/app/", nil)
	home.AddCookie(&http.Cookie{Name: session.Name, Value: session.Value})
	if rec := f.serve(home); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "octocat") {
		t.Errorf("home after login: %d", rec.Code)
	}

	// The user is matched by numeric ID, and the login name is updated.
	if n := f.count("SELECT count(*) FROM users WHERE id = 'user-old' AND github_login = 'octocat' AND last_login_at IS NOT NULL"); n != 1 {
		t.Error("user not updated by GitHub ID")
	}
	// Teams: platform added, security removed, local untouched.
	for team, want := range map[string]int{"team-platform": 1, "team-security": 0, "team-local": 1, "team-slug-only": 0} {
		if n := f.count("SELECT count(*) FROM team_members WHERE team_id = $1 AND user_id = 'user-old'", team); n != want {
			t.Errorf("%s membership = %d, want %d", team, n, want)
		}
	}
	if n := f.count("SELECT count(*) FROM audit_log WHERE action IN ('team.add_member', 'team.remove_member', 'session.login') AND outcome = 'success'"); n != 3 {
		t.Errorf("audit entries for the login: %d, want 3", n)
	}
	// The GitHub token is not stored.
	if n := f.count("SELECT count(*) FROM audit_log WHERE details::text LIKE '%ghu_%'"); n != 0 {
		t.Error("the GitHub token is in the audit log")
	}

	// The OAuth cookie cannot be replayed: the code was used.
	if rec := f.callback(c, "code=the-code&state="+url.QueryEscape(state)); rec.Code == http.StatusSeeOther {
		t.Error("callback replay succeeded")
	}
}

func TestGitHubLoginRejects(t *testing.T) {
	f := newLoginFixture(t)
	c, state := f.start()
	good := "code=the-code&state=" + url.QueryEscape(state)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"no cookie":      f.callback(nil, good),
		"wrong state":    f.callback(c, "code=the-code&state=other"),
		"no state":       f.callback(c, "code=the-code"),
		"no code":        f.callback(c, "state="+url.QueryEscape(state)),
		"denied by user": f.callback(c, "error=access_denied&state="+url.QueryEscape(state)),
	} {
		if rec.Code != http.StatusBadRequest || sessionCookieOf(rec) != nil {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	// Starting without the UI's origin is refused.
	r := httptest.NewRequest(http.MethodPost, "/app/login/github", nil)
	r.Header.Set("Origin", "https://evil.example.com")
	if rec := f.serve(r); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin start: %d", rec.Code)
	}
	if n := f.count("SELECT count(*) FROM users"); n != 0 {
		t.Errorf("users created: %d", n)
	}
}

func TestGitHubLoginOutsideAllowedOrganization(t *testing.T) {
	cases := map[string]struct {
		status  int
		want    int
		audited int
	}{
		"not a member": {http.StatusNotFound, http.StatusForbidden, 1},
		// Not documented for installation tokens: never let in.
		"redirect": {http.StatusFound, http.StatusBadGateway, 0},
		"error":    {http.StatusInternalServerError, http.StatusBadGateway, 0},
	}
	for name, c := range cases {
		f := newLoginFixture(t)
		f.gh.orgMember = c.status
		cookie, state := f.start()
		rec := f.callback(cookie, "code=the-code&state="+url.QueryEscape(state))
		if rec.Code != c.want || sessionCookieOf(rec) != nil {
			t.Errorf("%s: %d, want %d", name, rec.Code, c.want)
		}
		if n := f.count("SELECT count(*) FROM users"); n != 0 {
			t.Errorf("%s: user created", name)
		}
		if n := f.count("SELECT count(*) FROM audit_log WHERE action = 'session.login' AND outcome = 'denied' AND principal_id = 'github:583231'"); n != c.audited {
			t.Errorf("%s: denied entries %d, want %d", name, n, c.audited)
		}
	}
}

func TestGitHubLoginDisabledUser(t *testing.T) {
	f := newLoginFixture(t)
	f.admin.Exec(context.Background(), "INSERT INTO users (id, github_id, github_login, is_disabled) VALUES ('user-off', 583231, 'octocat', true)")
	c, state := f.start()
	rec := f.callback(c, "code=the-code&state="+url.QueryEscape(state))
	if rec.Code != http.StatusForbidden || sessionCookieOf(rec) != nil {
		t.Errorf("disabled user: %d", rec.Code)
	}
	if n := f.count("SELECT count(*) FROM sessions"); n != 0 {
		t.Errorf("sessions: %d", n)
	}
}

func TestLoginPageWithoutGitHub(t *testing.T) {
	f := newFixture(t)
	body := f.request(http.MethodGet, "/app/login", nil, nil, nil).Body.String()
	if strings.Contains(body, "/app/login/github") || !strings.Contains(body, "is not configured") {
		t.Errorf("login page without GitHub:\n%s", body)
	}
	if rec := f.request(http.MethodPost, "/app/login/github", nil, nil, map[string]string{"Origin": publicURL}); rec.Code != http.StatusNotFound {
		t.Errorf("start without GitHub: %d", rec.Code)
	}
}

// The sign-in form redirects to GitHub, and browsers apply form-action to
// that redirect: the login page allows GitHub's origin, and no other page
// does.
func TestLoginPageAllowsGitHubAsFormTarget(t *testing.T) {
	f := newLoginFixture(t)
	csp := f.serve(httptest.NewRequest(http.MethodGet, "/app/login", nil)).Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "form-action 'self' http://127.0.0.1:") || !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("login page CSP = %q", csp)
	}
	for _, path := range []string{"/app/", "/app/missing"} {
		if csp := f.serve(httptest.NewRequest(http.MethodGet, path, nil)).Header().Get("Content-Security-Policy"); csp != contentSecurityPolicy {
			t.Errorf("%s CSP = %q", path, csp)
		}
	}
}

// A known user who has left the allowed organizations loses their tokens
// and sessions when they try to sign in.
func TestGitHubLoginAfterLeavingOrganization(t *testing.T) {
	f := newLoginFixture(t)
	ctx := context.Background()
	f.admin.Exec(ctx, "INSERT INTO users (id, github_id, github_login) VALUES ('user-gone', 583231, 'octocat')")
	f.admin.Exec(ctx, "INSERT INTO api_tokens (id, token_sha256, owner_kind, owner_id, created_by, expires_at) VALUES ('at-1', sha256('t1'), 'user', 'user-gone', 'user-gone', now() + interval '1 day')")
	f.admin.Exec(ctx, "INSERT INTO sessions (id_sha256, user_id, csrf_secret, expires_at) VALUES (sha256('s'), 'user-gone', sha256('c'), now() + interval '1 hour')")
	f.gh.orgMember = http.StatusNotFound

	c, state := f.start()
	if rec := f.callback(c, "code=the-code&state="+url.QueryEscape(state)); rec.Code != http.StatusForbidden {
		t.Fatalf("callback: %d", rec.Code)
	}
	if n := f.count("SELECT count(*) FROM api_tokens WHERE revoked_at IS NULL"); n != 0 {
		t.Errorf("active tokens left: %d", n)
	}
	if n := f.count("SELECT count(*) FROM sessions"); n != 0 {
		t.Errorf("sessions left: %d", n)
	}
	if n := f.count("SELECT count(*) FROM audit_log WHERE principal_id = 'system' AND details->>'reason' = 'left_allowed_organization' AND action IN ('api_token.revoke', 'session.end_all')"); n != 2 {
		t.Errorf("audit entries: %d, want 2", n)
	}
	// The user row stays, not disabled, so that rejoining restores sign-in.
	if n := f.count("SELECT count(*) FROM users WHERE id = 'user-gone' AND NOT is_disabled"); n != 1 {
		t.Error("user row changed")
	}
}

// Teams that name a GitHub team but are not synchronized are reported.
func TestStaleTeamLinks(t *testing.T) {
	f := newLoginFixture(t)
	f.admin.Exec(context.Background(), "INSERT INTO teams (id, organization_id, name, github_org, github_team_slug, github_org_id, github_team_id) VALUES ('team-other-org', 'org-1', 'other', 'other-org', 'x', 3003, 401)")
	stale, err := StaleTeamLinks(context.Background(), f.admin, []githubapp.Org{{Login: "allowed-org", ID: 2002}})
	if err != nil || strings.Join(stale, ",") != "team-other-org,team-slug-only" {
		t.Errorf("stale = %q, %v", stale, err)
	}
}

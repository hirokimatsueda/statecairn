package githubapp

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

var testKey = func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}()

func pkcs1PEM(k *rsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})
}

func TestParsePrivateKey(t *testing.T) {
	pkcs8, err := x509.MarshalPKCS8PrivateKey(testKey)
	if err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string][]byte{
		"PKCS #1": pkcs1PEM(testKey),
		"PKCS #8": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}),
	} {
		if k, err := ParsePrivateKey(p); err != nil || !k.Equal(testKey) {
			t.Errorf("%s: %v", name, err)
		}
	}

	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecDER, _ := x509.MarshalPKCS8PrivateKey(ec)
	for name, p := range map[string][]byte{
		"not PEM":   []byte("not a key"),
		"1024 bits": pkcs1PEM(small),
		"ECDSA":     pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}),
		"garbage":   pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("x")}),
	} {
		if _, err := ParsePrivateKey(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// fakeGitHub answers the endpoints the App uses, the way GitHub documents
// them, and records what it was sent.
type fakeGitHub struct {
	t *testing.T

	mu             sync.Mutex
	tokensIssued   int
	installLookups int
	lastPerms      map[string]string
	lastRepos      []string
	expiresAt      string
	memberStatus   int    // answer of the membership check
	teamState      string // "" means 404
	now            func() time.Time
}

const installToken = "ghs_installation-token-value"

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != apiVersion || r.Header.Get("User-Agent") == "" {
		f.t.Errorf("%s %s: headers %v", r.Method, r.URL.Path, r.Header)
	}
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/orgs/example-org/installation":
		f.checkJWT(auth)
		f.installLookups++
		_, _ = io.WriteString(w, `{"id": 42, "account": {"login": "example-org", "id": 1001}}`)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/orgs/") && strings.HasSuffix(r.URL.Path, "/installation"):
		f.checkJWT(auth)
		http.NotFound(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
		f.checkJWT(auth)
		var body struct {
			Permissions  map[string]string `json:"permissions"`
			Repositories []string          `json:"repositories"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Error(err)
		}
		f.lastPerms, f.lastRepos = body.Permissions, body.Repositories
		f.tokensIssued++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": installToken, "expires_at": f.expiresAt, "permissions": body.Permissions})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/example-org/infra/installation":
		f.checkJWT(auth)
		_, _ = io.WriteString(w, `{"id": 42, "account": {"login": "example-org", "id": 1001}}`)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/example-org/missing/installation":
		f.checkJWT(auth)
		http.NotFound(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/example-org/infra":
		f.checkInstallToken(auth)
		_, _ = io.WriteString(w, `{"id": 555, "full_name": "example-org/infra", "private": true, "default_branch": "main"}`)
	case r.Method == http.MethodGet && r.URL.Path == "/orgs/example-org/members/octocat":
		f.checkInstallToken(auth)
		if f.memberStatus == http.StatusFound {
			w.Header().Set("Location", "https://api.github.com/orgs/example-org/public_members/octocat")
		}
		w.WriteHeader(f.memberStatus)
	case r.Method == http.MethodGet && r.URL.Path == "/orgs/example-org/teams/platform":
		f.checkInstallToken(auth)
		_, _ = io.WriteString(w, `{"id": 77, "slug": "platform", "name": "Platform"}`)
	case r.Method == http.MethodGet && r.URL.Path == "/orgs/example-org/teams/missing":
		f.checkInstallToken(auth)
		http.NotFound(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/organizations/1001/team/77/memberships/octocat":
		f.checkInstallToken(auth)
		if f.teamState == "" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"url": "https://api.github.com/x", "role": "member", "state": f.teamState})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

func (f *fakeGitHub) checkInstallToken(auth string) {
	if auth != installToken {
		f.t.Errorf("membership request sent %q, want the installation token", auth)
	}
}

// checkJWT verifies the JWT as GitHub would: RS256 with the App's key,
// iat in the past, exp at most 10 minutes ahead, iss the client ID.
func (f *fakeGitHub) checkJWT(token string) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		f.t.Errorf("JWT has %d parts", len(parts))
		return
	}
	enc := base64.RawURLEncoding
	var header map[string]string
	var claims struct {
		Iat, Exp int64
		Iss      string
	}
	h, _ := enc.DecodeString(parts[0])
	c, _ := enc.DecodeString(parts[1])
	sig, _ := enc.DecodeString(parts[2])
	if json.Unmarshal(h, &header) != nil || header["alg"] != "RS256" {
		f.t.Errorf("JWT header %s", h)
	}
	if json.Unmarshal(c, &claims) != nil {
		f.t.Errorf("JWT claims %s", c)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testKey.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		f.t.Errorf("JWT signature: %v", err)
	}
	now := f.now().Unix()
	if claims.Iss != "Iv1.client-id" || claims.Iat > now-30 || claims.Exp > now+600 || claims.Exp <= now {
		f.t.Errorf("JWT claims %+v (now %d)", claims, now)
	}
}

func newApp(t *testing.T) (*App, *fakeGitHub) {
	t.Helper()
	f := &fakeGitHub{t: t, now: time.Now, memberStatus: http.StatusNoContent, teamState: "active", expiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	app, err := New(Config{ClientID: "Iv1.client-id", PrivateKeyPEM: pkcs1PEM(testKey), BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return app, f
}

func TestInstallationToken(t *testing.T) {
	app, f := newApp(t)
	ctx := context.Background()

	tok, err := app.InstallationToken(ctx, testOrg, map[string]string{"members": "read"})
	if err != nil || tok != installToken {
		t.Fatalf("token %q, %v", tok, err)
	}
	if f.lastPerms["members"] != "read" || len(f.lastPerms) != 1 {
		t.Errorf("requested permissions %v", f.lastPerms)
	}
	// Reused while valid, and the installation is looked up once.
	if _, err := app.InstallationToken(ctx, testOrg, map[string]string{"members": "read"}); err != nil {
		t.Fatal(err)
	}
	if f.tokensIssued != 1 || f.installLookups != 1 {
		t.Errorf("tokens issued %d, installation lookups %d; want 1 and 1", f.tokensIssued, f.installLookups)
	}
	// Other permissions get their own token.
	if _, err := app.InstallationToken(ctx, testOrg, map[string]string{"checks": "write"}); err != nil {
		t.Fatal(err)
	}
	if f.tokensIssued != 2 {
		t.Errorf("tokens issued %d, want 2", f.tokensIssued)
	}
	// Five minutes before expiry a new token is made.
	later := func() time.Time { return time.Now().Add(56 * time.Minute) }
	app.now, f.now = later, later
	_, _ = app.InstallationToken(ctx, testOrg, map[string]string{"members": "read"})
	if f.tokensIssued != 3 {
		t.Errorf("tokens issued %d after near expiry, want 3", f.tokensIssued)
	}
	app.now, f.now = time.Now, time.Now

	// An expiry that is not RFC 3339 means no reuse.
	f.expiresAt = "soon"
	app2, _ := New(Config{ClientID: "Iv1.client-id", PrivateKeyPEM: pkcs1PEM(testKey), BaseURL: app.baseURL})
	for range 2 {
		if _, err := app2.InstallationToken(ctx, testOrg, map[string]string{"members": "read"}); err != nil {
			t.Fatal(err)
		}
	}
	if f.tokensIssued != 5 {
		t.Errorf("tokens issued %d, want 5", f.tokensIssued)
	}

	if _, err := app.InstallationToken(ctx, testOrg, nil); err == nil {
		t.Error("a token without permissions was issued")
	}
	var se *StatusError
	if _, err := app.InstallationToken(ctx, Org{Login: "not-installed", ID: 5}, map[string]string{"members": "read"}); !errors.As(err, &se) || se.Status != http.StatusNotFound {
		t.Errorf("not installed: %v", err)
	}
}

func TestIsOrgMember(t *testing.T) {
	app, f := newApp(t)
	ctx := context.Background()
	cases := []struct {
		status  int
		member  bool
		wantErr bool
	}{
		{http.StatusNoContent, true, false},
		{http.StatusNotFound, false, false},
		// Not documented for installation tokens: never "member".
		{http.StatusFound, false, true},
		{http.StatusForbidden, false, true},
		{http.StatusInternalServerError, false, true},
	}
	for _, c := range cases {
		f.memberStatus = c.status
		member, err := app.IsOrgMember(ctx, testOrg, "octocat")
		if member != c.member || (err != nil) != c.wantErr {
			t.Errorf("status %d: member=%v err=%v", c.status, member, err)
		}
		if err != nil && strings.Contains(err.Error(), installToken) {
			t.Errorf("error contains the token: %v", err)
		}
	}
}

func TestIsActiveTeamMember(t *testing.T) {
	app, f := newApp(t)
	for state, want := range map[string]bool{"active": true, "pending": false, "": false} {
		f.teamState = state
		got, err := app.IsActiveTeamMember(context.Background(), testOrg, 77, "octocat")
		if err != nil || got != want {
			t.Errorf("state %q: %v, %v; want %v", state, got, err, want)
		}
	}
}

func TestNamesAreChecked(t *testing.T) {
	app, _ := newApp(t)
	ctx := context.Background()
	for _, bad := range []string{"", ".", "..", "a/b", "a..b", "a%2Fb", "a b", "-x"} {
		if _, err := app.IsOrgMember(ctx, testOrg, bad); err == nil {
			t.Errorf("user %q accepted", bad)
		}
		if _, err := app.TeamBySlug(ctx, testOrg, bad); err == nil {
			t.Errorf("team %q accepted", bad)
		}
	}
}

func TestLargeResponseRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id": 1, "pad": "`+strings.Repeat("x", maxResponse)+`"}`)
	}))
	defer srv.Close()
	app, err := New(Config{ClientID: "Iv1.client-id", PrivateKeyPEM: pkcs1PEM(testKey), BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.installationID(context.Background(), testOrg); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("err = %v", err)
	}
}

var testOrg = Org{Login: "example-org", ID: 1001}

func TestParseOrg(t *testing.T) {
	if o, err := ParseOrg("example-org:1001"); err != nil || o != testOrg {
		t.Errorf("ParseOrg = %+v, %v", o, err)
	}
	for _, bad := range []string{"example-org", "example-org:", ":1001", "example-org:x", "example-org:0", "example-org:-1", "../x:1"} {
		if _, err := ParseOrg(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The installation must belong to the organization's numeric ID (R-13).
func TestInstallationOfAnotherAccount(t *testing.T) {
	app, f := newApp(t)
	if _, err := app.InstallationToken(context.Background(), Org{Login: "example-org", ID: 9999}, map[string]string{"members": "read"}); err == nil || !strings.Contains(err.Error(), "belongs to account 1001") {
		t.Errorf("err = %v", err)
	}
	if f.tokensIssued != 0 {
		t.Errorf("a token was issued for the wrong account")
	}
}

// A refused token request drops the cached installation and looks it up
// once more, as after the App was reinstalled (R-12).
func TestInstallationLookedUpAgain(t *testing.T) {
	refusals := 0
	lookups := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/example-org/installation":
			lookups++
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 40 + lookups, "account": map[string]any{"login": "example-org", "id": 1001}})
		case "/app/installations/41/access_tokens":
			refusals++
			w.WriteHeader(http.StatusNotFound)
		case "/app/installations/42/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_new", "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	app, err := New(Config{ClientID: "Iv1.client-id", PrivateKeyPEM: pkcs1PEM(testKey), BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := app.InstallationToken(context.Background(), testOrg, map[string]string{"members": "read"})
	if err != nil || tok != "ghs_new" || lookups != 2 || refusals != 1 {
		t.Errorf("token %q, %v; lookups %d, refusals %d", tok, err, lookups, refusals)
	}
}

func TestTeamBySlug(t *testing.T) {
	app, _ := newApp(t)
	team, err := app.TeamBySlug(context.Background(), testOrg, "platform")
	if err != nil || team != (Team{ID: 77, Slug: "platform", Name: "Platform"}) {
		t.Errorf("team %+v, %v", team, err)
	}
	if _, err := app.TeamBySlug(context.Background(), testOrg, "missing"); err == nil {
		t.Error("a missing team was found")
	}
}

// A cached installation is not reused for the same login with another ID.
func TestInstallationCacheKeepsTheID(t *testing.T) {
	app, _ := newApp(t)
	ctx := context.Background()
	if _, err := app.InstallationToken(ctx, testOrg, map[string]string{"members": "read"}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.InstallationToken(ctx, Org{Login: "example-org", ID: 9999}, map[string]string{"members": "read"}); err == nil {
		t.Error("the installation of 1001 was used for 9999")
	}
}

// A repository is looked up through the App's installation on it, with a
// token limited to its metadata.
func TestRepository(t *testing.T) {
	app, f := newApp(t)
	ctx := context.Background()
	inst, err := app.RepoInstallation(ctx, "example-org", "infra")
	if err != nil || inst != (Installation{ID: 42, AccountLogin: "example-org", AccountID: 1001}) {
		t.Fatalf("RepoInstallation = %+v, %v", inst, err)
	}
	r, err := app.Repository(ctx, inst.ID, "example-org", "infra")
	if err != nil || r != (Repository{ID: 555, FullName: "example-org/infra", DefaultBranch: "main"}) {
		t.Fatalf("Repository = %+v, %v", r, err)
	}
	if len(f.lastRepos) != 1 || f.lastRepos[0] != "infra" || len(f.lastPerms) != 1 || f.lastPerms["metadata"] != "read" {
		t.Errorf("token asked for %v %v", f.lastRepos, f.lastPerms)
	}
	var se *StatusError
	if _, err := app.RepoInstallation(ctx, "example-org", "missing"); !errors.As(err, &se) || se.Status != http.StatusNotFound {
		t.Errorf("not installed: %v", err)
	}
	if _, err := app.RepoInstallation(ctx, "example-org", "../x"); err == nil {
		t.Error("a bad name was sent")
	}
}

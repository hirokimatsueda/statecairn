package awsapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewPodIdentityEndpoint(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	cases := []struct {
		uri string
		ok  bool
	}{
		{"http://169.254.170.23/v1/credentials", true}, // the value EKS injects
		{"http://[fd00:ec2::23]/v1/credentials", true},
		{"http://169.254.170.23:2703/v1/credentials", true},
		{"http://127.0.0.1:8080/creds", true},
		{"http://[::1]/creds", true},
		{"", false},
		{"https://169.254.170.23/v1/credentials", false},
		{"http://localhost/creds", false},        // names are not resolved
		{"http://169.254.169.254/latest", false}, // IMDS
		{"http://169.254.170.2/v1/credentials", false},
		{"http://example.com/creds", false},
		{"http://user:pw@169.254.170.23/v1/credentials", false},
		{"http://169.254.170.23/v1/credentials?x=1", false},
		{"file:///etc/passwd", false},
	}
	for _, c := range cases {
		env := map[string]string{EnvCredentialsFullURI: c.uri, EnvAuthTokenFile: tok}
		_, err := NewPodIdentity(func(k string) string { return env[k] }, nil)
		if (err == nil) != c.ok {
			t.Errorf("%q: err = %v, want ok=%v", c.uri, err, c.ok)
		}
	}
	env := map[string]string{EnvCredentialsFullURI: "http://169.254.170.23/v1/credentials"}
	if _, err := NewPodIdentity(func(k string) string { return env[k] }, nil); err == nil {
		t.Error("missing token file variable accepted")
	}
}

// agent imitates the Pod Identity agent. The response format (AccessKeyId,
// SecretAccessKey, Token, RFC 3339 Expiration; errors as code and message)
// is the one the SDK's endpointcreds client reads.
type agent struct {
	t      *testing.T
	mu     sync.Mutex
	tokens []string
	status int
	body   string
}

func (a *agent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method != http.MethodGet || r.URL.Path != "/v1/credentials" {
		a.t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}
	a.tokens = append(a.tokens, r.Header.Get("Authorization"))
	w.Header().Set("Content-Type", "application/json")
	if a.status/100 == 3 {
		w.Header().Set("Location", "/v1/credentials?redirected=1")
	}
	w.WriteHeader(a.status)
	_, _ = w.Write([]byte(a.body))
}

func (a *agent) set(status int, body string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status, a.body = status, body
}

func (a *agent) sent() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.tokens...)
}

func credsJSON(exp time.Time) string {
	return `{"AccessKeyId":"ASIATEST","SecretAccessKey":"sk-test","Token":"tok-test","AccountId":"111122223333","Expiration":"` + exp.UTC().Format(time.RFC3339) + `"}`
}

func newTestPodIdentity(t *testing.T) (CredentialsProvider, *agent, string) {
	t.Helper()
	a := &agent{t: t, status: http.StatusOK}
	ts := httptest.NewServer(a)
	t.Cleanup(ts.Close)
	tok := filepath.Join(t.TempDir(), "eks-pod-identity-token")
	if err := os.WriteFile(tok, []byte("jwt-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{EnvCredentialsFullURI: ts.URL + "/v1/credentials", EnvAuthTokenFile: tok}
	p, err := NewPodIdentity(func(k string) string { return env[k] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p, a, tok
}

func TestPodIdentityFetchAndCache(t *testing.T) {
	p, a, _ := newTestPodIdentity(t)
	ctx := context.Background()
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	a.set(http.StatusOK, credsJSON(exp))

	c, err := p.Retrieve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The SDK's cache reports the expiry less the renewal window.
	if c.AccessKeyID != "ASIATEST" || c.SecretAccessKey != "sk-test" || c.SessionToken != "tok-test" ||
		c.Expires.After(exp) || c.Expires.Before(exp.Add(-credsRenewBefore)) {
		t.Fatalf("credentials = %+v", c)
	}
	// Reused while far from expiry.
	if _, err := p.Retrieve(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(a.sent()); n != 1 {
		t.Fatalf("agent called %d times, want 1", n)
	}
}

func TestPodIdentityRenewsAndRereadsToken(t *testing.T) {
	p, a, tok := newTestPodIdentity(t)
	ctx := context.Background()
	// Credentials inside the renewal window are fetched again on each use,
	// and the rotated token file is read again.
	a.set(http.StatusOK, credsJSON(time.Now().Add(credsRenewBefore-time.Minute)))
	if _, err := p.Retrieve(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tok, []byte("jwt-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Retrieve(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(a.sent(), ","); got != "jwt-1,jwt-2" {
		t.Fatalf("tokens sent = %s", got)
	}
}

func TestPodIdentityRejectsBadResponses(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		status int
		body   string
	}{
		"error status": {http.StatusBadRequest, `{"code":"AccessDenied","message":"m"}`},
		"not json":     {http.StatusOK, "SECRET-IN-BODY"},
		"no token": {http.StatusOK, `{"AccessKeyId":"A","SecretAccessKey":"SECRET-IN-BODY","Expiration":"` +
			now.Add(time.Hour).Format(time.RFC3339) + `"}`},
		"no expiration": {http.StatusOK, `{"AccessKeyId":"A","SecretAccessKey":"SECRET-IN-BODY","Token":"T"}`},
		"expired":       {http.StatusOK, credsJSON(now.Add(-time.Minute))},
		"redirect":      {http.StatusFound, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p, a, _ := newTestPodIdentity(t)
			a.set(c.status, c.body)
			_, err := p.Retrieve(context.Background())
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.Contains(err.Error(), "SECRET-IN-BODY") {
				t.Errorf("error echoes the response body: %v", err)
			}
		})
	}
}

func TestPodIdentityTokenFile(t *testing.T) {
	p, a, tok := newTestPodIdentity(t)
	a.set(http.StatusOK, credsJSON(time.Now().Add(time.Hour)))
	for name, content := range map[string]string{
		"empty":            "",
		"two lines":        "a\nb",
		"trailing newline": "jwt\n",
		"too large":        strings.Repeat("a", maxTokenFile+1),
	} {
		if err := os.WriteFile(tok, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Retrieve(context.Background()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := os.Remove(tok); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Retrieve(context.Background()); err == nil {
		t.Error("missing file accepted")
	}
	if sent := a.sent(); len(sent) != 0 {
		t.Errorf("agent called with a bad token: %v", sent)
	}
}

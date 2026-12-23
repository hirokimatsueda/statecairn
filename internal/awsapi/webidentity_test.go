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

// fakeSTS imitates STS AssumeRoleWithWebIdentity with the Query protocol:
// a form-encoded POST and an XML response whose elements are the ones the
// STS API reference lists (Credentials with AccessKeyId, SecretAccessKey,
// SessionToken and Expiration).
type fakeSTS struct {
	t      *testing.T
	mu     sync.Mutex
	forms  []map[string]string
	auth   []string
	status int
	body   string
}

func (f *fakeSTS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method != http.MethodPost {
		f.t.Errorf("unexpected method %s", r.Method)
	}
	if err := r.ParseForm(); err != nil {
		f.t.Errorf("parse form: %v", err)
	}
	form := map[string]string{}
	for k := range r.PostForm {
		form[k] = r.PostForm.Get(k)
	}
	f.forms = append(f.forms, form)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	w.Header().Set("Content-Type", "text/xml")
	if f.status/100 == 3 {
		w.Header().Set("Location", "/?redirected=1")
	}
	w.WriteHeader(f.status)
	_, _ = w.Write([]byte(f.body))
}

func (f *fakeSTS) set(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

func (f *fakeSTS) requests() ([]map[string]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]string(nil), f.forms...), append([]string(nil), f.auth...)
}

func stsXML(exp time.Time) string {
	return `<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleWithWebIdentityResult>
    <SubjectFromWebIdentityToken>system:serviceaccount:statecairn:statecairn-api</SubjectFromWebIdentityToken>
    <Audience>sts.amazonaws.com</Audience>
    <AssumedRoleUser>
      <Arn>arn:aws:sts::111122223333:assumed-role/sc-api/statecairn-api</Arn>
      <AssumedRoleId>AROATEST:statecairn-api</AssumedRoleId>
    </AssumedRoleUser>
    <Credentials>
      <SessionToken>tok-test</SessionToken>
      <SecretAccessKey>sk-test</SecretAccessKey>
      <Expiration>` + exp.UTC().Format(time.RFC3339) + `</Expiration>
      <AccessKeyId>ASIATEST</AccessKeyId>
    </Credentials>
  </AssumeRoleWithWebIdentityResult>
  <ResponseMetadata><RequestId>00000000-0000-0000-0000-000000000000</RequestId></ResponseMetadata>
</AssumeRoleWithWebIdentityResponse>`
}

const testRoleARN = "arn:aws:iam::111122223333:role/sc-api"

func newTestWebIdentity(t *testing.T) (CredentialsProvider, *fakeSTS, string) {
	t.Helper()
	f := &fakeSTS{t: t, status: http.StatusOK}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("jwt-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := newWebIdentity(webIdentityConfig{Region: "ap-northeast-1", RoleARN: testRoleARN, TokenFile: tok, endpoint: ts.URL})
	if err != nil {
		t.Fatal(err)
	}
	return p, f, tok
}

func TestWebIdentityExchangeAndCache(t *testing.T) {
	p, f, _ := newTestWebIdentity(t)
	ctx := context.Background()
	exp := time.Now().Add(time.Hour).Truncate(time.Second)
	f.set(http.StatusOK, stsXML(exp))

	c, err := p.Retrieve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessKeyID != "ASIATEST" || c.SecretAccessKey != "sk-test" || c.SessionToken != "tok-test" ||
		c.Expires.After(exp) || c.Expires.Before(exp.Add(-credsRenewBefore)) {
		t.Fatalf("credentials = %+v", c)
	}
	if _, err := p.Retrieve(ctx); err != nil {
		t.Fatal(err)
	}
	forms, auth := f.requests()
	if len(forms) != 1 {
		t.Fatalf("STS called %d times, want 1", len(forms))
	}
	want := map[string]string{
		"Action":           "AssumeRoleWithWebIdentity",
		"Version":          "2011-06-15",
		"RoleArn":          testRoleARN,
		"RoleSessionName":  defaultSessionName,
		"WebIdentityToken": "jwt-1",
	}
	for k, v := range want {
		if forms[0][k] != v {
			t.Errorf("%s = %q, want %q", k, forms[0][k], v)
		}
	}
	// The call is unsigned (STS API reference).
	if auth[0] != "" {
		t.Errorf("Authorization header sent: %q", auth[0])
	}
}

func TestWebIdentityRenewsAndRereadsToken(t *testing.T) {
	p, f, tok := newTestWebIdentity(t)
	ctx := context.Background()
	f.set(http.StatusOK, stsXML(time.Now().Add(credsRenewBefore-time.Minute)))
	if _, err := p.Retrieve(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tok, []byte("jwt-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Retrieve(ctx); err != nil {
		t.Fatal(err)
	}
	forms, _ := f.requests()
	var got []string
	for _, form := range forms {
		got = append(got, form["WebIdentityToken"])
	}
	if strings.Join(got, ",") != "jwt-1,jwt-2" {
		t.Fatalf("tokens sent = %v", got)
	}
}

func TestWebIdentityRejectsBadResponses(t *testing.T) {
	now := time.Now()
	cases := map[string]struct {
		status int
		body   string
	}{
		"access denied": {http.StatusForbidden, `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>SECRET-IN-BODY</Message></Error><RequestId>x</RequestId></ErrorResponse>`},
		"not xml":       {http.StatusOK, "SECRET-IN-BODY"},
		"expired":       {http.StatusOK, stsXML(now.Add(-time.Minute))},
		"no token": {http.StatusOK, strings.Replace(stsXML(now.Add(time.Hour)),
			"<SessionToken>tok-test</SessionToken>", "", 1)},
		"redirect": {http.StatusFound, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p, f, _ := newTestWebIdentity(t)
			f.set(c.status, c.body)
			_, err := p.Retrieve(context.Background())
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.Contains(err.Error(), "SECRET-IN-BODY") || strings.Contains(err.Error(), "jwt-1") {
				t.Errorf("error echoes the response or the token: %v", err)
			}
		})
	}
}

func TestWebIdentityTokenFile(t *testing.T) {
	p, f, tok := newTestWebIdentity(t)
	f.set(http.StatusOK, stsXML(time.Now().Add(time.Hour)))
	for name, content := range map[string]string{
		"empty":            "",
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
	if forms, _ := f.requests(); len(forms) != 0 {
		t.Errorf("STS called with a bad token file: %v", forms)
	}
}

func TestNewWebIdentityConfig(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	ok := webIdentityConfig{Region: "ap-northeast-1", RoleARN: testRoleARN, TokenFile: tok}
	if _, err := newWebIdentity(ok); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	withPath := ok
	withPath.RoleARN = "arn:aws:iam::111122223333:role/statecairn/sc-p-0123-plan"
	if _, err := newWebIdentity(withPath); err != nil {
		t.Errorf("role with a path: %v", err)
	}
	bad := map[string]func(*webIdentityConfig){
		"region":         func(c *webIdentityConfig) { c.Region = "tokyo" },
		"no role":        func(c *webIdentityConfig) { c.RoleARN = "" },
		"user ARN":       func(c *webIdentityConfig) { c.RoleARN = "arn:aws:iam::111122223333:user/u" },
		"short account":  func(c *webIdentityConfig) { c.RoleARN = "arn:aws:iam::1111:role/r" },
		"no token file":  func(c *webIdentityConfig) { c.TokenFile = "" },
		"relative token": func(c *webIdentityConfig) { c.TokenFile = "token" },
		"session name":   func(c *webIdentityConfig) { c.SessionName = "has space" },
		"short session":  func(c *webIdentityConfig) { c.SessionName = "a" },
	}
	for name, mut := range bad {
		c := ok
		mut(&c)
		if _, err := newWebIdentity(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNewCredentialsChooses(t *testing.T) {
	tok := filepath.Join(t.TempDir(), "token")
	pod := map[string]string{EnvCredentialsFullURI: "http://169.254.170.23/v1/credentials", EnvAuthTokenFile: tok}
	web := map[string]string{EnvRoleARN: testRoleARN, EnvWebIdentityTokenFile: tok}
	both := map[string]string{}
	for k, v := range pod {
		both[k] = v
	}
	for k, v := range web {
		both[k] = v
	}
	cases := []struct {
		name string
		env  map[string]string
		ok   bool
	}{
		{"pod identity", pod, true},
		{"web identity", web, true},
		{"both", both, false},
		{"none", map[string]string{}, false},
		{"web identity, role only", map[string]string{EnvRoleARN: testRoleARN}, false},
		{"pod identity, token only", map[string]string{EnvAuthTokenFile: tok}, false},
	}
	for _, c := range cases {
		_, err := NewCredentials(func(k string) string { return c.env[k] }, "ap-northeast-1", nil)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

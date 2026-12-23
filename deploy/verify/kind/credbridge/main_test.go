package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
)

var now = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

// bridge is a credbridge over files in a temporary directory, with its
// log in a buffer.
type bridge struct {
	creds, token string
	log          bytes.Buffer
	h            http.Handler
}

func newBridge(t *testing.T, creds string) *bridge {
	t.Helper()
	dir := t.TempDir()
	b := &bridge{creds: filepath.Join(dir, "credentials.json"), token: filepath.Join(dir, "token")}
	write(t, b.creds, creds)
	write(t, b.token, "shared-token")
	b.h = newHandler(b.creds, b.token, func() time.Time { return now }, slog.New(slog.NewJSONHandler(&b.log, nil)))
	return b
}

func write(t *testing.T, name, s string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (b *bridge) get(path, auth string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	b.h.ServeHTTP(rec, r)
	return rec
}

// stsJSON is the Credentials of aws sts assume-role, in the shape of the
// AWS CLI reference's example.
func stsJSON(exp string) string {
	return `{"AccessKeyId": "ASIAEXAMPLE", "SecretAccessKey": "secret-key-value", "SessionToken": "session-token-value", "Expiration": "` + exp + `"}` + "\n"
}

func TestServesTemporaryCredentials(t *testing.T) {
	// Both forms of an RFC 3339 time in UTC are accepted; the answer is in
	// UTC with Z.
	for _, exp := range []string{"2026-11-27T13:00:00Z", "2026-11-27T13:00:00+00:00", "2026-11-27T22:00:00+09:00"} {
		b := newBridge(t, stsJSON(exp))
		rec := b.get(path, "shared-token")
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %s", exp, rec.Code, rec.Body)
		}
		var got agentCredentials
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		want := agentCredentials{AccessKeyID: "ASIAEXAMPLE", SecretAccessKey: "secret-key-value", Token: "session-token-value", Expiration: "2026-11-27T13:00:00Z"}
		if got != want {
			t.Errorf("%s: %+v", exp, got)
		}
	}
}

// Every refusal answers code and message, and neither the log nor the
// message holds the credentials or the token.
func TestRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		creds, path, auth string
		status            int
	}{
		"no token":          {stsJSON("2026-11-27T13:00:00Z"), path, "", http.StatusUnauthorized},
		"wrong token":       {stsJSON("2026-11-27T13:00:00Z"), path, "shared-token-x", http.StatusUnauthorized},
		"token prefix":      {stsJSON("2026-11-27T13:00:00Z"), path, "shared", http.StatusUnauthorized},
		"other path":        {stsJSON("2026-11-27T13:00:00Z"), "/", "shared-token", http.StatusNotFound},
		"expired":           {stsJSON("2026-11-27T12:00:00Z"), path, "shared-token", http.StatusServiceUnavailable},
		"no session token":  {`{"AccessKeyId":"AKIAEXAMPLE","SecretAccessKey":"secret-key-value","Expiration":"2026-11-27T13:00:00Z"}`, path, "shared-token", http.StatusServiceUnavailable},
		"no expiration":     {`{"AccessKeyId":"ASIAEXAMPLE","SecretAccessKey":"secret-key-value","SessionToken":"session-token-value"}`, path, "shared-token", http.StatusServiceUnavailable},
		"bad expiration":    {stsJSON("2026-11-27 13:00:00"), path, "shared-token", http.StatusServiceUnavailable},
		"not json":          {"secret-key-value", path, "shared-token", http.StatusServiceUnavailable},
		"whole assume-role": {`{"Credentials":` + stsJSON("2026-11-27T13:00:00Z") + `}`, path, "shared-token", http.StatusServiceUnavailable},
	} {
		b := newBridge(t, c.creds)
		rec := b.get(c.path, c.auth)
		if rec.Code != c.status {
			t.Errorf("%s: %d, want %d", name, rec.Code, c.status)
		}
		var e agentError
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e.Code == "" || e.Message == "" {
			t.Errorf("%s: error body %q", name, rec.Body)
		}
		for _, secret := range []string{"secret-key-value", "session-token-value", "shared-token"} {
			if strings.Contains(rec.Body.String(), secret) || strings.Contains(b.log.String(), secret) {
				t.Errorf("%s: %q in the answer or the log", name, secret)
			}
		}
	}
	b := newBridge(t, stsJSON("2026-11-27T13:00:00Z"))
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.Header.Set("Authorization", "shared-token")
	rec := httptest.NewRecorder()
	b.h.ServeHTTP(rec, r)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", rec.Code)
	}
}

// A refreshed file is served from the next request on; a missing or
// empty token file refuses everything.
func TestRereadsFiles(t *testing.T) {
	b := newBridge(t, stsJSON("2026-11-27T12:00:00Z"))
	if rec := b.get(path, "shared-token"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expired: %d", rec.Code)
	}
	write(t, b.creds, stsJSON("2026-11-27T13:00:00Z"))
	if rec := b.get(path, "shared-token"); rec.Code != http.StatusOK {
		t.Fatalf("refreshed: %d", rec.Code)
	}
	write(t, b.token, "")
	if rec := b.get(path, ""); rec.Code != http.StatusInternalServerError {
		t.Errorf("empty token file: %d", rec.Code)
	}
	if err := os.Remove(b.token); err != nil {
		t.Fatal(err)
	}
	if rec := b.get(path, "shared-token"); rec.Code != http.StatusInternalServerError {
		t.Errorf("missing token file: %d", rec.Code)
	}
}

// The API's own Pod Identity client reads credentials from credbridge,
// sending the token from its token file.
func TestAPIClientReadsCredentials(t *testing.T) {
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	dir := t.TempDir()
	creds, token := filepath.Join(dir, "credentials.json"), filepath.Join(dir, "token")
	write(t, creds, stsJSON(exp.Format(time.RFC3339)))
	write(t, token, "shared-token")
	ts := httptest.NewServer(newHandler(creds, token, time.Now, slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil))))
	t.Cleanup(ts.Close)

	env := map[string]string{awsapi.EnvCredentialsFullURI: ts.URL + path, awsapi.EnvAuthTokenFile: token}
	p, err := awsapi.NewPodIdentity(func(k string) string { return env[k] }, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := p.Retrieve(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessKeyID != "ASIAEXAMPLE" || c.SecretAccessKey != "secret-key-value" || c.SessionToken != "session-token-value" {
		t.Errorf("credentials: %s", c.AccessKeyID)
	}
	// The API's cache reports the expiry a little early, so that it fetches
	// new credentials before these expire (awsapi credsRenewBefore).
	if !c.Expires.After(time.Now()) || c.Expires.After(exp) || c.Expires.Before(exp.Add(-10*time.Minute)) {
		t.Errorf("expires %v, credentials expire %v", c.Expires, exp)
	}
}

func TestCheckLoopback(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:2773": true, "[::1]:2773": true,
		"0.0.0.0:2773": false, ":2773": false, "localhost:2773": false, "10.0.0.1:2773": false, "127.0.0.1": false,
	} {
		if err := checkLoopback(addr); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
}

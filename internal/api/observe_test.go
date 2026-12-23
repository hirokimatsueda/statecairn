package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestClientIP(t *testing.T) {
	alb := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16")}
	two := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("172.16.0.0/12")}
	cases := []struct {
		name    string
		peer    string
		xff     []string
		trusted []netip.Prefix
		want    string
	}{
		{"no proxies trusted", "10.0.0.5:1234", []string{"198.51.100.1"}, nil, "10.0.0.5"},
		{"through the load balancer", "10.0.0.5:1234", []string{"198.51.100.1"}, alb, "198.51.100.1"},
		// A client can prepend anything; only the entries the trusted
		// proxies appended count.
		{"spoofed entry before the real one", "10.0.0.5:1234", []string{"203.0.113.9, 198.51.100.1"}, alb, "198.51.100.1"},
		// A request that does not come from a trusted proxy cannot claim
		// an address (R-14).
		{"direct request with the header", "198.51.100.66:1234", []string{"203.0.113.9"}, alb, "198.51.100.66"},
		{"two proxies", "10.0.0.5:1234", []string{"203.0.113.9, 198.51.100.1, 172.16.0.9"}, two, "198.51.100.1"},
		{"split over two headers", "10.0.0.5:1234", []string{"203.0.113.9", "198.51.100.1"}, alb, "198.51.100.1"},
		{"no header", "10.0.0.5:1234", nil, alb, "10.0.0.5"},
		{"only proxies", "10.0.0.5:1234", []string{"10.0.0.7"}, alb, "10.0.0.7"},
		{"not an address", "10.0.0.5:1234", []string{"evil"}, alb, "10.0.0.5"},
		{"garbage before a real entry", "10.0.0.5:1234", []string{"evil, 198.51.100.1"}, alb, "198.51.100.1"},
		{"IPv4-mapped", "10.0.0.5:1234", []string{"::ffff:198.51.100.1"}, alb, "198.51.100.1"},
		{"IPv6 peer", "[2001:db8::1]:443", nil, nil, "2001:db8::1"},
		{"IPv4-mapped peer", "[::ffff:10.0.0.5]:443", []string{"198.51.100.1"}, alb, "198.51.100.1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.peer
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := clientIP(r, c.trusted); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestRequestLog(t *testing.T) {
	var buf bytes.Buffer
	h := NewHandler(nil, Options{Logger: slog.New(slog.NewJSONHandler(&buf, nil)), TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}})

	r := httptest.NewRequest(http.MethodGet, "/api/v2/organizations/example-org/workspaces?filter%5Bsecret%5D=q-value", nil)
	r.RemoteAddr = "10.0.0.5:1234"
	// Malformed, so that no database is needed to reject it.
	r.Header.Set("Authorization", "Bearer sc1_"+strings.Repeat("x", 10))
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	r.Header.Set("Cookie", "__Host-sc_session=cookie-value")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)

	id := rec.Header().Get(RequestIDHeader)
	if len(id) != 16 {
		t.Errorf("%s = %q", RequestIDHeader, id)
	}
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("log is not one JSON line: %v\n%s", err, buf.String())
	}
	want := map[string]any{
		"msg": "request", "request_id": id, "method": "GET", "path": "/api/v2/organizations/example-org/workspaces",
		"status": 401.0, "client_ip": "198.51.100.7",
	}
	for k, v := range want {
		if line[k] != v {
			t.Errorf("%s = %v, want %v", k, line[k], v)
		}
	}
	for _, secret := range []string{"sc1_", "xxxx", "q-value", "cookie-value"} {
		if strings.Contains(buf.String(), secret) {
			t.Errorf("log contains %q: %s", secret, buf.String())
		}
	}
}

func TestRequestLogHidesCapabilityTokens(t *testing.T) {
	// The routes for capability URLs come in later PRs; the log must hide
	// the token whatever the router does with the path, including
	// malformed variants it only redirects.
	token := strings.Repeat("T0kEn", 9)
	for _, p := range []string{
		"/capability/v1/" + token,
		"/capability/v1/" + token + "/extra",
		"/capability//v1/" + token,
		"/capability/" + token,
	} {
		var buf bytes.Buffer
		h := NewHandler(nil, Options{Logger: slog.New(slog.NewJSONHandler(&buf, nil))})
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, p, nil))
		if strings.Contains(buf.String(), "T0kEn") {
			t.Errorf("%s: log contains the token: %s", p, buf.String())
		}
		// The top-level router redirects unclean paths before the log
		// middleware, so those leave no line at all.
		if buf.Len() > 0 && !strings.Contains(buf.String(), `"path":"/capability/REDACTED"`) {
			t.Errorf("%s: log = %s", p, buf.String())
		}
	}
}

func TestProbes(t *testing.T) {
	var buf bytes.Buffer
	ready := errors.New("database down")
	h := NewHandler(nil, Options{
		Logger: slog.New(slog.NewJSONHandler(&buf, nil)),
		Ready:  func(context.Context) error { return ready },
	})
	get := func(path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}
	if c := get("/healthz"); c != http.StatusNoContent {
		t.Errorf("healthz: %d", c)
	}
	if c := get("/readyz"); c != http.StatusServiceUnavailable {
		t.Errorf("readyz while not ready: %d", c)
	}
	ready = nil
	if c := get("/readyz"); c != http.StatusNoContent {
		t.Errorf("readyz: %d", c)
	}
	if strings.Contains(buf.String(), `"msg":"request"`) {
		t.Errorf("probes were logged as requests: %s", buf.String())
	}
}

// Audit entries carry the request ID returned to the client and the
// client address.
func TestAuditHasRequestSource(t *testing.T) {
	f := newFixture(t)
	f.handler = NewHandler(f.app, Options{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}})
	r := httptest.NewRequest(http.MethodGet, "/api/v2/organizations/example-org/entitlement-set", nil)
	r.Header.Set("Authorization", "Bearer "+f.outsider)
	r.Header.Set("X-Forwarded-For", "198.51.100.7")
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
	var id, ip string
	err := f.admin.QueryRow(context.Background(), "SELECT request_id, host(source_ip) FROM audit_log WHERE outcome = 'denied'").Scan(&id, &ip)
	if err != nil || id != rec.Header().Get(RequestIDHeader) || ip != "198.51.100.7" {
		t.Errorf("audit source = %q %q, %v; want %q 198.51.100.7", id, ip, err, rec.Header().Get(RequestIDHeader))
	}
}

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
)

// Discovery, ping and authentication failures need no database.

// GitHub's deliveries reach the webhook receiver without a bearer token;
// without a receiver the path is not served.
func TestWebhookRoute(t *testing.T) {
	reached := false
	hook := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached = true; w.WriteHeader(http.StatusNoContent) })
	rec := httptest.NewRecorder()
	NewHandler(nil, Options{Webhook: hook}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader("{}")))
	if !reached || rec.Code != http.StatusNoContent {
		t.Errorf("with a receiver: %d, reached %v", rec.Code, reached)
	}
	rec = httptest.NewRecorder()
	NewHandler(nil, Options{}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader("{}")))
	if rec.Code != http.StatusNotFound {
		t.Errorf("without a receiver: %d", rec.Code)
	}

	// A project App's path reaches the receiver with the App's name;
	// deeper paths do not.
	var name string
	hook = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name = r.PathValue("name")
		w.WriteHeader(http.StatusNoContent)
	})
	rec = httptest.NewRecorder()
	NewHandler(nil, Options{Webhook: hook}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/github/apps/team-a", strings.NewReader("{}")))
	if rec.Code != http.StatusNoContent || name != "team-a" {
		t.Errorf("a project App: %d, name %q", rec.Code, name)
	}
	for _, p := range []string{"/webhooks/github/apps/team-a/x", "/webhooks/github/apps/", "/webhooks/github/x"} {
		name = "unset"
		rec = httptest.NewRecorder()
		NewHandler(nil, Options{Webhook: hook}).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p, strings.NewReader("{}")))
		if rec.Code != http.StatusNotFound || name != "unset" {
			t.Errorf("%s: %d, reached with %q", p, rec.Code, name)
		}
	}
}

func TestDiscovery(t *testing.T) {
	rec := httptest.NewRecorder()
	NewHandler(nil, Options{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/terraform.json", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	var doc map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("body is not a JSON object of strings: %v", err)
	}
	want := map[string]string{"tfe.v2": "/api/v2/"}
	if len(doc) != len(want) || doc["tfe.v2"] != want["tfe.v2"] {
		t.Errorf("document = %v, want %v", doc, want)
	}
}

func TestPing(t *testing.T) {
	rec := httptest.NewRecorder()
	NewHandler(nil, Options{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/ping", nil))

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	if got := rec.Header().Get("TFP-API-Version"); got != APIVersion {
		t.Errorf("TFP-API-Version = %q, want %q", got, APIVersion)
	}
	if got := rec.Header().Values("TFP-AppName"); len(got) != 0 {
		t.Errorf("TFP-AppName must not be sent, got %q", got)
	}
	if b, _ := io.ReadAll(rec.Body); len(b) != 0 {
		t.Errorf("body = %q, want empty", b)
	}
}

// Every API route except ping needs a token, whether or not it exists, so
// that unauthenticated callers learn nothing about the routes.
func TestAPIRequiresToken(t *testing.T) {
	cases := []struct{ method, path string }{
		{http.MethodGet, "/api/v2/organizations/example-org/entitlement-set"},
		{http.MethodPost, "/api/v2/organizations/example-org/projects"},
		{http.MethodGet, "/api/v2/organizations/example-org/no-such-route"},
		{http.MethodGet, "/api/v2/"},
		{http.MethodPost, "/api/v2/ping"},
	}
	for _, c := range cases {
		for _, header := range []string{"", "Bearer not-a-token"} {
			rec := httptest.NewRecorder()
			r := httptest.NewRequest(c.method, c.path, nil)
			if header != "" {
				r.Header.Set("Authorization", header)
			}
			NewHandler(nil, Options{}).ServeHTTP(rec, r)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s (%q): status = %d, want 401", c.method, c.path, header, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != jsonapi.MediaType {
				t.Errorf("%s %s: Content-Type = %q", c.method, c.path, ct)
			}
		}
	}
}

// Paths outside the API keep the standard library's responses.
func TestNonAPIRoutes(t *testing.T) {
	cases := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodPost, "/.well-known/terraform.json", http.StatusMethodNotAllowed},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		NewHandler(nil, Options{}).ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("%s %s: status = %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
}

func trimmed(rec *httptest.ResponseRecorder) string { return strings.TrimSpace(rec.Body.String()) }

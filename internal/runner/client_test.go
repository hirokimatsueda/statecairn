package runner

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// apiServer is a TLS server standing in for the runner API, and a Client
// that trusts it.
func apiServer(t *testing.T, h http.HandlerFunc) (*Client, string) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	caFile, tokenFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "token")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(srv.URL, tokenFile, caFile)
	if err != nil {
		t.Fatal(err)
	}
	return c, tokenFile
}

func TestClient(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	c, tokenFile := apiServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		switch r.URL.Path {
		case Prefix + "/job":
			_ = json.NewEncoder(w).Encode(Job{RunID: "run-1", Phase: PlanPhase})
		case Prefix + "/state":
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var in map[string]string
			if json.NewDecoder(r.Body).Decode(&in) != nil || in["state"] != "e30=" || in["json_state"] != "W10=" {
				http.Error(w, "bad", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case Prefix + "/heartbeat":
			_, _ = io.WriteString(w, `{"cancel":true}`)
		case Prefix + "/result":
			http.Error(w, "the run is not in this phase", http.StatusConflict)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	ctx := context.Background()
	j, err := c.Job(ctx, "linux_amd64")
	if err != nil || j.RunID != "run-1" {
		t.Fatalf("Job = %+v, %v", j, err)
	}
	if _, ok, err := c.State(ctx); ok || err != nil {
		t.Errorf("State = %v, %v", ok, err)
	}
	if err := c.PutState(ctx, []byte("{}"), []byte("[]")); err != nil {
		t.Errorf("PutState: %v", err)
	}
	if cancel, err := c.Heartbeat(ctx); !cancel || err != nil {
		t.Errorf("Heartbeat = %v, %v", cancel, err)
	}
	// The token is read again for every request (it is renewed in place).
	if err := os.WriteFile(tokenFile, []byte("token-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.AppendLog(ctx, 3, []byte("line\n")); err != nil {
		t.Errorf("AppendLog: %v", err)
	}
	// A refusal is not retried, and its message is not passed on.
	err = c.Result(ctx, Result{Succeeded: true})
	if err == nil || strings.Contains(err.Error(), "phase") || !strings.Contains(err.Error(), "409") {
		t.Errorf("Result: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"GET " + Prefix + "/job?os_arch=linux_amd64 Bearer token-1",
		"GET " + Prefix + "/state Bearer token-1",
		"POST " + Prefix + "/state Bearer token-1",
		"POST " + Prefix + "/heartbeat Bearer token-1",
		"POST " + Prefix + "/logs?seq=3 Bearer token-2",
		"POST " + Prefix + "/result Bearer token-2",
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s", strings.Join(seen, "\n"))
	}
}

func TestNewClientRefuses(t *testing.T) {
	for _, base := range []string{"http://runner-api.example.com", "https://", "https://u:p@runner-api.example.com", "https://runner-api.example.com/?x=1"} {
		if _, err := NewClient(base, "/token", ""); err == nil {
			t.Errorf("%s accepted", base)
		}
	}
	if _, err := NewClient("https://runner-api.example.com", "", ""); err == nil {
		t.Error("no token file accepted")
	}
	// A server the client does not trust is refused.
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(srv.URL, token, "")
	if err != nil {
		t.Fatal(err)
	}
	c.busyWait = time.Millisecond
	if _, err := c.Job(context.Background(), "linux_amd64"); err == nil {
		t.Error("an untrusted server was accepted")
	}
}

// With a CA file, the API is trusted by that CA alone, while the terraform
// download also trusts the system's CAs.
func TestClientTrust(t *testing.T) {
	c, _ := apiServer(t, func(w http.ResponseWriter, _ *http.Request) {})
	system, err := x509.SystemCertPool()
	if err != nil {
		t.Skip("no system CA pool")
	}
	api := c.http.Transport.(*http.Transport).TLSClientConfig.RootCAs
	if api.Equal(system) {
		t.Error("the API is trusted by the system's CAs")
	}
	if c.TLSConfig().RootCAs.Equal(api) {
		t.Error("the download trusts only the API's CA")
	}
}

// A busy API (503) is tried again; other refusals are not.
func TestClientRetriesBusy(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	c, _ := apiServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if r.URL.Path == Prefix+"/config" && calls < 3 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == Prefix+"/plan-file" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "archive")
	})
	c.busyWait = time.Millisecond
	if b, err := c.Config(context.Background()); err != nil || string(b) != "archive" || calls != 3 {
		t.Errorf("Config = %q, %v after %d calls", b, err, calls)
	}
	calls = 0
	if _, err := c.PlanFile(context.Background()); err == nil || calls != 1 {
		t.Errorf("PlanFile: %v after %d calls", err, calls)
	}
}

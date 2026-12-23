package githubapp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// issuers wraps a fake GitHub and records the JWT issuer (the App's client
// ID) of each installation token request.
type issuers struct {
	next http.Handler
	mu   sync.Mutex
	iss  []string
}

func (i *issuers) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/access_tokens") {
		parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
		var claims struct {
			Iss string `json:"iss"`
		}
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			_ = json.Unmarshal(b, &claims)
		}
		i.mu.Lock()
		i.iss = append(i.iss, claims.Iss)
		i.mu.Unlock()
	}
	i.next.ServeHTTP(w, r)
}

// Each installation is called as the App it belongs to; the main App never
// speaks for a project App's installation.
func TestRegistry(t *testing.T) {
	f := &fakeRepoAPI{t: t}
	rec := &issuers{next: f}
	f.srv = httptest.NewServer(rec)
	t.Cleanup(f.srv.Close)
	main, err := New(Config{ClientID: "Iv23.main", PrivateKeyPEM: pkcs1PEM(testKey), BaseURL: f.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	apps, err := ParseProjectApps(twoApps(t), Config{BaseURL: f.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	owner := map[int64]string{9: "team-a", 10: "", 11: "team-gone"}
	var lookups int
	r, err := NewRegistry(main, apps, func(_ context.Context, installation int64) (string, error) {
		lookups++
		name, ok := owner[installation]
		if !ok {
			return "", errors.New("not recorded")
		}
		return name, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if _, err := r.CreateCheckRun(ctx, infra, CheckRun{Name: "statecairn", HeadSHA: headSHA, Status: "queued"}); err != nil {
		t.Fatal(err)
	}
	if err := r.UpdateCheckRun(ctx, infra, 4242, CheckRun{Status: "in_progress"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(rec.iss, ",") != "Iv23.team-a" || lookups != 1 {
		t.Errorf("issuers %v, %d lookups; want the project App's once (tokens and Apps are cached)", rec.iss, lookups)
	}
	a, _ := apps.Lookup("team-a")
	if got, err := r.For(ctx, 9); err != nil || got != a.App() {
		t.Errorf("installation 9: %v", err)
	}
	if got, err := r.For(ctx, 10); err != nil || got != main {
		t.Errorf("installation 10: %v, want the main App", err)
	}
	if _, err := r.For(ctx, 11); err == nil || !strings.Contains(err.Error(), "not in the project Apps file") {
		t.Errorf("an App missing from the file: %v", err)
	}
	if _, err := r.For(ctx, 12); err == nil || !strings.Contains(err.Error(), "not recorded") {
		t.Errorf("an unknown installation: %v", err)
	}
	// Without a project Apps file, only the main App's installations work.
	bare, _ := NewRegistry(main, nil, func(context.Context, int64) (string, error) { return "team-a", nil })
	if _, err := bare.For(ctx, 9); err == nil {
		t.Error("a project App's installation without the file")
	}
	if _, err := NewRegistry(nil, apps, r.lookup); err == nil {
		t.Error("a registry without the main App")
	}
}

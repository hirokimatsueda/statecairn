package capability_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/capability"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

func TestIssueAndRedeem(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()

	token, err := capability.Issue(ctx, app, capability.StateUpload, "sv-a", 10*time.Minute, "usr-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(token) != 43 || strings.ContainsAny(token, "+/=") {
		t.Fatalf("token %q is not 32 bytes of unpadded base64url", token)
	}
	if got := capability.Path(token); got != "/capability/v1/"+token {
		t.Errorf("Path = %q", got)
	}

	// Only the SHA-256 is stored.
	var stored []byte
	var kind, target, createdFor string
	var single bool
	if err := admin.QueryRow(ctx, `SELECT token_sha256, kind, target_id, single_use, created_for FROM capability_tokens`).
		Scan(&stored, &kind, &target, &single, &createdFor); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(token))
	if string(stored) != string(sum[:]) || kind != "state_upload" || target != "sv-a" || !single || createdFor != "usr-1" {
		t.Errorf("row = %x %s %s %v %s", stored, kind, target, single, createdFor)
	}

	g, err := capability.Redeem(ctx, app, token, capability.StateUpload)
	if err != nil {
		t.Fatal(err)
	}
	if g != (capability.Grant{Kind: capability.StateUpload, Target: "sv-a", CreatedFor: "usr-1"}) {
		t.Errorf("grant = %+v", g)
	}
	// Upload tokens work once.
	if _, err := capability.Redeem(ctx, app, token, capability.StateUpload); !errors.Is(err, capability.ErrInvalid) {
		t.Errorf("second use: err = %v", err)
	}
}

func TestMultiUseKinds(t *testing.T) {
	_, app := dbtest.Migrated(t)
	ctx := context.Background()
	for _, k := range []capability.Kind{capability.LogRead, capability.StateDownload} {
		token, err := capability.Issue(ctx, app, k, "plan-a", time.Minute, "usr-1")
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if _, err := capability.Redeem(ctx, app, token, k); err != nil {
				t.Fatalf("%s use %d: %v", k, i, err)
			}
		}
	}
}

func TestBoundToKindAndTarget(t *testing.T) {
	_, app := dbtest.Migrated(t)
	ctx := context.Background()
	a, err := capability.Issue(ctx, app, capability.StateUpload, "sv-a", time.Minute, "usr-1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := capability.Issue(ctx, app, capability.JSONStateUpload, "sv-b", time.Minute, "usr-1")
	if err != nil {
		t.Fatal(err)
	}
	// A token of another kind is refused and not used up.
	for _, k := range []capability.Kind{capability.JSONStateUpload, capability.ConfigUpload, capability.StateDownload, capability.LogRead} {
		if _, err := capability.Redeem(ctx, app, a, k); !errors.Is(err, capability.ErrInvalid) {
			t.Errorf("state_upload token redeemed as %s: %v", k, err)
		}
	}
	// Each token grants its own target only: the target comes from the
	// token, never from the request.
	ga, err := capability.Redeem(ctx, app, a, capability.StateUpload, capability.JSONStateUpload)
	if err != nil || ga.Target != "sv-a" || ga.Kind != capability.StateUpload {
		t.Fatalf("a: %+v, %v", ga, err)
	}
	gb, err := capability.Redeem(ctx, app, b, capability.StateUpload, capability.JSONStateUpload)
	if err != nil || gb.Target != "sv-b" || gb.Kind != capability.JSONStateUpload {
		t.Fatalf("b: %+v, %v", gb, err)
	}
}

func TestExpired(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()
	token, err := capability.Issue(ctx, app, capability.LogRead, "plan-a", time.Minute, "usr-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE capability_tokens SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if _, err := capability.Redeem(ctx, app, token, capability.LogRead); !errors.Is(err, capability.ErrInvalid) {
		t.Errorf("expired token: err = %v", err)
	}
	// Issuing another token removes the expired one.
	if _, err := capability.Issue(ctx, app, capability.LogRead, "plan-b", time.Minute, "usr-1"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM capability_tokens WHERE expires_at <= now()`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d expired tokens left", n)
	}
}

func TestSingleUseUnderConcurrency(t *testing.T) {
	_, app := dbtest.Migrated(t)
	ctx := context.Background()
	token, err := capability.Issue(ctx, app, capability.ConfigUpload, "cv-a", time.Minute, "usr-1")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := capability.Redeem(ctx, app, token, capability.ConfigUpload)
			if err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			} else if !errors.Is(err, capability.ErrInvalid) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Errorf("%d of 10 concurrent redeems succeeded, want 1", ok)
	}
}

func TestRejectsBeforeDatabase(t *testing.T) {
	// Malformed tokens and bad arguments are refused without a query; a
	// nil database would panic if one were made.
	ctx := context.Background()
	good := strings.Repeat("A", 43)
	for _, tok := range []string{"", "short", good + "A", strings.Repeat("A", 42) + "=", strings.Repeat("A", 42) + "/", strings.Repeat("A", 42) + "+"} {
		if _, err := capability.Redeem(ctx, nil, tok, capability.StateUpload); !errors.Is(err, capability.ErrInvalid) {
			t.Errorf("Redeem(%q) = %v", tok, err)
		}
	}
	if _, err := capability.Redeem(ctx, nil, good); !errors.Is(err, capability.ErrInvalid) {
		t.Errorf("Redeem without kinds = %v", err)
	}
	bad := []struct {
		kind     capability.Kind
		target   string
		lifetime time.Duration
		by       string
	}{
		{"other", "sv-a", time.Minute, "usr-1"},
		{capability.StateUpload, "", time.Minute, "usr-1"},
		{capability.StateUpload, "sv-a", 0, "usr-1"},
		{capability.StateUpload, "sv-a", -time.Second, "usr-1"},
		{capability.StateUpload, "sv-a", capability.MaxLifetime + time.Second, "usr-1"},
		{capability.StateUpload, "sv-a", time.Minute, ""},
	}
	for _, b := range bad {
		if _, err := capability.Issue(ctx, nil, b.kind, b.target, b.lifetime, b.by); err == nil {
			t.Errorf("Issue(%+v) accepted", b)
		}
	}
}

func TestRedactPath(t *testing.T) {
	for in, want := range map[string]string{
		"/capability/v1/abc":         "/capability/REDACTED",
		"/capability//v1/abc":        "/capability/REDACTED",
		"/capability/":               "/capability/REDACTED",
		"/capability":                "/capability",
		"/api/v2/workspaces/ws-a":    "/api/v2/workspaces/ws-a",
		"/api/v2/capability/v1/abc":  "/api/v2/capability/v1/abc",
		"/Capability/v1/not-a-route": "/Capability/v1/not-a-route",
	} {
		if got := capability.RedactPath(in); got != want {
			t.Errorf("RedactPath(%q) = %q, want %q", in, got, want)
		}
	}
}

package ui

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
)

func TestLimiter(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := newLimiter(3, time.Minute)
	l.now = func() time.Time { return now }

	for i := range 3 {
		if ok, _ := l.allow("a"); !ok {
			t.Fatalf("attempt %d refused", i+1)
		}
	}
	ok, wait := l.allow("a")
	if ok || wait <= 0 || wait > time.Minute {
		t.Errorf("4th attempt: %v, wait %s", ok, wait)
	}
	// Other keys have their own bucket.
	if ok, _ := l.allow("b"); !ok {
		t.Error("another address was refused")
	}
	// One token comes back per interval, up to the burst.
	now = now.Add(time.Minute)
	if ok, _ := l.allow("a"); !ok {
		t.Error("refused after the interval")
	}
	if ok, _ := l.allow("a"); ok {
		t.Error("more than one token came back")
	}
	now = now.Add(time.Hour)
	for i := range 3 {
		if ok, _ := l.allow("a"); !ok {
			t.Errorf("after an hour, attempt %d refused", i+1)
		}
	}
	if ok, _ := l.allow("a"); ok {
		t.Error("the bucket grew beyond the burst")
	}
}

func TestLimiterMemoryIsBounded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	l := newLimiter(1, time.Minute)
	l.now = func() time.Time { return now }
	for i := range limiterMaxKeys + 500 {
		l.allow(strconv.Itoa(i))
	}
	if len(l.buckets) > limiterMaxKeys {
		t.Errorf("%d buckets kept", len(l.buckets))
	}
	// Pruning forgets the buckets that have refilled, and keeps the rest.
	now = now.Add(time.Hour)
	l.allow("busy")
	l.prune(now)
	if _, ok := l.buckets["busy"]; !ok || len(l.buckets) != 1 {
		t.Errorf("%d buckets after pruning; busy kept: %v", len(l.buckets), ok)
	}
}

// Sign-in attempts beyond the burst get 429, per client address as the
// API layer determined it.
func TestLoginIsRateLimited(t *testing.T) {
	f := newLoginFixture(t)
	start := func(ip string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/app/login/github", nil)
		r.Header.Set("Origin", publicURL)
		r = r.WithContext(audit.WithSource(r.Context(), "", ip))
		return f.serve(r)
	}
	for i := range loginBurst {
		if rec := start("198.51.100.1"); rec.Code != http.StatusSeeOther {
			t.Fatalf("attempt %d: %d", i+1, rec.Code)
		}
	}
	rec := start("198.51.100.1")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("over the limit: %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	// The callback shares the limit.
	cb := httptest.NewRequest(http.MethodGet, "/app/login/callback?code=x&state=y", nil)
	cb = cb.WithContext(audit.WithSource(cb.Context(), "", "198.51.100.1"))
	if rec := f.serve(cb); rec.Code != http.StatusTooManyRequests {
		t.Errorf("callback over the limit: %d", rec.Code)
	}
	if rec := start("198.51.100.2"); rec.Code != http.StatusSeeOther {
		t.Errorf("another address: %d", rec.Code)
	}
	// Other pages are not limited here.
	if rec := f.serve(httptest.NewRequest(http.MethodGet, "/app/login", nil)); rec.Code != http.StatusOK {
		t.Errorf("login page: %d", rec.Code)
	}
}

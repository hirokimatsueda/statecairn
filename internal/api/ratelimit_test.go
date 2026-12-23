package api

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
)

// A principal over the limit is refused before its run variables are
// sealed: no KMS call is spent on a creation that will be refused.
func TestRateLimitBeforeSealing(t *testing.T) {
	f := newFixture(t)
	wsID, _ := f.stateWorkspace("write")
	cv := f.uploadedCV(wsID, false, false)
	q, err := queue.New(f.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		t.Fatal(err)
	}
	kms := fakeaws.NewKMS()
	secrets, err := envelope.New(kms, fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	f.handler = NewHandler(f.app, Options{PublicURL: testPublicURL, Queue: q, Secrets: secrets, CreateLimits: CreateLimits{Runs: 1, ConfigVersions: 10}})
	withVar := cliApply + `,"variables":[{"key":"a","value":"\"x\""}]`
	if rec := f.createRun(f.dev, wsID, cv, withVar); rec.Code != http.StatusCreated {
		t.Fatalf("first: %d %s", rec.Code, rec.Body)
	}
	before, _ := kms.Calls()
	if rec := f.createRun(f.dev, wsID, cv, withVar); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second: %d %s", rec.Code, rec.Body)
	}
	if after, _ := kms.Calls(); after != before {
		t.Errorf("KMS was called for a refused creation: %d -> %d", before, after)
	}
}

// withCreateLimits gives the fixture's handler configuration storage, a
// queue with a test executor and lim.
func (f *fixture) withCreateLimits(lim CreateLimits) {
	f.t.Helper()
	_, _, store := f.withConfigStorage(configarchive.Limits{})
	q, err := queue.New(f.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = NewHandler(f.app, Options{PublicURL: testPublicURL, States: store, Queue: q, CreateLimits: lim})
}

func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// checkRefused checks a 429 and the headers the CLI's client reads.
func checkRefused(t *testing.T, code int, h http.Header, minWait, maxWait int) {
	t.Helper()
	if code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", code)
	}
	after, err := strconv.Atoi(h.Get("Retry-After"))
	if err != nil || after < minWait || after > maxWait {
		t.Errorf("Retry-After %q, want %d to %d", h.Get("Retry-After"), minWait, maxWait)
	}
	reset, err := strconv.ParseFloat(h.Get("X-RateLimit-Reset"), 64)
	if err != nil || reset != float64(after) {
		t.Errorf("X-RateLimit-Reset %q, want %d as a number", h.Get("X-RateLimit-Reset"), after)
	}
}

// A principal's creations past the limit within a minute are refused with
// 429, audited as denied and leave no row; other principals go on, and
// places free as rows leave the window.
func TestCreateRateLimit(t *testing.T) {
	f := newFixture(t)
	f.withCreateLimits(CreateLimits{Runs: 2, ConfigVersions: 3})
	wsID, base := f.stateWorkspace("write")

	for i := range 3 {
		if rec := f.do(http.MethodPost, base+"/configuration-versions", f.dev, cvBody(cvSpeculative)); rec.Code != http.StatusCreated {
			t.Fatalf("configuration version %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	rec := f.do(http.MethodPost, base+"/configuration-versions", f.dev, cvBody(cvSpeculative))
	checkRefused(t, rec.Code, rec.Header(), 59, 60)
	if n := f.count(`SELECT count(*) FROM configuration_versions WHERE created_by = 'team-dev'`); n != 3 {
		t.Errorf("%d configuration versions, want 3", n)
	}
	if n := f.deniedCount("configuration_version.create"); n != 1 {
		t.Errorf("%d denied creations audited, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'configuration_version.create' AND outcome = 'denied'
  AND target_id = $1 AND details->>'reason' = 'rate_limited'`, wsID); n != 1 {
		t.Errorf("the denial is not recorded as rate_limited on the workspace")
	}
	// Another principal is not limited by the first.
	if rec := f.do(http.MethodPost, base+"/configuration-versions", f.owner, cvBody(cvSpeculative)); rec.Code != http.StatusCreated {
		t.Errorf("owner: %d %s", rec.Code, rec.Body)
	}

	// Runs are counted apart from configuration versions; a configuration
	// version made by someone else does not count for the caller.
	cvID := f.uploadedCV(wsID, true, false)
	for i := range 2 {
		if rec := f.createRun(f.dev, wsID, cvID, `"refresh":true`); rec.Code != http.StatusCreated {
			t.Fatalf("run %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	// The wait is until the oldest run leaves the window.
	f.exec(`UPDATE runs SET created_at = now() - interval '50 seconds' WHERE id = (SELECT id FROM runs WHERE created_by = 'team-dev' ORDER BY created_at LIMIT 1)`)
	rec = f.createRun(f.dev, wsID, cvID, `"refresh":true`)
	checkRefused(t, rec.Code, rec.Header(), 9, 10)
	if n := f.deniedCount("run.create"); n != 1 {
		t.Errorf("%d denied runs audited, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM runs WHERE created_by = 'team-dev'`); n != 2 {
		t.Errorf("%d runs, want 2", n)
	}

	// A run older than a minute frees its place.
	f.exec(`UPDATE runs SET created_at = now() - interval '61 seconds' WHERE created_by = 'team-dev' AND created_at < now() - interval '40 seconds'`)
	if rec := f.createRun(f.dev, wsID, cvID, `"refresh":true`); rec.Code != http.StatusCreated {
		t.Errorf("after the window: %d %s", rec.Code, rec.Body)
	}
	if rec := f.createRun(f.dev, wsID, cvID, `"refresh":true`); rec.Code != http.StatusTooManyRequests {
		t.Errorf("past the limit again: %d", rec.Code)
	}

	// A refused request without permission is answered as before: the
	// limit is checked after authorization.
	if rec := f.do(http.MethodPost, base+"/configuration-versions", f.outsider, cvBody(cvSpeculative)); rec.Code != http.StatusNotFound {
		t.Errorf("outsider: %d", rec.Code)
	}
}

// Requests of one principal at once never create more than the limit.
func TestCreateRateLimitConcurrent(t *testing.T) {
	f := newFixture(t)
	f.withCreateLimits(CreateLimits{ConfigVersions: 3})
	_, base := f.stateWorkspace("write")
	codes := make(chan int, 12)
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- f.do(http.MethodPost, base+"/configuration-versions", f.dev, cvBody(cvSpeculative)).Code
		}()
	}
	wg.Wait()
	close(codes)
	created, refused := 0, 0
	for c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusTooManyRequests:
			refused++
		default:
			t.Errorf("status %d", c)
		}
	}
	if created != 3 || refused != 9 {
		t.Errorf("%d created, %d refused; want 3 and 9", created, refused)
	}
}

// A negative limit disables it.
func TestCreateRateLimitDisabled(t *testing.T) {
	f := newFixture(t)
	f.withCreateLimits(CreateLimits{ConfigVersions: -1})
	_, base := f.stateWorkspace("write")
	for i := range DefaultConfigVersionsPerMinute + 1 {
		if rec := f.do(http.MethodPost, base+"/configuration-versions", f.dev, cvBody(cvSpeculative)); rec.Code != http.StatusCreated {
			t.Fatalf("configuration version %d: %d %s", i, rec.Code, rec.Body)
		}
	}
}

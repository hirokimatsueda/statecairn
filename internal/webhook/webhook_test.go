package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The test vector of GitHub's "Validating webhook deliveries".
func TestVerify(t *testing.T) {
	secret, body := []byte("It's a Secret to Everybody"), []byte("Hello, World!")
	const sig = "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17"
	if !Verify(secret, body, sig) {
		t.Error("the documented test vector does not verify")
	}
	for name, c := range map[string]struct {
		body []byte
		sig  string
	}{
		"tampered body":  {[]byte("Hello, World?"), sig},
		"no header":      {body, ""},
		"sha1 only":      {body, "sha1=01dc10d0c83e72ed246219cdd91669667fe2ca59"},
		"upper case tag": {body, "SHA256=" + sig[7:]},
		"short":          {body, sig[:len(sig)-2]},
		"not hex":        {body, "sha256=" + strings.Repeat("z", 64)},
	} {
		if Verify(secret, c.body, c.sig) {
			t.Errorf("%s verifies", name)
		}
	}
	if Verify([]byte("another secret"), body, sig) {
		t.Error("another secret verifies")
	}
}

type fixture struct {
	t     *testing.T
	admin *pgx.Conn
	app   *pgxpool.Pool
	h     *Handler
	org   string
	ws    string
}

const secret = "webhook-secret"

func newFixture(t *testing.T) *fixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(context.Background(), app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, admin: admin, app: app, h: &Handler{DB: app, Secret: []byte(secret)}, org: boot.OrganizationID, ws: id.New("ws")}
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, f.ws, f.org, boot.ProjectID)
	f.sql(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (11, 'example', 21)`)
	f.sql(`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ($1, 11, 31, 'example/infra', 'main')`, f.ws)
	return f
}

func (f *fixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func sign(body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// deliver posts body as event with delivery ID, signed unless sig is set.
func (f *fixture) deliver(event, delivery, body string, sig ...string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-GitHub-Event", event)
	r.Header.Set("X-GitHub-Delivery", delivery)
	s := sign(body)
	if len(sig) > 0 {
		s = sig[0]
	}
	if s != "" {
		r.Header.Set("X-Hub-Signature-256", s)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

// A pull_request payload as GitHub sends it, with fields that are not kept.
func prBody(action string, installation, repo int64) string {
	return `{"action":"` + action + `","number":7,"installation":{"id":` + itoa64(installation) + `},` +
		`"repository":{"id":` + itoa64(repo) + `,"full_name":"example/infra"},"sender":{"id":41,"login":"octo"},` +
		`"pull_request":{"title":"secret title","body":"secret body","head":{"sha":"aaaa","ref":"feature","repo":{"id":` + itoa64(repo) + `,"fork":false}},` +
		`"base":{"ref":"main","repo":{"id":` + itoa64(repo) + `}}}}`
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// A verified event of a mapped repository is queued once with only the
// kept fields; a redelivery and anything else are taken without a queue
// entry.
func TestReceive(t *testing.T) {
	f := newFixture(t)
	rec := f.deliver("pull_request", "d-1", prBody("opened", 11, 31))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("pull_request: %d %s", rec.Code, rec.Body)
	}
	var doc string
	if err := f.admin.QueryRow(context.Background(), `SELECT payload::text FROM github_events WHERE delivery_id = 'd-1'`).Scan(&doc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(doc, "secret") || !strings.Contains(doc, `"head_sha": "aaaa"`) || !strings.Contains(doc, `"head_repo_id": 31`) {
		t.Errorf("stored payload: %s", doc)
	}
	if f.count(`SELECT count(*) FROM audit_log WHERE action = 'github.webhook' AND target_id = 'd-1' AND organization_id = $1`, f.org) != 1 {
		t.Error("the queued delivery is not audited")
	}
	// A redelivery keeps its delivery ID and does nothing.
	if rec := f.deliver("pull_request", "d-1", prBody("opened", 11, 31)); rec.Code != http.StatusNoContent || f.count(`SELECT count(*) FROM github_events`) != 1 {
		t.Errorf("redelivery: %d", rec.Code)
	}

	push := `{"ref":"refs/heads/main","after":"bbbb","deleted":false,"forced":true,"installation":{"id":11},"repository":{"id":31,"full_name":"example/infra"},` +
		`"sender":{"id":41,"login":"octo"},"head_commit":{"message":"secret message"}}`
	if rec := f.deliver("push", "d-2", push); rec.Code != http.StatusAccepted {
		t.Errorf("push: %d %s", rec.Code, rec.Body)
	}

	for name, c := range map[string]struct{ event, body string }{
		"another installation": {"pull_request", prBody("opened", 12, 31)},
		"unmapped repository":  {"pull_request", prBody("opened", 11, 32)},
		"closed":               {"pull_request", prBody("closed", 11, 31)},
		"tag push":             {"push", strings.Replace(push, "refs/heads/main", "refs/tags/v1", 1)},
		"deleted branch":       {"push", strings.Replace(push, `"deleted":false`, `"deleted":true`, 1)},
		"other event":          {"issues", `{"action":"opened"}`},
		"no installation":      {"push", strings.Replace(push, `"installation":{"id":11},`, "", 1)},
	} {
		delivery := "d-" + strings.ReplaceAll(name, " ", "-")
		if rec := f.deliver(c.event, delivery, c.body); rec.Code != http.StatusNoContent {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if f.count(`SELECT count(*) FROM github_deliveries WHERE delivery_id = $1 AND outcome = 'ignored'`, delivery) != 1 {
			t.Errorf("%s: the delivery is not recorded as ignored", name)
		}
	}
	if n := f.count(`SELECT count(*) FROM github_events`); n != 2 {
		t.Errorf("%d events queued, want 2", n)
	}
}

// Unsigned or wrongly signed requests are refused before anything is read
// or stored; ping is answered.
func TestRefused(t *testing.T) {
	f := newFixture(t)
	body := prBody("opened", 11, 31)
	for name, sig := range map[string]string{
		"no signature":   "",
		"tampered":       sign(body + " "),
		"sha1 only":      "sha1=0000000000000000000000000000000000000000",
		"another secret": "sha256=" + strings.Repeat("0", 64),
	} {
		if rec := f.deliver("pull_request", "r-1", body, sig); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if rec := f.deliver("pull_request", "bad id!", body); rec.Code != http.StatusBadRequest {
		t.Errorf("bad delivery ID: %d", rec.Code)
	}
	if rec := f.deliver("ping", "p-1", `{"zen":"Keep it logically awesome."}`); rec.Code != http.StatusNoContent {
		t.Errorf("ping: %d", rec.Code)
	}
	if rec := f.deliver("pull_request", "j-1", "not json"); rec.Code != http.StatusBadRequest {
		t.Errorf("not JSON: %d", rec.Code)
	}
	r := httptest.NewRequest(http.MethodGet, Path, nil)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", rec.Code)
	}
	// Without a secret nothing verifies.
	f.h.Secret = nil
	if rec := f.deliver("pull_request", "s-1", body); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a secret: %d", rec.Code)
	}
	if n := f.count(`SELECT count(*) FROM github_deliveries`); n != 0 {
		t.Errorf("%d deliveries recorded", n)
	}
}

// A failed event waits before it is tried again, longer each time.
func TestWorkerWaitsBeforeTryingAgain(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver("pull_request", "w-1", prBody("opened", 11, 31))
	w := &Worker{DB: f.app, Process: func(context.Context, string, Event) error { return errors.New("injected") }}
	if did, err := w.Next(ctx); !did || err == nil {
		t.Fatalf("first: %v %v", did, err)
	}
	if did, _ := w.Next(ctx); did {
		t.Error("tried again at once")
	}
	var wait float64
	if err := f.admin.QueryRow(ctx, `SELECT extract(epoch FROM next_attempt_at - updated_at) FROM github_events`).Scan(&wait); err != nil || wait < 14 || wait > 16 {
		t.Errorf("first wait %v s, %v", wait, err)
	}
	f.sql(`UPDATE github_events SET next_attempt_at = now()`)
	if did, err := w.Next(ctx); !did || err == nil {
		t.Fatalf("second: %v %v", did, err)
	}
	if err := f.admin.QueryRow(ctx, `SELECT extract(epoch FROM next_attempt_at - updated_at) FROM github_events`).Scan(&wait); err != nil || wait < 29 || wait > 31 {
		t.Errorf("second wait %v s, %v", wait, err)
	}
}

// Bodies read before the signature is checked are bounded in number: a
// delivery beyond them is refused at once, before it is read.
func TestReadingIsBounded(t *testing.T) {
	f := newFixture(t)
	f.h.once.Do(func() { f.h.reading = make(chan struct{}, MaxReading) })
	for range MaxReading {
		f.h.reading <- struct{}{}
	}
	if rec := f.deliver("pull_request", "w-1", prBody("opened", 11, 31)); rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("busy: %d", rec.Code)
	}
	<-f.h.reading
	if rec := f.deliver("pull_request", "w-1", prBody("opened", 11, 31)); rec.Code != http.StatusAccepted {
		t.Errorf("after a slot is free: %d", rec.Code)
	}
}

// The worker processes each event once; a failure is tried again up to
// maxAttempts times, then marked failed. Old deliveries go with their
// events.
func TestWorker(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.deliver("pull_request", "w-1", prBody("opened", 11, 31))
	f.deliver("pull_request", "w-2", prBody("synchronize", 11, 31))
	var seen, deliveries []string
	fail := true
	w := &Worker{DB: f.app, RetryBase: time.Microsecond, Process: func(_ context.Context, event string, e Event) error {
		seen = append(seen, e.Action)
		deliveries = append(deliveries, e.DeliveryID)
		if e.Action == "synchronize" && fail {
			return errors.New("injected")
		}
		return nil
	}}
	if did, err := w.Next(ctx); !did || err != nil {
		t.Fatalf("first: %v %v", did, err)
	}
	for i := range maxAttempts {
		did, err := w.Next(ctx)
		if !did || err == nil {
			t.Fatalf("attempt %d: %v %v", i, did, err)
		}
		// The log names the delivery, to forget it for a redelivery.
		if !strings.Contains(err.Error(), "of delivery w-2") || (i == maxAttempts-1) != strings.Contains(err.Error(), "giving up") {
			t.Errorf("attempt %d: %v", i, err)
		}
	}
	if did, _ := w.Next(ctx); did {
		t.Error("a failed event was taken again")
	}
	if n := f.count(`SELECT count(*) FROM github_events WHERE status = 'failed' AND attempts = $1`, maxAttempts); n != 1 {
		t.Errorf("failed events: %d", n)
	}
	if len(seen) != 1+maxAttempts || seen[0] != "opened" || deliveries[0] != "w-1" || deliveries[1] != "w-2" {
		t.Errorf("processed %v %v", seen, deliveries)
	}

	f.sql(`UPDATE github_deliveries SET received_at = now() - interval '8 days' WHERE delivery_id = 'w-1'`)
	if n, err := w.Clean(ctx); err != nil || n != 1 {
		t.Errorf("Clean = %d, %v", n, err)
	}
	if f.count(`SELECT count(*) FROM github_events`) != 1 {
		t.Error("the old delivery's event was kept")
	}
}

const appSecret = "a-webhook-secret-of-team-a"

// deliverTo posts body to path, signed with key, as the mux would route it
// (name is the path's App).
func (f *fixture) deliverTo(name, key, event, delivery, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	path := Path
	if name != "" {
		path = AppsPath + name
	}
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.SetPathValue("name", name)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-GitHub-Event", event)
	r.Header.Set("X-GitHub-Delivery", delivery)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(body))
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

// A project App's deliveries are verified with its own secret and move
// only the links made through its installations; the main App's secret
// does not move them either.
func TestProjectAppDeliveries(t *testing.T) {
	f := newFixture(t)
	f.h.Apps = func(name string) ([]byte, bool) {
		if name == "team-a" {
			return []byte(appSecret), true
		}
		return nil, false
	}
	ws2 := id.New("ws")
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version)
SELECT $1, organization_id, project_id, 'w2', '1.17.1' FROM workspaces WHERE id = $2`, ws2, f.ws)
	f.sql(`INSERT INTO github_installations (installation_id, account_login, account_id, app) VALUES (12, 'example', 21, 'team-a')`)
	f.sql(`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ($1, 12, 32, 'example/team-infra', 'main')`, ws2)

	if rec := f.deliverTo("team-a", appSecret, "pull_request", "a-1", prBody("opened", 12, 32)); rec.Code != http.StatusAccepted {
		t.Fatalf("the App's own link: %d %s", rec.Code, rec.Body)
	}
	if f.count(`SELECT count(*) FROM audit_log WHERE action = 'github.webhook' AND target_id = 'a-1' AND details->>'app' = 'team-a'`) != 1 {
		t.Error("the App is not audited")
	}
	for name, c := range map[string]struct {
		delivery, app, key string
		installation, repo int64
	}{
		"the main App's link through the project App": {"i-1", "team-a", appSecret, 11, 31},
		"the project App's link through the main App": {"i-2", "", secret, 12, 32},
	} {
		if rec := f.deliverTo(c.app, c.key, "pull_request", c.delivery, prBody("opened", c.installation, c.repo)); rec.Code != http.StatusNoContent {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if f.count(`SELECT count(*) FROM github_deliveries WHERE delivery_id = $1 AND outcome = 'ignored'`, c.delivery) != 1 {
			t.Errorf("%s: not recorded as ignored", name)
		}
	}
	// The main App's own link still works.
	if rec := f.deliverTo("", secret, "pull_request", "m-1", prBody("opened", 11, 31)); rec.Code != http.StatusAccepted {
		t.Errorf("the main App's link: %d", rec.Code)
	}

	// Another App's secret, or the main App's, does not verify the App's
	// deliveries; an unknown App is not served, and nothing is read or
	// stored for it.
	if rec := f.deliverTo("team-a", secret, "pull_request", "x-1", prBody("opened", 12, 32)); rec.Code != http.StatusUnauthorized {
		t.Errorf("the main App's secret on the project App's path: %d", rec.Code)
	}
	if rec := f.deliverTo("team-b", appSecret, "pull_request", "x-2", prBody("opened", 12, 32)); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown App: %d", rec.Code)
	}
	f.h.Apps = nil
	if rec := f.deliverTo("team-a", appSecret, "pull_request", "x-3", prBody("opened", 12, 32)); rec.Code != http.StatusNotFound {
		t.Errorf("without project Apps: %d", rec.Code)
	}
	if n := f.count(`SELECT count(*) FROM github_deliveries WHERE delivery_id LIKE 'x-%'`); n != 0 {
		t.Errorf("%d refused deliveries recorded", n)
	}
	if n := f.count(`SELECT count(*) FROM github_events`); n != 2 {
		t.Errorf("%d events queued, want 2", n)
	}
}

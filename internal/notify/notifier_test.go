package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// slack is a test server in the place of Slack's webhooks: it records the
// messages and answers with the next of answers (200 "ok" when none are
// left).
type slack struct {
	srv *httptest.Server

	mu       sync.Mutex
	received []received
	answers  []answer
}

type received struct {
	path string
	msg  message
}

type answer struct {
	status     int
	retryAfter string
	body       string
}

func newSlack(t *testing.T) *slack {
	s := &slack{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m message
		if err := json.Unmarshal(b, &m); err != nil {
			t.Errorf("not JSON: %s", b)
		}
		s.mu.Lock()
		s.received = append(s.received, received{r.URL.Path, m})
		a := answer{status: 200, body: "ok"}
		if len(s.answers) > 0 {
			a, s.answers = s.answers[0], s.answers[1:]
		}
		s.mu.Unlock()
		if a.retryAfter != "" {
			w.Header().Set("Retry-After", a.retryAfter)
		}
		w.WriteHeader(a.status)
		io.WriteString(w, a.body)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *slack) take() []received {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.received
	s.received = nil
	return r
}

// destinations returns team-a and team-b at the test server, as
// LoadDestinations would refuse the server's URL.
func (s *slack) destinations() *Destinations {
	return &Destinations{byName: map[string]*Destination{
		"team-a": {name: "team-a", url: s.srv.URL + "/services/T/A/x"},
		"team-b": {name: "team-b", url: s.srv.URL + "/services/T/B/x"},
	}}
}

type fixture struct {
	t     *testing.T
	admin *pgx.Conn
	app   *pgxpool.Pool
	slack *slack
	n     *Notifier
}

func newFixture(t *testing.T) *fixture {
	admin, app := dbtest.Migrated(t)
	f := &fixture{t: t, admin: admin, app: app, slack: newSlack(t)}
	f.n = &Notifier{DB: app, Destinations: f.slack.destinations(), Client: NewClient(), PublicURL: "https://statecairn.example.com/"}
	for _, sql := range []string{
		"INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')",
		"INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'team-a')",
		"INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', 'network', '1.17.1')",
		"INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-2', 'org-1', 'prj-1', 'compute', '1.17.1')",
		"INSERT INTO configuration_versions (id, workspace_id, created_by) VALUES ('cv-1', 'ws-1', 'system')",
		"INSERT INTO configuration_versions (id, workspace_id, created_by) VALUES ('cv-2', 'ws-2', 'system')",
		"INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, 'octocat')",
	} {
		f.sql(sql)
	}
	return f
}

func (f *fixture) sql(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *fixture) subscribe(id, target, dest string, events ...string) {
	f.t.Helper()
	col := "project_id"
	if strings.HasPrefix(target, "ws-") {
		col = "workspace_id"
	}
	f.sql(`INSERT INTO notification_subscriptions (id, organization_id, `+col+`, destination, events, created_by) VALUES ($1, 'org-1', $2, $3, $4, 'user-1')`,
		id, target, dest, events)
}

func (f *fixture) run(id, ws, status string, extra string) {
	f.t.Helper()
	cv := "cv-1"
	if ws == "ws-2" {
		cv = "cv-2"
	}
	f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by) VALUES ($1, $2, $3, $4, '1.17.1', 'user-1')`, id, ws, cv, status)
	f.sql(`INSERT INTO plans (id, run_id) VALUES ($1, $2)`, "plan-"+strings.TrimPrefix(id, "run-"), id)
	if extra != "" {
		f.sql(`UPDATE runs SET `+extra+` WHERE id = $1`, id)
	}
}

func (f *fixture) status(id, status string) {
	f.t.Helper()
	f.sql(`UPDATE runs SET status = $2, updated_at = now() WHERE id = $1`, id, status)
}

func (f *fixture) pass() {
	f.t.Helper()
	if err := f.n.Pass(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// deliveries returns "destination event status" for each delivery, in
// order.
func (f *fixture) deliveries() []string {
	f.t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT destination || ' ' || event || ' ' || status FROM notification_deliveries ORDER BY id`)
	if err != nil {
		f.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func titles(rs []received) []string {
	var out []string
	for _, r := range rs {
		out = append(out, strings.SplitN(r.msg.Blocks[0].Text.Text, "\n", 2)[0])
	}
	return out
}

// TestNotifierFollowsRuns: runs are decided once per status, the events go
// to the workspace's and the project's destinations, each once, and the
// messages reach Slack.
func TestNotifierFollowsRuns(t *testing.T) {
	f := newFixture(t)
	f.subscribe("nsub-1", "prj-1", "team-a", DefaultEvents...)
	f.subscribe("nsub-2", "ws-1", "team-a", Applied)
	f.subscribe("nsub-3", "ws-1", "team-b", Created, NeedsAttention)

	f.run("run-1", "ws-1", "pending", "")
	f.pass()
	if got := f.deliveries(); !slices.Equal(got, []string{"team-b created sent"}) {
		t.Fatalf("after creation: %v", got)
	}
	f.status("run-1", "planning")
	f.pass()
	f.status("run-1", "planned")
	f.sql(`UPDATE runs SET source = 'ui' WHERE id = 'run-1'`) // waits for a confirmation in the UI
	f.sql(`UPDATE plans SET resource_additions = 1, resource_changes = 0, resource_destructions = 2 WHERE run_id = 'run-1'`)
	f.pass()
	f.pass() // nothing changed: nothing more
	f.status("run-1", "applied")
	f.pass()
	want := []string{"team-b created sent", "team-a needs_attention sent", "team-b needs_attention sent", "team-a applied sent"}
	if got := f.deliveries(); !slices.Equal(got, want) {
		t.Fatalf("deliveries: %v, want %v", got, want)
	}
	got := f.slack.take()
	if t1 := titles(got); !slices.Equal(t1, []string{"*Run created*", "*Run waiting for confirmation*", "*Run waiting for confirmation*", "*Run applied*"}) {
		t.Errorf("titles: %v", t1)
	}
	if got[0].path != "/services/T/B/x" || got[1].path != "/services/T/A/x" {
		t.Errorf("paths: %s %s", got[0].path, got[1].path)
	}
	text := got[1].msg.Blocks[0].Text.Text
	for _, w := range []string{"example-org / team-a / network", "<https://statecairn.example.com/app/runs/run-1|run-1>", "Created by: octocat", "Plan: 1 to add, 0 to change, 2 to destroy"} {
		if !strings.Contains(text, w) {
			t.Errorf("no %q in %q", w, text)
		}
	}

	// Another workspace of the project gets the project's subscription
	// only.
	f.run("run-2", "ws-2", "pending", "")
	f.pass()
	f.status("run-2", "errored")
	f.pass()
	if got := f.deliveries()[4:]; !slices.Equal(got, []string{"team-a errored sent"}) {
		t.Errorf("ws-2: %v", got)
	}
}

// TestNotifierWithoutDestinations: without the file, runs are marked as
// decided and nothing is queued, so that configuring it later does not
// send their past.
func TestNotifierWithoutDestinations(t *testing.T) {
	f := newFixture(t)
	f.subscribe("nsub-1", "prj-1", "team-a", Created, Errored)
	f.n.Destinations = nil
	f.run("run-1", "ws-1", "errored", "")
	f.pass()
	var notified *string
	if err := f.admin.QueryRow(context.Background(), `SELECT notified_status FROM runs WHERE id = 'run-1'`).Scan(&notified); err != nil || notified == nil || *notified != "errored" {
		t.Errorf("notified_status = %v, %v", notified, err)
	}
	if got := f.deliveries(); len(got) != 0 {
		t.Errorf("deliveries: %v", got)
	}
}

// TestNotifierSkipsStaleRuns: a run that changed more than a day ago is
// decided without notifications.
func TestNotifierSkipsStaleRuns(t *testing.T) {
	f := newFixture(t)
	f.subscribe("nsub-1", "prj-1", "team-a", Errored)
	f.run("run-1", "ws-1", "errored", "updated_at = now() - interval '25 hours'")
	f.pass()
	if got := f.deliveries(); len(got) != 0 {
		t.Errorf("deliveries: %v", got)
	}
}

// TestNotifierStopsInMaintenance: nothing is decided or sent.
func TestNotifierStopsInMaintenance(t *testing.T) {
	f := newFixture(t)
	f.subscribe("nsub-1", "prj-1", "team-a", Created)
	f.run("run-1", "ws-1", "pending", "")
	f.sql(`UPDATE maintenance SET enabled = true, reason = 'test', since = now()`)
	f.pass()
	if got := f.deliveries(); len(got) != 0 {
		t.Errorf("in maintenance: %v", got)
	}
	f.sql(`UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`)
	f.pass()
	if got := f.deliveries(); !slices.Equal(got, []string{"team-a created sent"}) {
		t.Errorf("after maintenance: %v", got)
	}
}

// TestNotifierOneProcess: while another session holds the lock, a pass
// does nothing.
func TestNotifierOneProcess(t *testing.T) {
	f := newFixture(t)
	f.subscribe("nsub-1", "prj-1", "team-a", Created)
	f.run("run-1", "ws-1", "pending", "")
	f.sql(`SELECT pg_advisory_lock($1)`, sendLockKey)
	f.pass()
	if got := f.deliveries(); len(got) != 0 {
		t.Errorf("while locked: %v", got)
	}
	f.sql(`SELECT pg_advisory_unlock($1)`, sendLockKey)
	f.pass()
	if got := f.deliveries(); len(got) != 1 {
		t.Errorf("after unlock: %v", got)
	}
}

// TestNotifierRetries: 5xx is retried up to five attempts, 429
// waits without counting, another 4xx fails at once, and an unknown
// destination fails.
func TestNotifierRetries(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	due := func() {
		f.sql(`UPDATE notification_deliveries SET next_at = now() WHERE status = 'pending'`)
		f.n.until = nil
	}
	row := func(id int) (status string, attempts int, lastError *string) {
		if err := f.admin.QueryRow(ctx, `SELECT status, attempts, last_error FROM notification_deliveries WHERE id = $1`, id).Scan(&status, &attempts, &lastError); err != nil {
			t.Fatal(err)
		}
		return
	}
	f.sql(`INSERT INTO notification_deliveries (destination, event, payload) VALUES ('team-a', 'test', $1)`, TestPayload())
	f.slack.answers = []answer{{status: 500}, {status: 429, retryAfter: "30"}, {status: 503}, {status: 502}, {status: 500}, {status: 500}}
	f.pass()
	if s, a, e := row(1); s != "pending" || a != 1 || e == nil || *e != "http 500" {
		t.Errorf("after 500: %s %d %v", s, a, e)
	}
	f.pass() // not due yet
	if n := len(f.slack.take()); n != 1 {
		t.Errorf("%d requests before the delivery was due", n)
	}
	due()
	f.pass()
	if s, a, e := row(1); s != "pending" || a != 1 || e == nil || *e != "http 429" {
		t.Errorf("after 429: %s %d %v", s, a, e)
	}
	for range 4 {
		due()
		f.pass()
	}
	if s, a, e := row(1); s != "failed" || a != 5 || e == nil || *e != "http 500" {
		t.Errorf("after five failures: %s %d %v", s, a, e)
	}

	f.sql(`INSERT INTO notification_deliveries (destination, event, payload) VALUES ('team-a', 'test', $1)`, TestPayload())
	f.sql(`INSERT INTO notification_deliveries (destination, event, payload) VALUES ('nowhere', 'test', $1)`, TestPayload())
	f.slack.answers = []answer{{status: 404, body: "channel_not_found"}}
	f.pass()
	if s, a, e := row(2); s != "failed" || a != 1 || e == nil || *e != "http 404 channel_not_found" {
		t.Errorf("after 404: %s %d %v", s, a, e)
	}
	if s, _, e := row(3); s != "failed" || e == nil || *e != "unknown destination" {
		t.Errorf("unknown destination: %s %v", s, e)
	}
}

// TestNotifierHoldsDestinationAfter429: after a 429, the destination is
// not sent to until Retry-After has passed; others are.
func TestNotifierHoldsDestinationAfter429(t *testing.T) {
	f := newFixture(t)
	for _, d := range []string{"team-a", "team-a", "team-b"} {
		f.sql(`INSERT INTO notification_deliveries (destination, event, payload) VALUES ($1, 'test', $2)`, d, TestPayload())
	}
	f.slack.answers = []answer{{status: 429, retryAfter: "60"}}
	f.pass()
	got := f.slack.take()
	if len(got) != 2 || got[0].path != "/services/T/A/x" || got[1].path != "/services/T/B/x" {
		t.Errorf("requests: %+v", got)
	}
	if d := f.deliveries(); !slices.Equal(d, []string{"team-a test pending", "team-a test pending", "team-b test sent"}) {
		t.Errorf("deliveries: %v", d)
	}
	// The wait is in the database: every delivery to team-a waits,
	// and another process, which has not seen the 429,
	// waits too.
	var waiting int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM notification_deliveries
WHERE destination = 'team-a' AND status = 'pending' AND next_at > now() + interval '50 seconds'`).Scan(&waiting); err != nil || waiting != 2 {
		t.Errorf("waiting in the database: %d, %v", waiting, err)
	}
	other := &Notifier{DB: f.app, Destinations: f.slack.destinations(), Client: NewClient()}
	if err := other.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.slack.take(); len(got) != 0 {
		t.Errorf("another process sent during the wait: %+v", got)
	}
}

// TestNotifierLeavesDownDestinations: a destination that does not answer
// is left for the rest of the pass, and others are sent; no
// delivery starts after sendFor.
func TestNotifierLeavesDownDestinations(t *testing.T) {
	f := newFixture(t)
	for _, d := range []string{"team-a", "team-a", "team-a", "team-b"} {
		f.sql(`INSERT INTO notification_deliveries (destination, event, payload) VALUES ($1, 'test', $2)`, d, TestPayload())
	}
	f.slack.answers = []answer{{status: 503}}
	f.pass()
	got := f.slack.take()
	if len(got) != 2 || got[0].path != "/services/T/A/x" || got[1].path != "/services/T/B/x" {
		t.Errorf("requests: %+v", got)
	}
	var attempts []int
	rows, err := f.admin.Query(context.Background(), `SELECT attempts FROM notification_deliveries WHERE destination = 'team-a' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	if attempts, err = pgx.CollectRows(rows, pgx.RowTo[int]); err != nil || !slices.Equal(attempts, []int{1, 0, 0}) {
		t.Errorf("attempts: %v, %v", attempts, err)
	}

	defer func(d time.Duration) { sendFor = d }(sendFor)
	sendFor = 0
	f.sql(`INSERT INTO notification_deliveries (destination, event, payload) VALUES ('team-b', 'test', $1)`, TestPayload())
	f.pass()
	if got := f.slack.take(); len(got) != 0 {
		t.Errorf("sent after sendFor: %+v", got)
	}
}

// TestNotifierGoesOnAfterAFailedDecision: a run that cannot be decided is
// left for the next pass, and the other runs and the sending go on.
func TestNotifierGoesOnAfterAFailedDecision(t *testing.T) {
	f := newFixture(t)
	f.subscribe("nsub-1", "prj-1", "team-a", Created)
	f.run("run-1", "ws-1", "pending", "")
	f.run("run-2", "ws-2", "pending", "")
	// Queueing for run-1 fails.
	f.sql(`CREATE FUNCTION refuse_run_1() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.run_id = 'run-1' THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$`)
	f.sql(`CREATE TRIGGER refuse_run_1 BEFORE INSERT ON notification_deliveries FOR EACH ROW EXECUTE FUNCTION refuse_run_1()`)
	if err := f.n.Pass(context.Background()); err == nil {
		t.Error("the pass did not report the failed run")
	}
	if d := f.deliveries(); !slices.Equal(d, []string{"team-a created sent"}) {
		t.Errorf("deliveries: %v", d)
	}
	f.slack.take()
	f.sql(`DROP TRIGGER refuse_run_1 ON notification_deliveries`)
	f.pass()
	if d := f.deliveries(); !slices.Equal(d, []string{"team-a created sent", "team-a created sent"}) {
		t.Errorf("after the trigger went: %v", d)
	}
}

// TestNotifierExpiresAndCleans: a delivery not sent within a day fails,
// and sent and failed ones go after 30 days.
func TestNotifierExpiresAndCleans(t *testing.T) {
	f := newFixture(t)
	f.n.Destinations = nil // nothing is sent; the expiry still applies
	f.sql(`INSERT INTO notification_deliveries (destination, event, payload, created_at) VALUES ('team-a', 'test', $1, now() - interval '25 hours')`, TestPayload())
	f.sql(`INSERT INTO notification_deliveries (destination, event, payload, status, sent_at, created_at) VALUES ('team-a', 'test', $1, 'sent', now(), now() - interval '31 days')`, TestPayload())
	f.sql(`INSERT INTO notification_deliveries (destination, event, payload, status, created_at) VALUES ('team-a', 'test', $1, 'failed', now() - interval '29 days')`, TestPayload())
	f.pass()
	if d := f.deliveries(); !slices.Equal(d, []string{"team-a test failed", "team-a test failed"}) {
		t.Errorf("deliveries: %v", d)
	}
}

// TestQueueWorkspaceDeleted: the project's subscriptions to
// workspace_deleted receive the deletion, with the names read before the
// row goes.
func TestQueueWorkspaceDeleted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.subscribe("nsub-1", "prj-1", "team-a", WorkspaceDeleted)
	f.subscribe("nsub-2", "prj-1", "team-b", Errored)
	f.subscribe("nsub-3", "ws-1", "team-b", Errored)
	err := pgx.BeginFunc(ctx, f.app, func(tx pgx.Tx) error {
		if err := QueueWorkspaceDeleted(ctx, tx, "ws-1", "user-1"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id = 'ws-1'`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	got := f.slack.take()
	if len(got) != 1 || got[0].path != "/services/T/A/x" {
		t.Fatalf("requests: %+v", got)
	}
	text := got[0].msg.Blocks[0].Text.Text
	if !strings.Contains(text, "*Workspace deleted*") || !strings.Contains(text, "example-org / team-a / network") || !strings.Contains(text, "Deleted by: octocat") {
		t.Errorf("text: %q", text)
	}
}

func TestQueueTest(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := pgx.BeginFunc(ctx, f.app, func(tx pgx.Tx) error { return QueueTest(ctx, tx, "team-b") }); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if got := titles(f.slack.take()); !slices.Equal(got, []string{"*Test notification from statecairn*"}) {
		t.Errorf("%v", got)
	}
}

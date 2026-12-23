package ui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
)

const (
	startPath = overviewPage + "/runs"
	pushSHA   = "1111111111111111111111111111111111111111"
)

// linkWithPush links workspace w to example-org/infra's main and adds a
// push of pushSHA by user-2 ("pusher") whose run failed, the case of:
// it returns the push's configuration version and run.
func (o *orgFixture) linkWithPush() (cvID, runID string) {
	o.t.Helper()
	o.exec(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (9, 'example-org', 1001)`)
	o.exec(`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ($1, 9, 555, 'example-org/infra', 'main')`, o.wsID)
	o.exec(`INSERT INTO users (id, github_id, github_login) VALUES ('user-2', 2, 'pusher') ON CONFLICT DO NOTHING`)
	cvID, runID = id.New("cv"), id.New("run")
	o.exec(`INSERT INTO configuration_versions (id, workspace_id, status, source, created_by, object_key, size_bytes, sha256,
  vcs_repo_id, vcs_repo_full_name, vcs_branch, vcs_commit_sha)
VALUES ($1, $2, 'uploaded', 'github', 'system', 'k', 1, decode(repeat('ab', 32), 'hex'), 555, 'example-org/infra', 'main', $3)`, cvID, o.wsID, pushSHA)
	o.exec(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, source, terraform_version, created_by,
  vcs_installation_id, vcs_repo_id, vcs_commit_sha, vcs_sender_id, vcs_sender_login, vcs_sender_user_id)
VALUES ($1, $2, $3, 'errored', 'github', '1.17.1', 'system', 9, 555, $4, 2, 'pusher', 'user-2')`, runID, o.wsID, cvID, pushSHA)
	o.exec(`INSERT INTO plans (id, run_id, status) VALUES ($1, $2, 'finished')`, id.New("plan"), runID)
	o.exec(`INSERT INTO applies (id, run_id, status) VALUES ($1, $2, 'errored')`, id.New("apply"), runID)
	return cvID, runID
}

// withLimit gives the UI a queue and a limit of runs per minute.
func (o *orgFixture) withLimit(perMinute int) {
	o.t.Helper()
	q, err := queue.New(o.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		o.t.Fatal(err)
	}
	if o.h, err = NewHandler(o.app, Options{PublicURL: publicURL, Queue: q, RunsPerMinute: perMinute}); err != nil {
		o.t.Fatal(err)
	}
}

func (o *orgFixture) uiRuns() []string {
	o.t.Helper()
	rows, err := o.admin.Query(context.Background(), `SELECT id || ' ' || plan_only::text || ' ' || created_by FROM runs WHERE source = 'ui' ORDER BY created_at, id`)
	if err != nil {
		o.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			o.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

// A writer sees the latest push and both buttons, and starts a run that
// waits after its plan; the run page says where it came from.
func TestStartRun(t *testing.T) {
	o := newOrgFixture(t, "write")
	o.withQueue()
	cvID, pushRun := o.linkWithPush()
	_, body := o.get(overviewPage)
	for _, want := range []string{`<h2 id="start">Start a run</h2>`, "Latest push to main", "https://github.com/example-org/infra/commit/" + pushSHA,
		"pushed by pusher", `value="` + cvID + `"`, `value="plan"`, `value="apply"`, `action="` + startPath + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q", want)
		}
	}
	// The push's failed run points to the overview.
	if _, body := o.get("/app/runs/" + pushRun); !strings.Contains(body, overviewPage+"#start") {
		t.Error("the failed push run does not point to the overview")
	}

	rec := o.postForm(startPath, url.Values{"kind": {"apply"}, "configuration_version": {cvID}})
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/app/runs/run-") {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	runID := strings.TrimPrefix(loc, "/app/runs/")
	if got := o.uiRuns(); len(got) != 1 || got[0] != runID+" false user-1" {
		t.Errorf("runs %v", got)
	}
	_, body = o.get(loc)
	for _, want := range []string{"Started", "In the statecairn UI", `href="/app/runs/` + pushRun + `"`, pushSHA, "pusher"} {
		if !strings.Contains(body, want) {
			t.Errorf("run page lacks %q", want)
		}
	}
	// Again while it has not finished: refused, naming it.
	rec = o.postForm(startPath, url.Values{"kind": {"apply"}, "configuration_version": {cvID}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), runID) {
		t.Errorf("second start: %d %s", rec.Code, rec.Body)
	}
	// A page opened before a newer push: refused.
	rec = o.postForm(startPath, url.Values{"kind": {"plan"}, "configuration_version": {"cv-older"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "newer push") {
		t.Errorf("stale page: %d %s", rec.Code, rec.Body)
	}
	if rec := o.postForm(startPath, url.Values{"kind": {"destroy"}, "configuration_version": {cvID}}); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("unknown kind: %d", rec.Code)
	}
	// Without the CSRF token: refused, nothing made.
	rec = o.request(http.MethodPost, startPath, o.cookie, url.Values{"kind": {"plan"}, "configuration_version": {cvID}}, map[string]string{"Origin": publicURL})
	if rec.Code != http.StatusForbidden || len(o.uiRuns()) != 1 {
		t.Errorf("post without the CSRF token: %d", rec.Code)
	}
	var audited int
	if err := o.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.create' AND outcome = 'success'
AND target_id = $1 AND details->>'via' = 'ui'`, runID).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("audited %d %v", audited, err)
	}
}

// The plan role starts plans only; read starts nothing. Refusals for the
// role are audited.
func TestStartRunRole(t *testing.T) {
	o := newOrgFixture(t, "plan")
	o.withQueue()
	cvID, _ := o.linkWithPush()
	if _, body := o.get(overviewPage); !strings.Contains(body, `value="plan"`) || strings.Contains(body, `value="apply"`) {
		t.Error("the plan role should be offered the plan only")
	}
	if rec := o.postForm(startPath, url.Values{"kind": {"apply"}, "configuration_version": {cvID}}); rec.Code != http.StatusForbidden {
		t.Errorf("plan role applies: %d", rec.Code)
	}
	if rec := o.postForm(startPath, url.Values{"kind": {"plan"}, "configuration_version": {cvID}}); rec.Code != http.StatusSeeOther {
		t.Errorf("plan role plans: %d %s", rec.Code, rec.Body)
	}
	o.exec(`UPDATE project_team_roles SET role = 'read'`)
	if _, body := o.get(overviewPage); strings.Contains(body, `value="plan"`) || !strings.Contains(body, "does not allow starting runs") {
		t.Error("a reader is offered a run")
	}
	if rec := o.postForm(startPath, url.Values{"kind": {"plan"}, "configuration_version": {cvID}}); rec.Code != http.StatusForbidden {
		t.Errorf("reader plans: %d", rec.Code)
	}
	if got := o.audits("denied"); len(got) != 2 || got[0] != "run.create  ui " || got[1] != "run.create  ui " {
		t.Errorf("denied %q", got)
	}
	if got := o.uiRuns(); len(got) != 1 || !strings.HasSuffix(got[0], " true user-1") {
		t.Errorf("runs %v", got)
	}
	o.exec(`DELETE FROM project_team_roles`)
	if rec := o.postForm(startPath, url.Values{"kind": {"plan"}, "configuration_version": {cvID}}); rec.Code != http.StatusNotFound {
		t.Errorf("without a role: %d", rec.Code)
	}
}

// A workspace not linked to GitHub has no section and refuses a start;
// without run execution, or in maintenance, nothing is offered.
func TestStartRunNotOffered(t *testing.T) {
	o := newOrgFixture(t, "write")
	o.withQueue()
	if _, body := o.get(overviewPage); strings.Contains(body, "Start a run") {
		t.Error("an unlinked workspace offers runs")
	}
	if rec := o.postForm(startPath, url.Values{"kind": {"plan"}, "configuration_version": {"cv-x"}}); rec.Code != http.StatusConflict {
		t.Errorf("unlinked: %d", rec.Code)
	}
	cvID, _ := o.linkWithPush()
	o.exec(`UPDATE maintenance SET enabled = true, reason = 'incident', since = now()`)
	if _, body := o.get(overviewPage); strings.Contains(body, `value="plan"`) || !strings.Contains(body, "paused during maintenance") {
		t.Error("maintenance offers runs")
	}
	if rec := o.postForm(startPath, url.Values{"kind": {"plan"}, "configuration_version": {cvID}}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("maintenance: %d", rec.Code)
	}
	o.exec(`UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`)
	o.exec(`UPDATE configuration_versions SET status = 'archived', object_key = NULL WHERE id = $1`, cvID)
	if _, body := o.get(overviewPage); strings.Contains(body, `value="plan"`) || !strings.Contains(body, "retention period") {
		t.Error("an archived push offers runs")
	}
	if len(o.uiRuns()) != 0 {
		t.Error("a run was made")
	}
}

// The user's runs per minute are limited, and the refusal audited.
func TestStartRunRateLimit(t *testing.T) {
	o := newOrgFixture(t, "write")
	o.withLimit(1)
	cvID, _ := o.linkWithPush()
	if rec := o.postForm(startPath, url.Values{"kind": {"plan"}, "configuration_version": {cvID}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("first: %d %s", rec.Code, rec.Body)
	}
	rec := o.postForm(startPath, url.Values{"kind": {"apply"}, "configuration_version": {cvID}})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "Try again in") {
		t.Errorf("second: %d %s", rec.Code, rec.Body)
	}
	var reason string
	if err := o.admin.QueryRow(context.Background(), `SELECT details->>'reason' FROM audit_log WHERE action = 'run.create' AND outcome = 'denied'`).Scan(&reason); err != nil || reason != "rate_limited" {
		t.Errorf("audited %q %v", reason, err)
	}
}

// The overview
// warns of a forced push; a run from GitHub that waits for its
// confirmation points to this page, not to a CLI that is not there;
// a refusal for the role is audited even without run execution.
func TestStartRunReviewFollowUps(t *testing.T) {
	o := newOrgFixture(t, "plan")
	_, pushRun := o.linkWithPush()
	o.exec(`UPDATE runs SET vcs_forced = true, status = 'planned' WHERE id = $1`, pushRun)
	if _, body := o.get(overviewPage); !strings.Contains(body, "This commit reached the branch by a force push.") {
		t.Error("the overview does not warn of the forced push")
	}
	_, body := o.get("/app/runs/" + pushRun)
	if !strings.Contains(body, "confirms or discards this run on this page") || strings.Contains(body, "from the CLI") {
		t.Errorf("run page hint:\n%s", body)
	}
	// No queue here: the reader's refusal still comes first, audited.
	o.exec(`UPDATE project_team_roles SET role = 'read'`)
	if rec := o.postForm(startPath, url.Values{"kind": {"plan"}, "configuration_version": {"cv-x"}}); rec.Code != http.StatusForbidden {
		t.Errorf("reader without run execution: %d", rec.Code)
	}
	if got := o.audits("denied"); len(got) != 1 {
		t.Errorf("denied %q", got)
	}
}

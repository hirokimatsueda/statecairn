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

// withQueue gives the UI a queue, so that the run page offers its buttons.
func (o *orgFixture) withQueue() {
	o.t.Helper()
	q, err := queue.New(o.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		o.t.Fatal(err)
	}
	if o.h, err = NewHandler(o.app, Options{PublicURL: publicURL, Queue: q}); err != nil {
		o.t.Fatal(err)
	}
}

func (o *orgFixture) runStatus(runID string) string {
	o.t.Helper()
	var s string
	if err := o.admin.QueryRow(context.Background(), `SELECT status FROM runs WHERE id = $1`, runID).Scan(&s); err != nil {
		o.t.Fatal(err)
	}
	return s
}

// needsApproval makes run need one approval of team-approvers, created by
// user-2; member says whether user-1 (the viewer) is in that team.
func (o *orgFixture) needsApproval(runID string, member bool) {
	o.t.Helper()
	o.exec(`INSERT INTO users (id, github_id, github_login) VALUES ('user-2', 2, 'creator') ON CONFLICT DO NOTHING`)
	o.exec(`INSERT INTO teams (id, organization_id, name) VALUES ('team-approvers', $1, 'approvers') ON CONFLICT DO NOTHING`, o.orgID)
	if member {
		o.exec(`INSERT INTO team_members (team_id, user_id) VALUES ('team-approvers', 'user-1') ON CONFLICT DO NOTHING`)
	}
	o.exec(`UPDATE runs SET approvals_required = 1, approver_team_id = 'team-approvers', allow_self_approval = false, created_by = 'user-2' WHERE id = $1`, runID)
}

// An approver sees what is approved, the RR-15 notice and the buttons;
// approving completes the approvals and the run goes on.
// Rejecting discards a run.
func TestApproveOnRunPage(t *testing.T) {
	o := newOrgFixture(t, "read")
	o.withQueue()
	runID, _ := o.addRun(o.wsID, "planned", 0)
	o.exec(`UPDATE configuration_versions SET status = 'uploaded', object_key = 'k', size_bytes = 1, sha256 = decode(repeat('ab', 32), 'hex')
WHERE id = (SELECT configuration_version_id FROM runs WHERE id = $1)`, runID)
	o.needsApproval(runID, true)

	code, body := o.get("/app/runs/" + runID)
	for _, want := range []string{"the team <strong>approvers</strong>", "needs 1 approval(s)", strings.Repeat("ab", 32), "The plan output is produced by the configuration's own code",
		`action="/app/runs/` + runID + `/approve"`, `formaction="/app/runs/` + runID + `/reject"`} {
		if !strings.Contains(body, want) {
			t.Errorf("run page (%d) lacks %q", code, want)
		}
	}
	// read is not enough to confirm or discard.
	if strings.Contains(body, "/discard") || strings.Contains(body, "/confirm") {
		t.Error("a reader is offered confirm or discard")
	}
	// What to do comes first, then the approvals, the phases and the
	// details; the notice is right before the buttons.
	order := []string{"<h2>Next steps</h2>", "The plan output is produced", `action="/app/runs/` + runID + `/approve"`,
		"<h2>Approvals</h2>", "<h2>plan</h2>", "<h2>apply</h2>", "<h2>Details</h2>"}
	for i := 1; i < len(order); i++ {
		if a, b := strings.Index(body, order[i-1]), strings.Index(body, order[i]); a < 0 || b < 0 || a > b {
			t.Errorf("%q (at %d) is not before %q (at %d)", order[i-1], a, order[i], b)
		}
	}

	rec := o.postForm("/app/runs/"+runID+"/approve", url.Values{"comment": {"<b>ok</b>"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/app/runs/"+runID {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if s := o.runStatus(runID); s != "confirmed" && s != "apply_queued" {
		t.Errorf("run is %s after the approval", s)
	}
	if _, body := o.get("/app/runs/" + runID); !strings.Contains(body, "octocat") || !strings.Contains(body, "&lt;b&gt;ok&lt;/b&gt;") {
		t.Errorf("the decision is not listed, escaped:\n%s", body)
	}

	other, _ := o.addRun(o.wsID, "planned", 0)
	o.needsApproval(other, true)
	if rec := o.postForm("/app/runs/"+other+"/reject", url.Values{"comment": {"wrong"}}); rec.Code != http.StatusSeeOther || o.runStatus(other) != "discarded" {
		t.Errorf("reject: %d, run %s", rec.Code, o.runStatus(other))
	}
	// Deciding twice, or on a run that moved on, is refused.
	if rec := o.postForm("/app/runs/"+other+"/approve", url.Values{}); rec.Code != http.StatusConflict {
		t.Errorf("approve a discarded run: %d", rec.Code)
	}
}

// Only members of the approvers' team may approve, never the run's creator
// (unless allowed); the page says why. A post without the CSRF token is
// refused.
func TestApproveRefused(t *testing.T) {
	o := newOrgFixture(t, "write")
	o.withQueue()
	runID, _ := o.addRun(o.wsID, "planned", 0)
	o.needsApproval(runID, false)
	_, body := o.get("/app/runs/" + runID)
	if strings.Contains(body, "/approve") || !strings.Contains(body, "Only members of the approver team (approvers) can approve this run.") {
		t.Errorf("a non-member is offered approval:\n%s", body)
	}
	if rec := o.postForm("/app/runs/"+runID+"/approve", url.Values{}); rec.Code != http.StatusForbidden || o.runStatus(runID) != "planned" {
		t.Errorf("non-member approves: %d", rec.Code)
	}
	// The creator, in the team, without self-approval.
	o.exec(`INSERT INTO team_members (team_id, user_id) VALUES ('team-approvers', 'user-1')`)
	o.exec(`UPDATE runs SET created_by = 'user-1' WHERE id = $1`, runID)
	if rec := o.postForm("/app/runs/"+runID+"/approve", url.Values{}); rec.Code != http.StatusForbidden {
		t.Errorf("creator approves: %d", rec.Code)
	}
	// Both refusals are audited.
	var reasons []string
	rows, err := o.admin.Query(context.Background(), `SELECT details->>'reason' FROM audit_log WHERE action = 'run.approve' AND outcome = 'denied' AND target_id = $1 ORDER BY id`, runID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		reasons = append(reasons, s)
	}
	if strings.Join(reasons, ",") != "not_approver,self_approval" {
		t.Errorf("audited refusals %v", reasons)
	}
	// A writer may still discard a run that waits for approvals.
	if _, body := o.get("/app/runs/" + runID); !strings.Contains(body, "/discard") || strings.Contains(body, "/confirm") {
		t.Error("a writer of a run that needs approvals should be offered discard only")
	}
	rec := o.request(http.MethodPost, "/app/runs/"+runID+"/discard", o.cookie, url.Values{}, map[string]string{"Origin": publicURL})
	if rec.Code != http.StatusForbidden || o.runStatus(runID) != "planned" {
		t.Errorf("post without the CSRF token: %d", rec.Code)
	}
	if rec := o.postForm("/app/runs/"+runID+"/unknown", url.Values{}); rec.Code != http.StatusNotFound {
		t.Errorf("unknown action: %d", rec.Code)
	}
}

// A run without a policy is confirmed or discarded on its page by a writer;
// a reader is refused.
func TestConfirmOnRunPage(t *testing.T) {
	o := newOrgFixture(t, "write")
	o.withQueue()
	runID, _ := o.addRun(o.wsID, "planned", 0)
	if _, body := o.get("/app/runs/" + runID); !strings.Contains(body, "/confirm") || !strings.Contains(body, "/discard") || strings.Contains(body, "/approve") {
		t.Errorf("writer's buttons:\n%s", body)
	}
	if rec := o.postForm("/app/runs/"+runID+"/confirm", url.Values{}); rec.Code != http.StatusSeeOther || o.runStatus(runID) != "confirmed" {
		t.Errorf("confirm: %d, run %s", rec.Code, o.runStatus(runID))
	}
	other, _ := o.addRun(o.wsID, "planned", 0)
	o.exec(`UPDATE project_team_roles SET role = 'read'`)
	if rec := o.postForm("/app/runs/"+other+"/discard", url.Values{}); rec.Code != http.StatusForbidden || o.runStatus(other) != "planned" {
		t.Errorf("reader discards: %d", rec.Code)
	}
	o.exec(`DELETE FROM project_team_roles`)
	if rec := o.postForm("/app/runs/"+other+"/discard", url.Values{}); rec.Code != http.StatusNotFound {
		t.Errorf("without a role: %d", rec.Code)
	}
}

// The workspace overview shows the policy that new runs copy; the runs
// page no longer does.
func TestOverviewShowsPolicy(t *testing.T) {
	o := newOrgFixture(t, "read")
	if _, body := o.get("/app/orgs/example-org/workspaces/w"); !strings.Contains(body, "No approval policy.") {
		t.Errorf("overview without a policy:\n%s", body)
	}
	o.exec(`INSERT INTO teams (id, organization_id, name) VALUES ('team-approvers', $1, 'approvers')`, o.orgID)
	o.exec(`INSERT INTO approval_policies (id, organization_id, project_id, approver_team_id, required_approvals) VALUES ($1, $2, $3, 'team-approvers', 2)`,
		id.New("ap"), o.orgID, o.projectID)
	if _, body := o.get("/app/orgs/example-org/workspaces/w"); !strings.Contains(body, "Set on the project.") || !strings.Contains(body, "needs 2 approval(s) from the team <strong>approvers</strong>") {
		t.Errorf("overview:\n%s", body)
	}
	if _, body := o.get("/app/orgs/example-org/workspaces/w/runs"); strings.Contains(body, "approvers") {
		t.Errorf("runs page shows the policy:\n%s", body)
	}
}

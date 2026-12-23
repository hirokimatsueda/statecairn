package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

// policy gives the workspace (or, with project set, its project) an
// approval policy whose approvers are team-approvers, with user-a in it.
func (f *fixture) policy(wsID, project string, required int, allowSelf, allowAuto bool) {
	f.t.Helper()
	f.exec(`INSERT INTO users (id, github_id, github_login) VALUES ('user-a', 101, 'a') ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO teams (id, organization_id, name) VALUES ('team-approvers', $1, 'approvers') ON CONFLICT DO NOTHING`, f.boot.OrganizationID)
	f.exec(`INSERT INTO team_members (team_id, user_id) VALUES ('team-approvers', 'user-a') ON CONFLICT DO NOTHING`)
	if project != "" {
		f.exec(`INSERT INTO approval_policies (id, organization_id, project_id, approver_team_id, required_approvals, allow_self_approval, allow_auto_apply)
VALUES ($1, $2, $3, 'team-approvers', $4, $5, $6)`, id.New("ap"), f.boot.OrganizationID, project, required, allowSelf, allowAuto)
		return
	}
	f.exec(`INSERT INTO approval_policies (id, organization_id, workspace_id, approver_team_id, required_approvals, allow_self_approval, allow_auto_apply)
VALUES ($1, $2, $3, 'team-approvers', $4, $5, $6)`, id.New("ap"), f.boot.OrganizationID, wsID, required, allowSelf, allowAuto)
}

// userToken gives user-a write on dev-project and returns a token of it.
func (f *fixture) userToken() string {
	f.t.Helper()
	f.exec(`INSERT INTO project_team_roles VALUES ('prj-dev', 'team-approvers', 'write') ON CONFLICT DO NOTHING`)
	token, _, _, err := auth.IssueToken(context.Background(), f.app, auth.User, "user-a", "system", "", time.Hour)
	if err != nil {
		f.t.Fatal(err)
	}
	return token
}

func (f *fixture) planRun(runID string) {
	f.t.Helper()
	f.exec(`UPDATE runs SET status = 'planned', has_changes = true WHERE id = $1`, runID)
}

// A run copies the policy of its workspace, else of its project; a
// plan-only run copies none. -auto-approve is refused under a policy that
// does not allow it, and the refusal is audited.
func TestRunCopiesPolicy(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, _ := f.stateWorkspace("write")
	f.policy("", "prj-dev", 2, false, false)
	copied := func(runID string) (required *int) {
		t.Helper()
		if err := f.admin.QueryRow(context.Background(), `SELECT approvals_required FROM runs WHERE id = $1`, runID).Scan(&required); err != nil {
			t.Fatal(err)
		}
		return required
	}
	rec := f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), cliApply)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	run := decodeRun(t, rec).Data.ID
	if r := copied(run); r == nil || *r != 2 {
		t.Errorf("the project's policy was not copied: %v", r)
	}
	f.exec(`UPDATE runs SET status = 'errored', holds_workspace = false WHERE id = $1`, run)
	f.exec(`UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL, locked_at = NULL WHERE id = $1`, wsID)

	// The workspace's own policy wins.
	f.policy(wsID, "", 1, true, false)
	rec = f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), cliApply)
	if r := copied(decodeRun(t, rec).Data.ID); r == nil || *r != 1 {
		t.Errorf("the workspace's policy was not copied: %v", r)
	}
	if rec := f.createRun(f.dev, wsID, f.uploadedCV(wsID, true, false), `"refresh":true`); rec.Code != http.StatusCreated || copied(decodeRun(t, rec).Data.ID) != nil {
		t.Errorf("a plan-only run copied the policy: %d %s", rec.Code, rec.Body)
	}

	before := f.count(`SELECT count(*) FROM runs`)
	rec = f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), `"auto-apply":true,"refresh":true,"save-plan":false`)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "-auto-approve cannot be used") {
		t.Errorf("auto-apply: %d %s", rec.Code, rec.Body)
	}
	if f.count(`SELECT count(*) FROM runs`) != before || f.count(`SELECT count(*) FROM audit_log WHERE action = 'run.create' AND outcome = 'denied'
  AND details->>'reason' = 'auto_apply_needs_approval'`) != 1 {
		t.Error("the refused run was created or not audited")
	}
	// A policy that allows it lets -auto-approve apply without approvals.
	f.exec(`UPDATE approval_policies SET allow_auto_apply = true WHERE workspace_id = $1`, wsID)
	rec = f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), `"auto-apply":true,"refresh":true,"save-plan":false`)
	if rec.Code != http.StatusCreated || !decodeRun(t, rec).Data.Attributes.AutoApply {
		t.Errorf("allowed auto-apply: %d %s", rec.Code, rec.Body)
	}
}

// is-confirmable is the caller's: false for a run that waits for others'
// approvals, true for a creator whose own approval completes them; a plain
// confirmation of such a run is 409.
func TestConfirmableWithApprovals(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, _ := f.stateWorkspace("write")
	f.policy(wsID, "", 1, false, false)
	user := f.userToken()
	rec := f.createRun(user, wsID, f.uploadedCV(wsID, false, false), cliApply)
	run := decodeRun(t, rec).Data.ID
	f.planRun(run)
	confirmable := func(token string) bool {
		t.Helper()
		rec := f.do(http.MethodGet, "/api/v2/runs/"+run, token, "")
		return decodeRun(t, rec).Data.Attributes.Actions["is-confirmable"]
	}
	if confirmable(user) || confirmable(f.dev) {
		t.Error("a run that waits for others' approvals is confirmable")
	}
	if rec := f.do(http.MethodPost, "/api/v2/runs/"+run+"/actions/apply", user, ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "approval") {
		t.Errorf("confirm: %d %s", rec.Code, rec.Body)
	}
	// The refusal is audited.
	if f.count(`SELECT count(*) FROM audit_log WHERE action = 'run.apply' AND outcome = 'denied' AND target_id = $1 AND details->>'reason' = 'approval_required'`, run) != 1 {
		t.Error("the refused confirmation was not audited")
	}

	// With self-approval the creator's own yes completes them.
	f.exec(`UPDATE runs SET allow_self_approval = true WHERE id = $1`, run)
	if !confirmable(user) || confirmable(f.dev) {
		t.Error("is-confirmable is not the caller's")
	}
	if rec := f.do(http.MethodPost, "/api/v2/runs/"+run+"/actions/apply", user, ""); rec.Code != http.StatusAccepted {
		t.Fatalf("self-approval: %d %s", rec.Code, rec.Body)
	}
	if f.count(`SELECT count(*) FROM run_approvals WHERE run_id = $1 AND principal_id = 'user-a'`, run) != 1 {
		t.Error("the creator's approval was not recorded")
	}
}

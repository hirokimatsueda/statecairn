package queue

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

// approvers adds users a, b and c, the first two in the approvers' team,
// and makes run need required approvals from it, created by creator.
func (f *fixture) approvers(runID string, required int, allowSelf bool, creator string) {
	f.t.Helper()
	f.sql(`INSERT INTO users (id, github_id, github_login) VALUES ('user-a', 1, 'a'), ('user-b', 2, 'b'), ('user-c', 3, 'c') ON CONFLICT DO NOTHING`)
	f.sql(`INSERT INTO teams (id, organization_id, name) VALUES ('team-approvers', $1, 'approvers') ON CONFLICT DO NOTHING`, f.org)
	f.sql(`INSERT INTO team_members (team_id, user_id) VALUES ('team-approvers', 'user-a'), ('team-approvers', 'user-b') ON CONFLICT DO NOTHING`)
	f.sql(`UPDATE runs SET approvals_required = $2, approver_team_id = 'team-approvers', allow_self_approval = $3, created_by = $4 WHERE id = $1`,
		runID, required, allowSelf, creator)
}

func (f *fixture) planLog(runID string) string {
	f.t.Helper()
	var s string
	if err := f.admin.QueryRow(context.Background(), `SELECT coalesce(string_agg(convert_from(c.data, 'UTF8'), '' ORDER BY c.seq), '')
FROM log_chunks c JOIN plans p ON p.id = c.log_id WHERE p.run_id = $1`, runID).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func approver(id string) Actor { return Actor{OrganizationID: "", PrincipalID: id} }

// A planned run that needs two approvals waits for them, says so at the end
// of its plan's log, refuses a plain confirmation, and goes on to its
// apply once two approvers have approved.
func TestApprovals(t *testing.T) {
	f := newFixture(t, Config{})
	ctx := context.Background()
	run := f.run(f.workspace(), holding)
	f.approvers(run, 2, false, "user-a")
	f.dispatch()
	f.finish(run, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	f.want(run, "planned")
	if log := f.planLog(run); !strings.Contains(log, "needs 2 approvals") || !strings.Contains(log, "starts by itself") {
		t.Errorf("plan log:\n%s", log)
	}

	if err := f.q.Confirm(ctx, run, approver("user-b"), ""); !errors.Is(err, ErrApprovalRequired) {
		t.Errorf("confirm without approvals: %v", err)
	}
	// The creator is no approver without self-approval; user-c is not in
	// the team; a team never approves.
	for who, want := range map[string]error{"user-a": approval.ErrSelf, "user-c": approval.ErrNotApprover, "team-approvers": approval.ErrNotApprover} {
		if err := f.q.Approve(ctx, run, approver(who), ""); !errors.Is(err, want) {
			t.Errorf("%s approves: %v, want %v", who, err, want)
		}
	}
	if err := f.q.Approve(ctx, run, approver("user-b"), "looks right"); err != nil {
		t.Fatal(err)
	}
	if err := f.q.Approve(ctx, run, approver("user-b"), ""); !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("second approval by the same approver: %v", err)
	}
	f.want(run, "planned")

	// A second approver completes them.
	f.sql(`INSERT INTO users (id, github_id, github_login) VALUES ('user-d', 4, 'd')`)
	f.sql(`INSERT INTO team_members (team_id, user_id) VALUES ('team-approvers', 'user-d')`)
	if err := f.q.Approve(ctx, run, approver("user-d"), ""); err != nil {
		t.Fatal(err)
	}
	f.want(run, "apply_queued")
	var details string
	if err := f.admin.QueryRow(ctx, `SELECT details::text FROM audit_log WHERE action = 'run.apply' AND target_id = $1`, run).Scan(&details); err != nil ||
		!strings.Contains(details, `"via": "approvals"`) || !strings.Contains(details, "user-b") || !strings.Contains(details, "user-d") {
		t.Errorf("audit %s, %v", details, err)
	}
}

// A rejection discards the run at once.
func TestRejection(t *testing.T) {
	f := newFixture(t, Config{})
	ctx := context.Background()
	ws := f.workspace()
	run := f.run(ws, holding)
	f.approvers(run, 1, false, "user-c")
	f.dispatch()
	f.finish(run, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	if err := f.q.Reject(ctx, run, approver("user-a"), "wrong region"); err != nil {
		t.Fatal(err)
	}
	f.want(run, "discarded")
	if f.holder(ws) != "" {
		t.Error("the workspace is still held")
	}
	if err := f.q.Approve(ctx, run, approver("user-b"), ""); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("approving a discarded run: %v", err)
	}
}

// The creator's own confirmation counts when self-approval is allowed and
// completes the approvals: the CLI's yes applies.
func TestSelfApproval(t *testing.T) {
	f := newFixture(t, Config{})
	ctx := context.Background()
	run := f.run(f.workspace(), holding)
	f.approvers(run, 1, true, "user-a")
	f.dispatch()
	f.finish(run, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	// Another approver's confirmation (an API token) is not an approval:
	// approvers approve in the UI.
	if err := f.q.Confirm(ctx, run, approver("user-b"), ""); !errors.Is(err, ErrApprovalRequired) {
		t.Errorf("another approver's confirmation: %v", err)
	}
	if err := f.q.Confirm(ctx, run, approver("user-a"), ""); err != nil {
		t.Fatal(err)
	}
	f.want(run, "apply_queued")
}

// A saved plan is not confirmed by its approvals: its apply <file> does
// that once they are complete.
func TestSavedPlanApprovals(t *testing.T) {
	f := newFixture(t, Config{})
	ctx := context.Background()
	run := f.run(f.workspace(), savePlan)
	f.approvers(run, 1, false, "user-c")
	f.dispatch()
	f.finish(run, runs.PlanPhase, Result{Succeeded: true, HasChanges: true})
	f.want(run, "planned_and_saved")
	if log := f.planLog(run); !strings.Contains(log, "then apply the saved plan") {
		t.Errorf("plan log:\n%s", log)
	}
	if err := f.q.Confirm(ctx, run, approver("user-c"), ""); !errors.Is(err, ErrApprovalRequired) {
		t.Errorf("apply <file> before approval: %v", err)
	}
	if err := f.q.Approve(ctx, run, approver("user-a"), ""); err != nil {
		t.Fatal(err)
	}
	f.want(run, "planned_and_saved")
	if err := f.q.Confirm(ctx, run, approver("user-c"), ""); err != nil {
		t.Fatal(err)
	}
	f.want(run, "confirmed")
}

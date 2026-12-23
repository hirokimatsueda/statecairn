//go:build compat

package compattest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/queue"
)

// approvalPolicy gives the workspace a policy whose approvers' team holds
// user-a. user-a may also write in the workspace's
// project, so that a token of it can run terraform.
func (e *env) approvalPolicy(wsID string, required int, allowSelf bool) {
	e.t.Helper()
	ctx := context.Background()
	for _, sql := range []string{
		`INSERT INTO users (id, github_id, github_login) VALUES ('user-a', 101, 'a')`,
		`INSERT INTO teams (id, organization_id, name) VALUES ('team-approvers', '` + e.boot.OrganizationID + `', 'approvers')`,
		`INSERT INTO team_members (team_id, user_id) VALUES ('team-approvers', 'user-a')`,
		`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ('` + e.boot.ProjectID + `', 'team-approvers', 'write')`,
	} {
		if _, err := e.admin.Exec(ctx, sql); err != nil {
			e.t.Fatalf("%s: %v", sql, err)
		}
	}
	if _, err := e.admin.Exec(ctx, `INSERT INTO approval_policies (id, organization_id, workspace_id, approver_team_id, required_approvals, allow_self_approval)
VALUES ($1, $2, $3, 'team-approvers', $4, $5)`, id.New("ap"), e.boot.OrganizationID, wsID, required, allowSelf); err != nil {
		e.t.Fatal(err)
	}
}

// approve records user-a's approval of the workspace's only run, as the UI
// will.
func (e *env) approve(wsID string) {
	e.t.Helper()
	runs := e.runs(wsID)
	if err := e.queue.Approve(context.Background(), runs[len(runs)-1].id, queue.Actor{OrganizationID: e.boot.OrganizationID, PrincipalID: "user-a"}, ""); err != nil {
		e.t.Fatal(err)
	}
}

// Under a policy, the creator's apply asks nothing: the run is not
// confirmable for it, so the CLI ends after the plan,
// with the notice statecairn adds to the plan's log. An approval then
// starts the apply by itself.
func TestRemoteApplyNeedsApproval(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.approvalPolicy(wsID, 1, false)
	e.planChanges()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraformInput(nil, []string{"TF_INPUT=1"}, "apply", "-no-color")
	t.Logf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	if !strings.Contains(res.stdout, "needs 1 approval before it is applied") || strings.Contains(res.stdout, "Do you want to perform these actions") {
		t.Fatalf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if runs := e.runs(wsID); len(runs) != 1 || runs[0].status != "planned" {
		t.Fatalf("runs = %+v", runs)
	}
	if e.requested("/actions/apply") {
		t.Errorf("the CLI confirmed:\n%s", e.recorder.String())
	}
	e.approve(wsID)
	e.waitForRun(wsID, 1, "applied")
}

// -auto-approve under a policy that does not allow it is refused when the
// run is created, and the CLI shows why.
func TestRemoteApplyAutoApproveRefused(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.approvalPolicy(wsID, 1, false)
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraform("apply", "-input=false", "-no-color", "-auto-approve")
	t.Logf("apply: exit %d\nstderr:\n%s", res.exitCode, res.stderr)
	if res.exitCode == 0 || !strings.Contains(res.stderr, "-auto-approve cannot be used") {
		t.Fatalf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if runs := e.runs(wsID); len(runs) != 0 {
		t.Errorf("runs = %+v", runs)
	}
}

// With self-approval and one approval needed, the creator's own yes is
// the approval: the CLI asks and applies.
func TestRemoteApplySelfApproval(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.approvalPolicy(wsID, 1, true)
	token, _, _, err := auth.IssueToken(context.Background(), e.app, auth.User, "user-a", "system", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e.useToken(token)
	e.planChanges()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraformInput(answerAt("yes"), []string{"TF_INPUT=1"}, "apply", "-no-color")
	if res.exitCode != 0 || !strings.Contains(res.stdout, "Do you want to perform these actions") || !strings.Contains(res.stdout, testApplyLog[3]) {
		t.Fatalf("apply: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	if runs := e.runs(wsID); runs[0].status != "applied" {
		t.Errorf("runs = %+v", runs)
	}
}

// A saved plan under a policy is applied by apply <file> only once it is
// approved. Before, the CLI itself stops at the run's
// is-confirmable with its own "Saved plan cannot be applied" and the
// run's URL, without asking the server (tf:internal/cloud/backend_apply.go,
// unusableSavedPlanError); the reason is in the notice plan -out showed.
func TestRemoteSavedPlanNeedsApproval(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.approvalPolicy(wsID, 1, false)
	e.planChanges()
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	if out := e.run("plan", "-input=false", "-out=tfplan").stdout; !strings.Contains(out, "then apply the saved plan") {
		t.Errorf("plan -out does not show the notice:\n%s", out)
	}
	res := e.terraform("apply", "-input=false", "-no-color", "tfplan")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "Saved plan cannot be applied") || e.requested("/actions/apply") {
		t.Fatalf("apply tfplan before approval: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
	e.approve(wsID)
	res = e.terraform("apply", "-input=false", "-no-color", "tfplan")
	if res.exitCode != 0 || !strings.Contains(res.stdout, testApplyLog[3]) {
		t.Fatalf("apply tfplan: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
}

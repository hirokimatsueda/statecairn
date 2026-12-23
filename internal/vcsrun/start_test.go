package vcsrun

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/createrate"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

// latest reads the prod workspace's latest push, failing the test on an
// error.
func (f *fixture) latest() *LatestPush {
	f.t.Helper()
	l, err := Latest(context.Background(), f.p.DB, f.prod)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

// start starts a run in the prod workspace on cvID as userID.
func (f *fixture) start(cvID, userID string, planOnly bool) (string, error) {
	return StartFromUI(context.Background(), f.p.DB, Start{WorkspaceID: f.prod, ConfigVersionID: cvID, PlanOnly: planOnly, UserID: userID, RunsPerMinute: 30})
}

type uiRun struct {
	status, source, createdBy, sender, cv string
	planOnly, autoReq, auto, holds        bool
	approvals                             *int
}

func (f *fixture) uiRun(runID string) uiRun {
	f.t.Helper()
	var r uiRun
	if err := f.admin.QueryRow(context.Background(), `SELECT status, source, created_by, coalesce(vcs_sender_user_id, ''), configuration_version_id,
  plan_only, auto_apply_requested, auto_apply_effective, holds_workspace, approvals_required FROM runs WHERE id = $1`, runID).
		Scan(&r.status, &r.source, &r.createdBy, &r.sender, &r.cv, &r.planOnly, &r.autoReq, &r.auto, &r.holds, &r.approvals); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// endPushRun ends the prod workspace's push run as errored and frees the
// workspace, as an apply that failed does.
func (f *fixture) endPushRun() string {
	f.t.Helper()
	var runID string
	if err := f.admin.QueryRow(context.Background(), `UPDATE runs SET status = 'errored', holds_workspace = false
WHERE workspace_id = $1 AND source = 'github' RETURNING id`, f.prod).Scan(&runID); err != nil {
		f.t.Fatal(err)
	}
	f.sql(`UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL, locked_at = NULL WHERE id = $1`, f.prod)
	return runID
}

func refusal(t *testing.T, err error, want string) *Refused {
	t.Helper()
	var r *Refused
	if !errors.As(err, &r) || !strings.Contains(r.Reason, want) {
		t.Fatalf("got %v, want a refusal with %q", err, want)
	}
	return r
}

// A run started in the UI uses the latest push to the tracked branch and
// stops after its plan; the pusher and the starter both count as its
// creators.
func TestStartFromUI(t *testing.T) {
	f := newFixture(t)
	if l := f.latest(); l.ConfigVersionID != "" || !strings.Contains(l.Problem, "not received a push") {
		t.Fatalf("before a push: %+v", l)
	}
	f.sql(`INSERT INTO approval_policies (id, organization_id, project_id, approver_team_id, required_approvals)
VALUES ($1, $2, $3, $4, 1)`, id.New("ap"), f.org, f.project, f.writers)
	f.push(33, false)
	l := f.latest()
	if l.Problem != "" || l.SHA != sha1st || l.Branch != "main" || l.Repo != "example-org/infra" || l.Pusher != "pusher" || l.PushRunID == "" {
		t.Fatalf("latest %+v", l)
	}
	// What the page showed must still be the latest.
	_, err := f.start("cv-other", "user-writer", true)
	refusal(t, err, "newer push")

	// A plan only while the push's run waits: it does not take the
	// workspace.
	planID, err := f.start(l.ConfigVersionID, "user-octo", true)
	if err != nil {
		t.Fatal(err)
	}
	if r := f.uiRun(planID); r.source != "ui" || !r.planOnly || r.holds || r.status != "plan_queued" || r.createdBy != "user-octo" ||
		r.cv != l.ConfigVersionID || r.approvals != nil {
		t.Errorf("plan only %+v", r)
	}
	// The same kind again is refused while the first has not finished;
	// so is an apply while the push's run has not.
	_, err = f.start(l.ConfigVersionID, "user-octo", true)
	if r := refusal(t, err, "has not finished"); r.RunID != planID {
		t.Errorf("refused for %q", r.RunID)
	}
	_, err = f.start(l.ConfigVersionID, "user-octo", false)
	if r := refusal(t, err, "has not finished"); r.RunID != l.PushRunID {
		t.Errorf("refused for %q", r.RunID)
	}

	// After the push's apply failed, the same commit is applied again.
	f.endPushRun()
	applyID, err := f.start(l.ConfigVersionID, "user-octo", false)
	if err != nil {
		t.Fatal(err)
	}
	r := f.uiRun(applyID)
	if r.planOnly || r.autoReq || r.auto || !r.holds || r.status != "plan_queued" || r.createdBy != "user-octo" || r.sender != "user-writer" ||
		r.approvals == nil || *r.approvals != 1 {
		t.Errorf("apply %+v", r)
	}
	req, err := approval.ForRun(context.Background(), f.p.DB, applyID)
	if err != nil || req == nil || !req.IsCreator("user-octo") || !req.IsCreator("user-writer") {
		t.Fatalf("requirement %+v %v", req, err)
	}
	// The pusher cannot approve the change through someone else's run.
	if err := approval.CanApprove(context.Background(), f.p.DB, *req, "user-writer"); !errors.Is(err, approval.ErrSelf) {
		t.Errorf("the pusher approving: %v", err)
	}
	var audited int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.create' AND target_id = ANY($1)
AND principal_id = 'user-octo' AND details->>'via' = 'ui' AND details->>'commit_sha' = $2`, []string{planID, applyID}, sha1st).Scan(&audited); err != nil || audited != 2 {
		t.Errorf("audited %d %v", audited, err)
	}

	// The push delivered again makes nothing, though the version now has
	// runs from the UI too (the event's own run is found).
	checks := len(f.gh.created)
	f.push(33, false)
	if len(f.gh.created) != checks {
		t.Error("the push delivered again made a check run")
	}
}

// The latest push is never replaced by an older one.
func TestStartFromUIRefuses(t *testing.T) {
	cases := map[string]struct {
		setup func(f *fixture, cvID string)
		want  string
	}{
		// Fetching while the push's event waits to be tried again.
		"fetching": {func(f *fixture, cvID string) {
			f.sql(`UPDATE configuration_versions SET status = 'fetching', object_key = NULL, size_bytes = NULL, sha256 = NULL WHERE id = $1`, cvID)
			f.sql(`INSERT INTO github_deliveries (delivery_id, event, outcome) VALUES ('d-1', 'push', 'queued')`)
			f.sql(`INSERT INTO github_events (delivery_id, event, payload) VALUES ('d-1', 'push', '{}')`)
		}, "still being received"},
		// Fetching left behind by an event that failed, or is gone: it
		// will never be received.
		"fetching, event failed": {func(f *fixture, cvID string) {
			f.sql(`UPDATE configuration_versions SET status = 'fetching', object_key = NULL, size_bytes = NULL, sha256 = NULL WHERE id = $1`, cvID)
			f.sql(`INSERT INTO github_deliveries (delivery_id, event, outcome) VALUES ('d-1', 'push', 'queued')`)
			f.sql(`INSERT INTO github_events (delivery_id, event, payload, status) VALUES ('d-1', 'push', '{}', 'failed')`)
		}, "could not be received"},
		"fetching, event gone": {func(f *fixture, cvID string) {
			f.sql(`UPDATE configuration_versions SET status = 'fetching', object_key = NULL, size_bytes = NULL, sha256 = NULL WHERE id = $1`, cvID)
		}, "could not be received"},
		"errored": {func(f *fixture, cvID string) {
			f.sql(`UPDATE configuration_versions SET status = 'errored', error_message = 'Too large.', object_key = NULL, size_bytes = NULL, sha256 = NULL WHERE id = $1`, cvID)
		}, "could not be used: Too large."},
		"archived": {func(f *fixture, cvID string) {
			f.sql(`UPDATE configuration_versions SET status = 'archived', object_key = NULL WHERE id = $1`, cvID)
		}, "retention period"},
		// An older push, uploaded, does not stand in for the latest.
		"older push uploaded": {func(f *fixture, cvID string) {
			f.sql(`UPDATE configuration_versions SET created_at = created_at - interval '1 hour' WHERE id = $1`, cvID)
			f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, source, speculative, working_directory, created_by,
  vcs_repo_id, vcs_repo_full_name, vcs_branch, vcs_commit_sha, error_message)
VALUES ($1, $2, 'errored', 'github', false, 'envs/prod', 'system', 555, 'example-org/infra', 'main', $3, 'Bad link.')`,
				id.New("cv"), f.prod, sha2nd)
		}, "Bad link."},
		"branch changed": {func(f *fixture, _ string) {
			f.sql(`UPDATE workspace_vcs SET branch = 'release' WHERE workspace_id = $1`, f.prod)
		}, "link to GitHub changed"},
		"working directory changed": {func(f *fixture, _ string) {
			f.sql(`UPDATE workspace_vcs SET working_directory = 'envs/other' WHERE workspace_id = $1`, f.prod)
		}, "link to GitHub changed"},
		"local execution": {func(f *fixture, _ string) {
			f.sql(`UPDATE workspaces SET execution_mode = 'local' WHERE id = $1`, f.prod)
		}, "local execution"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.push(33, false)
			f.endPushRun()
			l := f.latest()
			c.setup(f, l.ConfigVersionID)
			_, err := f.start(l.ConfigVersionID, "user-writer", true)
			refusal(t, err, c.want)
			if l := f.latest(); name != "local execution" && !strings.Contains(l.Problem, c.want) {
				t.Errorf("problem %q", l.Problem)
			}
		})
	}
}

func TestStartFromUINotLinked(t *testing.T) {
	f := newFixture(t)
	f.sql(`DELETE FROM workspace_vcs WHERE workspace_id = $1`, f.prod)
	if _, err := Latest(context.Background(), f.p.DB, f.prod); !errors.Is(err, ErrNotLinked) {
		t.Errorf("latest: %v", err)
	}
	if _, err := f.start("cv-x", "user-writer", true); !errors.Is(err, ErrNotLinked) {
		t.Errorf("start: %v", err)
	}
}

// Runs started in the UI count against the user's creation limit, with
// those created through the API.
func TestStartFromUIRateLimit(t *testing.T) {
	f := newFixture(t)
	f.push(33, false)
	l := f.latest()
	start := func() error {
		_, err := StartFromUI(context.Background(), f.p.DB, Start{WorkspaceID: f.prod, ConfigVersionID: l.ConfigVersionID, PlanOnly: true,
			UserID: "user-writer", RunsPerMinute: 1})
		return err
	}
	if err := start(); err != nil {
		t.Fatal(err)
	}
	var limited *createrate.Limited
	if err := start(); !errors.As(err, &limited) || limited.Limit != 1 {
		t.Errorf("second: %v", err)
	}
}

// The pusher is looked up when the run is started: one who signed in only
// after the push still counts as the change's creator.
// A forced push is shown.
func TestStartFromUIPusherLater(t *testing.T) {
	f := newFixture(t)
	f.push(99, true) // GitHub user 99 is not a statecairn user yet
	f.endPushRun()
	if r := f.pushRuns()[f.prod]; r.senderUser != "" {
		t.Fatalf("push run %+v", r)
	}
	f.sql(`INSERT INTO users (id, github_id, github_login, is_disabled) VALUES ('user-late', 99, 'late', true)`)
	l := f.latest()
	if !l.Forced {
		t.Errorf("latest %+v", l)
	}
	runID, err := f.start(l.ConfigVersionID, "user-octo", false)
	if err != nil {
		t.Fatal(err)
	}
	if r := f.uiRun(runID); r.sender != "user-late" {
		t.Errorf("run %+v", r)
	}
}

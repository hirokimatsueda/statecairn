package vcsrun

import (
	"context"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

// A push by someone who may apply, to a workspace that applies merges and
// has no policy, applies by itself (T2). Every workspace that tracks
// the branch is planned, whatever the push changed.
func TestPushApplies(t *testing.T) {
	f := newFixture(t)
	f.push(33, false)
	got := f.pushRuns()
	if len(got) != 2 {
		t.Fatalf("runs %+v", got)
	}
	for _, ws := range []string{f.prod, f.dev} {
		r := got[ws]
		// Each workspace is free, so its run takes it at once.
		if r.planOnly || !r.autoReq || !r.auto || !r.holds || r.status != "plan_queued" || r.senderUser != "user-writer" || r.approvals != nil {
			t.Errorf("%s: %+v", ws, r)
		}
	}
	var holder string
	if err := f.admin.QueryRow(context.Background(), `SELECT coalesce(current_run_id, '') FROM workspaces WHERE id = $1`, f.prod).Scan(&holder); err != nil || holder == "" {
		t.Errorf("workspace not held: %q %v", holder, err)
	}
	if len(f.gh.created) != 2 || f.gh.created[0].HeadSHA != sha1st || f.gh.created[0].Status != githubapp.CheckQueued {
		t.Errorf("check runs %+v", f.gh.created)
	}
	// The same push again makes nothing new.
	f.push(33, false)
	if len(f.pushRuns()) != 2 || len(f.gh.created) != 2 {
		t.Error("repeated push made more runs")
	}
}

func TestPushWaits(t *testing.T) {
	cases := map[string]struct {
		setup  func(f *fixture)
		sender int64
		check  func(t *testing.T, f *fixture, r pushRun)
	}{
		// A pusher without write, or unknown to statecairn, has the plan
		// wait for someone who may apply (T2).
		"pusher may only plan": {nil, 31, func(t *testing.T, f *fixture, r pushRun) {
			if !r.autoReq || r.auto || r.senderUser != "user-octo" {
				t.Errorf("%+v", r)
			}
		}},
		"unknown pusher": {nil, 99, func(t *testing.T, f *fixture, r pushRun) {
			if !r.autoReq || r.auto || r.senderUser != "" {
				t.Errorf("%+v", r)
			}
		}},
		"workspace does not apply merges": {func(f *fixture) {
			f.sql(`UPDATE workspace_vcs SET apply_on_merge = false`)
		}, 33, func(t *testing.T, f *fixture, r pushRun) {
			if r.autoReq || r.auto {
				t.Errorf("%+v", r)
			}
		}},
		// Under a policy the run always waits for its approvals, even
		// with allow_auto_apply; the pusher counts as its creator
		// for self-approval.
		"policy": {func(f *fixture) {
			f.sql(`INSERT INTO approval_policies (id, organization_id, project_id, approver_team_id, required_approvals, allow_auto_apply)
VALUES ($1, $2, $3, $4, 2, true)`, id.New("ap"), f.org, f.project, f.writers)
		}, 33, func(t *testing.T, f *fixture, r pushRun) {
			if !r.autoReq || r.auto || r.approvals == nil || *r.approvals != 2 {
				t.Errorf("%+v", r)
			}
			var runID string
			if err := f.admin.QueryRow(context.Background(), `SELECT id FROM runs WHERE workspace_id = $1`, f.prod).Scan(&runID); err != nil {
				t.Fatal(err)
			}
			req, err := approval.ForRun(context.Background(), f.p.DB, runID)
			if err != nil || req == nil || !req.IsCreator("user-writer") {
				t.Fatalf("requirement %+v %v", req, err)
			}
			if err := approval.CanApprove(context.Background(), f.p.DB, *req, "user-writer"); err != approval.ErrSelf {
				t.Errorf("the pusher approving: %v", err)
			}
		}},
		// A busy workspace makes the run wait as pending.
		"busy workspace": {func(f *fixture) {
			f.sql(`UPDATE workspaces SET locked_by_kind = 'principal', locked_by_id = 'user-writer', locked_at = now() WHERE id = $1`, f.prod)
		}, 33, func(t *testing.T, f *fixture, r pushRun) {
			if r.status != "pending" || r.holds || !r.auto {
				t.Errorf("%+v", r)
			}
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if c.setup != nil {
				c.setup(f)
			}
			f.push(c.sender, false)
			r, ok := f.pushRuns()[f.prod]
			if !ok {
				t.Fatal("no run")
			}
			c.check(t, f, r)
		})
	}
}

// Only the branch's head, as GitHub says it is now, is applied (T7).
func TestPushNotHead(t *testing.T) {
	for name, head := range map[string]string{"newer head": sha2nd, "branch gone": ""} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.gh.head = head
			f.push(33, false)
			if len(f.pushRuns()) != 0 || f.gh.tarballs != 0 || len(f.gh.created) != 0 {
				t.Errorf("applied: %+v", f.pushRuns())
			}
			var n int
			if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.create' AND outcome = 'denied'
  AND details->>'reason' = 'not_branch_head'`).Scan(&n); err != nil || n != 1 {
				t.Errorf("audited %d %v", n, err)
			}
		})
	}
}

func TestForcedPush(t *testing.T) {
	f := newFixture(t)
	f.push(33, true)
	r := f.pushRuns()[f.prod]
	if !r.forced {
		t.Errorf("%+v", r)
	}
	var message string
	if err := f.admin.QueryRow(context.Background(), `SELECT message FROM runs WHERE workspace_id = $1`, f.prod).Scan(&message); err != nil || message != "GitHub forced push to main (1111111)" {
		t.Errorf("message %q %v", message, err)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.create' AND (details->>'forced')::boolean`).Scan(&n); err != nil || n != 2 {
		t.Errorf("audited %d %v", n, err)
	}
}

func TestPushOfAnotherBranch(t *testing.T) {
	f := newFixture(t)
	e := f.pushEvent()
	e.Ref = "refs/heads/feature"
	if err := f.p.Process(context.Background(), "push", e); err != nil {
		t.Fatal(err)
	}
	// An untracked branch is not even read.
	if len(f.pushRuns()) != 0 || f.gh.branchReads != 0 {
		t.Error("an untracked branch was planned")
	}
	// A tracked name that cannot be read safely is not applied.
	f.sql(`UPDATE workspace_vcs SET branch = 'feat ure'`)
	e.Ref = "refs/heads/feat ure"
	if err := f.p.Process(context.Background(), "push", e); err != nil {
		t.Fatal(err)
	}
	if len(f.pushRuns()) != 0 || f.gh.branchReads != 0 {
		t.Error("an unsupported branch name was planned")
	}
}

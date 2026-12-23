package queue

import (
	"context"
	"errors"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
)

// uploadedCV adds an uploaded configuration version to workspace wsID.
func (f *fixture) uploadedCV(wsID string, speculative bool) string {
	f.t.Helper()
	cvID := id.New("cv")
	f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, speculative, object_key, size_bytes, sha256, created_by)
VALUES ($1, $2, 'uploaded', $3, 'k', 1, decode(repeat('00', 32), 'hex'), 'system')`, cvID, wsID, speculative)
	return cvID
}

// create runs CreateRun in its own transaction, as the callers do.
func (f *fixture) create(wsID string, n NewRun) (Created, error) {
	f.t.Helper()
	var c Created
	err := pgx.BeginFunc(context.Background(), f.app, func(tx pgx.Tx) error {
		ws, err := LockWorkspace(context.Background(), tx, wsID)
		if err != nil {
			return err
		}
		c, err = CreateRun(context.Background(), tx, ws, n)
		return err
	})
	return c, err
}

// createdRow is what CreateRun wrote for a run.
type createdRow struct {
	status, planStatus                   string
	holds, autoApply, requested, refresh bool
	queued                               bool
	required                             *int
	source                               string
	installation                         *int64
	pr                                   *int
	sha, login, senderUser               *string
	forced                               bool
	targets                              []string
}

func (f *fixture) createdRow(runID string) createdRow {
	f.t.Helper()
	var r createdRow
	if err := f.admin.QueryRow(context.Background(), `SELECT r.status, p.status, r.holds_workspace, r.auto_apply_effective, r.auto_apply_requested,
  r.refresh, r.queued_at IS NOT NULL, r.approvals_required, r.source, r.vcs_installation_id, r.vcs_pr_number, r.vcs_commit_sha,
  r.vcs_sender_login, r.vcs_sender_user_id, r.vcs_forced, r.target_addrs
FROM runs r JOIN plans p ON p.run_id = r.id JOIN applies a ON a.run_id = r.id WHERE r.id = $1`, runID).
		Scan(&r.status, &r.planStatus, &r.holds, &r.autoApply, &r.requested, &r.refresh, &r.queued, &r.required, &r.source,
			&r.installation, &r.pr, &r.sha, &r.login, &r.senderUser, &r.forced, &r.targets); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// TestCreateRunPlacement: a run that holds its workspace while planning
// takes a free workspace at once, unless a run waits before it; other runs
// are queued without taking it.
func TestCreateRunPlacement(t *testing.T) {
	f := newFixture(t, Config{})
	always := func(*approval.Policy) (bool, error) { return true, nil }
	for _, tc := range []struct {
		name       string
		kind       runs.Kind
		busy       bool // another run waits for the workspace
		autoApply  func(*approval.Policy) (bool, error)
		requested  bool
		wantStatus string
		wantHolds  bool
		wantAuto   bool
	}{
		{name: "free", wantStatus: "plan_queued", wantHolds: true},
		{name: "someone waits", busy: true, wantStatus: "pending"},
		{name: "plan only", kind: runs.Kind{PlanOnly: true}, busy: true, wantStatus: "plan_queued"},
		{name: "save plan", kind: runs.Kind{SavePlan: true}, wantStatus: "plan_queued"},
		{name: "auto apply", autoApply: always, requested: true, wantStatus: "plan_queued", wantHolds: true, wantAuto: true},
		{name: "auto apply not asked", autoApply: always, wantStatus: "plan_queued", wantHolds: true},
		{name: "auto apply asked in the kind only", kind: runs.Kind{AutoApply: true}, wantStatus: "plan_queued", wantHolds: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wsID := f.workspace()
			if tc.busy {
				f.run(wsID, holding)
			}
			c, err := f.create(wsID, NewRun{ConfigVersionID: f.uploadedCV(wsID, tc.kind.PlanOnly), Source: "cli", Kind: tc.kind,
				AutoApply: tc.autoApply, AutoApplyRequested: tc.requested, CreatedBy: "user-a"})
			if err != nil {
				t.Fatal(err)
			}
			r := f.createdRow(c.ID)
			if r.status != tc.wantStatus || string(c.Status) != tc.wantStatus || r.holds != tc.wantHolds || r.autoApply != tc.wantAuto || c.Kind.AutoApply != tc.wantAuto ||
				r.requested != tc.requested {
				t.Errorf("status %s (returned %s), holds %v, auto-apply %v (returned %v, requested %v)", r.status, c.Status, r.holds, r.autoApply, c.Kind.AutoApply, r.requested)
			}
			wantPlan := "pending"
			if tc.wantStatus == "plan_queued" {
				wantPlan = "queued"
			}
			if r.planStatus != wantPlan || r.queued != (tc.wantStatus == "plan_queued") {
				t.Errorf("plan %s, queued_at set %v", r.planStatus, r.queued)
			}
			want := ""
			if tc.wantHolds {
				want = c.ID
			}
			if got := f.holder(wsID); got != want {
				t.Errorf("workspace held by %q, want %q", got, want)
			}
			if !r.refresh || r.targets == nil || len(r.targets) != 0 || r.installation != nil || r.sha != nil || r.forced {
				t.Errorf("defaults: %+v", r)
			}
		})
	}
}

// TestCreateRunPolicy: a run that may apply copies the workspace's
// approval policy and passes it to AutoApply, whose refusal is returned
// and creates nothing; a plan-only run copies none.
func TestCreateRunPolicy(t *testing.T) {
	f := newFixture(t, Config{})
	wsID := f.workspace()
	f.sql(`INSERT INTO teams (id, organization_id, name) VALUES ('team-approvers', $1, 'approvers')`, f.org)
	f.sql(`INSERT INTO approval_policies (id, organization_id, workspace_id, required_approvals, approver_team_id) VALUES ('ap-1', $1, $2, 2, 'team-approvers')`,
		f.org, wsID)

	var seen *approval.Policy
	c, err := f.create(wsID, NewRun{ConfigVersionID: f.uploadedCV(wsID, false), Source: "cli", CreatedBy: "user-a", AutoApplyRequested: true,
		AutoApply: func(p *approval.Policy) (bool, error) { seen = p; return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if seen == nil || seen.ID != "ap-1" || c.Policy == nil || c.Policy.ID != "ap-1" {
		t.Errorf("policy seen %+v, returned %+v", seen, c.Policy)
	}
	if r := f.createdRow(c.ID); r.required == nil || *r.required != 2 {
		t.Errorf("approvals_required = %v", r.required)
	}

	spec, err := f.create(wsID, NewRun{ConfigVersionID: f.uploadedCV(wsID, true), Source: "cli", CreatedBy: "user-a", Kind: runs.Kind{PlanOnly: true},
		AutoApply: func(p *approval.Policy) (bool, error) { seen = p; return false, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if seen != nil || spec.Policy != nil || f.createdRow(spec.ID).required != nil {
		t.Errorf("plan-only run: policy seen %+v, returned %+v", seen, spec.Policy)
	}

	refused := errors.New("refused")
	var before int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM runs`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := f.create(wsID, NewRun{ConfigVersionID: f.uploadedCV(wsID, false), Source: "cli", CreatedBy: "user-a",
		AutoApply: func(*approval.Policy) (bool, error) { return false, refused }}); !errors.Is(err, refused) {
		t.Errorf("err = %v, want the refusal", err)
	}
	var after int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM runs`).Scan(&after); err != nil || after != before {
		t.Errorf("runs %d before, %d after a refusal (%v)", before, after, err)
	}
}

// TestCreateRunVCS: the vcs_* columns are written for a run from GitHub
// only, which must come with them.
func TestCreateRunVCS(t *testing.T) {
	f := newFixture(t, Config{})
	wsID := f.workspace()
	pr := 7
	user := "user-a"
	vcs := &VCS{InstallationID: 1 << 40, RepoID: 2, PRNumber: &pr, CommitSHA: "0123456789abcdef0123456789abcdef01234567", SenderID: 3, SenderLogin: "a", Forced: true}
	c, err := f.create(wsID, NewRun{ConfigVersionID: f.uploadedCV(wsID, true), Source: "github", Kind: runs.Kind{PlanOnly: true},
		CreatedBy: "system", SenderUserID: &user, VCS: vcs})
	if err != nil {
		t.Fatal(err)
	}
	r := f.createdRow(c.ID)
	if r.source != "github" || r.installation == nil || *r.installation != 1<<40 || r.pr == nil || *r.pr != 7 || r.sha == nil || *r.sha != vcs.CommitSHA ||
		r.login == nil || *r.login != "a" || r.senderUser == nil || *r.senderUser != user || !r.forced {
		t.Errorf("vcs columns: %+v", r)
	}

	for name, n := range map[string]NewRun{
		"github without VCS": {Source: "github", CreatedBy: "system"},
		"VCS from elsewhere": {Source: "ui", CreatedBy: "user-a", VCS: vcs},
		"no source":          {CreatedBy: "user-a"},
		"no creator":         {Source: "cli"},
	} {
		if n.ConfigVersionID == "" {
			n.ConfigVersionID = f.uploadedCV(wsID, false)
		}
		if _, err := f.create(wsID, n); err == nil {
			t.Errorf("%s: created", name)
		}
	}
}

package queue

import (
	"context"
	"errors"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
)

// Workspace is a workspace whose row a transaction locked to create a run
// in it. The row lock orders concurrent creations in one workspace.
type Workspace struct {
	ID, OrganizationID string
	ExecutionMode      string
	TerraformVersion   string
	// AutoApply is the workspace's Auto Apply setting.
	AutoApply bool
	// Linked tells that the workspace is linked to a GitHub repository.
	Linked bool
	// free: no run holds the workspace and nobody locked it.
	free bool
}

// LockWorkspace locks workspace wsID's row in tx and reads what creating a
// run needs. Callers take the creation rate limit's lock before it, so
// that the locks are always taken in one order.
func LockWorkspace(ctx context.Context, tx pgx.Tx, wsID string) (*Workspace, error) {
	w := &Workspace{ID: wsID}
	err := tx.QueryRow(ctx, `SELECT organization_id, execution_mode, terraform_version, auto_apply,
  current_run_id IS NULL AND locked_by_kind IS NULL, EXISTS (SELECT 1 FROM workspace_vcs WHERE workspace_id = w.id)
FROM workspaces w WHERE id = $1 FOR UPDATE`, wsID).
		Scan(&w.OrganizationID, &w.ExecutionMode, &w.TerraformVersion, &w.AutoApply, &w.free, &w.Linked)
	if err != nil {
		return nil, err
	}
	return w, nil
}

// VCS is where a run from a GitHub event comes from (source github).
type VCS struct {
	InstallationID, RepoID int64
	PRNumber               *int // nil for a push
	CommitSHA              string
	SenderID               int64
	SenderLogin            string
	Forced                 bool
}

// NewRun is a run to create. The zero value of each field is the usual
// choice; Source, ConfigVersionID and CreatedBy are required.
type NewRun struct {
	// ID is the run's ID; "" makes one. The API makes it first, to seal
	// the run variables to it.
	ID              string
	ConfigVersionID string // an uploaded version of the workspace
	// Source is cli, github, ui or drift.
	Source  string
	Message string
	// Kind is the run's kind; its AutoApply is decided by AutoApply.
	Kind runs.Kind
	// AutoApplyRequested is recorded as asked (auto_apply_requested).
	AutoApplyRequested bool
	// AutoApply decides whether the run applies by itself, given the
	// approval policy that applies to it (nil when none does, or for a
	// plan-only run). It may refuse the run with an error, which CreateRun
	// returns as is. nil: the run never applies by itself.
	AutoApply func(policy *approval.Policy) (bool, error)

	IsDestroy, RefreshOnly, SkipRefresh bool
	TargetAddrs, ReplaceAddrs           []string
	// VariablesCiphertext is the sealed -var values, nil for none.
	VariablesCiphertext []byte

	CreatedBy string
	// SenderUserID is the statecairn user the commit's pusher maps to,
	// treated as the run's creator by the approval rules.
	SenderUserID *string
	VCS          *VCS // set exactly for source github
}

// Created is a run CreateRun made.
type Created struct {
	ID     string
	Status runs.Status
	// Kind is the run's kind, with AutoApply as decided.
	Kind runs.Kind
	// Policy is the approval policy the run copied, nil for none.
	Policy *approval.Policy
}

// CreateRun creates run n in workspace w, whose row tx locked.
// A run that may apply copies the approval policy
// that applies now, so that loosening the policy later
// does not let it skip its approvals. A run that holds its workspace while
// planning takes the workspace at once when it is free and no run waits
// before it; the run is then plan_queued, else pending. Its plan and its
// apply are created with it. The caller checks the configuration version
// and records the creation in the audit log.
func CreateRun(ctx context.Context, tx pgx.Tx, w *Workspace, n NewRun) (Created, error) {
	if n.Source == "" || n.ConfigVersionID == "" || n.CreatedBy == "" || (n.Source == "github") != (n.VCS != nil) {
		return Created{}, errors.New("queue: incomplete run")
	}
	c := Created{ID: n.ID, Kind: n.Kind}
	if c.ID == "" {
		c.ID = id.New("run")
	}
	c.Kind.AutoApply = false
	if !c.Kind.PlanOnly {
		var err error
		if c.Policy, err = approval.ForWorkspace(ctx, tx, w.ID); err != nil {
			return Created{}, err
		}
	}
	if n.AutoApply != nil {
		auto, err := n.AutoApply(c.Policy)
		if err != nil {
			return Created{}, err
		}
		// Never a run that applies by itself unless that was asked.
		c.Kind.AutoApply = auto && n.AutoApplyRequested
	}
	acquired := false
	if c.Kind.HoldsWhilePlanning() && w.free {
		// Runs that wait include confirmed saved plans, as for the
		// dispatcher.
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM runs r WHERE r.workspace_id = $1 AND `+Waiting+`)`, w.ID).Scan(&waiting); err != nil {
			return Created{}, err
		}
		acquired = !waiting
	}
	c.Status = runs.Initial(c.Kind, acquired)

	var required *int
	var approverTeam *string
	var allowSelf *bool
	if c.Policy != nil {
		required, approverTeam, allowSelf = &c.Policy.Required, &c.Policy.ApproverTeamID, &c.Policy.AllowSelf
	}
	// The vcs_* columns are NULL for a run that is not from GitHub.
	var installation, repo, sender *int64
	var pr *int
	var sha, login *string
	forced := false
	if v := n.VCS; v != nil {
		installation, repo, sender, pr, sha, login, forced = &v.InstallationID, &v.RepoID, &v.SenderID, v.PRNumber, &v.CommitSHA, &v.SenderLogin, v.Forced
	}
	if _, err := tx.Exec(ctx, `INSERT INTO runs (id, workspace_id, configuration_version_id, status, source, message,
  plan_only, save_plan, is_destroy, refresh, refresh_only, auto_apply_requested, auto_apply_effective, target_addrs, replace_addrs,
  terraform_version, holds_workspace, queued_at, created_by, variables_ciphertext, approvals_required, approver_team_id, allow_self_approval,
  vcs_installation_id, vcs_repo_id, vcs_pr_number, vcs_commit_sha, vcs_sender_id, vcs_sender_login, vcs_sender_user_id, vcs_forced)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, CASE WHEN $4 = 'plan_queued' THEN now() END,
  $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30)`,
		c.ID, w.ID, n.ConfigVersionID, string(c.Status), n.Source, n.Message,
		c.Kind.PlanOnly, c.Kind.SavePlan, n.IsDestroy, !n.SkipRefresh, n.RefreshOnly, n.AutoApplyRequested, c.Kind.AutoApply,
		nonNil(n.TargetAddrs), nonNil(n.ReplaceAddrs),
		w.TerraformVersion, acquired, n.CreatedBy, n.VariablesCiphertext, required, approverTeam, allowSelf,
		installation, repo, pr, sha, sender, login, n.SenderUserID, forced); err != nil {
		return Created{}, err
	}
	planStatus := "pending"
	if c.Status == runs.PlanQueued {
		planStatus = "queued"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO plans (id, run_id, status) VALUES ($1, $2, $3)`, id.New("plan"), c.ID, planStatus); err != nil {
		return Created{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO applies (id, run_id) VALUES ($1, $2)`, id.New("apply"), c.ID); err != nil {
		return Created{}, err
	}
	if acquired {
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET current_run_id = $2, locked_by_kind = 'run', locked_by_id = $2, locked_at = now(), updated_at = now()
WHERE id = $1`, w.ID, c.ID); err != nil {
			return Created{}, err
		}
	}
	return c, nil
}

// nonNil turns nil into an empty list, for the NOT NULL array columns.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

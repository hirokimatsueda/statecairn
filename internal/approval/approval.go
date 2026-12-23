// Package approval decides whether a run needs approvals before its apply,
// who may approve it and whether enough have.
// The API, the UI and the queue share these rules; the queue enforces
// them under the run's row lock.
package approval

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// Policy is an approval policy.
type Policy struct {
	ID, OrganizationID        string
	ProjectID, WorkspaceID    string // one is set
	ApproverTeamID            string
	Required                  int
	AllowSelf, AllowAutoApply bool
}

const policyColumns = `id, organization_id, coalesce(project_id, ''), coalesce(workspace_id, ''), approver_team_id, required_approvals,
  allow_self_approval, allow_auto_apply`

func scanPolicy(row pgx.Row) (*Policy, error) {
	var p Policy
	err := row.Scan(&p.ID, &p.OrganizationID, &p.ProjectID, &p.WorkspaceID, &p.ApproverTeamID, &p.Required, &p.AllowSelf, &p.AllowAutoApply)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &p, err
}

// ForWorkspace returns the policy that applies to the workspace: its own,
// else its project's, else nil (no approval needed).
func ForWorkspace(ctx context.Context, q db.Querier, workspaceID string) (*Policy, error) {
	return scanPolicy(q.QueryRow(ctx, `SELECT `+policyColumns+` FROM approval_policies
WHERE workspace_id = $1 OR project_id = (SELECT project_id FROM workspaces WHERE id = $1)
ORDER BY workspace_id IS NULL LIMIT 1`, workspaceID))
}

// Requirement is what a run copied from its policy.
type Requirement struct {
	Required       int
	ApproverTeamID string
	AllowSelf      bool
	// Creators are who count as the run's creators: who created it (a
	// user or a team; the system for a run from GitHub) and the user the
	// pusher of its commit maps to, if any. For a run from a GitHub push
	// that is the pusher; for a run
	// started in the UI on a pushed commit, both the user who started it
	// and the pusher, so that a pusher cannot
	// approve their own change by having someone else start the run.
	Creators []string
}

// IsCreator tells whether principalID is one of the run's creators.
func (r Requirement) IsCreator(principalID string) bool {
	return slices.Contains(r.Creators, principalID)
}

// ForRun reads the requirement a run copied; nil when it needs none.
func ForRun(ctx context.Context, q db.Querier, runID string) (*Requirement, error) {
	var req Requirement
	var required *int
	var team, sender *string
	var self *bool
	var createdBy string
	if err := q.QueryRow(ctx, `SELECT approvals_required, approver_team_id, allow_self_approval, created_by, vcs_sender_user_id FROM runs WHERE id = $1`, runID).
		Scan(&required, &team, &self, &createdBy, &sender); err != nil {
		return nil, err
	}
	if required == nil {
		return nil, nil
	}
	req.Required, req.ApproverTeamID, req.AllowSelf = *required, *team, *self
	req.Creators = []string{createdBy}
	if sender != nil && *sender != createdBy {
		req.Creators = append(req.Creators, *sender)
	}
	return &req, nil
}

// Why an approver may not approve.
var (
	ErrNotApprover = errors.New("only members of the approvers' team may approve this run")
	ErrSelf        = errors.New("the run's creator may not approve it")
)

// CanApprove checks that principal (user-… or team-…) may approve a run
// with req: a user, a member of the approvers' team now, and not the
// run's creator unless self-approval is allowed. Teams cannot
// approve: approval is a person's decision.
func CanApprove(ctx context.Context, q db.Querier, req Requirement, principalID string) error {
	if req.IsCreator(principalID) && !req.AllowSelf {
		return ErrSelf
	}
	var member bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM team_members m JOIN users u ON u.id = m.user_id
WHERE m.team_id = $1 AND m.user_id = $2 AND NOT u.is_disabled)`, req.ApproverTeamID, principalID).Scan(&member); err != nil {
		return err
	}
	if !member {
		return ErrNotApprover
	}
	return nil
}

// Approvals counts the approvals recorded for a run. Only approvers that
// CanApprove allowed are recorded, so every one counts.
func Approvals(ctx context.Context, q db.Querier, runID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM run_approvals WHERE run_id = $1 AND decision = 'approve'`, runID).Scan(&n)
	return n, err
}

// Completes reports whether an approval by principalID would make the
// run's approvals enough: the run's own creator confirming in the CLI under
// a policy that allows self-approval.
func Completes(ctx context.Context, q db.Querier, runID string, req Requirement, principalID string) (bool, error) {
	// Only the creator's own confirmation, under a policy that allows
	// self-approval, counts as an approval: other approvers approve in the
	// UI, so that a stolen token of an approver cannot approve through the
	// API.
	if !req.IsCreator(principalID) || !req.AllowSelf {
		return false, nil
	}
	if err := CanApprove(ctx, q, req, principalID); err != nil {
		if errors.Is(err, ErrSelf) || errors.Is(err, ErrNotApprover) {
			return false, nil
		}
		return false, err
	}
	var decided bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_approvals WHERE run_id = $1 AND principal_id = $2)`, runID, principalID).Scan(&decided); err != nil {
		return false, err
	}
	if decided {
		return false, nil
	}
	n, err := Approvals(ctx, q, runID)
	return err == nil && n+1 >= req.Required, err
}

// PlanNotice is added to the end of the plan log of a run that waits for
// approvals, since the CLI ends after the plan without asking.
// A saved plan is applied by its apply <file> once approved.
func PlanNotice(required int, saved bool) string {
	s := "s"
	if required == 1 {
		s = ""
	}
	then := "the apply then starts by itself"
	if saved {
		then = "then apply the saved plan"
	}
	return fmt.Sprintf("\nstatecairn: this run needs %d approval%s before it is applied.\n"+
		"statecairn: approvers approve it on the run's page in the statecairn UI; %s.\n", required, s, then)
}

package ui

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/jackc/pgx/v5"
)

// workspaceOverview is the workspace overview page's data.
type workspaceOverview struct {
	Project, ExecutionMode, TerraformVersion string
	AutoApply                                bool
	ProviderLockRequired                     bool // set by an administrative command only
	Lock                                     *lockView
	Repo                                     *repoView
	LatestRun                                *runItem
	WaitingRunID                             string     // the run that holds the workspace until it is confirmed, if any
	Tags                                     []tagView  // all of them, by key
	CanEditTags                              bool       // maintain or admin
	Start                                    *startView // for a workspace linked to GitHub
	Drift                                    *driftView // for a workspace with a drift check
	Link                                     *linkView  // for the project's administrators, when the project has an App
}

// tagView is one of a workspace's tags. Value is "" for a key-only tag.
type tagView struct{ Key, Value string }

// lockView is who holds a workspace's lock.
type lockView struct {
	RunID  string // set when a run holds it
	Holder string // a user's login or a team's name, when a principal does
	Reason string
	At     time.Time
}

// repoView is the repository a workspace is linked to (workspace_vcs).
// The numeric repository ID, which matching uses, is not shown.
type repoView struct {
	FullName, Branch, WorkingDirectory string
	PRPlans, ApplyOnMerge              bool
}

// overview serves GET /app/orgs/{org}/workspaces/{ws}, the first page of
// a workspace. It needs read on the workspace, like its runs.
func (h *handler) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	org, ws := r.PathValue("org"), r.PathValue("ws")
	wsID, err := h.readableWorkspace(r, org, ws)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var o workspaceOverview
	role, err := auth.AuthorizeRole(ctx, h.db, h.principal(r), auth.ReadWorkspace, wsID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	// No tag form in maintenance mode, which refuses the change.
	o.CanEditTags = auth.Allows(role, auth.UpdateWorkspace) && !h.inMaintenance(r)
	var lockKind, lockID *string
	var lock lockView
	var lockAt *time.Time
	err = h.db.QueryRow(ctx, `SELECT p.name, w.execution_mode, w.terraform_version, w.auto_apply, w.provider_lock_required,
  w.locked_by_kind, w.locked_by_id, w.locked_reason, w.locked_at,
  COALESCE((SELECT github_login FROM users WHERE id = w.locked_by_id), (SELECT name FROM teams WHERE id = w.locked_by_id), w.locked_by_id, '')
FROM workspaces w JOIN projects p ON p.id = w.project_id WHERE w.id = $1`, wsID).Scan(
		&o.Project, &o.ExecutionMode, &o.TerraformVersion, &o.AutoApply, &o.ProviderLockRequired,
		&lockKind, &lockID, &lock.Reason, &lockAt, &lock.Holder)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if lockKind != nil {
		if *lockKind == "run" {
			lock.RunID, lock.Holder = *lockID, ""
		}
		if lockAt != nil {
			lock.At = *lockAt
		}
		o.Lock = &lock
	}
	var repo repoView
	err = h.db.QueryRow(ctx, `SELECT repo_full_name, branch, working_directory, pr_plans_enabled, apply_on_merge
FROM workspace_vcs WHERE workspace_id = $1`, wsID).Scan(&repo.FullName, &repo.Branch, &repo.WorkingDirectory, &repo.PRPlans, &repo.ApplyOnMerge)
	switch {
	case err == nil:
		o.Repo = &repo
		if o.Start, err = h.startOf(r, wsID, role); err != nil {
			h.internalError(w, r, err)
			return
		}
		if o.Drift, err = h.driftOf(ctx, wsID); err != nil {
			h.internalError(w, r, err)
			return
		}
	case !errors.Is(err, pgx.ErrNoRows):
		h.internalError(w, r, err)
		return
	}
	if o.Link, err = h.linkOf(r, wsID); err != nil {
		h.internalError(w, r, err)
		return
	}
	rows, err := h.db.Query(ctx, `SELECT key, value FROM workspace_tags WHERE workspace_id = $1 ORDER BY key`, wsID)
	if err == nil {
		o.Tags, err = pgx.CollectRows(rows, pgx.RowToStructByPos[tagView])
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	latest, err := scanRunItem(h.db.QueryRow(ctx, `SELECT `+runItemColumns+`
FROM runs r JOIN plans p ON p.run_id = r.id JOIN applies a ON a.run_id = r.id
WHERE r.workspace_id = $1 ORDER BY r.created_at DESC, r.id DESC LIMIT 1`, wsID))
	switch {
	case err == nil:
		o.LatestRun = &latest
	case !errors.Is(err, pgx.ErrNoRows):
		h.internalError(w, r, err)
		return
	}
	// Not necessarily the latest run: plan-only runs do not wait for it. A
	// saved plan is left out, since it does not hold the workspace.
	err = h.db.QueryRow(ctx, `SELECT id FROM runs WHERE workspace_id = $1 AND status = 'planned' ORDER BY created_at, id LIMIT 1`, wsID).Scan(&o.WaitingRunID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		h.internalError(w, r, err)
		return
	}
	policy, err := h.policyOf(ctx, wsID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	h.page(w, r, "overview", pageData{Org: org, Workspace: ws, Tab: "overview", Overview: &o, Policy: policy})
}

// policyOf is the approval policy that new runs of the workspace copy,
// or nil.
func (h *handler) policyOf(ctx context.Context, wsID string) (*policyView, error) {
	policy, err := approval.ForWorkspace(ctx, h.db, wsID)
	if err != nil || policy == nil {
		return nil, err
	}
	pv := policyView{Required: policy.Required, AllowSelf: policy.AllowSelf, AllowAutoApply: policy.AllowAutoApply, OfProject: policy.WorkspaceID == ""}
	if err := h.db.QueryRow(ctx, `SELECT name FROM teams WHERE id = $1`, policy.ApproverTeamID).Scan(&pv.ApproverTeam); err != nil {
		return nil, err
	}
	return &pv, nil
}

// projectName is the form of a project's name (projects.name's CHECK).
// The project filter answers a value of another form without asking the
// database, the same as a project with no readable workspace.
var projectName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9 _-]{1,38}[A-Za-z0-9_-]$`)

package ui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/createrate"
	"github.com/hirokimatsueda/statecairn/internal/vcsrun"
)

// startView is the overview's "Start a run" section of a workspace linked
// to GitHub: the latest push to its
// tracked branch, and which runs the user may start on it.
type startView struct {
	*vcsrun.LatestPush
	CanPlan, CanApply bool
	Paused            bool // maintenance mode
	NoQueue           bool // run execution is not configured
}

// CommitURL links to the commit on GitHub (github.com only).
func (s startView) CommitURL() string { return "https://github.com/" + s.Repo + "/commit/" + s.SHA }

// startOf reads the section for a workspace linked to GitHub; nil for one
// that is not.
func (h *handler) startOf(r *http.Request, wsID string, role auth.Role) (*startView, error) {
	l, err := vcsrun.Latest(r.Context(), h.db, wsID)
	if errors.Is(err, vcsrun.ErrNotLinked) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	s := &startView{LatestPush: l, Paused: h.inMaintenance(r), NoQueue: h.queue == nil}
	if l.Problem == "" && !s.Paused && !s.NoQueue {
		s.CanPlan = auth.Allows(role, auth.QueuePlan)
		s.CanApply = auth.Allows(role, auth.QueueApply)
	}
	return s, nil
}

// startRun serves POST /app/orgs/{org}/workspaces/{ws}/runs: a run on the
// latest push to the workspace's tracked branch, plan only (the plan
// role) or plan and apply (write), which waits after its plan for a
// confirmation or its approvals.
func (h *handler) startRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if h.refusedInMaintenance(w, r) {
		return
	}
	wsID, err := h.readableWorkspace(r, r.PathValue("org"), r.PathValue("ws"))
	var role auth.Role
	if err == nil {
		role, err = auth.AuthorizeRole(ctx, h.db, h.principal(r), auth.ReadWorkspace, wsID)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var planOnly bool
	switch r.PostFormValue("kind") {
	case "plan":
		planOnly = true
	case "apply":
	default:
		h.render(w, r, http.StatusUnprocessableEntity, "error", pageData{Message: "Choose to plan only or to plan and apply."})
		return
	}
	userID := sessionFrom(r).userID
	perm := auth.QueueApply
	if planOnly {
		perm = auth.QueuePlan
	}
	// The role first, so that its refusal is audited whatever else.
	if !auth.Allows(role, perm) {
		if h.auditStartDenied(ctx, w, r, wsID, userID, planOnly, "role") {
			h.render(w, r, http.StatusForbidden, "error", pageData{Message: "Your role on this workspace does not allow starting this run."})
		}
		return
	}
	if h.queue == nil {
		h.render(w, r, http.StatusServiceUnavailable, "error", pageData{Message: "Run execution is not configured, so runs cannot be started."})
		return
	}
	runID, err := vcsrun.StartFromUI(ctx, h.db, vcsrun.Start{WorkspaceID: wsID, ConfigVersionID: r.PostFormValue("configuration_version"),
		PlanOnly: planOnly, UserID: userID, RunsPerMinute: h.runsPerMinute})
	var refused *vcsrun.Refused
	var limited *createrate.Limited
	switch {
	case errors.Is(err, vcsrun.ErrNotLinked):
		h.render(w, r, http.StatusConflict, "error", pageData{Message: "This workspace is not linked to a GitHub repository. Start its runs with the Terraform CLI."})
	case errors.As(err, &refused):
		h.render(w, r, http.StatusConflict, "error", pageData{Message: refused.Reason})
	case errors.As(err, &limited):
		if h.auditStartDenied(ctx, w, r, wsID, userID, planOnly, "rate_limited") {
			secs := max(1, int(math.Ceil(limited.Retry.Seconds())))
			h.render(w, r, http.StatusTooManyRequests, "error", pageData{Message: fmt.Sprintf(
				"You have created %d runs in the last minute, the most allowed. Try again in %d seconds.", limited.Limit, secs)})
		}
	case err != nil:
		h.internalError(w, r, err)
	default:
		h.queue.Kick()
		http.Redirect(w, r, "/app/runs/"+runID, http.StatusSeeOther)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// auditStartDenied records a start refused for the role or the rate limit.
// It reports false after
// answering an error itself.
func (h *handler) auditStartDenied(ctx context.Context, w http.ResponseWriter, r *http.Request, wsID, userID string, planOnly bool, reason string) bool {
	var orgID string
	err := h.db.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1`, wsID).Scan(&orgID)
	if err == nil {
		err = audit.Record(ctx, h.db, audit.Entry{OrganizationID: orgID, PrincipalID: userID, Action: "run.create", TargetType: "workspace",
			TargetID: wsID, Outcome: audit.Denied, Details: map[string]any{"reason": reason, "via": "ui", "plan_only": planOnly}})
	}
	if err != nil {
		h.internalError(w, r, err)
		return false
	}
	return true
}

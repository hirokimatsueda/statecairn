package ui

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
)

// The run page's approvals and its buttons:
// approve and reject for approvers of a run that needs approvals,
// confirm and discard for writers. Every button is a form
// POST, which signedIn checks for the session's CSRF token and the origin.

// maxComment bounds an approval's comment (run_approvals.comment).
const maxComment = 1024

// runControls is what the run page shows about confirming the run.
type runControls struct {
	// What is approved: the configuration version and its archive's
	// SHA-256.
	ConfigVersionID, ConfigSHA256 string
	// Approval is set for a run that needs approvals.
	Approval *runApproval
	// The buttons the viewer may use now.
	CanApprove, CanConfirm, CanDiscard bool
	// Reason says why an approver cannot approve, if the run waits.
	Reason string
	// CLI says the run waits for the CLI: "saved" for a saved plan, which
	// its apply <file> confirms, and "confirm" for a run that only
	// terraform apply can confirm or discard for this viewer. "" otherwise.
	CLI string
	// Paused says the run would wait for an approval or a confirmation,
	// which maintenance mode holds back.
	Paused bool
}

// setCLI sets CLI for a run with the given status, once the buttons are
// known. A run from GitHub or started in the UI has no CLI waiting for it:
// it is confirmed on this page, by someone who may.
func (c *runControls) setCLI(status string, noCLI bool) {
	switch {
	case c.Approval != nil:
	case status == string(runs.PlannedAndSaved):
		c.CLI = "saved"
	case status == string(runs.Planned) && !c.CanConfirm && noCLI:
		c.CLI = "page"
	case status == string(runs.Planned) && !c.CanConfirm:
		c.CLI = "confirm"
	}
}

// pauseForMaintenance takes away, in maintenance mode, the buttons and
// pointers of what the server would refuse: approving, rejecting and
// confirming, here or from the CLI. Discard stays, since it stops a run.
func (c *runControls) pauseForMaintenance(on bool) {
	if !on {
		return
	}
	waits := c.CanApprove || c.CanConfirm || c.Reason != "" || c.CLI != ""
	c.CanApprove, c.CanConfirm, c.Reason, c.CLI = false, false, "", ""
	c.Paused = waits
}

// HasNextSteps tells whether the run page has a "Next steps" section: a
// button, a reason why there is none, or a pointer to the CLI.
func (c *runControls) HasNextSteps() bool {
	return c.CanApprove || c.CanConfirm || c.CanDiscard || c.Reason != "" || c.CLI != "" || c.Paused
}

type runApproval struct {
	Required     int
	ApproverTeam string
	Decisions    []decisionItem
}

type decisionItem struct {
	Who, Decision, Comment string
	At                     time.Time
}

// Approved counts the approvals.
func (a runApproval) Approved() int {
	n := 0
	for _, d := range a.Decisions {
		if d.Decision == "approve" {
			n++
		}
	}
	return n
}

// controls reads what the run page shows for run ri of wsID to the
// signed-in user, whose role on the workspace is role.
func (h *handler) controls(ctx context.Context, ri runItem, wsID, userID string, role auth.Role) (*runControls, error) {
	c := &runControls{}
	var sum []byte
	if err := h.db.QueryRow(ctx, `SELECT configuration_version_id, (SELECT sha256 FROM configuration_versions WHERE id = r.configuration_version_id)
FROM runs r WHERE id = $1`, ri.ID).Scan(&c.ConfigVersionID, &sum); err != nil {
		return nil, err
	}
	c.ConfigSHA256 = hex.EncodeToString(sum)
	req, err := approval.ForRun(ctx, h.db, ri.ID)
	if err != nil {
		return nil, err
	}
	status := runs.Status(ri.Status)
	waiting := status == runs.Planned || status == runs.PlannedAndSaved
	write := auth.Allows(role, auth.QueueApply)
	c.CanDiscard = waiting && write && h.queue != nil
	if req == nil {
		// A saved plan is confirmed by its apply <file>.
		c.CanConfirm = status == runs.Planned && write && h.queue != nil
		return c, nil
	}
	a := &runApproval{Required: req.Required}
	if err := h.db.QueryRow(ctx, `SELECT coalesce((SELECT name FROM teams WHERE id = $1), $1)`, req.ApproverTeamID).Scan(&a.ApproverTeam); err != nil {
		return nil, err
	}
	rows, err := h.db.Query(ctx, `SELECT coalesce((SELECT github_login FROM users WHERE id = d.principal_id), d.principal_id), d.decision, d.comment, d.decided_at
FROM run_approvals d WHERE d.run_id = $1 ORDER BY d.decided_at, d.principal_id`, ri.ID)
	if err != nil {
		return nil, err
	}
	if a.Decisions, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (decisionItem, error) {
		var d decisionItem
		err := row.Scan(&d.Who, &d.Decision, &d.Comment, &d.At)
		return d, err
	}); err != nil {
		return nil, err
	}
	c.Approval = a
	if !waiting || h.queue == nil {
		return c, nil
	}
	var decided bool
	if err := h.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_approvals WHERE run_id = $1 AND principal_id = $2)`, ri.ID, userID).Scan(&decided); err != nil {
		return nil, err
	}
	switch err := approval.CanApprove(ctx, h.db, *req, userID); {
	case decided:
		c.Reason = "You have already approved or rejected this run."
	case errors.Is(err, approval.ErrSelf):
		c.Reason = "The run's creator (for a run from a GitHub push, the person who pushed; for a run started in the UI, also the person who pushed its commit) cannot approve it."
	case errors.Is(err, approval.ErrNotApprover):
		c.Reason = "Only members of the approver team (" + a.ApproverTeam + ") can approve this run."
	case err != nil:
		return nil, err
	default:
		c.CanApprove = true
	}
	// An approved saved plan waits for its apply <file>.
	if status == runs.PlannedAndSaved && a.Approved() >= a.Required {
		c.CanApprove, c.Reason = false, ""
	}
	return c, nil
}

// runAction serves POST /app/runs/{id}/{action}: approve, reject, confirm
// or discard. The same queue functions as the API's run the action and
// audit it; the page is shown again.
func (h *handler) runAction(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	action := r.PathValue("action")
	if action != "approve" && action != "reject" && action != "confirm" && action != "discard" {
		h.notFound(w, r)
		return
	}
	if action != "discard" && h.refusedInMaintenance(w, r) {
		return
	}
	var wsID, orgID string
	err := h.db.QueryRow(ctx, `SELECT r.workspace_id, w.organization_id FROM runs r JOIN workspaces w ON w.id = r.workspace_id WHERE r.id = $1`,
		r.PathValue("id")).Scan(&wsID, &orgID)
	var role auth.Role
	if err == nil {
		role, err = auth.AuthorizeRole(ctx, h.db, h.principal(r), auth.ReadWorkspace, wsID)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if h.queue == nil {
		h.render(w, r, http.StatusServiceUnavailable, "error", pageData{Message: "Run execution is not configured, so runs cannot be changed."})
		return
	}
	comment := r.PostFormValue("comment")
	if utf8.RuneCountInString(comment) > maxComment || !utf8.ValidString(comment) {
		h.render(w, r, http.StatusUnprocessableEntity, "error", pageData{Message: "The comment is too long (up to 1024 characters)."})
		return
	}
	runID := r.PathValue("id")
	by := queue.Actor{OrganizationID: orgID, PrincipalID: sessionFrom(r).userID}
	switch action {
	case "approve":
		err = h.queue.Approve(ctx, runID, by, comment)
	case "reject":
		err = h.queue.Reject(ctx, runID, by, comment)
	case "confirm", "discard":
		// Like R-12 and R-14: write on the workspace.
		if !auth.Allows(role, auth.QueueApply) {
			h.render(w, r, http.StatusForbidden, "error", pageData{Message: "Your role on this workspace does not allow this action."})
			return
		}
		if action == "confirm" {
			err = h.queue.Confirm(ctx, runID, by, comment)
		} else {
			err = h.queue.Discard(ctx, runID, by)
		}
	}
	// Refusals by the approval rules are audited, as refusals for the role
	// are.
	if reason := refusalReason(err); reason != "" {
		auditAction := map[string]string{"approve": "run.approve", "reject": "run.reject", "confirm": "run.apply", "discard": "run.discard"}[action]
		if aerr := audit.Record(ctx, h.db, audit.Entry{OrganizationID: orgID, PrincipalID: by.PrincipalID, Action: auditAction,
			TargetType: "run", TargetID: runID, Outcome: audit.Denied, Details: map[string]any{"reason": reason, "via": "ui"}}); aerr != nil {
			h.internalError(w, r, aerr)
			return
		}
	}
	switch {
	case errors.Is(err, approval.ErrSelf), errors.Is(err, approval.ErrNotApprover):
		h.render(w, r, http.StatusForbidden, "error", pageData{Message: "Only members of the approver team other than the run's creator can approve this run."})
	case errors.Is(err, queue.ErrAlreadyDecided):
		h.render(w, r, http.StatusConflict, "error", pageData{Message: "You have already approved or rejected this run."})
	case errors.Is(err, queue.ErrApprovalRequired):
		h.render(w, r, http.StatusConflict, "error", pageData{Message: "This run cannot be confirmed until it has all the approvals it needs."})
	case errors.Is(err, queue.ErrNotAllowed):
		h.render(w, r, http.StatusConflict, "error", pageData{Message: "The run's status has changed, so this action is no longer possible. Reload the page."})
	case err != nil:
		h.internalError(w, r, err)
	default:
		http.Redirect(w, r, "/app/runs/"+runID, http.StatusSeeOther)
	}
}

// refusalReason names a refusal by the approval rules for the audit log,
// or "" for anything else.
func refusalReason(err error) string {
	switch {
	case errors.Is(err, approval.ErrSelf):
		return "self_approval"
	case errors.Is(err, approval.ErrNotApprover):
		return "not_approver"
	case errors.Is(err, queue.ErrAlreadyDecided):
		return "already_decided"
	case errors.Is(err, queue.ErrApprovalRequired):
		return "approval_required"
	}
	return ""
}

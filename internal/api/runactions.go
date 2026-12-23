package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/jackc/pgx/v5"
)

// Confirming, discarding and canceling runs: compat R-12, R-14, R-15

const maxComment = 1024

// runActionsFor computes what a caller with role may do with run v now.
// Confirming and discarding need write; canceling needs the role that may
// create the run. Force cancel is never offered.
func runActionsFor(v runRow, role auth.Role) (runActions, runPermissions) {
	write := auth.Allows(role, auth.QueueApply)
	cancel := write || (v.planOnly && auth.Allows(role, auth.QueuePlan))
	p := runPermissions{CanApply: write, CanDiscard: write, CanCancel: cancel}
	var a runActions
	switch runs.Status(v.status) {
	case runs.Planned, runs.PlannedAndSaved:
		// A run that needs approvals is confirmable only by a caller whose
		// own approval completes them; a saved plan also once it has them.
		// A planned run that has them has already
		// gone on to its apply.
		confirmable := v.approvalsRequired == nil || v.callerCompletes || (v.approved && runs.Status(v.status) == runs.PlannedAndSaved)
		a.IsConfirmable, a.IsDiscardable = write && confirmable, write
	case runs.Pending, runs.PlanQueued, runs.Planning, runs.Confirmed, runs.ApplyQueued, runs.Applying:
		a.IsCancelable = cancel
	}
	return a, p
}

// runAction serves the three actions: it checks that the caller may read
// the run's workspace (404 otherwise) and may take the action (403), then
// lets the queue check the run's status (409).
func (s *server) runAction(w http.ResponseWriter, r *http.Request, action string) {
	ctx := r.Context()
	if s.queue == nil {
		fail(w, r, errNoExecutor)
		return
	}
	comment, err := readComment(w, r)
	if err != nil {
		fail(w, r, err)
		return
	}
	v, err := scanRun(s.db.QueryRow(ctx, `SELECT `+runColumns+runFrom+` WHERE r.id = $1`, r.PathValue("id")))
	if err != nil {
		fail(w, r, err)
		return
	}
	p := principal(r)
	role, err := auth.AuthorizeRole(ctx, s.db, p, auth.ReadWorkspace, v.workspaceID)
	if err != nil {
		fail(w, r, err)
		return
	}
	_, perms := runActionsFor(v, role)
	allowed := map[string]bool{"apply": perms.CanApply, "discard": perms.CanDiscard, "cancel": perms.CanCancel}[action]
	if !allowed {
		// The caller can see the run but its role does not allow the
		// action: record the refusal like auth.AuthorizeRole does.
		if err := audit.Record(ctx, s.db, audit.Entry{
			OrganizationID: v.orgID, PrincipalID: p.ID, Action: "run." + action, TargetType: "run", TargetID: v.id,
			Outcome: audit.Denied, Details: map[string]any{"role": role.String(), "token_id": p.TokenID},
		}); err != nil {
			fail(w, r, err)
			return
		}
		fail(w, r, &jsonapi.Error{Status: http.StatusForbidden, Title: "forbidden", Detail: "your role on this workspace does not allow this operation"})
		return
	}
	by := queue.Actor{OrganizationID: v.orgID, PrincipalID: p.ID, TokenID: p.TokenID}
	switch action {
	case "apply":
		err = s.queue.Confirm(ctx, v.id, by, comment)
	case "discard":
		err = s.queue.Discard(ctx, v.id, by)
	default:
		err = s.queue.Cancel(ctx, v.id, by)
	}
	if errors.Is(err, queue.ErrApprovalRequired) {
		// A confirmation the approvals do not allow is a refusal, audited
		// like one for the role.
		if err := audit.Record(ctx, s.db, audit.Entry{
			OrganizationID: v.orgID, PrincipalID: p.ID, Action: "run.apply", TargetType: "run", TargetID: v.id,
			Outcome: audit.Denied, Details: map[string]any{"reason": "approval_required", "token_id": p.TokenID},
		}); err != nil {
			fail(w, r, err)
			return
		}
		fail(w, r, &jsonapi.Error{Status: http.StatusConflict, Title: "approval required",
			Detail: "the run needs the approvals of its approvers before it is applied; approvers approve it on the run's page in the statecairn UI"})
		return
	}
	if errors.Is(err, queue.ErrNotAllowed) {
		fail(w, r, &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the run cannot be " + map[string]string{
			"apply": "confirmed", "discard": "discarded", "cancel": "canceled"}[action] + " in its current status"})
		return
	} else if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (s *server) applyRun(w http.ResponseWriter, r *http.Request)   { s.runAction(w, r, "apply") }
func (s *server) discardRun(w http.ResponseWriter, r *http.Request) { s.runAction(w, r, "discard") }
func (s *server) cancelRun(w http.ResponseWriter, r *http.Request)  { s.runAction(w, r, "cancel") }

// readComment reads the optional body {"comment": "…"}. go-tfe sends a
// plain JSON object (RunApplyOptions and the like), not a JSON:API
// document; an empty body means no comment.
func readComment(w http.ResponseWriter, r *http.Request) (string, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		return "", &jsonapi.Error{Status: http.StatusRequestEntityTooLarge, Title: "request body too large"}
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return "", nil
	}
	var in struct {
		Comment *string `json:"comment"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return "", &jsonapi.Error{Status: http.StatusBadRequest, Title: "malformed request body"}
	}
	if in.Comment == nil {
		return "", nil
	}
	if len(*in.Comment) > maxComment {
		return "", &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "comment is too long"}
	}
	return *in.Comment, nil
}

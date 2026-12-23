package ui

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/wstags"
	"github.com/jackc/pgx/v5"
)

// editTag serves POST /app/orgs/{org}/workspaces/{ws}/tags (add, or change
// the value of a key) and .../tags/remove. One
// request changes one tag. It needs maintain on the workspace, as W-6
// does; the same origin and the CSRF token are checked by signedIn and
// secure.
func (h *handler) editTag(remove bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.refusedInMaintenance(w, r) {
			return
		}
		ctx := r.Context()
		org, ws := r.PathValue("org"), r.PathValue("ws")
		var orgID, wsID string
		err := h.db.QueryRow(ctx, `SELECT o.id, w.id FROM workspaces w JOIN organizations o ON o.id = w.organization_id
WHERE o.name = $1 AND w.name = $2`, org, ws).Scan(&orgID, &wsID)
		var role auth.Role
		if err == nil {
			// A refusal is audited by AuthorizeRole.
			role, err = auth.AuthorizeRole(ctx, h.db, h.principal(r), auth.UpdateWorkspace, wsID)
		}
		if errors.Is(err, jsonapi.ErrNotFound) && auth.Allows(role, auth.ReadWorkspace) {
			h.render(w, r, http.StatusForbidden, "error", pageData{Message: "Your role on this workspace does not allow changing its tags."})
			return
		}
		if err != nil {
			h.fail(w, r, err)
			return
		}

		t := wstags.Tag{Key: r.PostFormValue("key")}
		op := "remove"
		if !remove {
			t.Value, op = r.PostFormValue("value"), "add"
		}
		if err := wstags.Validate([]wstags.Tag{t}); err != nil {
			h.render(w, r, http.StatusUnprocessableEntity, "error", pageData{Message: "Tag keys must be 1 to 128 letters, digits, '_', '.', ':' or '-', and values at most 256 bytes."})
			return
		}
		err = pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) error {
			if remove {
				removed, err := wstags.Remove(ctx, tx, wsID, t.Key)
				if err != nil || !removed {
					return err // removing a key the workspace does not have changes nothing
				}
			} else if err := wstags.Upsert(ctx, tx, wsID, []wstags.Tag{t}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE workspaces SET updated_at = now() WHERE id = $1`, wsID); err != nil {
				return err
			}
			// Keys only, as the API records (values are not recorded).
			return audit.Record(ctx, tx, audit.Entry{
				OrganizationID: orgID, PrincipalID: sessionFrom(r).userID, Action: "workspace.update_tags", TargetType: "workspace", TargetID: wsID,
				Outcome: audit.Success, Details: map[string]any{"tag_keys": []string{t.Key}, "op": op, "via": "ui"},
			})
		})
		if errors.Is(err, wstags.ErrTooMany) {
			h.render(w, r, http.StatusUnprocessableEntity, "error", pageData{Message: "A workspace can have at most 64 tags."})
			return
		}
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		http.Redirect(w, r, "/app/orgs/"+url.PathEscape(org)+"/workspaces/"+url.PathEscape(ws)+"#tags", http.StatusSeeOther)
	}
}

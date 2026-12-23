package ui

import (
	"net/http"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/wsvars"
	"github.com/jackc/pgx/v5"
)

// valuePreview is how many characters of a value the variable list shows
// before the rest is folded away.
const valuePreview = 200

// variableItem is a row of the variables page.
type variableItem struct {
	Key, Category, Description string
	HCL, Sensitive             bool
	// Value is the whole value; Shown tells whether it may be shown: not
	// for a sensitive variable, nor without the secrets key.
	Value string
	Shown bool
}

// Preview is the start of the value, and Folded tells whether there is
// more of it.
func (v variableItem) Preview() string {
	if utf8.RuneCountInString(v.Value) <= valuePreview {
		return v.Value
	}
	return string([]rune(v.Value)[:valuePreview])
}

// Folded tells whether Preview leaves part of the value out.
func (v variableItem) Folded() bool { return utf8.RuneCountInString(v.Value) > valuePreview }

// variables serves GET /app/orgs/{org}/workspaces/{ws}/variables: the
// workspace's variables, with the values of the non-sensitive ones.
// Like V-2 it needs read; a sensitive
// value is never opened.
func (h *handler) variables(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	org, ws := r.PathValue("org"), r.PathValue("ws")
	wsID, err := h.readableWorkspace(r, org, ws)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var orgID string
	if err := h.db.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1`, wsID).Scan(&orgID); err != nil {
		h.internalError(w, r, err)
		return
	}
	rows, err := h.db.Query(ctx, `SELECT id, key, category, description, hcl, sensitive, value_ciphertext
FROM variables WHERE workspace_id = $1 ORDER BY category, key`, wsID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	type row struct {
		id     string
		item   variableItem
		sealed []byte
	}
	list, err := pgx.CollectRows(rows, func(cr pgx.CollectableRow) (row, error) {
		var v row
		err := cr.Scan(&v.id, &v.item.Key, &v.item.Category, &v.item.Description, &v.item.HCL, &v.item.Sensitive, &v.sealed)
		return v, err
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	items := make([]variableItem, 0, len(list))
	for _, v := range list {
		if !v.item.Sensitive && h.secrets != nil {
			value, err := wsvars.Open(ctx, h.secrets, orgID, wsID, v.id, v.sealed)
			if err != nil {
				h.internalError(w, r, err)
				return
			}
			v.item.Value, v.item.Shown = value, true
		}
		items = append(items, v.item)
	}
	h.page(w, r, "variables", pageData{Org: org, Workspace: ws, Tab: "variables", Variables: items})
}

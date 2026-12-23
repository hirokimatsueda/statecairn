package ui

import (
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// stateItem is a row of a workspace's state versions page: metadata only,
// never the State or its outputs.
type stateItem struct {
	Serial     int64
	Status     string // "finalized" or "pending"
	CreatedAt  time.Time
	Creator    string
	RunID      string // the run that wrote it, if any
	Resources  *int
	Current    bool
	RollbackOf *int64 // the serial a rollback restored
}

// states serves GET /app/orgs/{org}/workspaces/{ws}/states[?before=serial]:
// newest first, runsPerPage at a time. Discarded versions are left out.
// Reading needs the read role, like the current version's metadata
// (S-4), and is not audited, like the runs page.
func (h *handler) states(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	org, ws := r.PathValue("org"), r.PathValue("ws")
	wsID, err := h.readableWorkspace(r, org, ws)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	// before is a serial; anything else is not a page (404).
	var before *int64
	if v := r.URL.Query().Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			h.notFound(w, r)
			return
		}
		before = &n
	}
	// The creator is a user's login, a team's name, "Run" for a version a
	// run wrote, "Rollback" for one a rollback made, or the stored
	// principal.
	rows, err := h.db.Query(ctx, `SELECT s.serial, s.status, s.created_at,
  COALESCE((SELECT github_login FROM users WHERE id = s.created_by), (SELECT name FROM teams WHERE id = s.created_by),
    CASE WHEN s.run_id IS NOT NULL THEN 'Run' WHEN s.rollback_of IS NOT NULL THEN 'Rollback' END, s.created_by),
  COALESCE(s.run_id, ''), s.managed_resources, w.current_state_version_id IS NOT DISTINCT FROM s.id,
  (SELECT b.serial FROM state_versions b WHERE b.id = s.rollback_of)
FROM state_versions s JOIN workspaces w ON w.id = s.workspace_id
WHERE s.workspace_id = $1 AND s.status <> 'discarded' AND ($2::bigint IS NULL OR s.serial < $2)
ORDER BY s.serial DESC LIMIT $3`, wsID, before, runsPerPage+1)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (stateItem, error) {
		var s stateItem
		err := row.Scan(&s.Serial, &s.Status, &s.CreatedAt, &s.Creator, &s.RunID, &s.Resources, &s.Current, &s.RollbackOf)
		return s, err
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	d := pageData{Org: org, Workspace: ws, Tab: "states"}
	if len(items) > runsPerPage {
		items = items[:runsPerPage]
		d.Before = strconv.FormatInt(items[runsPerPage-1].Serial, 10)
	}
	d.States = items
	h.page(w, r, "states", d)
}

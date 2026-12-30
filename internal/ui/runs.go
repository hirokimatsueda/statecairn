package ui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5"
)

// The pages that lead to a run's logs: the
// user's organizations on the home page, an organization's workspaces, a
// workspace's runs and a run. All are GET and need read on what they show;
// otherwise they answer 404, as the API does.

// runsPerPage is the length of a page of runs.
const runsPerPage = 20

// maxWorkspaces bounds the workspace list, which has no pages.
const maxWorkspaces = 500

// statusLabels explains run statuses in a few words.
var statusLabels = map[string]string{
	"pending":              "Pending",
	"plan_queued":          "Plan queued",
	"planning":             "Planning",
	"planned":              "Needs confirmation",
	"planned_and_saved":    "Saved plan (needs confirmation)",
	"planned_and_finished": "Planned, no apply",
	"confirmed":            "Confirmed",
	"apply_queued":         "Apply queued",
	"applying":             "Applying",
	"applied":              "Applied",
	"discarded":            "Discarded",
	"errored":              "Errored",
	"canceled":             "Canceled",
	"force_canceled":       "Force canceled",
}

// creatorName shows who created a run: a user's login, a team's name, the
// GitHub user who caused a run from GitHub, or the stored principal
// (system).
const creatorName = `COALESCE((SELECT github_login FROM users WHERE id = r.created_by),
  (SELECT name FROM teams WHERE id = r.created_by),
  CASE WHEN r.source = 'github' THEN r.vcs_sender_login || ' (GitHub)' WHEN r.source = 'drift' THEN 'Drift check' END, r.created_by)`

// githubView is where a run from GitHub came from,
// shown so that approvers see what they approve.
type githubView struct {
	Repo, Branch, SHA, Sender string
	PR                        *int
	Forced                    bool
	// PushRunID is, for a run started in the UI, the run the push of its
	// commit made.
	FromUI    bool
	PushRunID string
	// Drift is a drift check's run.
	Drift bool
}

// CommitURL and PRURL link to GitHub (github.com only; GitHub Enterprise
// Server is out of scope).
func (g githubView) CommitURL() string { return "https://github.com/" + g.Repo + "/commit/" + g.SHA }
func (g githubView) PRURL() string {
	if g.PR == nil {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", g.Repo, *g.PR)
}

// githubOf reads where the run came from; nil for a run from the CLI. A
// run started in the UI shows the commit of its configuration version and
// the push's run.
func (h *handler) githubOf(ctx context.Context, runID string) (*githubView, error) {
	var g githubView
	var source string
	var sender, pushRun *string
	err := h.db.QueryRow(ctx, `SELECT cv.vcs_repo_full_name, cv.vcs_branch, cv.vcs_commit_sha, r.source,
  CASE WHEN r.source = 'github' THEN r.vcs_sender_login ELSE p.vcs_sender_login END, r.vcs_pr_number,
  CASE WHEN r.source = 'github' THEN r.vcs_forced ELSE coalesce(p.vcs_forced, false) END, CASE WHEN r.source <> 'github' THEN p.id END
FROM runs r JOIN configuration_versions cv ON cv.id = r.configuration_version_id
LEFT JOIN LATERAL (SELECT x.id, x.vcs_sender_login, x.vcs_forced FROM runs x
  WHERE x.configuration_version_id = cv.id AND x.source = 'github' ORDER BY x.created_at, x.id LIMIT 1) p ON true
WHERE r.id = $1 AND r.source IN ('github', 'ui', 'drift') AND cv.source = 'github'`, runID).
		Scan(&g.Repo, &g.Branch, &g.SHA, &source, &sender, &g.PR, &g.Forced, &pushRun)
	g.Sender, g.PushRunID = deref(sender), deref(pushRun)
	g.FromUI, g.Drift = source == "ui", source == "drift"
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &g, err
}

func (h *handler) principal(r *http.Request) *auth.Principal {
	return &auth.Principal{Kind: auth.User, ID: sessionFrom(r).userID}
}

func (h *handler) page(w http.ResponseWriter, r *http.Request, page string, d pageData) {
	s := sessionFrom(r)
	d.Login, d.CSRFToken = s.login, s.csrfToken()
	d.Maintenance = h.inMaintenance(r)
	h.render(w, r, http.StatusOK, page, d)
}

func (h *handler) notFound(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, http.StatusNotFound, "error", pageData{Message: "Page not found."})
}

// fail answers 404 for jsonapi.ErrNotFound (missing, or not readable) and
// 500 otherwise.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, jsonapi.ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
		h.notFound(w, r)
		return
	}
	h.internalError(w, r, err)
}

// orgItem is a row of the organization list on the home page.
type orgItem struct {
	Name       string
	Workspaces int // the workspaces the user may read
	id         string
}

// home lists the organizations of the user's teams (as API D-5 does),
// with the number of workspaces the user may read in each, counted as
// the workspace list does.
func (h *handler) home(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := h.db.Query(ctx, `SELECT DISTINCT o.name, o.id FROM organizations o
JOIN teams t ON t.organization_id = o.id
JOIN team_members m ON m.team_id = t.id AND m.user_id = $1
ORDER BY o.name`, sessionFrom(r).userID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	orgs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (orgItem, error) {
		var o orgItem
		err := row.Scan(&o.Name, &o.id)
		return o, err
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	for i := range orgs {
		owner, roles, err := auth.WorkspaceRoles(ctx, h.db, h.principal(r), orgs[i].id)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if !owner {
			orgs[i].Workspaces = len(roles)
			continue
		}
		if err := h.db.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE organization_id = $1`, orgs[i].id).Scan(&orgs[i].Workspaces); err != nil {
			h.internalError(w, r, err)
			return
		}
	}
	exp, err := h.expiring(r)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	h.page(w, r, "home", pageData{Orgs: orgs, Expiring: exp})
}

// workspaceItem is a row of the workspace list.
type workspaceItem struct {
	Name, Project, ExecutionMode string
	LastRunID, LastStatus        string   // "" when it has no run
	Tags                         []string // the first listTags tags, "key" or "key=value", by key
	MoreTags                     int      // how many more tags the workspace has
	Drift                        bool     // its last drift check found changes
}

// listTags is how many tags of a workspace the list shows; a workspace
// may have 64.
const listTags = 5

// StatusLabel explains LastStatus.
func (wi workspaceItem) StatusLabel() string { return statusLabels[wi.LastStatus] }

// workspaces serves GET /app/orgs/{org}/workspaces[?project=name]. The
// project filter offers only the projects of workspaces the user may
// read, and a project that does not exist, has no readable workspace or
// is not a project's name all list nothing alike.
func (h *handler) workspaces(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	org := r.PathValue("org")
	var orgID string
	err := h.db.QueryRow(ctx, `SELECT id FROM organizations WHERE name = $1`, org).Scan(&orgID)
	if err == nil {
		err = auth.Authorize(ctx, h.db, h.principal(r), auth.ReadOrganization, orgID)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	owner, roles, err := auth.WorkspaceRoles(ctx, h.db, h.principal(r), orgID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	visible := make([]string, 0, len(roles))
	for id := range roles {
		visible = append(visible, id)
	}
	rows, err := h.db.Query(ctx, `SELECT DISTINCT p.name FROM workspaces w JOIN projects p ON p.id = w.project_id
WHERE w.organization_id = $1 AND ($2 OR w.id = ANY($3)) ORDER BY p.name`, orgID, owner, visible)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	projects, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	d := pageData{Org: org, Projects: projects, Project: r.URL.Query().Get("project")}
	if d.Create, err = h.createOf(r, orgID); err != nil {
		h.internalError(w, r, err)
		return
	}
	if d.Project != "" && !projectName.MatchString(d.Project) {
		h.page(w, r, "workspaces", d)
		return
	}
	// Only a project in the filter, where the user reads a workspace.
	if slices.Contains(projects, d.Project) {
		if d.Notifications, err = h.notificationsOf(r, orgID, d.Project); err != nil {
			h.internalError(w, r, err)
			return
		}
	}
	rows, err = h.db.Query(ctx, `SELECT w.name, p.name, w.execution_mode,
  COALESCE(l.id, ''), COALESCE(l.status, ''),
  ARRAY(SELECT t.key || CASE WHEN t.value = '' THEN '' ELSE '=' || t.value END
    FROM workspace_tags t WHERE t.workspace_id = w.id ORDER BY t.key LIMIT $6),
  (SELECT count(*) FROM workspace_tags t WHERE t.workspace_id = w.id), `+driftFound+`
FROM workspaces w JOIN projects p ON p.id = w.project_id
LEFT JOIN LATERAL (SELECT r.id, r.status FROM runs r WHERE r.workspace_id = w.id ORDER BY r.created_at DESC, r.id DESC LIMIT 1) l ON true
WHERE w.organization_id = $1 AND ($2 OR w.id = ANY($3)) AND ($5 = '' OR p.name = $5)
ORDER BY w.name LIMIT $4`, orgID, owner, visible, maxWorkspaces, d.Project, listTags)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	d.Workspaces, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (workspaceItem, error) {
		var wi workspaceItem
		var n int
		err := row.Scan(&wi.Name, &wi.Project, &wi.ExecutionMode, &wi.LastRunID, &wi.LastStatus, &wi.Tags, &n, &wi.Drift)
		wi.MoreTags = n - len(wi.Tags)
		return wi, err
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	d.More = len(d.Workspaces) == maxWorkspaces
	h.page(w, r, "workspaces", d)
}

// policyView is the approval policy shown on a workspace's overview.
type policyView struct {
	Required                  int
	ApproverTeam              string
	AllowSelf, AllowAutoApply bool
	OfProject                 bool // the project's, not the workspace's own
}

// runItem is a run in the list and on its page.
type runItem struct {
	ID, Status, Message, Creator, TerraformVersion string
	PlanOnly, SavePlan, IsDestroy, RefreshOnly     bool
	AutoApply                                      bool
	HasChanges                                     *bool
	Additions, Changes, Destructions               *int
	TargetAddrs, ReplaceAddrs                      []string
	PlanStatus, ApplyStatus                        string
	CreatedAt                                      time.Time
	FinishedAt                                     *time.Time
}

// StatusLabel explains Status.
func (ri runItem) StatusLabel() string { return statusLabels[ri.Status] }

// ChangesText tells whether the plan has changes, with the counts.
func (ri runItem) ChangesText() string {
	if ri.HasChanges == nil {
		return "—"
	}
	s := "None"
	if *ri.HasChanges {
		s = "Yes"
	}
	if ri.Additions != nil && ri.Changes != nil && ri.Destructions != nil {
		s += fmt.Sprintf(" (%d to add, %d to change, %d to destroy)", *ri.Additions, *ri.Changes, *ri.Destructions)
	}
	return s
}

// Kind names what the run does.
func (ri runItem) Kind() string {
	switch {
	case ri.IsDestroy:
		return "destroy"
	case ri.RefreshOnly:
		return "refresh-only"
	case ri.SavePlan:
		return "saved plan"
	case ri.PlanOnly:
		return "plan only"
	}
	return "plan and apply"
}

const runItemColumns = `r.id, r.status, r.message, ` + creatorName + `, r.terraform_version,
  r.plan_only, r.save_plan, r.is_destroy, r.refresh_only, r.auto_apply_effective,
  r.has_changes, p.resource_additions, p.resource_changes, p.resource_destructions,
  r.target_addrs, r.replace_addrs, p.status, a.status, r.created_at, r.finished_at`

// scanRunItem scans runItemColumns, then extra.
func scanRunItem(row pgx.Row, extra ...any) (runItem, error) {
	var ri runItem
	err := row.Scan(append([]any{&ri.ID, &ri.Status, &ri.Message, &ri.Creator, &ri.TerraformVersion,
		&ri.PlanOnly, &ri.SavePlan, &ri.IsDestroy, &ri.RefreshOnly, &ri.AutoApply,
		&ri.HasChanges, &ri.Additions, &ri.Changes, &ri.Destructions,
		&ri.TargetAddrs, &ri.ReplaceAddrs, &ri.PlanStatus, &ri.ApplyStatus, &ri.CreatedAt, &ri.FinishedAt}, extra...)...)
	return ri, err
}

// readableWorkspace finds the workspace by organization and name and
// checks that the user may read it.
func (h *handler) readableWorkspace(r *http.Request, org, name string) (string, error) {
	var wsID string
	err := h.db.QueryRow(r.Context(), `SELECT w.id FROM workspaces w JOIN organizations o ON o.id = w.organization_id
WHERE o.name = $1 AND w.name = $2`, org, name).Scan(&wsID)
	if err != nil {
		return "", err
	}
	return wsID, auth.Authorize(r.Context(), h.db, h.principal(r), auth.ReadWorkspace, wsID)
}

// runs serves GET /app/orgs/{org}/workspaces/{ws}/runs[?before=run-id]:
// newest first, runsPerPage at a time.
func (h *handler) runs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	org, ws := r.PathValue("org"), r.PathValue("ws")
	wsID, err := h.readableWorkspace(r, org, ws)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	before := r.URL.Query().Get("before")
	// A run of another workspace in before matches nothing: an empty page.
	rows, err := h.db.Query(ctx, `SELECT `+runItemColumns+`
FROM runs r JOIN plans p ON p.run_id = r.id JOIN applies a ON a.run_id = r.id
WHERE r.workspace_id = $1
  AND ($2 = '' OR (r.created_at, r.id) < (SELECT b.created_at, b.id FROM runs b WHERE b.id = $2 AND b.workspace_id = $1))
ORDER BY r.created_at DESC, r.id DESC LIMIT $3`, wsID, before, runsPerPage+1)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (runItem, error) { return scanRunItem(row) })
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	d := pageData{Org: org, Workspace: ws, Tab: "runs"}
	if len(items) > runsPerPage {
		items = items[:runsPerPage]
		d.Before = items[runsPerPage-1].ID
	}
	d.Runs = items
	h.page(w, r, "runs", d)
}

// run serves GET /app/runs/{id}: the run, what to do next and the logs of
// its phases, so that a run is followed, read and confirmed on one
// page.
func (h *handler) run(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var wsID, orgID, org, ws, planID, applyID string
	ri, err := scanRunItem(h.db.QueryRow(ctx, `SELECT `+runItemColumns+`, r.workspace_id, o.id, o.name, w.name, p.id, a.id
FROM runs r JOIN plans p ON p.run_id = r.id JOIN applies a ON a.run_id = r.id
JOIN workspaces w ON w.id = r.workspace_id JOIN organizations o ON o.id = w.organization_id
WHERE r.id = $1`, r.PathValue("id")), &wsID, &orgID, &org, &ws, &planID, &applyID)
	var role auth.Role
	if err == nil {
		role, err = auth.AuthorizeRole(ctx, h.db, h.principal(r), auth.ReadWorkspace, wsID)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	controls, err := h.controls(ctx, ri, wsID, sessionFrom(r).userID, role)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	gh, err := h.githubOf(ctx, ri.ID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	controls.setCLI(ri.Status, gh != nil)
	controls.pauseForMaintenance(h.inMaintenance(r))
	logs := shownLogs(ri, orgID, planID, applyID)
	for _, log := range logs {
		if err := h.auditLogRead(r, log, "run_page"); err != nil {
			h.internalError(w, r, err)
			return
		}
	}
	if len(logs) > 0 {
		w.Header().Set("Content-Security-Policy", runPageCSP)
	}
	h.page(w, r, "run", pageData{Org: org, Workspace: ws, Tab: "runs", Run: &ri, Controls: controls, GitHub: gh, Logs: logs})
}

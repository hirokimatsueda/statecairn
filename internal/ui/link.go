package ui

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/vcslink"
	"github.com/jackc/pgx/v5"
)

// RepoFinder is what linking needs of a project App (*githubapp.App): the
// App's installation on a repository and the repository, both found with
// the App's own credentials, so that only repositories the App reaches can
// be linked.
type RepoFinder interface {
	RepoInstallation(ctx context.Context, owner, repo string) (githubapp.Installation, error)
	Repository(ctx context.Context, installation int64, owner, repo string) (githubapp.Repository, error)
}

// Each link calls GitHub twice with the project App's credentials, so a
// user may make linkBurst at once and one more per linkInterval; per
// process, like the sign-in limit.
const (
	linkBurst    = 10
	linkInterval = time.Minute
)

// linkView is the overview's form to link the workspace to a repository
// through its project's App, shown to the project's administrators.
type linkView struct {
	App              string
	Linked           bool // through the project's App
	Repo             string
	WorkingDirectory string
	TriggerPrefixes  string // one per line
	PRPlans          bool
	ApplyOnMerge     bool
	// Why the form is not offered.
	ByOwners      bool // linked by the owners, or through another App
	NotConfigured bool // the App is not in the server's file
	Paused        bool // maintenance mode
}

// CanEdit tells whether the form is offered.
func (v *linkView) CanEdit() bool { return !v.ByOwners && !v.NotConfigured && !v.Paused }

// linkOf reads the form's data; nil when the user is not an administrator
// of the workspace's project or the project has no App.
func (h *handler) linkOf(r *http.Request, wsID string) (*linkView, error) {
	if h.projectApps == nil {
		return nil, nil
	}
	ctx := r.Context()
	var prjID, app string
	err := h.db.QueryRow(ctx, `SELECT w.project_id, a.app FROM workspaces w JOIN project_github_apps a ON a.project_id = w.project_id
WHERE w.id = $1`, wsID).Scan(&prjID, &app)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	role, _, err := auth.ProjectRole(ctx, h.db, h.principal(r), prjID)
	if err != nil || !auth.Allows(role, auth.AdminProject) {
		return nil, err
	}
	v := &linkView{App: app, Paused: h.inMaintenance(r), PRPlans: true, ApplyOnMerge: true}
	_, configured := h.projectApps(app)
	v.NotConfigured = !configured
	var through *string
	var prefixes []string
	err = h.db.QueryRow(ctx, `SELECT v.repo_full_name, v.working_directory, v.trigger_prefixes, v.pr_plans_enabled, v.apply_on_merge, i.app
FROM workspace_vcs v JOIN github_installations i ON i.installation_id = v.installation_id WHERE v.workspace_id = $1`, wsID).Scan(
		&v.Repo, &v.WorkingDirectory, &prefixes, &v.PRPlans, &v.ApplyOnMerge, &through)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return v, nil
	case err != nil:
		return nil, err
	case through == nil || *through != app:
		return &linkView{App: app, ByOwners: true}, nil
	}
	v.Linked, v.TriggerPrefixes = true, strings.Join(prefixes, "\n")
	return v, nil
}

// linkRepo serves POST /app/orgs/{org}/workspaces/{ws}/github: link the
// workspace, or change its link, to a repository that its project's App
// reaches, on the repository's default branch.
// It needs admin on the project, not only on the
// workspace; the same origin and the CSRF token are checked by signedIn
// and secure. Unlinking stays with the owners.
func (h *handler) linkRepo(w http.ResponseWriter, r *http.Request) {
	if h.refusedInMaintenance(w, r) {
		return
	}
	ctx := r.Context()
	org, ws := r.PathValue("org"), r.PathValue("ws")
	wsID, err := h.readableWorkspace(r, org, ws)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var orgID, prjID string
	if err := h.db.QueryRow(ctx, `SELECT organization_id, project_id FROM workspaces WHERE id = $1`, wsID).Scan(&orgID, &prjID); err != nil {
		h.fail(w, r, err)
		return
	}
	// A refusal is audited by AuthorizeRole.
	if _, err := auth.AuthorizeRole(ctx, h.db, h.principal(r), auth.AdminProject, prjID); errors.Is(err, jsonapi.ErrNotFound) {
		h.render(w, r, http.StatusForbidden, "error", pageData{Message: "Only the administrators of the workspace's project may link it to a repository."})
		return
	} else if err != nil {
		h.internalError(w, r, err)
		return
	}
	userID := sessionFrom(r).userID
	deny := func(d *denial) {
		h.deny(w, r, d, audit.Entry{OrganizationID: orgID, PrincipalID: userID, Action: "workspace.vcs_link", TargetType: "workspace", TargetID: wsID})
	}
	t, d, err := h.findRepo(r, userID, prjID)
	if err != nil {
		h.internalError(w, r, err)
		return
	} else if d != nil {
		deny(d)
		return
	}
	reason := ""
	err = pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) (err error) {
		reason, err = writeLink(ctx, tx, orgID, prjID, wsID, userID, t)
		return err
	})
	switch {
	case reason != "":
		deny(refusal(reason))
	case err != nil:
		h.internalError(w, r, err)
	default:
		http.Redirect(w, r, "/app/orgs/"+url.PathEscape(org)+"/workspaces/"+url.PathEscape(ws)+"#repository", http.StatusSeeOther)
	}
}

// denial is a refusal of a link, audited with its reason; one without a
// reason, for a form that does not parse, is not audited.
type denial struct {
	status          int
	reason, message string
}

// deny audits the denial as e, with its reason, and shows its message.
func (h *handler) deny(w http.ResponseWriter, r *http.Request, d *denial, e audit.Entry) {
	if d.reason != "" {
		e.Outcome, e.Details = audit.Denied, map[string]any{"reason": d.reason, "source": "ui"}
		if err := audit.Record(r.Context(), h.db, e); err != nil {
			h.internalError(w, r, err)
			return
		}
	}
	h.render(w, r, d.status, "error", pageData{Message: d.message})
}

// refusal is the denial of a reason found in the transaction.
func refusal(reason string) *denial {
	switch reason {
	case "app_changed":
		return &denial{http.StatusConflict, reason, "The project's GitHub App changed meanwhile. Open the page again."}
	case "linked_by_owners":
		return &denial{http.StatusConflict, reason, "This workspace was linked by the organization's owners. Ask them to change its link."}
	case "installation":
		return &denial{http.StatusConflict, reason, "The App's installation on this repository is recorded for another App. Ask the organization's owners."}
	case "name_taken":
		return &denial{http.StatusConflict, reason, "A workspace with this name already exists in the organization."}
	}
	return &denial{http.StatusConflict, reason, "The request was refused."}
}

// linkTarget is a repository found through a project's App, with the link's
// settings.
type linkTarget struct {
	app  string
	inst githubapp.Installation
	repo githubapp.Repository
	s    vcslink.Settings
}

// findRepo reads the link's form and finds the repository through the
// project's App, after the caller checked that the
// user is the project's administrator.
func (h *handler) findRepo(r *http.Request, userID, prjID string) (*linkTarget, *denial, error) {
	ctx := r.Context()
	if ok, _ := h.linkLimit.allow(userID); !ok {
		return nil, &denial{http.StatusTooManyRequests, "rate_limited", "You have linked repositories too often. Try again in a minute."}, nil
	}
	t := &linkTarget{}
	err := h.db.QueryRow(ctx, `SELECT app FROM project_github_apps WHERE project_id = $1`, prjID).Scan(&t.app)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &denial{http.StatusConflict, "no_app", "The project has no GitHub App. Ask the organization's owners to assign one."}, nil
	} else if err != nil {
		return nil, nil, err
	}
	finder, ok := h.projectApps(t.app)
	if !ok {
		return nil, &denial{http.StatusServiceUnavailable, "app_not_configured", "The project's GitHub App is not configured on this server. Ask the organization's owners."}, nil
	}

	owner, name, err := vcslink.ParseRepo(strings.TrimSpace(r.PostFormValue("repo")))
	t.s = vcslink.Settings{WorkingDirectory: strings.TrimSpace(r.PostFormValue("working_directory")),
		PRPlans: r.PostFormValue("pr_plans") == "on", ApplyOnMerge: r.PostFormValue("apply_on_merge") == "on"}
	for _, p := range strings.Split(r.PostFormValue("trigger_prefixes"), "\n") {
		if p = strings.TrimSpace(p); p != "" {
			t.s.TriggerPrefixes = append(t.s.TriggerPrefixes, p)
		}
	}
	if err == nil {
		err = t.s.CheckPaths()
	}
	if err != nil {
		return nil, &denial{status: http.StatusUnprocessableEntity,
			message: "Give the repository as OWNER/NAME, and the working directory and trigger paths as clean relative paths in it (at most 32 trigger paths)."}, nil
	}
	// Found with the project App's own credentials: an installation of
	// that App is the only way to a repository.
	t.inst, err = finder.RepoInstallation(ctx, owner, name)
	if err == nil {
		t.repo, err = finder.Repository(ctx, t.inst.ID, owner, name)
	}
	if err != nil {
		return nil, &denial{http.StatusUnprocessableEntity, "not_reachable",
			"The project's GitHub App is not installed on this repository, or GitHub could not be asked. Install the App on the repository, or try again."}, nil
	}
	// The App could have been made public and installed elsewhere.
	if !h.allowedAccount(t.inst.AccountID) {
		return nil, &denial{http.StatusUnprocessableEntity, "account", "The repository does not belong to a GitHub organization that this server allows."}, nil
	}
	// Only the default branch.
	t.s.Branch = t.repo.DefaultBranch
	if err := t.s.Check(); err != nil {
		return nil, &denial{http.StatusUnprocessableEntity, "branch", "The repository's default branch cannot be tracked."}, nil
	}
	return t, nil, nil
}

// writeLink links the workspace as t says, in tx; reason
// says why it did not.
func writeLink(ctx context.Context, tx pgx.Tx, orgID, prjID, wsID, userID string, t *linkTarget) (reason string, err error) {
	// The project's row orders this against set-project-github-app, which
	// counts the links of the App under the same lock.
	var now string
	err = tx.QueryRow(ctx, `SELECT a.app FROM projects p JOIN project_github_apps a ON a.project_id = p.id WHERE p.id = $1 FOR SHARE OF p`, prjID).Scan(&now)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && now != t.app) {
		return "app_changed", nil
	} else if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workspaces WHERE id = $1 FOR UPDATE`, wsID); err != nil {
		return "", err
	}
	var through *string
	err = tx.QueryRow(ctx, `SELECT i.app FROM workspace_vcs v JOIN github_installations i ON i.installation_id = v.installation_id
WHERE v.workspace_id = $1`, wsID).Scan(&through)
	if err == nil && (through == nil || *through != t.app) {
		return "linked_by_owners", nil
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	// The error rolls the transaction back; the reason is shown.
	if err := vcslink.RecordInstallation(ctx, tx, t.inst, &t.app); err != nil {
		return "installation", err
	}
	if err := vcslink.Write(ctx, tx, wsID, t.inst.ID, t.repo, t.s); err != nil {
		return "", err
	}
	details := vcslink.AuditDetails(t.inst.ID, t.repo, t.s, "ui")
	details["app"] = t.app
	return "", audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: userID, Action: "workspace.vcs_link",
		TargetType: "workspace", TargetID: wsID, Outcome: audit.Success, Details: details})
}

// allowedAccount tells whether the GitHub account is one of the
// organizations whose members may sign in.
func (h *handler) allowedAccount(id int64) bool {
	if h.github == nil {
		return false
	}
	for _, o := range h.github.AllowedOrgs {
		if o.ID == id {
			return true
		}
	}
	return false
}

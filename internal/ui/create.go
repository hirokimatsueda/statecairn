package ui

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/toolversions"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// workspaceName is the form of a workspace's name, as for the API's W-3.
var workspaceName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,90}$`)

// createView is the workspace list's form to create a workspace linked to
// a repository, shown to the administrators
// of projects that have an App on this server.
type createView struct {
	Projects []string
	Paused   bool // maintenance mode
}

// createOf reads the form's data; nil when the user administers no project
// of the organization with an App on this server.
func (h *handler) createOf(r *http.Request, orgID string) (*createView, error) {
	if h.projectApps == nil {
		return nil, nil
	}
	ctx := r.Context()
	rows, err := h.db.Query(ctx, `SELECT p.id, p.name, a.app FROM projects p JOIN project_github_apps a ON a.project_id = p.id
WHERE p.organization_id = $1 ORDER BY p.name`, orgID)
	if err != nil {
		return nil, err
	}
	type project struct{ id, name, app string }
	projects, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (project, error) {
		var p project
		return p, row.Scan(&p.id, &p.name, &p.app)
	})
	if err != nil {
		return nil, err
	}
	v := &createView{Paused: h.inMaintenance(r)}
	for _, p := range projects {
		if _, ok := h.projectApps(p.app); !ok {
			continue
		}
		role, _, err := auth.ProjectRole(ctx, h.db, h.principal(r), p.id)
		if err != nil {
			return nil, err
		}
		if auth.Allows(role, auth.AdminProject) {
			v.Projects = append(v.Projects, p.name)
		}
	}
	if len(v.Projects) == 0 {
		return nil, nil
	}
	return v, nil
}

// errRefused rolls back a creation refused in its transaction.
var errRefused = errors.New("refused")

// createLinked serves POST /app/orgs/{org}/workspaces: create a workspace
// in a project and link it to a repository that the project's App
// reaches, in one transaction. It needs
// admin on the project, like linking; the workspace has the defaults of
// the API's W-3 (remote execution, the default Terraform version).
func (h *handler) createLinked(w http.ResponseWriter, r *http.Request) {
	if h.refusedInMaintenance(w, r) {
		return
	}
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
	name, project := r.PostFormValue("name"), r.PostFormValue("project")
	if !workspaceName.MatchString(name) || !projectName.MatchString(project) {
		h.render(w, r, http.StatusUnprocessableEntity, "error", pageData{Message: "Give the workspace a name of 1 to 90 letters, digits, '-' or '_', and choose a project."})
		return
	}
	var prjID string
	if err := h.db.QueryRow(ctx, `SELECT id FROM projects WHERE organization_id = $1 AND name = $2`, orgID, project).Scan(&prjID); err != nil {
		h.fail(w, r, err)
		return
	}
	// A refusal is audited by AuthorizeRole.
	if _, err := auth.AuthorizeRole(ctx, h.db, h.principal(r), auth.AdminProject, prjID); errors.Is(err, jsonapi.ErrNotFound) {
		h.render(w, r, http.StatusForbidden, "error", pageData{Message: "Only the administrators of the project may create workspaces linked to repositories in it."})
		return
	} else if err != nil {
		h.internalError(w, r, err)
		return
	}
	userID := sessionFrom(r).userID
	deny := func(d *denial) {
		h.deny(w, r, d, audit.Entry{OrganizationID: orgID, PrincipalID: userID, Action: "workspace.create", TargetType: "project", TargetID: prjID})
	}
	t, d, err := h.findRepo(r, userID, prjID)
	if err != nil {
		h.internalError(w, r, err)
		return
	} else if d != nil {
		deny(d)
		return
	}
	version, err := toolversions.Default(ctx, h.db)
	if errors.Is(err, toolversions.ErrNoDefault) {
		h.render(w, r, http.StatusServiceUnavailable, "error", pageData{Message: "No Terraform version is registered on this server. Ask the organization's owners."})
		return
	} else if err != nil {
		h.internalError(w, r, err)
		return
	}

	wsID, reason := id.New("ws"), ""
	err = pgx.BeginFunc(ctx, h.db, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, execution_mode, terraform_version)
VALUES ($1, $2, $3, $4, 'remote', $5)`, wsID, orgID, prjID, name, version)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			reason = "name_taken"
			return errRefused
		} else if err != nil {
			return err
		}
		err = audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: userID, Action: "workspace.create",
			TargetType: "workspace", TargetID: wsID, Outcome: audit.Success, Details: map[string]any{"project_id": prjID, "via": "ui"}})
		if err != nil {
			return err
		}
		if reason, err = writeLink(ctx, tx, orgID, prjID, wsID, userID, t); reason != "" && err == nil {
			err = errRefused
		}
		return err
	})
	switch {
	case reason != "":
		deny(refusal(reason))
	case err != nil:
		h.internalError(w, r, err)
	default:
		http.Redirect(w, r, "/app/orgs/"+url.PathEscape(org)+"/workspaces/"+url.PathEscape(name)+"#repository", http.StatusSeeOther)
	}
}

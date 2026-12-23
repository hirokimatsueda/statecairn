package api

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5/pgconn"
)

// projectNamePattern is the rule of the Projects API: 3 to 40 letters,
// digits, spaces, '-' and '_', not starting or ending with a space.
// The table has the same CHECK.
var projectNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9 _-]{1,38}[A-Za-z0-9_-]$`)

type projectAttrs struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func projectResource(orgName, id string, a projectAttrs) jsonapi.Resource {
	return jsonapi.Resource{
		Type:       "projects",
		ID:         id,
		Attributes: a,
		// Organizations are identified by name in the API.
		Relationships: map[string]jsonapi.Relationship{"organization": jsonapi.ToOne("organizations", orgName)},
	}
}

// listProjects serves P-1. filter[names] holds comma-separated names
// matched without regard to case. Only projects the caller may read are
// listed.
//
// The CLI treats this list as present whenever the request succeeds, so
// for an organization the caller can read it must not fail with 404
// (tf:internal/cloud/backend.go:778-790).
func (s *server) listProjects(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	o, err := s.readableOrganization(ctx, r)
	if err != nil {
		fail(w, r, err)
		return
	}
	page, err := jsonapi.ParsePage(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var names []string // nil: no filter
	if v := r.URL.Query().Get("filter[names]"); v != "" {
		for _, n := range strings.Split(v, ",") {
			names = append(names, strings.ToLower(n))
		}
	}
	all, visible, err := auth.VisibleProjects(ctx, s.db, principal(r), o.id)
	if err != nil {
		fail(w, r, err)
		return
	}

	const where = `organization_id = $1
  AND ($2::text[] IS NULL OR lower(name) = ANY($2))
  AND ($3 OR id = ANY($4))`
	var total int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM projects WHERE `+where, o.id, names, all, visible).Scan(&total); err != nil {
		fail(w, r, err)
		return
	}
	rows, err := s.db.Query(ctx, `SELECT id, name, description FROM projects WHERE `+where+`
ORDER BY lower(name), id LIMIT $5 OFFSET $6`, o.id, names, all, visible, page.Size, page.Offset())
	if err != nil {
		fail(w, r, err)
		return
	}
	defer rows.Close()
	var items []jsonapi.Resource
	for rows.Next() {
		var pid string
		var a projectAttrs
		if err := rows.Scan(&pid, &a.Name, &a.Description); err != nil {
			fail(w, r, err)
			return
		}
		items = append(items, projectResource(o.name, pid, a))
	}
	if err := rows.Err(); err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteCollection(w, http.StatusOK, items, page, total, nil)
}

type createProjectAttrs struct {
	Name        string  `json:"name"`
	Description *string `json:"description"`
}

// createProject serves P-2. Only owners of the organization may create
// projects, including the projects the
// CLI creates when the cloud block names one that does not exist.
//
// A caller who can read the organization but may not create projects gets
// 403, not 404: the CLI treats a 404 from this request as success without
// a project and then creates the workspace in the default project
// (tf:internal/cloud/backend.go:811-830), and the organization's existence
// is already known to such a caller.
func (s *server) createProject(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	o, err := s.readableOrganization(ctx, r)
	if err != nil {
		fail(w, r, err)
		return
	}
	p := principal(r)
	if err := auth.Authorize(ctx, s.db, p, auth.ManageOrganization, o.id); errors.Is(err, jsonapi.ErrNotFound) {
		fail(w, r, &jsonapi.Error{Status: http.StatusForbidden, Title: "forbidden", Detail: "only owners of the organization may create projects"})
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}

	var attrs createProjectAttrs
	if _, err := jsonapi.DecodeResource(w, r, "projects", maxRequestBody, &attrs); err != nil {
		fail(w, r, err)
		return
	}
	a := projectAttrs{Name: attrs.Name}
	if attrs.Description != nil {
		a.Description = *attrs.Description
	}
	if !projectNamePattern.MatchString(a.Name) {
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute",
			Detail: "name must be 3 to 40 letters, digits, spaces, '-' or '_', and must not start or end with a space"})
		return
	}
	if len(a.Description) > 256 {
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: "description must be at most 256 bytes"})
		return
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		fail(w, r, err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	pid := id.New("prj")
	_, err = tx.Exec(ctx, `INSERT INTO projects (id, organization_id, name, description) VALUES ($1, $2, $3, $4)`, pid, o.id, a.Name, a.Description)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		fail(w, r, &jsonapi.Error{Status: http.StatusConflict, Title: "conflict",
			Detail: "a project with this name already exists; project names are compared without regard to case"})
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	err = audit.Record(ctx, tx, audit.Entry{
		OrganizationID: o.id,
		PrincipalID:    p.ID,
		Action:         "project.create",
		TargetType:     "project",
		TargetID:       pid,
		Outcome:        audit.Success,
		Details:        map[string]any{"token_id": p.TokenID},
	})
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, http.StatusCreated, projectResource(o.name, pid, a), nil)
}

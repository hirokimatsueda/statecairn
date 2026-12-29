package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/notify"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/toolversions"
	"github.com/hirokimatsueda/statecairn/internal/wstags"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Input rules. The tables have the
// same CHECK constraints.
var (
	workspaceNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,90}$`)
	taggedFilterPattern  = regexp.MustCompile(`^filter\[tagged\]\[([0-9]{1,3})\]\[(key|value)\]$`)
)

const (
	maxTags = wstags.Max
	// maxDescription matches projects.description.
	maxDescription = 256
)

type workspaceRow struct {
	id, name, projectID      string
	executionMode, tfVersion string
	description              string
	autoApply, locked        bool
	createdAt, updatedAt     time.Time
	currentStateVersion      string // "" when there is none
	currentRun               string // the run holding the workspace, or ""
	// Every tag key, with or without a value. The CLI accepts a key-only
	// tag of the configuration when its key is here, so a workspace that
	// has the key with a value keeps it instead of being rewritten (W-6).
	tagNames []string
	// The GitHub repository and branch the workspace is linked to, or nil.
	vcsRepo, vcsBranch *string
}

// vcsRepo is the workspace's vcs-repo: only what statecairn knows, since
// the CLI only checks that it is not null; HCP's other attributes
// (service-provider and so on) are not guessed.
type vcsRepo struct {
	Identifier        string `json:"identifier"`
	DisplayIdentifier string `json:"display-identifier"`
	Branch            string `json:"branch"`
}

const workspaceColumns = `w.id, w.name, w.project_id, w.execution_mode, w.terraform_version, w.description,
  w.auto_apply, w.locked_by_kind IS NOT NULL, w.created_at, w.updated_at, coalesce(w.current_state_version_id, ''),
  coalesce(w.current_run_id, ''),
  ARRAY(SELECT t.key FROM workspace_tags t WHERE t.workspace_id = w.id ORDER BY t.key),
  (SELECT v.repo_full_name FROM workspace_vcs v WHERE v.workspace_id = w.id), (SELECT v.branch FROM workspace_vcs v WHERE v.workspace_id = w.id)`

// scanWorkspace scans workspaceColumns followed by the columns in extra.
func scanWorkspace(row pgx.Row, extra ...any) (workspaceRow, error) {
	var w workspaceRow
	err := row.Scan(append([]any{&w.id, &w.name, &w.projectID, &w.executionMode, &w.tfVersion, &w.description,
		&w.autoApply, &w.locked, &w.createdAt, &w.updatedAt, &w.currentStateVersion, &w.currentRun, &w.tagNames,
		&w.vcsRepo, &w.vcsBranch}, extra...)...)
	if w.tagNames == nil {
		w.tagNames = []string{}
	}
	return w, err
}

// workspacePermissions are the permissions shown to the caller.
// The CLI reads can-queue-run,
// can-update, can-queue-apply, and whether can-force-delete is present,
// which makes it use safe delete (tf:internal/cloud/state.go:526).
type workspacePermissions struct {
	CanQueueRun    bool `json:"can-queue-run"`
	CanQueueApply  bool `json:"can-queue-apply"`
	CanLock        bool `json:"can-lock"`
	CanUnlock      bool `json:"can-unlock"`
	CanUpdate      bool `json:"can-update"`
	CanForceUnlock bool `json:"can-force-unlock"`
	CanForceDelete bool `json:"can-force-delete"`
}

type workspaceAttrs struct {
	Name             string   `json:"name"`
	ExecutionMode    string   `json:"execution-mode"`
	TerraformVersion string   `json:"terraform-version"`
	Description      string   `json:"description"`
	AutoApply        bool     `json:"auto-apply"`
	Locked           bool     `json:"locked"`
	TagNames         []string `json:"tag-names"`
	// Null unless the workspace is linked to a GitHub repository; then the
	// CLI refuses remote applies and saved plans.
	VCSRepo *vcsRepo `json:"vcs-repo"`
	// Always false, which keeps the CLI from expecting structured run
	// output.
	StructuredRunOutputEnabled bool                 `json:"structured-run-output-enabled"`
	Permissions                workspacePermissions `json:"permissions"`
	CreatedAt                  string               `json:"created-at"`
	UpdatedAt                  string               `json:"updated-at"`
}

func workspaceResource(orgName string, w workspaceRow, role auth.Role) jsonapi.Resource {
	var vcs *vcsRepo
	if w.vcsRepo != nil && w.vcsBranch != nil {
		vcs = &vcsRepo{Identifier: *w.vcsRepo, DisplayIdentifier: *w.vcsRepo, Branch: *w.vcsBranch}
	}
	return jsonapi.Resource{
		Type: "workspaces",
		ID:   w.id,
		Attributes: workspaceAttrs{
			Name:             w.name,
			ExecutionMode:    w.executionMode,
			TerraformVersion: w.tfVersion,
			Description:      w.description,
			AutoApply:        w.autoApply,
			Locked:           w.locked,
			TagNames:         w.tagNames,
			VCSRepo:          vcs,
			Permissions: workspacePermissions{
				CanQueueRun:    auth.Allows(role, auth.QueuePlan),
				CanQueueApply:  auth.Allows(role, auth.QueueApply),
				CanLock:        auth.Allows(role, auth.LockWorkspace),
				CanUnlock:      auth.Allows(role, auth.LockWorkspace),
				CanUpdate:      auth.Allows(role, auth.UpdateWorkspace),
				CanForceUnlock: auth.Allows(role, auth.AdminWorkspace),
				CanForceDelete: auth.Allows(role, auth.AdminWorkspace),
			},
			CreatedAt: w.createdAt.UTC().Format(time.RFC3339),
			UpdatedAt: w.updatedAt.UTC().Format(time.RFC3339),
		},
		Relationships: map[string]jsonapi.Relationship{
			"organization": jsonapi.ToOne("organizations", orgName),
			"project":      jsonapi.ToOne("projects", w.projectID),
			// The run holding the workspace.
			"current-run":           jsonapi.ToOne("runs", w.currentRun),
			"current-state-version": jsonapi.ToOne("state-versions", w.currentStateVersion),
		},
	}
}

// authorizeWorkspace checks perm on the workspace. A caller who may read
// the workspace but lacks perm gets 403; any other caller 404, as for a
// workspace that does not exist.
func (s *server) authorizeWorkspace(ctx context.Context, p *auth.Principal, perm auth.Permission, wsID string) (auth.Role, error) {
	role, err := auth.AuthorizeRole(ctx, s.db, p, perm, wsID)
	if errors.Is(err, jsonapi.ErrNotFound) && auth.Allows(role, auth.ReadWorkspace) {
		return role, &jsonapi.Error{Status: http.StatusForbidden, Title: "forbidden", Detail: "your role on this workspace does not allow this operation"}
	}
	return role, err
}

// workspaceByName finds {name} in organization {org}. It does not check
// permissions.
func (s *server) workspaceByName(ctx context.Context, r *http.Request) (orgID, wsID string, err error) {
	err = s.db.QueryRow(ctx, `SELECT o.id, w.id FROM workspaces w JOIN organizations o ON o.id = w.organization_id
WHERE o.name = $1 AND w.name = $2`, r.PathValue("org"), r.PathValue("name")).Scan(&orgID, &wsID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", jsonapi.ErrNotFound
	}
	return orgID, wsID, err
}

// writeWorkspace reads the workspace and writes it with the caller's
// permissions.
func (s *server) writeWorkspace(w http.ResponseWriter, r *http.Request, status int, wsID string, role auth.Role) {
	ctx := r.Context()
	var orgName string
	ws, err := scanWorkspace(s.db.QueryRow(ctx, `SELECT `+workspaceColumns+`, o.name
FROM workspaces w JOIN organizations o ON o.id = w.organization_id WHERE w.id = $1`, wsID), &orgName)
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteResource(w, status, workspaceResource(orgName, ws, role), nil)
}

// getWorkspace serves W-1.
func (s *server) getWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_, wsID, err := s.workspaceByName(ctx, r)
	if err != nil {
		fail(w, r, err)
		return
	}
	role, err := auth.AuthorizeRole(ctx, s.db, principal(r), auth.ReadWorkspace, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	s.writeWorkspace(w, r, http.StatusOK, wsID, role)
}

// unsupportedListParams change which workspaces are listed. They are
// rejected rather than ignored, so that a client never mistakes an
// unfiltered list for a filtered one. search[tags] is the list form of
// tags, which statecairn does not support.
var unsupportedListParams = []string{"search[name]", "search[tags]", "search[exclude-tags]", "search[wildcard-name]", "filter[current-run][status]"}

type tagFilter struct{ key, value string }

// listWorkspaces serves W-2 with filter[project][id] and
// filter[tagged][i][key|value]. Tag filters are combined with AND; a
// filter with an empty value matches the key with any value. Only
// workspaces the caller may read are listed.
func (s *server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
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
	q := r.URL.Query()
	for _, k := range unsupportedListParams {
		if q.Has(k) {
			fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "unsupported parameter", Detail: k + " is not supported"})
			return
		}
	}
	filters := map[int]*tagFilter{}
	for k, v := range q {
		m := taggedFilterPattern.FindStringSubmatch(k)
		if m == nil {
			continue
		}
		i, _ := strconv.Atoi(m[1])
		if filters[i] == nil {
			filters[i] = &tagFilter{}
		}
		if m[2] == "key" {
			filters[i].key = v[0]
		} else {
			filters[i].value = v[0]
		}
	}
	if len(filters) > maxTags {
		fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "too many tag filters"})
		return
	}

	owner, roles, err := auth.WorkspaceRoles(ctx, s.db, principal(r), o.id)
	if err != nil {
		fail(w, r, err)
		return
	}
	visible := make([]string, 0, len(roles))
	for wsID := range roles {
		visible = append(visible, wsID)
	}
	where := `w.organization_id = $1 AND ($2 = '' OR w.project_id = $2) AND ($3 OR w.id = ANY($4))`
	args := []any{o.id, q.Get("filter[project][id]"), owner, visible}
	for _, f := range filters {
		if f.key == "" {
			fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "invalid tag filter", Detail: "every filter[tagged][i] needs a key"})
			return
		}
		args = append(args, f.key, f.value)
		where += fmt.Sprintf(` AND EXISTS (SELECT 1 FROM workspace_tags t WHERE t.workspace_id = w.id AND t.key = $%d AND ($%d = '' OR t.value = $%d))`,
			len(args)-1, len(args), len(args))
	}

	var total int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM workspaces w WHERE `+where, args...).Scan(&total); err != nil {
		fail(w, r, err)
		return
	}
	args = append(args, page.Size, page.Offset())
	rows, err := s.db.Query(ctx, fmt.Sprintf(`SELECT %s FROM workspaces w WHERE %s ORDER BY w.name LIMIT $%d OFFSET $%d`,
		workspaceColumns, where, len(args)-1, len(args)), args...)
	if err != nil {
		fail(w, r, err)
		return
	}
	defer rows.Close()
	var items []jsonapi.Resource
	for rows.Next() {
		ws, err := scanWorkspace(rows)
		if err != nil {
			fail(w, r, err)
			return
		}
		role := roles[ws.id]
		if owner {
			role = auth.RoleAdmin
		}
		items = append(items, workspaceResource(o.name, ws, role))
	}
	if err := rows.Err(); err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteCollection(w, http.StatusOK, items, page, total, nil)
}

type tagBindingAttrs = wstags.Tag

// tagError turns the errors of package wstags into API errors.
func tagError(err error) error {
	switch {
	case errors.Is(err, wstags.ErrInvalid):
		return &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid tag", Detail: err.Error()}
	case errors.Is(err, wstags.ErrTooMany):
		return &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "too many tags", Detail: err.Error()}
	}
	return err
}

func validateTags(tags []tagBindingAttrs) error { return tagError(wstags.Validate(tags)) }

// relationshipTags reads the tag-bindings relationship of a create
// request. Its data is a list of tag-binding objects with attributes and
// without IDs.
func relationshipTags(rr *jsonapi.RequestResource) ([]tagBindingAttrs, error) {
	raw, ok := rr.Relationships["tag-bindings"]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var data []struct {
		Type       string          `json:"type"`
		Attributes tagBindingAttrs `json:"attributes"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, &jsonapi.Error{Status: http.StatusBadRequest, Title: "invalid relationship", Detail: "tag-bindings"}
	}
	tags := make([]tagBindingAttrs, 0, len(data))
	for _, d := range data {
		if d.Type != "tag-bindings" {
			return nil, &jsonapi.Error{Status: http.StatusConflict, Title: "resource type mismatch", Detail: "tag-bindings must refer to tag-bindings"}
		}
		tags = append(tags, d.Attributes)
	}
	return tags, validateTags(tags)
}

// upsertTags adds tags to the workspace and updates the values of existing
// keys, keeping the other tags.
func upsertTags(ctx context.Context, tx pgx.Tx, wsID string, tags []tagBindingAttrs) error {
	return tagError(wstags.Upsert(ctx, tx, wsID, tags))
}

func tagKeys(tags []tagBindingAttrs) []string { return wstags.Keys(tags) }

type createWorkspaceAttrs struct {
	Name             *string `json:"name"`
	ExecutionMode    *string `json:"execution-mode"`
	TerraformVersion *string `json:"terraform-version"`
	Description      *string `json:"description"`
}

// createWorkspace serves W-3, which the CLI calls when W-1 returned 404
// (docs/reference/compat-matrix.md §2). It needs maintain on the project, which is
// the organization's default project when none is given. A caller who can
// read the organization but may not create workspaces in the project gets
// 403, as for P-2.
func (s *server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	o, err := s.readableOrganization(ctx, r)
	if err != nil {
		fail(w, r, err)
		return
	}
	var attrs createWorkspaceAttrs
	rr, err := jsonapi.DecodeResource(w, r, "workspaces", maxRequestBody, &attrs)
	if err != nil {
		fail(w, r, err)
		return
	}
	projectID, hasProject, err := rr.ToOneID("project", "projects")
	if err != nil {
		fail(w, r, err)
		return
	}
	tags, err := relationshipTags(rr)
	if err != nil {
		fail(w, r, err)
		return
	}
	if len(tags) > maxTags {
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "too many tags"})
		return
	}

	invalid := func(detail string) {
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute", Detail: detail})
	}
	if attrs.Name == nil || !workspaceNamePattern.MatchString(*attrs.Name) {
		invalid("name must be 1 to 90 letters, digits, '-' or '_'")
		return
	}
	mode := "remote"
	if attrs.ExecutionMode != nil {
		mode = *attrs.ExecutionMode
	}
	if mode != "remote" && mode != "local" {
		invalid("execution-mode must be remote or local")
		return
	}
	version, err := s.workspaceVersion(ctx, attrs.TerraformVersion)
	if err != nil {
		fail(w, r, err)
		return
	}
	description := ""
	if attrs.Description != nil {
		description = *attrs.Description
	}
	if len(description) > maxDescription {
		invalid(fmt.Sprintf("description must be at most %d bytes", maxDescription))
		return
	}

	// The project must belong to the organization; without one, the
	// workspace goes to the default project.
	query, arg := `SELECT id FROM projects WHERE organization_id = $1 AND id = $2`, projectID
	if !hasProject {
		query, arg = `SELECT id FROM projects WHERE organization_id = $1 AND is_default AND $2 = ''`, ""
	}
	if err := s.db.QueryRow(ctx, query, o.id, arg).Scan(&projectID); errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, &jsonapi.Error{Status: http.StatusNotFound, Title: "not found", Detail: "project not found"})
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	p := principal(r)
	if err := auth.Authorize(ctx, s.db, p, auth.CreateWorkspace, projectID); errors.Is(err, jsonapi.ErrNotFound) {
		fail(w, r, &jsonapi.Error{Status: http.StatusForbidden, Title: "forbidden", Detail: "your role on this project does not allow creating workspaces"})
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}

	wsID := id.New("ws")
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, execution_mode, terraform_version, description)
VALUES ($1, $2, $3, $4, $5, $6, $7)`, wsID, o.id, projectID, *attrs.Name, mode, version, description)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "a workspace with this name already exists in the organization"}
		} else if err != nil {
			return err
		}
		if err := upsertTags(ctx, tx, wsID, tags); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: o.id, PrincipalID: p.ID, Action: "workspace.create", TargetType: "workspace", TargetID: wsID,
			Outcome: audit.Success, Details: map[string]any{"project_id": projectID, "tag_keys": tagKeys(tags), "token_id": p.TokenID},
		})
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	role, _, err := auth.WorkspaceRole(ctx, s.db, p, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	s.writeWorkspace(w, r, http.StatusCreated, wsID, role)
}

// updateWorkspace serves W-4. Only terraform-version can be changed, to a
// version this server offers; the CLI sets
// it to its own version right after creating a workspace and only warns
// when that fails. Other attributes are rejected rather than ignored.
func (s *server) updateWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	p := principal(r)
	role, err := s.authorizeWorkspace(ctx, p, auth.UpdateWorkspace, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	var attrs map[string]json.RawMessage
	rr, err := jsonapi.DecodeResource(w, r, "workspaces", maxRequestBody, &attrs)
	if err != nil {
		fail(w, r, err)
		return
	}
	var version *string
	for k, v := range attrs {
		if k != "terraform-version" {
			fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "unsupported attribute", Detail: k + " cannot be changed"})
			return
		}
		if err := json.Unmarshal(v, &version); err != nil {
			fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "invalid attributes"})
			return
		}
	}
	if len(rr.Relationships) > 0 {
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "unsupported relationship", Detail: "relationships cannot be changed"})
		return
	}
	if version != nil {
		if _, err := s.workspaceVersion(ctx, version); err != nil {
			fail(w, r, err)
			return
		}
		err = s.inTx(ctx, func(tx pgx.Tx) error {
			var orgID string
			err := tx.QueryRow(ctx, `UPDATE workspaces SET terraform_version = $2, updated_at = now()
WHERE id = $1 AND terraform_version <> $2 RETURNING organization_id`, wsID, *version).Scan(&orgID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil // unchanged
			} else if err != nil {
				return err
			}
			return audit.Record(ctx, tx, audit.Entry{
				OrganizationID: orgID, PrincipalID: p.ID, Action: "workspace.update", TargetType: "workspace", TargetID: wsID,
				Outcome: audit.Success, Details: map[string]any{"attributes": []string{"terraform-version"}, "token_id": p.TokenID},
			})
		})
		if err != nil {
			fail(w, r, err)
			return
		}
	}
	s.writeWorkspace(w, r, http.StatusOK, wsID, role)
}

func (s *server) writeTagBindings(w http.ResponseWriter, r *http.Request, wsID string) {
	rows, err := s.db.Query(r.Context(), `SELECT key, value FROM workspace_tags WHERE workspace_id = $1 ORDER BY key`, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	defer rows.Close()
	var items []jsonapi.Resource
	for rows.Next() {
		var t tagBindingAttrs
		if err := rows.Scan(&t.Key, &t.Value); err != nil {
			fail(w, r, err)
			return
		}
		// Tags have no ID of their own; the workspace and key identify one.
		items = append(items, jsonapi.Resource{Type: "tag-bindings", ID: "tb-" + wsID + "-" + t.Key, Attributes: t})
	}
	if err := rows.Err(); err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteCollection(w, http.StatusOK, items, jsonapi.Page{Number: 1, Size: maxTags}, len(items), nil)
}

// listTagBindings serves W-5. The CLI reads a 404 here as "the server
// does not support key/value tags", so it must succeed for any workspace
// the caller can read (tf:internal/cloud/backend.go:1236-1243).
func (s *server) listTagBindings(w http.ResponseWriter, r *http.Request) {
	wsID := r.PathValue("id")
	if err := auth.Authorize(r.Context(), s.db, principal(r), auth.ReadWorkspace, wsID); err != nil {
		fail(w, r, err)
		return
	}
	s.writeTagBindings(w, r, wsID)
}

// addTagBindings serves W-6: it adds the given tags and changes the
// values of existing keys, keeping the other tags (the behavior go-tfe
// documents for AddTagBindings, tfe:workspace.go:852).
func (s *server) addTagBindings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	p := principal(r)
	if _, err := s.authorizeWorkspace(ctx, p, auth.UpdateWorkspace, wsID); err != nil {
		fail(w, r, err)
		return
	}
	raws, err := jsonapi.DecodeResourceList(w, r, "tag-bindings", maxRequestBody)
	if err != nil {
		fail(w, r, err)
		return
	}
	// Checked before the transaction, so that a large request does not run
	// one INSERT per tag first.
	if len(raws) > maxTags {
		fail(w, r, &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "too many tags", Detail: fmt.Sprintf("a workspace can have at most %d tags", maxTags)})
		return
	}
	tags := make([]tagBindingAttrs, 0, len(raws))
	for _, raw := range raws {
		var t tagBindingAttrs
		if err := json.Unmarshal(raw, &t); err != nil {
			fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "invalid attributes"})
			return
		}
		tags = append(tags, t)
	}
	if err := validateTags(tags); err != nil {
		fail(w, r, err)
		return
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var orgID string
		if err := tx.QueryRow(ctx, `UPDATE workspaces SET updated_at = now() WHERE id = $1 RETURNING organization_id`, wsID).Scan(&orgID); err != nil {
			return err
		}
		if err := upsertTags(ctx, tx, wsID, tags); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: p.ID, Action: "workspace.update_tags", TargetType: "workspace", TargetID: wsID,
			Outcome: audit.Success, Details: map[string]any{"tag_keys": tagKeys(tags), "token_id": p.TokenID},
		})
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	s.writeTagBindings(w, r, wsID)
}

// deleteWorkspace serves W-7 (force) and, with safe set, W-8. Both need
// admin on the workspace. A locked workspace is not deleted.
//
// Safe delete also refuses a workspace whose current State manages
// resources, or may.
func (s *server) deleteWorkspace(safe bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		orgID, wsID, err := s.workspaceByName(ctx, r)
		if err != nil {
			fail(w, r, err)
			return
		}
		p := principal(r)
		if _, err := s.authorizeWorkspace(ctx, p, auth.AdminWorkspace, wsID); err != nil {
			fail(w, r, err)
			return
		}
		var objects []statestore.Object
		err = s.inTx(ctx, func(tx pgx.Tx) error {
			var locked bool
			if err := tx.QueryRow(ctx, `SELECT locked_by_kind IS NOT NULL FROM workspaces WHERE id = $1 FOR UPDATE`, wsID).Scan(&locked); err != nil {
				return err
			}
			if locked {
				return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the workspace is locked"}
			}
			if safe {
				// Safe delete needs the current State to manage no resources,
				// as counted from its JSON State; a workspace without State
				// may go. The detail avoids "locked" and "being processed",
				// which go-tfe reads as other conditions (tfe:tfe.go:1083-1093).
				var hasState bool
				var managed *int
				err := tx.QueryRow(ctx, `SELECT sv.id IS NOT NULL, sv.managed_resources
FROM workspaces w LEFT JOIN state_versions sv ON sv.id = w.current_state_version_id WHERE w.id = $1`, wsID).Scan(&hasState, &managed)
				if err != nil {
					return err
				}
				if hasState && (managed == nil || *managed > 0) {
					return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict",
						Detail: "the workspace's state still manages resources, or their number is unknown; destroy them first, or delete the workspace with -force"}
				}
			}
			var err error
			if objects, err = stateObjects(ctx, tx, orgID, wsID); err != nil {
				return err
			}
			// Before the row goes, while the names can be read.
			if s.notifications {
				if err := notify.QueueWorkspaceDeleted(ctx, tx, wsID, p.ID); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, wsID); err != nil {
				return err
			}
			return audit.Record(ctx, tx, audit.Entry{
				OrganizationID: orgID, PrincipalID: p.ID, Action: "workspace.delete", TargetType: "workspace", TargetID: wsID,
				Outcome: audit.Success, Details: map[string]any{"safe": safe, "token_id": p.TokenID, "state_objects": len(objects)},
			})
		})
		if err != nil {
			fail(w, r, err)
			return
		}
		s.deleteStateObjects(r, orgID, wsID, p.ID, objects)
		w.WriteHeader(http.StatusNoContent)
	}
}

// stateObjects lists the keys where a workspace's versions may have State
// bodies and JSON States: both keys of every version, whatever its status,
// because a body may have been stored without the version being finalized
// (an upload that failed after S3, a version discarded meanwhile). Deleting a key that holds nothing is harmless
// (statestore.Delete). The keys come from the database, so the API's role
// needs no s3:ListBucket.
//
// The archives of the workspace's configuration versions are included,
// whatever their status, for the same reason. The audit
// action keeps its name, workspace.delete_state_objects.
func stateObjects(ctx context.Context, q pgx.Tx, orgID, wsID string) ([]statestore.Object, error) {
	rows, err := q.Query(ctx, `SELECT id, 'sv' FROM state_versions WHERE workspace_id = $1
UNION ALL SELECT id, 'cv' FROM configuration_versions WHERE workspace_id = $1 ORDER BY 2 DESC, 1`, wsID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []statestore.Object
	for rows.Next() {
		var objID, table string
		if err := rows.Scan(&objID, &table); err != nil {
			return nil, err
		}
		kinds := []statestore.Kind{statestore.State, statestore.JSONState}
		if table == "cv" {
			kinds = []statestore.Kind{statestore.Config}
		}
		for _, kind := range kinds {
			out = append(out, statestore.Object{Org: orgID, Workspace: wsID, ID: objID, Kind: kind})
		}
	}
	return out, rows.Err()
}

// deleteStateObjects removes a deleted workspace's objects from S3.
// It runs after the deletion is
// committed and does not undo it: objects that could not be removed are
// logged and audited by key, for an operator to remove.
func (s *server) deleteStateObjects(r *http.Request, orgID, wsID, principalID string, objects []statestore.Object) {
	if s.states == nil || len(objects) == 0 {
		return
	}
	// The client may go away once the workspace is gone; finish anyway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
	defer cancel()
	var left []string
	for _, o := range objects {
		if err := s.states.Delete(ctx, o); err != nil {
			key, _ := o.Key()
			s.logger.ErrorContext(ctx, "state object of a deleted workspace was not removed", "key", key, "err", err)
			left = append(left, key)
		}
	}
	e := audit.Entry{
		OrganizationID: orgID, PrincipalID: principalID, Action: "workspace.delete_state_objects", TargetType: "workspace", TargetID: wsID,
		Outcome: audit.Success, Details: map[string]any{"removed": len(objects) - len(left)},
	}
	if len(left) > 0 {
		e.Outcome = audit.Error
		e.Details["not_removed"] = left
	}
	if err := audit.Record(ctx, s.db, e); err != nil {
		s.logger.ErrorContext(ctx, "audit entry for state object removal failed", "workspace_id", wsID, "err", err)
	}
}

// inTx runs f in a transaction and commits it when f returns nil.
func (s *server) inTx(ctx context.Context, f func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.db, f)
}

// errNoVersions answers a workspace creation before any terraform version
// is registered.
var errNoVersions = &jsonapi.Error{Status: http.StatusServiceUnavailable, Title: "service unavailable",
	Detail: "no terraform version is registered on this server"}

// workspaceVersion checks a requested terraform-version against the
// registered versions, or returns the default when none is requested.
func (s *server) workspaceVersion(ctx context.Context, requested *string) (string, error) {
	if requested == nil {
		v, err := toolversions.Default(ctx, s.db)
		if errors.Is(err, toolversions.ErrNoDefault) {
			return "", errNoVersions
		}
		return v, err
	}
	ok, err := toolversions.Available(ctx, s.db, *requested)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid attribute",
			Detail: "terraform-version " + strconv.Quote(*requested) + " is not available on this server"}
	}
	return *requested, nil
}

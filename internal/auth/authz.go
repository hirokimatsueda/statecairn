package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/jackc/pgx/v5"
)

// Role is a team's role on a project or workspace, ordered from weakest
// to strongest.
type Role int

// Roles. RoleNone is also the result when the caller has no role at all.
const (
	RoleNone Role = iota
	RoleRead
	RolePlan
	RoleWrite
	RoleMaintain
	RoleAdmin
)

var roleNames = []string{"none", "read", "plan", "write", "maintain", "admin"}

func (r Role) String() string { return roleNames[r] }

func parseRole(s string) (Role, error) {
	for i, n := range roleNames {
		if n == s {
			return Role(i), nil
		}
	}
	return RoleNone, fmt.Errorf("unknown role %q", s)
}

// Permission is something a caller may be allowed to do. Its prefix names
// the kind of resource whose ID is passed to Authorize.
type Permission string

// Permissions and the weakest role that grants them.
const (
	ReadWorkspace      Permission = "workspace.read"             // read
	QueuePlan          Permission = "workspace.queue_plan"       // plan: speculative plans
	QueueApply         Permission = "workspace.queue_apply"      // write: runs, apply confirmation
	LockWorkspace      Permission = "workspace.lock"             // write: lock and unlock
	ReadSensitive      Permission = "workspace.read_sensitive"   // plan: reading state and sensitive outputs (A5, revised 2026-12-11)
	UpdateVariables    Permission = "workspace.update_variables" // maintain
	UpdateWorkspace    Permission = "workspace.update"           // maintain: terraform-version and tags (can-update)
	AdminWorkspace     Permission = "workspace.admin"            // admin: settings, deletion, force unlock
	ReadProject        Permission = "project.read"               // read
	CreateWorkspace    Permission = "project.create_workspace"   // maintain
	AdminProject       Permission = "project.admin"              // admin: approval policies, team roles
	ReadOrganization   Permission = "organization.read"          // any team of the organization
	ManageOrganization Permission = "organization.manage"        // owners only: projects, teams, tool versions, runner roles, audit log
)

var minRole = map[Permission]Role{
	ReadWorkspace:      RoleRead,
	QueuePlan:          RolePlan,
	QueueApply:         RoleWrite,
	LockWorkspace:      RoleWrite,
	ReadSensitive:      RolePlan,
	UpdateVariables:    RoleMaintain,
	UpdateWorkspace:    RoleMaintain,
	AdminWorkspace:     RoleAdmin,
	ReadProject:        RoleRead,
	CreateWorkspace:    RoleMaintain,
	AdminProject:       RoleAdmin,
	ReadOrganization:   RoleRead,
	ManageOrganization: RoleAdmin, // only owner teams are admin of the organization
}

// myTeams lists the teams of the principal ($1 kind, $2 ID): a team token
// acts as its team, a user as every team they belong to.
const myTeams = `my_teams AS (
  SELECT id FROM teams WHERE $1 = 'team' AND id = $2
  UNION
  SELECT team_id FROM team_members WHERE $1 = 'user' AND user_id = $2
)`

// isOwner tells whether one of my_teams owns the organization org_id.
const isOwner = `EXISTS (
  SELECT 1 FROM org_owners own
  JOIN my_teams m ON m.id = own.team_id
  JOIN teams ot ON ot.id = own.team_id AND ot.organization_id = own.organization_id
  WHERE own.organization_id = %s)`

// The queries return the organization ID, whether the caller owns it, and
// the role of each of the caller's teams that has one. Teams of another
// organization never count. Every team of an organization may read it.
var roleQueries = map[string]string{
	"workspace": `WITH ` + myTeams + `
SELECT w.organization_id, ` + fmt.Sprintf(isOwner, "w.organization_id") + `,
  ARRAY(SELECT COALESCE(wr.role, pr.role)
        FROM my_teams m
        JOIN teams t ON t.id = m.id AND t.organization_id = w.organization_id
        LEFT JOIN workspace_team_roles wr ON wr.workspace_id = w.id AND wr.team_id = m.id
        LEFT JOIN project_team_roles pr ON pr.project_id = w.project_id AND pr.team_id = m.id
        WHERE COALESCE(wr.role, pr.role) IS NOT NULL)
FROM workspaces w WHERE w.id = $3`,
	"project": `WITH ` + myTeams + `
SELECT p.organization_id, ` + fmt.Sprintf(isOwner, "p.organization_id") + `,
  ARRAY(SELECT pr.role
        FROM my_teams m
        JOIN teams t ON t.id = m.id AND t.organization_id = p.organization_id
        JOIN project_team_roles pr ON pr.project_id = p.id AND pr.team_id = m.id)
FROM projects p WHERE p.id = $3`,
	"organization": `WITH ` + myTeams + `
SELECT o.id, ` + fmt.Sprintf(isOwner, "o.id") + `,
  ARRAY(SELECT 'read' FROM my_teams m JOIN teams t ON t.id = m.id AND t.organization_id = o.id)
FROM organizations o WHERE o.id = $3`,
}

// role returns the caller's role on the resource and its organization:
// an owner of the organization is
// admin everywhere; otherwise a workspace override of a team replaces that
// team's project role, and the strongest role of all teams wins. found is
// false when the resource does not exist.
func role(ctx context.Context, q db.Querier, p *Principal, scope, resourceID string) (r Role, orgID string, found bool, err error) {
	query, ok := roleQueries[scope]
	if !ok {
		return RoleNone, "", false, fmt.Errorf("unknown scope %q", scope)
	}
	var (
		owner bool
		roles []string
	)
	err = q.QueryRow(ctx, query, string(p.Kind), p.ID, resourceID).Scan(&orgID, &owner, &roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return RoleNone, "", false, nil
	} else if err != nil {
		return RoleNone, "", false, err
	}
	if owner {
		return RoleAdmin, orgID, true, nil
	}
	for _, s := range roles {
		v, err := parseRole(s)
		if err != nil {
			return RoleNone, "", false, err
		}
		r = max(r, v)
	}
	return r, orgID, true, nil
}

// Authorize returns nil when p holds perm on the resource resourceID (a
// workspace, project or organization ID, by the permission's prefix).
//
// Otherwise it returns jsonapi.ErrNotFound, the same error as for a
// resource that does not exist, so that existence is not revealed. A
// denial on an existing resource is recorded in the audit log. Allowed
// operations are recorded by the handler together with their outcome.
func Authorize(ctx context.Context, q db.Querier, p *Principal, perm Permission, resourceID string) error {
	_, err := AuthorizeRole(ctx, q, p, perm, resourceID)
	return err
}

// Allows tells whether role r grants perm.
func Allows(r Role, perm Permission) bool {
	want, ok := minRole[perm]
	return ok && r >= want
}

// AuthorizeRole is Authorize that also returns the caller's role on the
// resource, even when it denies (RoleNone if the resource does not
// exist). Handlers use the role to compute the permissions they show, and
// to tell a caller who can see the resource but may not change it.
func AuthorizeRole(ctx context.Context, q db.Querier, p *Principal, perm Permission, resourceID string) (Role, error) {
	want, ok := minRole[perm]
	if !ok {
		return RoleNone, fmt.Errorf("unknown permission %q", perm)
	}
	scope, _, _ := strings.Cut(string(perm), ".")
	got, orgID, found, err := role(ctx, q, p, scope, resourceID)
	if err != nil {
		return RoleNone, err
	}
	if !found {
		return RoleNone, jsonapi.ErrNotFound
	}
	if got >= want {
		return got, nil
	}
	err = audit.Record(ctx, q, audit.Entry{
		OrganizationID: orgID,
		PrincipalID:    p.ID,
		Action:         string(perm),
		TargetType:     scope,
		TargetID:       resourceID,
		Outcome:        audit.Denied,
		Details:        map[string]any{"role": got.String(), "token_id": p.TokenID},
	})
	if err != nil {
		return got, err
	}
	return got, jsonapi.ErrNotFound
}

// VisibleProjects tells which projects of the organization orgID the
// caller may read, for filtering lists: all of them for an owner (all is
// true), otherwise those where one of the caller's teams has a project
// role. The caller is expected to have checked ReadOrganization.
func VisibleProjects(ctx context.Context, q db.Querier, p *Principal, orgID string) (all bool, ids []string, err error) {
	err = q.QueryRow(ctx, `WITH `+myTeams+`
SELECT `+fmt.Sprintf(isOwner, "$3")+`,
  ARRAY(SELECT DISTINCT pr.project_id
        FROM my_teams m
        JOIN teams t ON t.id = m.id AND t.organization_id = $3
        JOIN project_team_roles pr ON pr.team_id = m.id
        JOIN projects pj ON pj.id = pr.project_id AND pj.organization_id = $3)`,
		string(p.Kind), p.ID, orgID).Scan(&all, &ids)
	if all {
		ids = nil
	}
	return all, ids, err
}

// WorkspaceRole returns the caller's role on the workspace; found is false
// when it does not exist. Use it to compute the permissions shown to the
// caller, and Authorize to decide.
func WorkspaceRole(ctx context.Context, q db.Querier, p *Principal, workspaceID string) (r Role, found bool, err error) {
	r, _, found, err = role(ctx, q, p, "workspace", workspaceID)
	return r, found, err
}

// ProjectRole returns the caller's role on the project itself, without
// workspace overrides; found is false when it does not exist. Like
// WorkspaceRole, it is for what is shown; Authorize decides.
func ProjectRole(ctx context.Context, q db.Querier, p *Principal, projectID string) (r Role, found bool, err error) {
	r, _, found, err = role(ctx, q, p, "project", projectID)
	return r, found, err
}

// WorkspaceRoles returns the caller's role on every workspace of the
// organization orgID where it is at least read, for filtering lists. An
// owner (owner is true) is admin on all of them and roles is nil.
func WorkspaceRoles(ctx context.Context, q db.Querier, p *Principal, orgID string) (owner bool, roles map[string]Role, err error) {
	if err := q.QueryRow(ctx, `WITH `+myTeams+` SELECT `+fmt.Sprintf(isOwner, "$3"), string(p.Kind), p.ID, orgID).Scan(&owner); err != nil || owner {
		return owner, nil, err
	}
	rows, err := q.Query(ctx, `WITH `+myTeams+`
SELECT w.id, COALESCE(wr.role, pr.role)
FROM workspaces w
JOIN my_teams m ON true
JOIN teams t ON t.id = m.id AND t.organization_id = w.organization_id
LEFT JOIN workspace_team_roles wr ON wr.workspace_id = w.id AND wr.team_id = m.id
LEFT JOIN project_team_roles pr ON pr.project_id = w.project_id AND pr.team_id = m.id
WHERE w.organization_id = $3 AND COALESCE(wr.role, pr.role) IS NOT NULL`, string(p.Kind), p.ID, orgID)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	roles = map[string]Role{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return false, nil, err
		}
		r, err := parseRole(name)
		if err != nil {
			return false, nil, err
		}
		roles[id] = max(roles[id], r)
	}
	if err := rows.Err(); err != nil {
		return false, nil, err
	}
	for id, r := range roles {
		if r < RoleRead {
			delete(roles, id)
		}
	}
	return false, roles, nil
}

// IsOwner tells whether one of the caller's teams owns the organization
// orgID. Use it to choose what a page shows; Authorize decides.
func IsOwner(ctx context.Context, q db.Querier, p *Principal, orgID string) (owner bool, err error) {
	err = q.QueryRow(ctx, `WITH `+myTeams+` SELECT `+fmt.Sprintf(isOwner, "$3"), string(p.Kind), p.ID, orgID).Scan(&owner)
	return owner, err
}

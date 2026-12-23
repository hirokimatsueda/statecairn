// Package teams creates and deletes teams and gives them roles on projects
// and workspaces. The operator's commands
// call it with the application role; every change is audited as the
// system principal with "source": "cli".
//
// Authorization itself is in internal/auth, which reads the tables this
// package writes.
package teams

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Roles a team may hold on a project, weakest first.
var ProjectRoles = []string{"read", "plan", "write", "maintain", "admin"}

// WorkspaceRoles are the project roles and "none", which hides the
// workspace from the team.
var WorkspaceRoles = append([]string{"none"}, ProjectRoles...)

// ErrNotFound reports a team, project, workspace or organization that does
// not exist.
var ErrNotFound = errors.New("not found")

func valid(role string, roles []string) bool {
	for _, r := range roles {
		if r == role {
			return true
		}
	}
	return false
}

func record(ctx context.Context, tx pgx.Tx, orgID, action, targetType, targetID string, details map[string]any) error {
	details["source"] = "cli"
	return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: action,
		TargetType: targetType, TargetID: targetID, Outcome: audit.Success, Details: details})
}

// Create adds a team without members to the organization named org and
// returns its ID. Members come from a GitHub team (link-team); a team that
// is never linked holds only tokens.
func Create(ctx context.Context, q db.Querier, org, name string) (string, error) {
	teamID := id.New("team")
	err := pgx.BeginFunc(ctx, q, func(tx pgx.Tx) error {
		var orgID string
		err := tx.QueryRow(ctx, `SELECT id FROM organizations WHERE name = $1`, org).Scan(&orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("organization %s: %w", org, ErrNotFound)
		} else if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO teams (id, organization_id, name) VALUES ($1, $2, $3)`, teamID, orgID, name)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("organization %s already has a team named %s", org, name)
		} else if errors.As(err, &pgErr) && pgErr.Code == "23514" {
			return fmt.Errorf("invalid team name %q: use 1 to 40 letters, digits, - and _", name)
		} else if err != nil {
			return err
		}
		return record(ctx, tx, orgID, "team.create", "team", teamID, map[string]any{"name": name})
	})
	if err != nil {
		return "", err
	}
	return teamID, nil
}

// Delete removes a team with its roles and memberships, and revokes its
// tokens, which stay for the audit log. An owner team cannot be deleted
// (the organization would lose its administrators), nor an approver team
// of an approval policy (change the policy first). It returns how many
// tokens were revoked.
func Delete(ctx context.Context, q db.Querier, teamID string) (revoked int, err error) {
	err = pgx.BeginFunc(ctx, q, func(tx pgx.Tx) error {
		var orgID, name string
		var owner bool
		err := tx.QueryRow(ctx, `SELECT organization_id, name, EXISTS (SELECT 1 FROM org_owners WHERE team_id = t.id)
FROM teams t WHERE id = $1 FOR UPDATE`, teamID).Scan(&orgID, &name, &owner)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("team %s: %w", teamID, ErrNotFound)
		} else if err != nil {
			return err
		}
		if owner {
			return fmt.Errorf("team %s owns its organization and cannot be deleted", teamID)
		}
		var policies []string
		if err := tx.QueryRow(ctx, `SELECT ARRAY(SELECT coalesce(workspace_id, project_id) FROM approval_policies WHERE approver_team_id = $1 ORDER BY 1)`,
			teamID).Scan(&policies); err != nil {
			return err
		}
		if len(policies) > 0 {
			return fmt.Errorf("team %s approves runs in the approval policies of %v: change or delete those policies first", teamID, policies)
		}
		// A run copies its policy: a run that has not
		// finished could never be approved once the team is gone.
		var runs []string
		if err := tx.QueryRow(ctx, `SELECT ARRAY(SELECT id FROM runs WHERE approver_team_id = $1
  AND status NOT IN ('planned_and_finished', 'applied', 'discarded', 'errored', 'canceled', 'force_canceled') ORDER BY id)`,
			teamID).Scan(&runs); err != nil {
			return err
		}
		if len(runs) > 0 {
			return fmt.Errorf("team %s approves the unfinished runs %v: wait for them to finish or discard them first", teamID, runs)
		}
		tag, err := tx.Exec(ctx, `UPDATE api_tokens SET revoked_at = now()
WHERE owner_kind = 'team' AND owner_id = $1 AND revoked_at IS NULL AND expires_at > now()`, teamID)
		if err != nil {
			return err
		}
		revoked = int(tag.RowsAffected())
		if _, err := tx.Exec(ctx, `DELETE FROM teams WHERE id = $1`, teamID); err != nil {
			return err
		}
		return record(ctx, tx, orgID, "team.delete", "team", teamID, map[string]any{"name": name, "tokens_revoked": revoked})
	})
	return revoked, err
}

// teamFor locks the team and checks that it belongs to orgID and does not
// own it: an owner is admin everywhere, so a role would have no effect.
func teamFor(ctx context.Context, tx pgx.Tx, teamID, orgID string) error {
	var teamOrg string
	var owner bool
	err := tx.QueryRow(ctx, `SELECT organization_id, EXISTS (SELECT 1 FROM org_owners WHERE team_id = t.id)
FROM teams t WHERE id = $1 FOR UPDATE`, teamID).Scan(&teamOrg, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("team %s: %w", teamID, ErrNotFound)
	} else if err != nil {
		return err
	}
	if teamOrg != orgID {
		// Roles of another organization's team never count;
		// refuse rather than store a role that has no effect.
		return fmt.Errorf("team %s is not in the same organization", teamID)
	}
	if owner {
		return fmt.Errorf("team %s owns the organization and is admin everywhere; a role would have no effect", teamID)
	}
	return nil
}

// scope describes the two role tables.
type scope struct {
	kind, table, column, parent string
	roles                       []string
}

var (
	projectScope   = scope{"project", "project_team_roles", "project_id", "projects", ProjectRoles}
	workspaceScope = scope{"workspace", "workspace_team_roles", "workspace_id", "workspaces", WorkspaceRoles}
)

// set gives the team role on the target, replacing its previous role.
// Setting the same role again changes and records nothing.
func set(ctx context.Context, q db.Querier, s scope, targetID, teamID, role string) error {
	if !valid(role, s.roles) {
		return fmt.Errorf("invalid role %q for a %s: one of %v", role, s.kind, s.roles)
	}
	return pgx.BeginFunc(ctx, q, func(tx pgx.Tx) error {
		var orgID string
		err := tx.QueryRow(ctx, `SELECT organization_id FROM `+s.parent+` WHERE id = $1`, targetID).Scan(&orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s %s: %w", s.kind, targetID, ErrNotFound)
		} else if err != nil {
			return err
		}
		if err := teamFor(ctx, tx, teamID, orgID); err != nil {
			return err
		}
		var old string
		err = tx.QueryRow(ctx, `SELECT role FROM `+s.table+` WHERE `+s.column+` = $1 AND team_id = $2`, targetID, teamID).Scan(&old)
		details := map[string]any{"team_id": teamID, "to": role}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			_, err = tx.Exec(ctx, `INSERT INTO `+s.table+` (`+s.column+`, team_id, role) VALUES ($1, $2, $3)`, targetID, teamID, role)
		case err != nil:
			return err
		case old == role:
			return nil
		default:
			details["from"] = old
			_, err = tx.Exec(ctx, `UPDATE `+s.table+` SET role = $3 WHERE `+s.column+` = $1 AND team_id = $2`, targetID, teamID, role)
		}
		if err != nil {
			return err
		}
		return record(ctx, tx, orgID, s.kind+"_role.set", s.kind, targetID, details)
	})
}

// remove takes the team's role on the target away.
func remove(ctx context.Context, q db.Querier, s scope, targetID, teamID string) error {
	return pgx.BeginFunc(ctx, q, func(tx pgx.Tx) error {
		var orgID, old string
		err := tx.QueryRow(ctx, `DELETE FROM `+s.table+` r USING `+s.parent+` p
WHERE r.`+s.column+` = $1 AND r.team_id = $2 AND p.id = r.`+s.column+`
RETURNING p.organization_id, r.role`, targetID, teamID).Scan(&orgID, &old)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("team %s has no role on %s %s: %w", teamID, s.kind, targetID, ErrNotFound)
		} else if err != nil {
			return err
		}
		return record(ctx, tx, orgID, s.kind+"_role.remove", s.kind, targetID, map[string]any{"team_id": teamID, "from": old})
	})
}

// SetProjectRole gives the team role (one of ProjectRoles) on the project.
func SetProjectRole(ctx context.Context, q db.Querier, projectID, teamID, role string) error {
	return set(ctx, q, projectScope, projectID, teamID, role)
}

// RemoveProjectRole takes the team's role on the project away.
func RemoveProjectRole(ctx context.Context, q db.Querier, projectID, teamID string) error {
	return remove(ctx, q, projectScope, projectID, teamID)
}

// SetWorkspaceRole overrides the team's project role on one workspace with
// role (one of WorkspaceRoles; "none" hides the workspace from the team).
func SetWorkspaceRole(ctx context.Context, q db.Querier, workspaceID, teamID, role string) error {
	return set(ctx, q, workspaceScope, workspaceID, teamID, role)
}

// RemoveWorkspaceRole removes the override, so that the team's project
// role applies again.
func RemoveWorkspaceRole(ctx context.Context, q db.Querier, workspaceID, teamID string) error {
	return remove(ctx, q, workspaceScope, workspaceID, teamID)
}

// Team is a team as listed.
type Team struct {
	ID, Name     string
	GitHubTeam   string // "org/slug" when linked
	Owner        bool
	Members      int
	ActiveTokens int
}

// List returns the teams of the organization named org, by name.
func List(ctx context.Context, q db.Querier, org string) ([]Team, error) {
	rows, err := q.Query(ctx, `SELECT t.id, t.name, coalesce(t.github_org || '/' || t.github_team_slug, ''),
  EXISTS (SELECT 1 FROM org_owners WHERE team_id = t.id),
  (SELECT count(*) FROM team_members WHERE team_id = t.id),
  (SELECT count(*) FROM api_tokens WHERE owner_kind = 'team' AND owner_id = t.id AND revoked_at IS NULL AND expires_at > now())
FROM teams t JOIN organizations o ON o.id = t.organization_id
WHERE o.name = $1 ORDER BY t.name`, org)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Team, error) {
		var t Team
		err := r.Scan(&t.ID, &t.Name, &t.GitHubTeam, &t.Owner, &t.Members, &t.ActiveTokens)
		return t, err
	})
}

// Role is one team's role on a project or a workspace.
type Role struct {
	Kind       string // "project" or "workspace"
	TargetID   string
	TargetName string // the workspace's name is prefixed with its project's
	TeamID     string
	TeamName   string
	Role       string
}

// Roles returns the roles in the organization named org: project roles
// first, then workspace overrides, by name. With teamID, only that team's.
func Roles(ctx context.Context, q db.Querier, org, teamID string) ([]Role, error) {
	rows, err := q.Query(ctx, `SELECT 'project', p.id, p.name, t.id, t.name, r.role, 0
FROM project_team_roles r JOIN projects p ON p.id = r.project_id JOIN teams t ON t.id = r.team_id
JOIN organizations o ON o.id = p.organization_id
WHERE o.name = $1 AND ($2 = '' OR t.id = $2)
UNION ALL
SELECT 'workspace', w.id, p.name || '/' || w.name, t.id, t.name, r.role, 1
FROM workspace_team_roles r JOIN workspaces w ON w.id = r.workspace_id JOIN projects p ON p.id = w.project_id
JOIN teams t ON t.id = r.team_id JOIN organizations o ON o.id = w.organization_id
WHERE o.name = $1 AND ($2 = '' OR t.id = $2)
ORDER BY 7, 3, 5`, org, teamID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Role, error) {
		var x Role
		var order int
		err := r.Scan(&x.Kind, &x.TargetID, &x.TargetName, &x.TeamID, &x.TeamName, &x.Role, &order)
		return x, err
	})
}

// MemberOf returns the IDs of the teams of the organization named org that
// the user belongs to.
func MemberOf(ctx context.Context, q db.Querier, org, userID string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT t.id FROM teams t JOIN team_members m ON m.team_id = t.id
JOIN organizations o ON o.id = t.organization_id WHERE o.name = $1 AND m.user_id = $2 ORDER BY t.name`, org, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Token is an active team token as listed; its value is never stored.
type Token struct {
	ID, TeamID, TeamName, Description string
	ExpiresAt                         time.Time
	LastUsedAt                        *time.Time
}

// Tokens returns the active tokens of the teams of the organization named
// org, by team name and expiry.
func Tokens(ctx context.Context, q db.Querier, org string) ([]Token, error) {
	rows, err := q.Query(ctx, `SELECT a.id, t.id, t.name, a.description, a.expires_at, a.last_used_at
FROM api_tokens a JOIN teams t ON a.owner_kind = 'team' AND t.id = a.owner_id JOIN organizations o ON o.id = t.organization_id
WHERE o.name = $1 AND a.revoked_at IS NULL AND a.expires_at > now() ORDER BY t.name, a.expires_at, a.id`, org)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Token, error) {
		var t Token
		err := r.Scan(&t.ID, &t.TeamID, &t.TeamName, &t.Description, &t.ExpiresAt, &t.LastUsedAt)
		return t, err
	})
}

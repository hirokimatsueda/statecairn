package ui

import (
	"net/http"
	"slices"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/teams"
	"github.com/jackc/pgx/v5"
)

// accessPage shows an organization's teams and roles, read-only.
// The operator changes them with the
// statecairn-api commands. An owner sees everything; any other member
// sees only their own teams and those teams' roles.
type accessPage struct {
	Owner    bool
	Teams    []teams.Team
	Roles    []teams.Role
	Tokens   []tokenView // owners only
	Policies []policyRow // owners only
}

type tokenView struct {
	teams.Token
	Expires string
}

type policyRow struct {
	Kind, Target, ApproverTeam string
	Required                   int
	AllowSelf, AllowAutoApply  bool
}

func (h *handler) access(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	org := r.PathValue("org")
	p := h.principal(r)
	var orgID string
	err := h.db.QueryRow(ctx, `SELECT id FROM organizations WHERE name = $1`, org).Scan(&orgID)
	if err == nil {
		err = auth.Authorize(ctx, h.db, p, auth.ReadOrganization, orgID)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var a accessPage
	if a.Owner, err = auth.IsOwner(ctx, h.db, p, orgID); err != nil {
		h.internalError(w, r, err)
		return
	}
	if a.Teams, err = teams.List(ctx, h.db, org); err != nil {
		h.internalError(w, r, err)
		return
	}
	if a.Roles, err = teams.Roles(ctx, h.db, org, ""); err != nil {
		h.internalError(w, r, err)
		return
	}
	if a.Owner {
		if err := h.ownerViews(r, org, &a); err != nil {
			h.internalError(w, r, err)
			return
		}
	} else {
		mine, err := teams.MemberOf(ctx, h.db, org, p.ID)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		a.Teams = slices.DeleteFunc(a.Teams, func(t teams.Team) bool { return !slices.Contains(mine, t.ID) })
		a.Roles = slices.DeleteFunc(a.Roles, func(x teams.Role) bool { return !slices.Contains(mine, x.TeamID) })
		// Token counts are for owners, who manage the tokens.
		for i := range a.Teams {
			a.Teams[i].ActiveTokens = 0
		}
	}
	h.page(w, r, "access", pageData{Org: org, Access: &a})
}

// ownerViews adds what only owners see: the teams' tokens and the approval
// policies.
func (h *handler) ownerViews(r *http.Request, org string, a *accessPage) error {
	ctx := r.Context()
	tokens, err := teams.Tokens(ctx, h.db, org)
	if err != nil {
		return err
	}
	for _, t := range tokens {
		a.Tokens = append(a.Tokens, tokenView{Token: t, Expires: t.ExpiresAt.UTC().Format(time.DateOnly)})
	}
	rows, err := h.db.Query(ctx, `SELECT CASE WHEN ap.workspace_id IS NULL THEN 'project' ELSE 'workspace' END,
  coalesce(p.name, wp.name || '/' || w.name), t.name, ap.required_approvals, ap.allow_self_approval, ap.allow_auto_apply
FROM approval_policies ap JOIN organizations o ON o.id = ap.organization_id
JOIN teams t ON t.id = ap.approver_team_id
LEFT JOIN projects p ON p.id = ap.project_id
LEFT JOIN workspaces w ON w.id = ap.workspace_id LEFT JOIN projects wp ON wp.id = w.project_id
WHERE o.name = $1 ORDER BY 1, 2`, org)
	if err != nil {
		return err
	}
	a.Policies, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (policyRow, error) {
		var x policyRow
		err := row.Scan(&x.Kind, &x.Target, &x.ApproverTeam, &x.Required, &x.AllowSelf, &x.AllowAutoApply)
		return x, err
	})
	return err
}

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/jackc/pgx/v5"
)

// Approval policies are statecairn's own, with no API:
// the organization's owners set them with these
// commands, and every change is audited.

// policyTarget reads -workspace or -project (exactly one) and returns the
// column, the ID and the organization of the target.
func policyTarget(ctx context.Context, tx pgx.Tx, ws, prj string) (column, targetID, orgID string, err error) {
	switch {
	case (ws == "") == (prj == ""):
		return "", "", "", errUsage
	case ws != "":
		column, targetID = "workspace_id", ws
		err = tx.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1`, ws).Scan(&orgID)
	default:
		column, targetID = "project_id", prj
		err = tx.QueryRow(ctx, `SELECT organization_id FROM projects WHERE id = $1`, prj).Scan(&orgID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", fmt.Errorf("no %s %s", map[string]string{"workspace_id": "workspace", "project_id": "project"}[column], targetID)
	}
	return column, targetID, orgID, err
}

type policyValues struct {
	Team                      string
	Required                  int
	AllowSelf, AllowAutoApply bool
}

func (p policyValues) audit() map[string]any {
	return map[string]any{"approver_team_id": p.Team, "required_approvals": p.Required,
		"allow_self_approval": p.AllowSelf, "allow_auto_apply": p.AllowAutoApply}
}

// runSetApprovalPolicy creates or replaces the policy of a workspace or a
// project. Runs created before keep the policy they copied.
func runSetApprovalPolicy(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-approval-policy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	prj := fs.String("project", "", "ID of the project (prj-…)")
	var v policyValues
	fs.StringVar(&v.Team, "approver-team", "", "ID of the team whose members approve (team-…)")
	fs.IntVar(&v.Required, "required", 1, "approvals needed, 1 to 5")
	fs.BoolVar(&v.AllowSelf, "allow-self-approval", false, "count the run's creator as an approver")
	fs.BoolVar(&v.AllowAutoApply, "allow-auto-apply", false, "let -auto-approve apply without approvals")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if v.Team == "" || v.Required < 1 || v.Required > 5 || (*ws == "") == (*prj == "") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		column, targetID, orgID, err := policyTarget(ctx, tx, *ws, *prj)
		if err != nil {
			return err
		}
		var sameOrg bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM teams WHERE id = $1 AND organization_id = $2)`, v.Team, orgID).Scan(&sameOrg); err != nil {
			return err
		}
		if !sameOrg {
			return fmt.Errorf("no team %s in the target's organization", v.Team)
		}
		// A team whose token creates runs (CI) should not approve them:
		// its members' approvals count for its runs.
		// Warn rather than refuse.
		var tokens int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_tokens WHERE owner_kind = 'team' AND owner_id = $1 AND revoked_at IS NULL AND expires_at > now()`,
			v.Team).Scan(&tokens); err != nil {
			return err
		}
		if tokens > 0 {
			fmt.Fprintf(stderr, "warning: team %s has %d active tokens; if they create runs (CI), choose another approver team (docs/operations/config-as-code.md §1.1)\n", v.Team, tokens)
		}
		var old policyValues
		var policyID string
		err = tx.QueryRow(ctx, `SELECT id, approver_team_id, required_approvals, allow_self_approval, allow_auto_apply
FROM approval_policies WHERE `+column+` = $1 FOR UPDATE`, targetID).Scan(&policyID, &old.Team, &old.Required, &old.AllowSelf, &old.AllowAutoApply)
		details := map[string]any{"target_type": column[:len(column)-3], "target_id": targetID, "to": v.audit(), "source": "cli"}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			policyID = id.New("ap")
			if _, err := tx.Exec(ctx, `INSERT INTO approval_policies (id, organization_id, `+column+`, approver_team_id, required_approvals, allow_self_approval, allow_auto_apply)
VALUES ($1, $2, $3, $4, $5, $6, $7)`, policyID, orgID, targetID, v.Team, v.Required, v.AllowSelf, v.AllowAutoApply); err != nil {
				return err
			}
		case err != nil:
			return err
		case old == v:
			return nil
		default:
			details["from"] = old.audit()
			if _, err := tx.Exec(ctx, `UPDATE approval_policies SET approver_team_id = $2, required_approvals = $3, allow_self_approval = $4,
  allow_auto_apply = $5, updated_at = now() WHERE id = $1`, policyID, v.Team, v.Required, v.AllowSelf, v.AllowAutoApply); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "approval_policy.set",
			TargetType: "approval_policy", TargetID: policyID, Outcome: audit.Success, Details: details})
	})
}

// runDeleteApprovalPolicy removes the policy of a workspace or a project.
func runDeleteApprovalPolicy(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("delete-approval-policy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	prj := fs.String("project", "", "ID of the project (prj-…)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*ws == "") == (*prj == "") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		column, targetID, orgID, err := policyTarget(ctx, tx, *ws, *prj)
		if err != nil {
			return err
		}
		var policyID string
		var old policyValues
		err = tx.QueryRow(ctx, `DELETE FROM approval_policies WHERE `+column+` = $1
RETURNING id, approver_team_id, required_approvals, allow_self_approval, allow_auto_apply`, targetID).
			Scan(&policyID, &old.Team, &old.Required, &old.AllowSelf, &old.AllowAutoApply)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s has no approval policy", targetID)
		} else if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "approval_policy.delete",
			TargetType: "approval_policy", TargetID: policyID, Outcome: audit.Success,
			Details: map[string]any{"target_type": column[:len(column)-3], "target_id": targetID, "from": old.audit(), "source": "cli"}})
	})
}

// runListApprovalPolicies prints an organization's policies, one a line.
func runListApprovalPolicies(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-approval-policies", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT coalesce(p.workspace_id, p.project_id), p.approver_team_id, p.required_approvals, p.allow_self_approval, p.allow_auto_apply
FROM approval_policies p JOIN organizations o ON o.id = p.organization_id WHERE o.name = $1 ORDER BY 1`, *org)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var target, team string
		var required int
		var self, auto bool
		if err := rows.Scan(&target, &team, &required, &self, &auto); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s approvers=%s required=%d allow-self-approval=%t allow-auto-apply=%t\n", target, team, required, self, auto)
	}
	return rows.Err()
}

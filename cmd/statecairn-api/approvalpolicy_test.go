package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

func TestApprovalPolicyCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	other, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "other-org", Team: "others", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	var team string
	if err := admin.QueryRow(ctx, `SELECT id FROM teams WHERE organization_id = $1`, boot.OrganizationID).Scan(&team); err != nil {
		t.Fatal(err)
	}
	var otherTeam string
	if err := admin.QueryRow(ctx, `SELECT id FROM teams WHERE organization_id = $1`, other.OrganizationID).Scan(&otherTeam); err != nil {
		t.Fatal(err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	for _, args := range [][]string{
		{"set-approval-policy", "-workspace", ws, "-approver-team", team, "-required", "2", "-allow-self-approval"},
		{"set-approval-policy", "-project", boot.ProjectID, "-approver-team", team},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
	}
	if n := count(`SELECT count(*) FROM approval_policies WHERE workspace_id = $1 AND required_approvals = 2 AND allow_self_approval AND NOT allow_auto_apply`, ws); n != 1 {
		t.Errorf("workspace policy: %d", n)
	}
	// Setting it again unchanged records nothing; a change records from and to.
	if err := run(ctx, []string{"set-approval-policy", "-workspace", ws, "-approver-team", team, "-required", "2", "-allow-self-approval"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"set-approval-policy", "-workspace", ws, "-approver-team", team, "-required", "3"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'approval_policy.set'`); n != 3 {
		t.Errorf("%d policy changes audited, want 3", n)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'approval_policy.set' AND details->'from'->>'required_approvals' = '2' AND details->'to'->>'required_approvals' = '3'`); n != 1 {
		t.Error("the change is not audited with from and to")
	}

	var out strings.Builder
	if err := run(ctx, []string{"list-approval-policies", "-organization", "example-org"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), ws+" approvers="+team+" required=3") || !strings.Contains(out.String(), boot.ProjectID+" approvers="+team+" required=1") {
		t.Errorf("list:\n%s", out.String())
	}

	if err := run(ctx, []string{"delete-approval-policy", "-workspace", ws}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM approval_policies WHERE workspace_id = $1`, ws) != 0 || count(`SELECT count(*) FROM audit_log WHERE action = 'approval_policy.delete'`) != 1 {
		t.Error("delete")
	}
	for _, args := range [][]string{
		{"set-approval-policy", "-workspace", ws, "-approver-team", otherTeam},
		{"set-approval-policy", "-workspace", ws, "-project", boot.ProjectID, "-approver-team", team},
		{"set-approval-policy", "-workspace", ws, "-approver-team", team, "-required", "6"},
		{"set-approval-policy", "-workspace", ws},
		{"set-approval-policy", "-workspace", "ws-missing", "-approver-team", team},
		{"delete-approval-policy", "-workspace", ws},
		{"list-approval-policies"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	// The approvers' team cannot be removed while a policy names it.
	if _, err := admin.Exec(ctx, `DELETE FROM teams WHERE id = $1`, team); err == nil {
		t.Error("the approvers' team was removed under its policy")
	}
}

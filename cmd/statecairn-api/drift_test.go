package main

import (
	"context"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

// The owners set a drift check's interval on a linked workspace only,
// within its range, and every change is audited.
func TestDriftCheckCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	// As the application role, as the operators connect.
	appURL := dbURL(admin.Config()) + "&options=" + strings.ReplaceAll(url.QueryEscape("-c role="+dbtest.AppRole), "+", "%20")
	t.Setenv(envDatabaseURL, appURL)
	if conn, err := connect(ctx); err != nil {
		t.Fatal(err)
	} else {
		var role string
		err := conn.QueryRow(ctx, `SELECT current_user`).Scan(&role)
		conn.Close(ctx)
		if err != nil || role != dbtest.AppRole {
			t.Fatalf("the commands connect as %q (%v), want %s", role, err, dbtest.AppRole)
		}
	}
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`,
		ws, boot.OrganizationID, boot.ProjectID); err != nil {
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
	set := []string{"set-drift-check", "-workspace", ws, "-interval", "24h"}
	if err := run(ctx, set, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "not linked") {
		t.Errorf("an unlinked workspace: %v", err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (9, 'example-org', 1001)`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ($1, 9, 555, 'example-org/infra', 'main')`, ws); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, set, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	// The first check comes within one interval.
	if count(`SELECT count(*) FROM workspace_drift_checks WHERE workspace_id = $1 AND interval_seconds = 86400
  AND next_at BETWEEN now() AND now() + interval '24 hours'`, ws) != 1 {
		t.Error("the drift check is not stored as given")
	}
	var out strings.Builder
	if err := run(ctx, []string{"list-drift-checks", "-organization", "example-org"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), ws+" w interval=24h0m0s next=") {
		t.Errorf("list:\n%s", out.String())
	}
	for _, args := range [][]string{
		{"set-drift-check", "-workspace", ws, "-interval", "59m"},
		{"set-drift-check", "-workspace", ws, "-interval", "721h"},
		{"set-drift-check", "-workspace", ws, "-interval", "1h0m0.5s"},
		{"set-drift-check", "-workspace", ws},
		{"set-drift-check", "-workspace", ws, "-interval", "2h", "-off"},
		{"set-drift-check", "-workspace", "ws-missing", "-interval", "2h"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	if err := run(ctx, []string{"set-drift-check", "-workspace", ws, "-off"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM workspace_drift_checks`) != 0 {
		t.Error("-off left the drift check")
	}
	if err := run(ctx, []string{"set-drift-check", "-workspace", ws, "-off"}, io.Discard, io.Discard); err == nil {
		t.Error("-off twice succeeded")
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE target_id = $1 AND action IN ('workspace.drift_check_set', 'workspace.drift_check_unset')`, ws); n != 2 {
		t.Errorf("%d changes audited", n)
	}
}

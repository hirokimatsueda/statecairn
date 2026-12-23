package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

func TestSetProviderLock(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	read := func() (required bool, audited int) {
		t.Helper()
		if err := admin.QueryRow(ctx, `SELECT provider_lock_required, (SELECT count(*) FROM audit_log WHERE action = 'workspace.update' AND target_id = $1)
FROM workspaces WHERE id = $1`, ws).Scan(&required, &audited); err != nil {
			t.Fatal(err)
		}
		return required, audited
	}
	if required, _ := read(); !required {
		t.Error("a new workspace does not require the lock file (PL2)")
	}
	if err := run(ctx, []string{"set-provider-lock", "-workspace", ws, "-required", "false"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if required, audited := read(); required || audited != 1 {
		t.Errorf("required %v, audited %d", required, audited)
	}
	var details string
	if err := admin.QueryRow(ctx, `SELECT details::text FROM audit_log WHERE action = 'workspace.update' AND target_id = $1`, ws).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if want := `{"to": false, "from": true, "source": "cli", "setting": "provider_lock_required"}`; details != want {
		t.Errorf("details %s, want %s", details, want)
	}
	// Setting the same value again changes nothing.
	if err := run(ctx, []string{"set-provider-lock", "-workspace", ws, "-required", "false"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if required, audited := read(); required || audited != 1 {
		t.Errorf("required %v, audited %d", required, audited)
	}
	if err := run(ctx, []string{"set-provider-lock", "-workspace", ws, "-required", "true"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if required, audited := read(); !required || audited != 2 {
		t.Errorf("required %v, audited %d", required, audited)
	}
	for _, args := range [][]string{
		{"set-provider-lock", "-workspace", ws, "-required", "no"},
		{"set-provider-lock", "-workspace", ws},
		{"set-provider-lock", "-required", "false"},
		{"set-provider-lock", "-workspace", "ws-unknown", "-required", "false"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	if required, _ := read(); !required {
		t.Error("changed by a refused command")
	}
}

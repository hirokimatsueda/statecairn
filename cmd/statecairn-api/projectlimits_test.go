package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

func TestSetProjectLimits(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	read := func() (limit, audited int) {
		t.Helper()
		if err := admin.QueryRow(ctx, `SELECT max_concurrent_runs, (SELECT count(*) FROM audit_log WHERE action = 'project.limits' AND target_id = $1)
FROM projects WHERE id = $1`, boot.ProjectID).Scan(&limit, &audited); err != nil {
			t.Fatal(err)
		}
		return limit, audited
	}
	if limit, _ := read(); limit != 3 {
		t.Errorf("default limit %d, want 3 (RL1)", limit)
	}
	if err := run(ctx, []string{"set-project-limits", "-project", boot.ProjectID, "-max-concurrent-runs", "5"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if limit, audited := read(); limit != 5 || audited != 1 {
		t.Errorf("limit %d, audited %d", limit, audited)
	}
	var details string
	if err := admin.QueryRow(ctx, `SELECT details::text FROM audit_log WHERE action = 'project.limits'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if want := `{"to": 5, "from": 3, "source": "cli", "setting": "max_concurrent_runs"}`; details != want {
		t.Errorf("details %s, want %s", details, want)
	}
	// Setting the same limit again changes nothing.
	if err := run(ctx, []string{"set-project-limits", "-project", boot.ProjectID, "-max-concurrent-runs", "5"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if limit, audited := read(); limit != 5 || audited != 1 {
		t.Errorf("limit %d, audited %d", limit, audited)
	}
	for _, args := range [][]string{
		{"set-project-limits", "-project", boot.ProjectID, "-max-concurrent-runs", "0"},
		{"set-project-limits", "-project", boot.ProjectID, "-max-concurrent-runs", "101"},
		{"set-project-limits", "-project", boot.ProjectID},
		{"set-project-limits", "-max-concurrent-runs", "2"},
		{"set-project-limits", "-project", "prj-unknown", "-max-concurrent-runs", "2"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	if limit, _ := read(); limit != 5 {
		t.Errorf("limit %d after refused commands", limit)
	}
}

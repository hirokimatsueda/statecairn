package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runstate"
	"github.com/hirokimatsueda/statecairn/internal/staterollback"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
)

func TestListStateVersions(t *testing.T) {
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
	list := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		if err := run(ctx, append([]string{"list-state-versions", "-workspace", ws}, args...), &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := list(); got != "" {
		t.Errorf("no versions: %q", got)
	}

	// Three versions: written by a token, discarded, and a rollback of the
	// first one that is now current.
	v1, v2, v3 := id.New("sv"), id.New("sv"), id.New("sv")
	if _, err := admin.Exec(ctx, `INSERT INTO state_versions (id, workspace_id, serial, lineage, md5, status, state_size, managed_resources, created_by, created_at, finalized_at)
VALUES ($1, $4, 1, 'lin-a', '\x00000000000000000000000000000000', 'finalized', 120, 2, 'at-owner', '2026-12-01T01:00:00Z', '2026-12-01T01:00:00Z'),
       ($2, $4, 2, '', '\x00000000000000000000000000000000', 'discarded', NULL, NULL, 'at-owner', '2026-12-01T02:00:00Z', NULL),
       ($3, $4, 2, 'lin-a', '\x00000000000000000000000000000000', 'finalized', 121, 2, 'system', '2026-12-01T03:00:00Z', '2026-12-01T03:00:00Z')`, v1, v2, v3, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE state_versions SET rollback_of = $1 WHERE id = $2`, v1, v3); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `UPDATE workspaces SET current_state_version_id = $1 WHERE id = $2`, v3, ws); err != nil {
		t.Fatal(err)
	}
	want := v3 + " serial=2 status=finalized created=2026-12-01T03:00:00Z by=system run=- resources=2 size=121 lineage=lin-a rollback-of=" + v1 + " current\n" +
		v2 + " serial=2 status=discarded created=2026-12-01T02:00:00Z by=at-owner run=- resources=- size=- lineage=- rollback-of=-\n" +
		v1 + " serial=1 status=finalized created=2026-12-01T01:00:00Z by=at-owner run=- resources=2 size=120 lineage=lin-a rollback-of=-\n"
	if got := list(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if got := list("-limit", "1"); got != strings.SplitAfter(want, "\n")[0] {
		t.Errorf("-limit 1:\n%s", got)
	}
	// Nothing was audited.
	var audited int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE target_id = $1`, ws).Scan(&audited); err != nil || audited != 0 {
		t.Errorf("audited %d, %v", audited, err)
	}

	for _, args := range [][]string{
		{"list-state-versions"},
		{"list-state-versions", "-workspace", ws, "-limit", "0"},
		{"list-state-versions", "-workspace", ws, "-limit", "1001"},
		{"list-state-versions", "-workspace", ws, "extra"},
		{"list-state-versions", "-workspace", "ws-unknown"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}

func TestRollbackState(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	store, err := statestore.New(fakeaws.NewS3(), env)
	if err != nil {
		t.Fatal(err)
	}
	ws, runID, cv := id.New("ws"), id.New("run"), id.New("cv")
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`,
			[]any{ws, boot.OrganizationID, boot.ProjectID}},
		{`INSERT INTO configuration_versions (id, workspace_id, status, speculative, provisional, object_key, size_bytes, sha256, created_by)
VALUES ($1, $2, 'uploaded', false, false, 'k', 1, decode(repeat('00', 32), 'hex'), 'system')`, []any{cv, ws}},
		{`INSERT INTO runs (id, workspace_id, configuration_version_id, status, holds_workspace, terraform_version, created_by)
VALUES ($1, $2, $3, 'applying', true, '1.17.1', 'system')`, []any{runID, ws, cv}},
		{`UPDATE workspaces SET current_run_id = $2, locked_by_kind = 'run', locked_by_id = $2, locked_at = now() WHERE id = $1`, []any{ws, runID}},
	} {
		if _, err := admin.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	var versions []string
	for serial := 1; serial <= 2; serial++ {
		sv, err := runstate.Write(ctx, app, store, runID, fmt.Appendf(nil, `{"version":4,"serial":%d,"lineage":"l-1"}`, serial),
			[]byte(`{"format_version":"1.0","values":{"root_module":{}}}`))
		if err != nil {
			t.Fatal(err)
		}
		versions = append(versions, sv)
	}
	if _, err := admin.Exec(ctx, `UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL, locked_at = NULL WHERE id = $1`, ws); err != nil {
		t.Fatal(err)
	}

	// Without an API process the command gives up after -wait.
	err = run(ctx, []string{"rollback-state", "-workspace", ws, "-to", versions[0], "-reason", "bad apply", "-wait", "1s"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "is still requested") {
		t.Errorf("no worker: %v", err)
	}
	if _, err := admin.Exec(ctx, `UPDATE state_rollback_requests SET status = 'expired', finished_at = now()`); err != nil {
		t.Fatal(err)
	}

	// With a worker, it prints the new version.
	wctx, stop := context.WithCancel(ctx)
	defer stop()
	worker := &staterollback.Worker{DB: app, Store: store}
	go func() {
		for wctx.Err() == nil {
			if did, _ := worker.Next(wctx); !did {
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	var out strings.Builder
	if err := run(ctx, []string{"rollback-state", "-workspace", ws, "-to", versions[0], "-reason", "bad apply"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "sv-") || !strings.HasSuffix(out.String(), " serial=3 rollback-of="+versions[0]+"\n") {
		t.Errorf("output %q", out.String())
	}
	newVersion := strings.Fields(out.String())[0]
	var list strings.Builder
	if err := run(ctx, []string{"list-state-versions", "-workspace", ws, "-limit", "1"}, &list, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(list.String(), newVersion+" serial=3 ") || !strings.Contains(list.String(), " rollback-of="+versions[0]+" current\n") {
		t.Errorf("list after rollback: %q", list.String())
	}

	// A failure is explained.
	if _, err := admin.Exec(ctx, `UPDATE workspaces SET locked_by_kind = 'run', locked_by_id = $2, locked_at = now() WHERE id = $1`, ws, runID); err != nil {
		t.Fatal(err)
	}
	err = run(ctx, []string{"rollback-state", "-workspace", ws, "-to", versions[1], "-reason", "x"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "the workspace is locked") {
		t.Errorf("locked workspace: %v", err)
	}

	for _, args := range [][]string{
		{"rollback-state", "-workspace", ws, "-to", versions[0]},
		{"rollback-state", "-workspace", ws, "-reason", "x"},
		{"rollback-state", "-to", versions[0], "-reason", "x"},
		{"rollback-state", "-workspace", ws, "-to", versions[0], "-reason", "x", "-wait", "11m"},
		{"rollback-state", "-workspace", ws, "-to", versions[0], "-reason", "x", "-wait", "0s"},
		{"rollback-state", "-workspace", ws, "-to", "sv-unknown", "-reason", "x"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}

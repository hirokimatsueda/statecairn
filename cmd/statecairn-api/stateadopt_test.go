package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/stateadopt"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
)

func TestAdoptStateVersions(t *testing.T) {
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
	ws, gone := id.New("ws"), id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`,
		ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}

	// Two versions the restore lost, one from the CLI without a JSON State,
	// and one in a workspace made after the backup.
	since := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	v1, v2, v3 := id.New("sv"), id.New("sv"), id.New("sv")
	for _, v := range []struct {
		id     string
		serial int
		json   bool
	}{{v1, 1, true}, {v2, 2, false}} {
		if err := store.Put(ctx, statestore.Object{Org: boot.OrganizationID, Workspace: ws, ID: v.id, Kind: statestore.State},
			fmt.Appendf(nil, `{"version":4,"serial":%d,"lineage":"l-1"}`, v.serial)); err != nil {
			t.Fatal(err)
		}
		if v.json {
			if err := store.Put(ctx, statestore.Object{Org: boot.OrganizationID, Workspace: ws, ID: v.id, Kind: statestore.JSONState},
				[]byte(`{"format_version":"1.0","values":{"root_module":{}}}`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	var lines strings.Builder
	for i, r := range []struct {
		action, target string
		details        map[string]any
	}{
		{"state_version.create", v1, map[string]any{"workspace_id": ws, "serial": 1, "run_id": "run-0123456789abcdef"}},
		{"state_version.create", v2, map[string]any{"workspace_id": ws, "serial": 2}},
		{"state_version.upload", v2, map[string]any{"kind": "state"}},
		{"state_version.create", v3, map[string]any{"workspace_id": gone, "serial": 1}},
	} {
		b, err := json.Marshal(map[string]any{"id": i + 1, "occurred_at": since.Add(time.Duration(i+1) * time.Minute), "organization_id": boot.OrganizationID,
			"principal_id": "system", "action": r.action, "target_type": "state_version", "target_id": r.target, "outcome": "success", "details": r.details})
		if err != nil {
			t.Fatal(err)
		}
		lines.Write(append(b, '\n'))
	}
	file := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(file, []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"adopt-state-versions", "-audit", file, "-since", since.Format(time.RFC3339)}

	plan := fmt.Sprintf("adopt %s %s serial=1\nadopt %s %s serial=2\n", ws, v1, ws, v2)
	skipGone := fmt.Sprintf("skip  %s %s serial=1 workspace_not_found\n", gone, v3)
	if ws < gone {
		plan += skipGone
	} else {
		plan = skipGone + plan
	}
	var out strings.Builder
	if err := run(ctx, append(base, "-dry-run"), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if out.String() != plan {
		t.Errorf("dry run\n%s\nwant\n%s", out.String(), plan)
	}
	var n int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM state_adopt_requests`).Scan(&n); err != nil || n != 0 {
		t.Errorf("dry run asked: %d, %v", n, err)
	}

	// With a worker, the versions are adopted.
	wctx, stop := context.WithCancel(ctx)
	defer stop()
	worker := &stateadopt.Worker{DB: app, Store: store}
	go func() {
		for wctx.Err() == nil {
			if did, _ := worker.Next(wctx); !did {
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	out.Reset()
	if err := run(ctx, append(base, "-reason", "restored the database"), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := plan + fmt.Sprintf("adopted %s %s serial=1\nadopted %s %s serial=2 without-outputs\n", ws, v1, ws, v2)
	if out.String() != want {
		t.Errorf("output\n%s\nwant\n%s", out.String(), want)
	}
	var list strings.Builder
	if err := run(ctx, []string{"list-state-versions", "-workspace", ws, "-limit", "1"}, &list, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(list.String(), v2+" serial=2 ") || !strings.HasSuffix(list.String(), " current\n") {
		t.Errorf("list after adopting: %q", list.String())
	}

	// Run again, nothing is left to adopt.
	out.Reset()
	if err := run(ctx, append(base, "-dry-run"), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), v1+" serial=1 already_registered") || strings.Contains(out.String(), "adopt ") {
		t.Errorf("second dry run %q", out.String())
	}

	for _, args := range [][]string{
		{"adopt-state-versions", "-since", since.Format(time.RFC3339), "-dry-run"},
		{"adopt-state-versions", "-audit", file, "-dry-run"},
		{"adopt-state-versions", "-audit", file, "-since", "2026-12-01", "-dry-run"},
		base,
		append(base[:len(base):len(base)], "-dry-run", "-reason", "x"),
		append(base[:len(base):len(base)], "-reason", "x", "-wait", "11m"),
		{"adopt-state-versions", "-audit", filepath.Join(t.TempDir(), "missing"), "-since", since.Format(time.RFC3339), "-dry-run"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}

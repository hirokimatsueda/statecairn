package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

// set-maintenance turns maintenance mode on and off, audited with the
// reason; show-maintenance prints it.
func TestMaintenanceCommands(t *testing.T) {
	admin, _ := dbtest.Migrated(t)
	ctx := context.Background()
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))

	for _, args := range [][]string{
		{"set-maintenance"},
		{"set-maintenance", "-on"},
		{"set-maintenance", "-on", "-off", "-reason", "x"},
		{"set-maintenance", "-off", "-reason", "x"},
		{"set-maintenance", "-on", "-reason", "x", "extra"},
		{"show-maintenance", "extra"},
		{"set-maintenance", "-on", "-reason", "x", "-drop-held-events"},
		{"set-maintenance", "-off", "-drop-held-events", "-process-held-events"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%q: err = %v, want usage error", args, err)
		}
	}
	if err := run(ctx, []string{"set-maintenance", "-on", "-reason", strings.Repeat("x", 257)}, io.Discard, io.Discard); err == nil {
		t.Error("a 257-character reason was accepted")
	}

	show := func() string {
		t.Helper()
		var out strings.Builder
		if err := run(ctx, []string{"show-maintenance"}, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if got := show(); got != "off\n" {
		t.Errorf("show = %q", got)
	}
	for range 2 {
		if err := run(ctx, []string{"set-maintenance", "-on", "-reason", "incident\n\x1b[2J42"}, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if got := show(); !strings.HasPrefix(got, "on\nsince: ") || !strings.HasSuffix(got, "\nreason: incident  [2J42\nheld GitHub events: 0\nrunning phases: 0\n") {
		t.Errorf("show = %q", got)
	}
	for range 2 {
		if err := run(ctx, []string{"set-maintenance", "-off"}, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	if got := show(); got != "off\n" {
		t.Errorf("show = %q", got)
	}

	// Each change is audited once; doing it again changes nothing.
	rows, err := admin.Query(ctx, `SELECT action, principal_id, details->>'source', coalesce(details->>'reason', '-') FROM audit_log WHERE action LIKE 'maintenance.%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var action, principal, source, reason string
		if err := rows.Scan(&action, &principal, &source, &reason); err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.Join([]string{action, principal, source, reason}, " "))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{"maintenance.on system cli incident\n\x1b[2J42", "maintenance.off system cli -"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("audit = %q, want %q", got, want)
	}
}

// While GitHub events are held, -off without a choice leaves maintenance
// mode on and says how many there are.
func TestSetMaintenanceOffWithHeldEvents(t *testing.T) {
	admin, _ := dbtest.Migrated(t)
	ctx := context.Background()
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	if err := run(ctx, []string{"set-maintenance", "-on", "-reason", "x"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`INSERT INTO github_deliveries (delivery_id, event, outcome) VALUES ('d-1', 'push', 'queued')`,
		`INSERT INTO github_events (delivery_id, event, payload) VALUES ('d-1', 'push', '{}')`,
	} {
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := run(ctx, []string{"show-maintenance"}, &out, io.Discard); err != nil || !strings.HasSuffix(out.String(), "held GitHub events: 1\nrunning phases: 0\n") {
		t.Errorf("show = %q, %v", out.String(), err)
	}
	err := run(ctx, []string{"set-maintenance", "-off"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "1 GitHub events are held; maintenance mode stays on") {
		t.Fatalf("off without a choice: %v", err)
	}
	var errOut strings.Builder
	if err := run(ctx, []string{"set-maintenance", "-off", "-drop-held-events"}, io.Discard, &errOut); err != nil || !strings.Contains(errOut.String(), "dropped 1 held GitHub events") {
		t.Fatalf("off, dropping: %q, %v", errOut.String(), err)
	}
	var status string
	if err := admin.QueryRow(ctx, `SELECT status FROM github_events`).Scan(&status); err != nil || status != "dropped" {
		t.Errorf("status %q, %v", status, err)
	}
}

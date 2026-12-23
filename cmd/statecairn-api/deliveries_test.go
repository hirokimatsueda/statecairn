package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

// Only failed and ignored deliveries are forgotten, each audited.
func TestGitHubDeliveryCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, d := range []struct{ id, outcome, status string }{
		{"d-failed", "queued", "failed"}, {"d-done", "queued", "done"}, {"d-pending", "queued", "pending"}, {"d-ignored", "ignored", ""},
	} {
		exec(`INSERT INTO github_deliveries (delivery_id, event, outcome) VALUES ($1, 'push', $2)`, d.id, d.outcome)
		if d.status != "" {
			exec(`INSERT INTO github_events (delivery_id, event, payload, status) VALUES ($1, 'push', '{}', $2)`, d.id, d.status)
		}
	}
	exec(`INSERT INTO audit_log (organization_id, principal_id, action, target_type, target_id, outcome, details)
VALUES ($1, 'system', 'github.webhook', 'github_delivery', 'd-failed', 'success', '{}')`, boot.OrganizationID)

	var out strings.Builder
	if err := run(ctx, []string{"list-github-deliveries", "-failed"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.HasPrefix(got, "d-failed push queued event=failed attempts=0 received=") || strings.Count(got, "\n") != 1 {
		t.Errorf("list -failed:\n%s", got)
	}
	out.Reset()
	if err := run(ctx, []string{"list-github-deliveries"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Count(got, "\n") != 4 || !strings.Contains(got, "d-ignored push ignored event=- ") {
		t.Errorf("list:\n%s", got)
	}

	for _, id := range []string{"d-failed", "d-ignored"} {
		out.Reset()
		if err := run(ctx, []string{"forget-github-delivery", "-delivery", id}, &out, io.Discard); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if !strings.Contains(out.String(), "Recent Deliveries") {
			t.Errorf("%s: %s", id, out.String())
		}
	}
	for _, args := range [][]string{
		{"forget-github-delivery", "-delivery", "d-done"},
		{"forget-github-delivery", "-delivery", "d-pending"},
		{"forget-github-delivery", "-delivery", "d-missing"},
		{"forget-github-delivery", "-delivery", "bad'id"},
		{"forget-github-delivery"},
		{"list-github-deliveries", "extra"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	var left, events int
	if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM github_deliveries), (SELECT count(*) FROM github_events)`).Scan(&left, &events); err != nil || left != 2 || events != 2 {
		t.Errorf("deliveries %d, events %d, %v", left, events, err)
	}
	rows, err := admin.Query(ctx, `SELECT target_id || ' ' || COALESCE(organization_id, '-') || ' ' || (details->>'outcome') || ' ' || COALESCE(details->>'event_status', '-')
FROM audit_log WHERE action = 'github.delivery_forget' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if want := "d-failed " + boot.OrganizationID + " queued failed,d-ignored - ignored -"; strings.Join(got, ",") != want {
		t.Errorf("audited %q, want %q", strings.Join(got, ","), want)
	}
}

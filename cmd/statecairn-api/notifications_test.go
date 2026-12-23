package main

import (
	"context"
	"io"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/notify"
)

func TestParseEvents(t *testing.T) {
	cases := []struct {
		in        string
		workspace bool
		want      []string
		err       string
	}{
		{"", false, notify.DefaultEvents, ""},
		{" ", true, notify.DefaultEvents, ""},
		{"applied", false, []string{"applied"}, ""},
		{"drifted, needs_attention,drifted", false, []string{"needs_attention", "drifted"}, ""},
		{"workspace_deleted,errored", false, []string{"errored", "workspace_deleted"}, ""},
		{"workspace_deleted", true, nil, "project"},
		{"run:errored", false, nil, "not one of"},
		{"errored,", false, nil, "not one of"},
		{"test", false, nil, "not one of"},
	}
	for _, c := range cases {
		got, err := parseEvents(c.in, c.workspace)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: %v, want an error with %q", c.in, err, c.err)
			}
			continue
		}
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%q: %v %v, want %v", c.in, got, err, c.want)
		}
	}
}

// The owners subscribe projects and workspaces to destinations, change
// and remove the subscriptions, list them with the destinations' last
// results, and queue test messages; every change is audited.
func TestNotificationCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	// As the application role, as the operators connect.
	t.Setenv(envDatabaseURL, dbURL(admin.Config())+"&options="+strings.ReplaceAll(url.QueryEscape("-c role="+dbtest.AppRole), "+", "%20"))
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
	ok := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		if err := run(ctx, args, &out, io.Discard); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		return out.String()
	}
	fails := func(want string, args ...string) {
		t.Helper()
		if err := run(ctx, args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want an error with %q", args, err, want)
		}
	}

	ok("set-notification", "-project", boot.ProjectID, "-destination", "team-a")
	ok("set-notification", "-workspace", ws, "-destination", "team-b", "-events", "applied,created")
	if n := count(`SELECT count(*) FROM notification_subscriptions WHERE project_id = $1 AND destination = 'team-a' AND events = '{needs_attention,errored,drifted}'`, boot.ProjectID); n != 1 {
		t.Errorf("project subscription with the default events: %d", n)
	}
	// Unchanged records nothing; a change records from and to.
	ok("set-notification", "-workspace", ws, "-destination", "team-b", "-events", "created,applied")
	ok("set-notification", "-workspace", ws, "-destination", "team-b", "-events", "errored")
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'notification.subscription_set'`); n != 3 {
		t.Errorf("%d changes audited, want 3", n)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'notification.subscription_set' AND details->'from' = '["applied", "created"]' AND details->'events' = '["errored"]'`); n != 1 {
		t.Error("the change is not audited with from and to")
	}

	fails("not one of", "set-notification", "-project", boot.ProjectID, "-destination", "team-a", "-events", "run:errored")
	fails("project", "set-notification", "-workspace", ws, "-destination", "team-a", "-events", "workspace_deleted")
	fails("-destination must be", "set-notification", "-project", boot.ProjectID, "-destination", "https://hooks.slack.com/services/T/B/x")
	fails("no workspace", "set-notification", "-workspace", "ws-missing", "-destination", "team-a")
	fails("invalid arguments", "set-notification", "-workspace", ws, "-project", boot.ProjectID, "-destination", "team-a")
	fails("invalid arguments", "set-notification", "-project", boot.ProjectID)

	// Results of the destinations named by the organization's
	// subscriptions.
	if _, err := admin.Exec(ctx, `INSERT INTO notification_deliveries (destination, event, payload, status, sent_at) VALUES ('team-a', 'test', '{}', 'sent', '2026-12-12T01:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, `INSERT INTO notification_deliveries (destination, event, payload, status, last_error, created_at) VALUES ('team-b', 'test', '{}', 'failed', 'http 404 channel_not_found', '2026-12-12T02:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	out := ok("list-notifications", "-organization", "example-org")
	for _, want := range []string{
		boot.ProjectID + " destination=team-a events=needs_attention,errored,drifted\n",
		ws + " destination=team-b events=errored\n",
		"destination team-a last-sent=2026-12-12T01:00:00Z last-failed-queued=- pending=0\n",
		"destination team-b last-sent=- last-failed-queued=2026-12-12T02:00:00Z last-error=http_404_channel_not_found pending=0\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("list: no %q in\n%s", want, out)
		}
	}
	if out := ok("list-notifications", "-organization", "other-org"); out != "" {
		t.Errorf("another organization: %q", out)
	}

	if out := ok("test-notification", "-destination", "team-a"); !strings.Contains(out, "queued") {
		t.Errorf("test: %q", out)
	}
	if n := count(`SELECT count(*) FROM notification_deliveries WHERE destination = 'team-a' AND event = 'test' AND status = 'pending'`); n != 1 {
		t.Errorf("test messages queued: %d", n)
	}
	fails("-destination must be", "test-notification", "-destination", "Team-A")

	ok("remove-notification", "-workspace", ws, "-destination", "team-b")
	fails("is not subscribed", "remove-notification", "-workspace", ws, "-destination", "team-b")
	if n := count(`SELECT count(*) FROM notification_subscriptions`); n != 1 {
		t.Errorf("%d subscriptions left", n)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action IN ('notification.subscription_removed', 'notification.test_requested')`); n != 2 {
		t.Errorf("%d removals and tests audited, want 2", n)
	}
}

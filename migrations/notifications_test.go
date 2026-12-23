package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// TestNotificationSubscriptions: a subscription belongs to a project or a
// workspace, names a destination and known events, and is unique per
// target and destination.
func TestNotificationSubscriptions(t *testing.T) {
	conn := migrated(t)
	mustExec(t, conn, "INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')")
	mustExec(t, conn, "INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'team-a')")
	mustExec(t, conn, "INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', 'ws', '1.17.1')")

	insert := "INSERT INTO notification_subscriptions (id, organization_id, project_id, workspace_id, destination, events, created_by) VALUES ($1, 'org-1', $2, $3, $4, $5, 'user-1')"
	var none *string
	prj, ws := "prj-1", "ws-1"
	if err := execAs(t, conn, "statecairn_app", insert, "nsub-1", &prj, none, "team-a", []string{"needs_attention", "errored", "drifted", "workspace_deleted"}); err != nil {
		t.Errorf("project subscription: %v", err)
	}
	if err := execAs(t, conn, "statecairn_app", insert, "nsub-1", none, &ws, "team-a", []string{"applied", "created", "planning", "applying", "canceled"}); err != nil {
		t.Errorf("workspace subscription: %v", err)
	}
	for _, tc := range []struct {
		name        string
		id          string
		project, ws *string
		destination string
		events      []string
	}{
		{"bad id", "sub-1", &prj, none, "team-a", []string{"errored"}},
		{"both targets", "nsub-1", &prj, &ws, "team-a", []string{"errored"}},
		{"no target", "nsub-1", none, none, "team-a", []string{"errored"}},
		{"upper case destination", "nsub-1", &prj, none, "Team-a", []string{"errored"}},
		{"URL as destination", "nsub-1", &prj, none, "https://hooks.slack.com/services/T/B/x", []string{"errored"}},
		{"no events", "nsub-1", &prj, none, "team-a", []string{}},
		{"unknown event", "nsub-1", &prj, none, "team-a", []string{"run:errored"}},
		{"test is not an event to subscribe", "nsub-1", &prj, none, "team-a", []string{"test"}},
		{"workspace_deleted on a workspace", "nsub-1", none, &ws, "team-a", []string{"workspace_deleted"}},
	} {
		if err := execAs(t, conn, "statecairn_app", insert, tc.id, tc.project, tc.ws, tc.destination, tc.events); sqlState(err) != checkViolation {
			t.Errorf("%s: err = %v, want check violation", tc.name, err)
		}
	}

	mustExec(t, conn, insert, "nsub-1", &prj, none, "team-a", []string{"errored"})
	mustExec(t, conn, insert, "nsub-2", none, &ws, "team-a", []string{"errored"})
	if _, err := conn.Exec(context.Background(), insert, "nsub-3", &prj, none, "team-a", []string{"drifted"}); sqlState(err) != uniqueViolation {
		t.Errorf("second project subscription to a destination: err = %v", err)
	}
	if _, err := conn.Exec(context.Background(), insert, "nsub-3", none, &ws, "team-a", []string{"drifted"}); sqlState(err) != uniqueViolation {
		t.Errorf("second workspace subscription to a destination: err = %v", err)
	}
	mustExec(t, conn, insert, "nsub-3", &prj, none, "team-b", []string{"drifted"})

	// The application may delete subscriptions (remove-notification), and
	// they go with their workspace or project.
	if err := execAs(t, conn, "statecairn_app", "DELETE FROM notification_subscriptions WHERE id = 'nsub-3'"); err != nil {
		t.Errorf("application deletes a subscription: %v", err)
	}
	mustExec(t, conn, "DELETE FROM workspaces WHERE id = 'ws-1'")
	mustExec(t, conn, "DELETE FROM projects WHERE id = 'prj-1'")
	var n int
	if err := conn.QueryRow(context.Background(), "SELECT count(*) FROM notification_subscriptions").Scan(&n); err != nil || n != 0 {
		t.Errorf("%d subscriptions left, %v", n, err)
	}
}

// TestNotificationDeliveries: the statuses, the sent time and the bounds
// on a delivery; a delivery outlives its run.
func TestNotificationDeliveries(t *testing.T) {
	conn := migrated(t)
	ctx := context.Background()
	runFixture(t, conn)

	insert := "INSERT INTO notification_deliveries (destination, run_id, event, payload, status, sent_at, last_error) VALUES ($1, $2, $3, $4, $5, $6, $7)"
	var none *string
	run, now, short := "run-1", "2026-12-12T00:00:00Z", "http 404 channel_not_found"
	if err := execAs(t, conn, "statecairn_app", insert, "team-a", &run, "needs_attention", `{"text":"x"}`, "pending", none, none); err != nil {
		t.Errorf("pending: %v", err)
	}
	if err := execAs(t, conn, "statecairn_app", insert, "team-a", none, "test", `{"text":"x"}`, "sent", &now, none); err != nil {
		t.Errorf("sent test: %v", err)
	}
	if err := execAs(t, conn, "statecairn_app", insert, "team-a", &run, "errored", `{"text":"x"}`, "failed", none, &short); err != nil {
		t.Errorf("failed: %v", err)
	}
	big := `{"text":"` + strings.Repeat("a", 16384) + `"}`
	longError := strings.Repeat("e", 257)
	for _, tc := range []struct {
		name, destination, event, payload, status string
		sentAt, lastError                         *string
	}{
		{"bad destination", "Team-A", "errored", `{}`, "pending", none, none},
		{"unknown event", "team-a", "run:errored", `{}`, "pending", none, none},
		{"array payload", "team-a", "errored", `[]`, "pending", none, none},
		{"large payload", "team-a", "errored", big, "pending", none, none},
		{"unknown status", "team-a", "errored", `{}`, "done", none, none},
		{"sent without time", "team-a", "errored", `{}`, "sent", none, none},
		{"pending with time", "team-a", "errored", `{}`, "pending", &now, none},
		{"long error", "team-a", "errored", `{}`, "failed", none, &longError},
	} {
		if err := execAs(t, conn, "statecairn_app", insert, tc.destination, &run, tc.event, tc.payload, tc.status, tc.sentAt, tc.lastError); sqlState(err) != checkViolation {
			t.Errorf("%s: err = %v, want check violation", tc.name, err)
		}
	}

	mustExec(t, conn, insert, "team-a", &run, "errored", `{"text":"x"}`, "pending", none, none)
	mustExec(t, conn, "DELETE FROM workspaces WHERE id = 'ws-1'")
	var left int
	var runID *string
	if err := conn.QueryRow(ctx, "SELECT count(*), max(run_id) FROM notification_deliveries").Scan(&left, &runID); err != nil || left != 1 || runID != nil {
		t.Errorf("after the run is gone: %d deliveries, run %v, %v", left, runID, err)
	}
	if err := execAs(t, conn, "statecairn_app", "DELETE FROM notification_deliveries"); err != nil {
		t.Errorf("application deletes old deliveries: %v", err)
	}
}

// runFixture adds an organization, a project, a workspace, a configuration
// version and a planned run, run-1.
func runFixture(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	for _, sql := range []string{
		"INSERT INTO organizations (id, name) VALUES ('org-1', 'example-org')",
		"INSERT INTO projects (id, organization_id, name) VALUES ('prj-1', 'org-1', 'team-a')",
		"INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ('ws-1', 'org-1', 'prj-1', 'ws', '1.17.1')",
		"INSERT INTO configuration_versions (id, workspace_id, created_by) VALUES ('cv-1', 'ws-1', 'system')",
		"INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by) VALUES ('run-1', 'ws-1', 'cv-1', 'planned', '1.17.1', 'system')",
	} {
		if _, err := conn.Exec(context.Background(), sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}

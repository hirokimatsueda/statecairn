package audit_test

import (
	"context"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

func TestRecord(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()

	entries := []struct {
		ctx context.Context
		e   audit.Entry
	}{
		{audit.WithSource(ctx, "req-1", "192.0.2.10"), audit.Entry{
			OrganizationID: "org-1", PrincipalID: "team-a", Action: "workspace.lock",
			TargetType: "workspace", TargetID: "ws-1", Outcome: audit.Success,
			Details: map[string]any{"reason_length": 3},
		}},
		// No source, no organization, no details; an IPv4-mapped address
		// is stored as IPv4, and an invalid one as NULL.
		{ctx, audit.Entry{PrincipalID: audit.System, Action: "x.y", TargetType: "t", TargetID: "1", Outcome: audit.Error}},
		{audit.WithSource(ctx, "", "::ffff:192.0.2.11"), audit.Entry{PrincipalID: "p", Action: "a", TargetType: "t", TargetID: "2", Outcome: audit.Denied}},
		{audit.WithSource(ctx, "", "not-an-ip"), audit.Entry{PrincipalID: "p", Action: "a", TargetType: "t", TargetID: "3", Outcome: audit.Denied}},
	}
	for _, c := range entries {
		if err := audit.Record(c.ctx, app, c.e); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := admin.Query(ctx, `SELECT COALESCE(organization_id, '-'), outcome, COALESCE(request_id, '-'), COALESCE(host(source_ip), '-'), details::text FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got [][5]string
	for rows.Next() {
		var r [5]string
		if err := rows.Scan(&r[0], &r[1], &r[2], &r[3], &r[4]); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	want := [][5]string{
		{"org-1", "success", "req-1", "192.0.2.10", `{"reason_length": 3}`},
		{"-", "error", "-", "-", "{}"},
		{"-", "denied", "-", "192.0.2.11", "{}"},
		{"-", "denied", "-", "-", "{}"},
	}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %v, want %v", i, got[i], want[i])
		}
	}
}

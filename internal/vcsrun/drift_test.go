package vcsrun

import (
	"context"
	"strings"
	"testing"
)

type driftRow struct {
	lastRun, skip string
	minutesToNext float64
}

func (f *fixture) driftRow(wsID string) driftRow {
	f.t.Helper()
	var d driftRow
	if err := f.admin.QueryRow(context.Background(), `SELECT coalesce(last_run_id, ''), coalesce(last_skip, ''),
  extract(epoch FROM next_at - now()) / 60 FROM workspace_drift_checks WHERE workspace_id = $1`, wsID).
		Scan(&d.lastRun, &d.skip, &d.minutesToNext); err != nil {
		f.t.Fatal(err)
	}
	return d
}

func (f *fixture) driftChecks(want int) {
	f.t.Helper()
	n, err := f.p.DriftChecks(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	if n != want {
		f.t.Fatalf("%d drift checks created, want %d", n, want)
	}
}

// A drift check due makes a plan-only run on the latest push, by the
// system; one that cannot be made is skipped with its reason; either way
// the next comes an interval later.
func TestDriftChecks(t *testing.T) {
	f := newFixture(t)
	f.push(33, false)
	f.endPushRun()
	// dev uses local execution: its check is skipped.
	f.sql(`UPDATE workspaces SET execution_mode = 'local' WHERE id = $1`, f.dev)
	f.sql(`INSERT INTO workspace_drift_checks (workspace_id, interval_seconds, next_at) VALUES
  ($1, 3600, now() - interval '10 minutes'), ($2, 3600, now() - interval '1 minute')`, f.prod, f.dev)

	f.driftChecks(1)
	d := f.driftRow(f.prod)
	if d.lastRun == "" || d.skip != "" || d.minutesToNext < 49 || d.minutesToNext > 51 {
		t.Fatalf("prod %+v", d)
	}
	r := f.uiRun(d.lastRun)
	if r.source != "drift" || r.createdBy != "system" || !r.planOnly || r.holds || r.auto || r.status != "plan_queued" || r.sender != "user-writer" {
		t.Errorf("run %+v", r)
	}
	var audited int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.create' AND target_id = $1
  AND principal_id = 'system' AND details->>'via' = 'drift'`, d.lastRun).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("audited %d %v", audited, err)
	}
	if dev := f.driftRow(f.dev); dev.lastRun != "" || !strings.Contains(dev.skip, "local execution") || dev.minutesToNext < 58 {
		t.Errorf("dev %+v", dev)
	}

	// Nothing is due now.
	f.driftChecks(0)

	// Due again while its run has not finished: skipped, the run kept.
	f.sql(`UPDATE workspace_drift_checks SET next_at = now() - interval '1 second' WHERE workspace_id = $1`, f.prod)
	f.driftChecks(0)
	if d2 := f.driftRow(f.prod); d2.lastRun != d.lastRun || !strings.Contains(d2.skip, "has not finished yet") {
		t.Errorf("prod while its run is unfinished %+v", d2)
	}

	// After a long stop, one run only, and the next an interval from now.
	f.sql(`UPDATE runs SET status = 'planned_and_finished', has_changes = true WHERE id = $1`, d.lastRun)
	f.sql(`UPDATE workspace_drift_checks SET next_at = now() - interval '10 days' WHERE workspace_id = $1`, f.prod)
	f.driftChecks(1)
	if d3 := f.driftRow(f.prod); d3.lastRun == d.lastRun || d3.skip != "" || d3.minutesToNext < 29 || d3.minutesToNext > 61 {
		t.Errorf("prod after a stop %+v", d3)
	}
	f.driftChecks(0)
}

// In maintenance mode nothing is created, and the checks due wait for its
// end.
func TestDriftChecksInMaintenance(t *testing.T) {
	f := newFixture(t)
	f.push(33, false)
	f.endPushRun()
	f.sql(`INSERT INTO workspace_drift_checks (workspace_id, interval_seconds, next_at) VALUES ($1, 3600, now() - interval '1 minute')`, f.prod)
	f.sql(`UPDATE maintenance SET enabled = true, reason = 'incident', since = now()`)
	f.driftChecks(0)
	if d := f.driftRow(f.prod); d.lastRun != "" || d.skip != "" || d.minutesToNext > 0 {
		t.Errorf("in maintenance %+v", d)
	}
	f.sql(`UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`)
	f.driftChecks(1)
}

// Unlinking the workspace removes its drift check.
func TestDriftCheckGoesWithTheLink(t *testing.T) {
	f := newFixture(t)
	f.sql(`INSERT INTO workspace_drift_checks (workspace_id, interval_seconds, next_at) VALUES ($1, 3600, now())`, f.prod)
	f.sql(`DELETE FROM workspace_vcs WHERE workspace_id = $1`, f.prod)
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM workspace_drift_checks`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d drift checks left, %v", n, err)
	}
}

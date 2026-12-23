package ui

import (
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/id"
)

// The overview shows a drift check's schedule and last result, the
// workspace list marks a workspace whose last check found changes, and a
// check's run is shown as the drift check's.
func TestDriftCheckShown(t *testing.T) {
	o := newOrgFixture(t, "read")
	cvID, _ := o.linkWithPush()
	if _, body := o.get(overviewPage); strings.Contains(body, "Drift check") {
		t.Error("a workspace without a drift check shows one")
	}
	o.exec(`INSERT INTO workspace_drift_checks (workspace_id, interval_seconds, next_at, last_skip, last_skip_at)
VALUES ($1, 86400, '2030-01-02 03:04:00+00', 'The latest push is still being received.', now())`, o.wsID)
	_, body := o.get(overviewPage)
	for _, want := range []string{`id="drift"`, "every 1 day; next at 2030-01-02 03:04 UTC", "<td>—</td>", "The latest push is still being received."} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q", want)
		}
	}

	runID := id.New("run")
	o.exec(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, source, plan_only, terraform_version, created_by, has_changes)
VALUES ($1, $2, $3, 'planned_and_finished', 'drift', true, '1.17.1', 'system', false)`, runID, o.wsID, cvID)
	o.exec(`INSERT INTO plans (id, run_id, status) VALUES ($1, $2, 'finished')`, id.New("plan"), runID)
	o.exec(`INSERT INTO applies (id, run_id, status) VALUES ($1, $2, 'unreachable')`, id.New("apply"), runID)
	o.exec(`UPDATE workspace_drift_checks SET last_run_id = $1, last_skip = NULL, last_skip_at = NULL`, runID)
	if _, body := o.get(overviewPage); !strings.Contains(body, "<strong>No changes</strong>") || strings.Contains(body, "Last skipped") {
		t.Error("the overview does not show the check found no changes")
	}
	if _, body := o.get("/app/orgs/example-org/workspaces"); strings.Contains(body, ">Drift</a>") {
		t.Error("the list marks a workspace without changes")
	}
	o.exec(`UPDATE runs SET has_changes = true WHERE id = $1`, runID)
	if _, body := o.get(overviewPage); !strings.Contains(body, "<strong>Changes found</strong>") {
		t.Error("the overview does not show the check found changes")
	}
	if _, body := o.get("/app/orgs/example-org/workspaces"); !strings.Contains(body, `href="/app/orgs/example-org/workspaces/w#drift"`) {
		t.Error("the list does not mark the drift")
	}
	_, body = o.get("/app/runs/" + runID)
	if !strings.Contains(body, "drift check, on the latest push") || !strings.Contains(body, "Drift check") {
		t.Errorf("run page:\n%s", body)
	}
}

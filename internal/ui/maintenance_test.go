package ui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// In maintenance mode the UI refuses tag changes, approvals, rejections
// and confirmations, and audits the refusals; discard still works, since
// it stops a run.
func TestMaintenanceRefusesChanges(t *testing.T) {
	o := newOrgFixture(t, "maintain")
	o.withQueue()
	runID, _ := o.addRun(o.wsID, "planned", 0)
	o.exec(`UPDATE maintenance SET enabled = true, reason = 'incident 42', since = now()`)

	for _, path := range []string{addTagPath, rmTagPath, "/app/runs/" + runID + "/approve", "/app/runs/" + runID + "/reject", "/app/runs/" + runID + "/confirm"} {
		rec := o.postForm(path, url.Values{"key": {"env"}})
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "maintenance mode") || strings.Contains(rec.Body.String(), "incident") {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
	if len(o.tagMap()) != 0 || o.runStatus(runID) != "planned" {
		t.Errorf("changed: tags %v, run %s", o.tagMap(), o.runStatus(runID))
	}
	var n int
	if err := o.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log
WHERE action = 'maintenance.denied' AND outcome = 'denied' AND principal_id = 'user-1' AND details->>'via' = 'ui'`).Scan(&n); err != nil || n != 5 {
		t.Errorf("%d refusals audited, %v", n, err)
	}

	if rec := o.postForm("/app/runs/"+runID+"/discard", url.Values{}); rec.Code != http.StatusSeeOther || o.runStatus(runID) != "discarded" {
		t.Errorf("discard: %d, run %s", rec.Code, o.runStatus(runID))
	}
}

// In maintenance mode every page shows the banner, and the forms of
// refused changes are not offered; discard is.
func TestMaintenanceBanner(t *testing.T) {
	o := newOrgFixture(t, "maintain")
	o.withQueue()
	runID, _ := o.addRun(o.wsID, "planned", 0)
	const banner = `<p class="maintenance" role="status">`

	if _, body := o.get(overviewPage); strings.Contains(body, banner) || !strings.Contains(body, `action="`+addTagPath+`"`) {
		t.Fatalf("before maintenance:\n%s", body)
	}
	if _, body := o.get("/app/runs/" + runID); !strings.Contains(body, "/confirm") {
		t.Fatalf("no confirm before maintenance:\n%s", body)
	}

	o.exec(`UPDATE maintenance SET enabled = true, reason = 'incident 42', since = now()`)
	for _, path := range []string{"/app/", overviewPage, overviewPage + "/runs", "/app/runs/" + runID, "/app/settings/tokens"} {
		code, body := o.get(path)
		if code != http.StatusOK || !strings.Contains(body, banner) || strings.Contains(body, "incident") {
			t.Errorf("%s: %d, banner %v", path, code, strings.Contains(body, banner))
		}
	}
	if _, body := o.get(overviewPage); strings.Contains(body, "/tags") {
		t.Error("the tag form is offered in maintenance")
	}
	_, body := o.get("/app/runs/" + runID)
	if strings.Contains(body, "/confirm") || strings.Contains(body, "terraform apply</code>.") {
		t.Errorf("confirming is offered in maintenance:\n%s", body)
	}
	if !strings.Contains(body, "/discard") || !strings.Contains(body, "Approving and confirming runs are paused during maintenance.") {
		t.Errorf("run page in maintenance:\n%s", body)
	}
}

package ui

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The States tab lists the workspace's state versions, newest first, a
// page at a time, without discarded ones and without their contents.
func TestStatesPage(t *testing.T) {
	o := newOrgFixture(t, "read")
	runID, _ := o.addRun(o.wsID, "applied", 0)
	add := func(serial int, status, createdBy string) string {
		t.Helper()
		id := fmt.Sprintf("sv-%d-%s", serial, status)
		finalized := "now()"
		if status != "finalized" {
			finalized = "NULL"
		}
		o.exec(`INSERT INTO state_versions (id, workspace_id, serial, md5, status, created_by, finalized_at, managed_resources)
VALUES ($1, $2, $3, '\x00000000000000000000000000000000', $4, $5, `+finalized+`, 100)`, id, o.wsID, serial, status, createdBy)
		return id
	}
	for i := range runsPerPage + 3 {
		add(i, "finalized", "user-1")
	}
	top := runsPerPage + 2
	o.exec(`UPDATE state_versions SET run_id = $1, created_by = 'system' WHERE workspace_id = $2 AND serial = $3`, runID, o.wsID, top)
	o.exec(`UPDATE state_versions SET rollback_of = 'sv-1-finalized', created_by = 'system' WHERE workspace_id = $1 AND serial = $2`, o.wsID, top-1)
	o.exec(`UPDATE workspaces SET current_state_version_id = $1 WHERE id = $2`, fmt.Sprintf("sv-%d-finalized", top), o.wsID)
	add(top+1, "pending", "user-1")
	add(top+1, "discarded", "user-1")

	base := "/app/orgs/example-org/workspaces/w/states"
	code, body := o.get(base)
	if code != http.StatusOK {
		t.Fatalf("page 1: %d", code)
	}
	row := func(serial int) string { return fmt.Sprintf("<td>%d</td>", serial) }
	for _, want := range []string{row(top + 1), "Upload pending", row(top), "<strong>Current</strong>", `href="/app/runs/` + runID + `"`,
		"Rollback to serial 1", "&lt;b&gt;octocat&lt;/b&gt;", `aria-current="page">States`} {
		if !strings.Contains(body, want) {
			t.Errorf("page 1 lacks %q", want)
		}
	}
	if strings.Count(body, "Upload pending") != 1 {
		t.Error("the discarded version is listed")
	}
	if strings.Index(body, row(top+1)) > strings.Index(body, row(top)) {
		t.Error("page 1 is not newest first")
	}
	// Page 1 holds serials top+1 down to top+2-runsPerPage.
	last := top + 2 - runsPerPage
	if !strings.Contains(body, row(last)) || strings.Contains(body, row(last-1)) {
		t.Error("page 1 does not hold the newest versions")
	}
	next := fmt.Sprintf(`href="%s?before=%d"`, base, last)
	if !strings.Contains(body, next) {
		t.Fatalf("no link to the next page %s", next)
	}
	_, body = o.get(fmt.Sprintf("%s?before=%d", base, last))
	if !strings.Contains(body, row(last-1)) || !strings.Contains(body, row(0)) || strings.Contains(body, row(last)) || strings.Contains(body, "before=") {
		t.Errorf("page 2:\n%s", body)
	}
	for _, bad := range []string{"x", "-1", "99999999999999999999"} {
		if code, _ := o.get(base + "?before=" + bad); code != http.StatusNotFound {
			t.Errorf("before=%s: %d", bad, code)
		}
	}
}

func TestStatesPageNeedsReadRole(t *testing.T) {
	o := newOrgFixture(t, "")
	if code, _ := o.get("/app/orgs/example-org/workspaces/w/states"); code != http.StatusNotFound {
		t.Errorf("%d", code)
	}
}

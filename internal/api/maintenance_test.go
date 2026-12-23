package api

import (
	"net/http"
	"strings"
	"testing"
)

func (f *fixture) setMaintenance(on bool) {
	f.t.Helper()
	if on {
		f.exec(`UPDATE maintenance SET enabled = true, reason = 'incident 42', since = now()`)
	} else {
		f.exec(`UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`)
	}
}

// In maintenance mode every change is refused with 423 before anything
// else, and audited; reads and the requests that stop things are not.
func TestMaintenanceRefusesChanges(t *testing.T) {
	f := newFixture(t)
	wsID := f.createWS(wsBody("ws-dev", `,"relationships":{"project":{"data":{"type":"projects","id":"prj-dev"}}}`))
	f.setMaintenance(true)

	ws := "/api/v2/workspaces/" + wsID
	org := "/api/v2/organizations/example-org"
	refused := []struct{ method, path string }{
		{http.MethodPost, org + "/projects"},
		{http.MethodPost, org + "/workspaces"},
		{http.MethodDelete, org + "/workspaces/ws-dev"},
		{http.MethodPost, org + "/workspaces/ws-dev/actions/safe-delete"},
		{http.MethodPatch, ws},
		{http.MethodPatch, ws + "/tag-bindings"},
		{http.MethodPost, ws + "/actions/lock"},
		{http.MethodPost, ws + "/state-versions"},
		{http.MethodPost, ws + "/vars"},
		{http.MethodPatch, ws + "/vars/var-x"},
		{http.MethodDelete, ws + "/vars/var-x"},
		{http.MethodPost, ws + "/configuration-versions"},
		{http.MethodPost, "/api/v2/runs"},
		{http.MethodPost, "/api/v2/runs/run-x/actions/apply"},
	}
	for _, c := range refused {
		for _, tok := range []string{f.owner, f.outsider} {
			rec := f.do(c.method, c.path, tok, `{"data":{}}`)
			if rec.Code != http.StatusLocked || !strings.Contains(rec.Body.String(), "maintenance mode") || strings.Contains(rec.Body.String(), "incident") {
				t.Errorf("%s %s: %d %s", c.method, c.path, rec.Code, rec.Body)
			}
		}
	}
	if n := f.deniedCount("maintenance.denied"); n != 2*len(refused) {
		t.Errorf("%d refusals audited, want %d", n, 2*len(refused))
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'maintenance.denied' AND principal_id = 'team-dev'`); n != 0 {
		t.Errorf("%d refusals of team-dev", n)
	}
	var route, id string
	if err := f.admin.QueryRow(t.Context(), `SELECT details->>'route', details->>'id' FROM audit_log
WHERE action = 'maintenance.denied' AND details->>'route' LIKE 'PATCH %/vars/%' LIMIT 1`).Scan(&route, &id); err != nil || route != "PATCH /api/v2/workspaces/{id}/vars/{var_id}" || id != wsID {
		t.Errorf("audited route %q id %q, %v", route, id, err)
	}

	// Not refused: reads, unlocking, discard and cancel.
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, org + "/workspaces/ws-dev"},
		{http.MethodGet, ws + "/current-state-version"},
		{http.MethodGet, ws + "/runs"},
		{http.MethodPost, ws + "/actions/unlock"},
		{http.MethodPost, ws + "/actions/force-unlock"},
		{http.MethodPost, "/api/v2/runs/run-x/actions/discard"},
		{http.MethodPost, "/api/v2/runs/run-x/actions/cancel"},
	} {
		if rec := f.do(c.method, c.path, f.owner, ""); rec.Code == http.StatusLocked {
			t.Errorf("%s %s refused", c.method, c.path)
		}
	}

	f.setMaintenance(false)
	if rec := f.do(http.MethodPost, org+"/projects", f.owner, `{"data":{"type":"projects","attributes":{"name":"after"}}}`); rec.Code != http.StatusCreated {
		t.Errorf("after maintenance: %d %s", rec.Code, rec.Body)
	}
}

// A State upload URL made before maintenance mode does not change the
// current State while it is on.
func TestMaintenanceRefusesStateUpload(t *testing.T) {
	f := newFixture(t)
	f.withStates()
	_, base := f.stateWorkspace("write")
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")
	d := decodeSV(t, f.do(http.MethodPost, base+"/state-versions", f.dev, svBody(1, "the-state", "")))
	f.setMaintenance(true)
	for _, url := range []string{*d.Data.Attributes.JSONUpload, *d.Data.Attributes.UploadURL} {
		if rec := f.put(url, "the-state"); rec.Code != http.StatusLocked {
			t.Errorf("upload in maintenance: %d %s", rec.Code, rec.Body)
		}
	}
	if rec := f.do(http.MethodGet, base+"/current-state-version", f.dev, ""); rec.Code != http.StatusNotFound {
		t.Errorf("current after a refused upload: %d", rec.Code)
	}
	if n := f.count(`SELECT count(*) FROM audit_log WHERE action = 'maintenance.denied' AND details->>'id' = $1`, d.Data.ID); n != 2 {
		t.Errorf("%d refused uploads audited", n)
	}
}

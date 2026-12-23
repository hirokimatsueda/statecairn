package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func (f *fixture) runStatus(runID string) string {
	f.t.Helper()
	var s string
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM runs WHERE id = $1`, runID).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

// plannedRun creates a run and moves it to planned, as a plan with changes
// leaves it.
func (f *fixture) plannedRun(wsID string, savePlan bool) string {
	f.t.Helper()
	attrs := cliApply
	if savePlan {
		attrs = `"auto-apply":false,"save-plan":true`
	}
	run := decodeRun(f.t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, savePlan), attrs))
	status := "planned"
	if savePlan {
		status = "planned_and_saved"
	}
	f.exec(`UPDATE runs SET status = $2, has_changes = true WHERE id = $1`, run.Data.ID, status)
	return run.Data.ID
}

func TestRunActions(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, _ := f.stateWorkspace("write")
	act := func(token, runID, action, body string) int {
		return f.do(http.MethodPost, "/api/v2/runs/"+runID+"/actions/"+action, token, body).Code
	}

	r := f.plannedRun(wsID, false)
	got := decodeRun(t, f.do(http.MethodGet, "/api/v2/runs/"+r, f.dev, ""))
	if a := got.Data.Attributes.Actions; !a["is-confirmable"] || !a["is-discardable"] || a["is-cancelable"] {
		t.Errorf("actions of a planned run: %v", a)
	}
	if c := act(f.dev, r, "cancel", ""); c != http.StatusConflict {
		t.Errorf("cancel a planned run: %d", c)
	}
	if c := act(f.dev, r, "apply", `{"comment":"looks good"}`); c != http.StatusAccepted {
		t.Fatalf("apply: %d", c)
	}
	if s := f.runStatus(r); s != "apply_queued" {
		t.Errorf("after apply: %s", s)
	}
	if c := act(f.dev, r, "apply", "{}"); c != http.StatusConflict {
		t.Errorf("second apply: %d", c)
	}
	if c := act(f.dev, r, "apply", `{"comment":"`+strings.Repeat("x", 1025)+`"}`); c != http.StatusUnprocessableEntity {
		t.Errorf("long comment: %d", c)
	}
	if c := act(f.dev, r, "cancel", ""); c != http.StatusAccepted || f.runStatus(r) != "canceled" {
		t.Errorf("cancel a queued apply: %d %s", c, f.runStatus(r))
	}

	d := f.plannedRun(wsID, true)
	if c := act(f.dev, d, "discard", ""); c != http.StatusAccepted || f.runStatus(d) != "discarded" {
		t.Errorf("discard a saved plan: %d %s", c, f.runStatus(d))
	}

	// Roles: read may do nothing; plan may cancel only plan-only runs.
	p := f.plannedRun(wsID, false)
	f.exec("UPDATE project_team_roles SET role = 'read' WHERE team_id = 'team-dev'")
	got = decodeRun(t, f.do(http.MethodGet, "/api/v2/runs/"+p, f.dev, ""))
	if a := got.Data.Attributes.Actions; a["is-confirmable"] || a["is-discardable"] || got.Data.Attributes.Permissions["can-apply"] {
		t.Errorf("read role sees %v %v", a, got.Data.Attributes.Permissions)
	}
	for _, action := range []string{"apply", "discard", "cancel"} {
		if c := act(f.dev, p, action, ""); c != http.StatusForbidden {
			t.Errorf("read %s: %d", action, c)
		}
		if c := act(f.outsider, p, action, ""); c != http.StatusNotFound {
			t.Errorf("outsider %s: %d", action, c)
		}
	}
	f.exec("UPDATE project_team_roles SET role = 'plan' WHERE team_id = 'team-dev'")
	spec := decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, true, false), cliApply)).Data.ID
	if c := act(f.dev, p, "cancel", ""); c != http.StatusForbidden {
		t.Errorf("plan role cancels an apply run: %d", c)
	}
	if c := act(f.dev, spec, "cancel", ""); c != http.StatusAccepted || f.runStatus(spec) != "canceled" {
		t.Errorf("plan role cancels its plan-only run: %d %s", c, f.runStatus(spec))
	}
	if c := act(f.dev, "run-missing000000000", "cancel", ""); c != http.StatusNotFound {
		t.Errorf("unknown run: %d", c)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action IN ('run.apply', 'run.discard', 'run.cancel') AND outcome = 'success'`).Scan(&n); err != nil || n != 4 {
		t.Errorf("audited actions: %d, %v", n, err)
	}
	// Refusals for the role are audited too: the read
	// role's three and the plan role's cancel of an apply run.
	var details string
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*), max(details::text) FROM audit_log
WHERE action IN ('run.apply', 'run.discard', 'run.cancel') AND outcome = 'denied' AND target_id = $1 AND principal_id = 'team-dev'`, p).Scan(&n, &details); err != nil || n != 4 {
		t.Errorf("audited refusals: %d, %v", n, err)
	}
	if !strings.Contains(details, `"role"`) || !strings.Contains(details, `"token_id"`) {
		t.Errorf("refusal details %s", details)
	}
}

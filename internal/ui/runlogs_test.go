package ui

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/logs"
)

// orgFixture adds the organization example-org whose team "devs" has
// user-1, with the given role on the default project ("" for none), and a
// workspace "w" in that project.
type orgFixture struct {
	*fixture
	orgID, projectID, wsID string
}

func newOrgFixture(t *testing.T, role string) *orgFixture {
	t.Helper()
	f := newFixture(t)
	boot, err := bootstrap.Run(context.Background(), f.app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	o := &orgFixture{fixture: f, orgID: boot.OrganizationID, projectID: boot.ProjectID, wsID: id.New("ws")}
	f.exec(`INSERT INTO teams (id, organization_id, name) VALUES ('team-devs', $1, 'devs')`, o.orgID)
	f.exec(`INSERT INTO team_members (team_id, user_id) VALUES ('team-devs', 'user-1')`)
	if role != "" {
		f.exec(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, 'team-devs', $2)`, o.projectID, role)
	}
	f.exec(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, o.wsID, o.orgID, o.projectID)
	return o
}

// addRun inserts a run of the workspace created age ago, with its plan and
// apply, and returns the IDs.
func (o *orgFixture) addRun(wsID, status string, age time.Duration) (runID, planID string) {
	o.t.Helper()
	cvID := id.New("cv")
	runID, planID = id.New("run"), id.New("plan")
	o.exec(`INSERT INTO configuration_versions (id, workspace_id, created_by) VALUES ($1, $2, 'system')`, cvID, wsID)
	o.exec(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by, created_at)
VALUES ($1, $2, $3, $4, '1.17.1', 'user-1', now() - $5 * interval '1 second')`, runID, wsID, cvID, status, age.Seconds())
	o.exec(`INSERT INTO plans (id, run_id, status) VALUES ($1, $2, 'running')`, planID, runID)
	o.exec(`INSERT INTO applies (id, run_id) VALUES ($1, $2)`, id.New("apply"), runID)
	return runID, planID
}

// logFixture is an orgFixture with a run whose plan has a log.
func logFixture(t *testing.T, role string) (f *fixture, runID string) {
	t.Helper()
	o := newOrgFixture(t, role)
	runID, planID := o.addRun(o.wsID, "planning", 0)
	for i, chunk := range []string{"\x1b[1mPlan:\x1b[0m 1 to add.\n", "<script>alert(1)</script>\n"} {
		if err := logs.Append(context.Background(), o.app, planID, i, []byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	return o.fixture, runID
}

func (f *fixture) logReads() int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.log_read'`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

const wantLog = "Plan: 1 to add.\n<script>alert(1)</script>\n"

func TestLogs(t *testing.T) {
	f, runID := logFixture(t, "read")
	base := "/app/runs/" + runID + "/plan/log"

	// The diff is cleaned text in JSON; reading it is not audited.
	rec := f.request(http.MethodGet, base+".json?offset=0", f.cookie, nil, nil)
	var d logs.Diff
	if err := json.Unmarshal(rec.Body.Bytes(), &d); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("diff: %d %v %s", rec.Code, err, rec.Body)
	}
	if d.Data != wantLog || d.Complete || rec.Header().Get("Content-Type") != "application/json" {
		t.Errorf("diff: %+v %q", d, rec.Header().Get("Content-Type"))
	}
	if rec := f.request(http.MethodGet, base+".json?offset=1000", f.cookie, nil, nil); !strings.Contains(rec.Body.String(), `"next_offset":`) || strings.Contains(rec.Body.String(), "Plan") {
		t.Errorf("past the end: %s", rec.Body)
	}
	for _, bad := range []string{"-1", "abc", "+1", "1e3", "%201"} {
		if rec := f.request(http.MethodGet, base+".json?offset="+bad, f.cookie, nil, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("offset %q: %d", bad, rec.Code)
		}
	}

	// The whole text: plain, sandboxed, cleaned.
	rec = f.request(http.MethodGet, base+".txt", f.cookie, nil, nil)
	h := rec.Header()
	if rec.Code != http.StatusOK || rec.Body.String() != wantLog {
		t.Errorf("text: %d %q", rec.Code, rec.Body)
	}
	for k, want := range map[string]string{
		"Content-Type":            "text/plain; charset=utf-8",
		"Content-Security-Policy": "sandbox",
		"X-Content-Type-Options":  "nosniff",
		"Cache-Control":           "no-store",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("text: %s = %q, want %q", k, got, want)
		}
	}

	// The text is audited, the diffs are not.
	if n := f.logReads(); n != 1 {
		t.Errorf("run.log_read: %d, want 1", n)
	}
	var details string
	if err := f.admin.QueryRow(context.Background(), `SELECT details::text FROM audit_log WHERE action = 'run.log_read' AND target_id = $1 AND principal_id = 'user-1' LIMIT 1`, runID).Scan(&details); err != nil || !strings.Contains(details, `"via": "ui"`) {
		t.Errorf("details %s %v", details, err)
	}

	// The apply's log exists, empty; there is no other phase, and no page
	// of a log's own.
	if rec := f.request(http.MethodGet, "/app/runs/"+runID+"/apply/log.txt", f.cookie, nil, nil); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("apply text: %d %q", rec.Code, rec.Body)
	}
	if rec := f.request(http.MethodGet, "/app/runs/"+runID+"/destroy/log.txt", f.cookie, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("other phase: %d", rec.Code)
	}
	if rec := f.request(http.MethodGet, base, f.cookie, nil, nil); rec.Code != http.StatusNotFound {
		t.Errorf("log page: %d", rec.Code)
	}
}

// Without a role on the workspace, a run's log does not exist,
// the same as an unknown run. Signed out, the browser goes to login.
func TestLogNeedsReadRole(t *testing.T) {
	f, runID := logFixture(t, "")
	for _, path := range []string{"/app/runs/" + runID, "/app/runs/" + runID + "/plan/log.json", "/app/runs/" + runID + "/plan/log.txt", "/app/runs/run-missing/plan/log.txt"} {
		rec := f.request(http.MethodGet, path, f.cookie, nil, nil)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "Plan") {
			t.Errorf("%s: %d", path, rec.Code)
		}
		if rec := f.request(http.MethodGet, path, nil, nil, nil); rec.Code != http.StatusSeeOther {
			t.Errorf("%s signed out: %d", path, rec.Code)
		}
	}
	if n := f.logReads(); n != 0 {
		t.Errorf("run.log_read: %d", n)
	}
}

// The run page shows the logs of the phases that started, with the script
// and its policy: the latest one open, which it follows only while the run
// moves by itself.
func TestRunPageLogs(t *testing.T) {
	o := newOrgFixture(t, "read")
	for _, c := range []struct {
		run, plan, apply string
		phases           []string // the last one is current
		live             bool
	}{
		{"pending", "pending", "pending", []string{"plan"}, true},
		{"planning", "running", "pending", []string{"plan"}, true},
		{"planned", "finished", "pending", []string{"plan"}, false},
		{"planned_and_saved", "finished", "pending", []string{"plan"}, false},
		{"confirmed", "finished", "pending", []string{"plan"}, true},
		{"applying", "finished", "running", []string{"plan", "apply"}, true},
		{"applied", "finished", "finished", []string{"plan", "apply"}, false},
		{"discarded", "finished", "pending", []string{"plan"}, false},
		{"canceled", "pending", "pending", nil, false},
	} {
		runID, _ := o.addRun(o.wsID, c.run, 0)
		o.exec(`UPDATE plans SET status = $2 WHERE run_id = $1`, runID, c.plan)
		o.exec(`UPDATE applies SET status = $2 WHERE run_id = $1`, runID, c.apply)
		before := o.logReads()
		rec := o.request(http.MethodGet, "/app/runs/"+runID, o.cookie, nil, nil)
		body, csp := rec.Body.String(), rec.Header().Get("Content-Security-Policy")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", c.run, rec.Code)
		}
		wantCSP := contentSecurityPolicy
		if len(c.phases) > 0 {
			wantCSP += "; script-src 'self'; connect-src 'self'"
		}
		if csp != wantCSP || strings.Contains(body, `<script src="/app/static/log.js" defer></script>`) != (len(c.phases) > 0) {
			t.Errorf("%s: script or CSP %q", c.run, csp)
		}
		if n := strings.Count(body, `<details class="runlog"`); n != len(c.phases) {
			t.Errorf("%s: %d logs, want %d", c.run, n, len(c.phases))
		}
		// Each log offered is audited once.
		if n := o.logReads() - before; n != len(c.phases) {
			t.Errorf("%s: %d run.log_read, want %d", c.run, n, len(c.phases))
		}
		for i, phase := range c.phases {
			open, live := "", ""
			if i == len(c.phases)-1 {
				open = " open"
				if c.live {
					live = " data-live"
				}
			}
			for _, want := range []string{
				`<details class="runlog"` + open + ">\n<summary>" + phase + " log</summary>",
				`data-src="/app/runs/` + runID + `/` + phase + `/log.json" data-run-status="` + c.run + `"` + live + `>`,
				`href="/app/runs/` + runID + `/` + phase + `/log.txt"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("%s: the page lacks %q", c.run, want)
				}
			}
			if rec := o.request(http.MethodGet, "/app/runs/"+runID+"/"+phase+"/log.json", o.cookie, nil, nil); !strings.Contains(rec.Body.String(), `"run_status":"`+c.run+`"`) {
				t.Errorf("%s: log.json %s", c.run, rec.Body)
			}
		}
	}
	// Other pages get no script.
	if csp := o.request(http.MethodGet, "/app/", o.cookie, nil, nil).Header().Get("Content-Security-Policy"); csp != contentSecurityPolicy {
		t.Errorf("home CSP %q", csp)
	}
}

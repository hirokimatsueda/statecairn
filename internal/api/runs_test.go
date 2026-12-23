package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
	"github.com/hirokimatsueda/statecairn/internal/runvars"
)

// withExecutor gives the fixture's handler a queue with a test executor,
// which the tests drive themselves (the queue's loop does not run).
func (f *fixture) withExecutor() {
	q, err := queue.New(f.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = NewHandler(f.app, Options{PublicURL: testPublicURL, Queue: q})
}

// uploadedCV inserts an uploaded configuration version of wsID.
func (f *fixture) uploadedCV(wsID string, speculative, provisional bool) string {
	f.t.Helper()
	cvID := id.New("cv")
	f.exec(`INSERT INTO configuration_versions (id, workspace_id, status, speculative, provisional, object_key, size_bytes, sha256, created_by)
VALUES ($1, $2, 'uploaded', $3, $4, 'config/x', 1, decode(repeat('00', 32), 'hex'), 'system')`, cvID, wsID, speculative, provisional)
	return cvID
}

func runBody(wsID, cvID, attrs string) string {
	return `{"data":{"type":"runs","attributes":{` + attrs + `},"relationships":{` +
		`"workspace":{"data":{"type":"workspaces","id":"` + wsID + `"}},` +
		`"configuration-version":{"data":{"type":"configuration-versions","id":"` + cvID + `"}}}}}`
}

type runDoc struct {
	Data struct {
		ID         string `json:"id"`
		Attributes struct {
			Status      string `json:"status"`
			PlanOnly    bool   `json:"plan-only"`
			SavePlan    bool   `json:"save-plan"`
			AutoApply   bool   `json:"auto-apply"`
			Source      string `json:"source"`
			Actions     map[string]bool
			Permissions map[string]bool `json:"permissions"`
		} `json:"attributes"`
		Relationships map[string]struct {
			Data json.RawMessage `json:"data"`
		} `json:"relationships"`
	} `json:"data"`
	Included []struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	} `json:"included"`
}

func decodeRun(t *testing.T, rec *httptest.ResponseRecorder) runDoc {
	t.Helper()
	var d runDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return d
}

func (f *fixture) createRun(token, wsID, cvID, attrs string) *httptest.ResponseRecorder {
	return f.do(http.MethodPost, "/api/v2/runs", token, runBody(wsID, cvID, attrs))
}

const cliApply = `"auto-apply":false,"refresh":true,"save-plan":false`

// The first run that needs the workspace takes it at creation; the next
// waits as pending. Plan-only and save-plan runs never take it. A run's
// lock cannot be unlocked or force-unlocked by anyone.
func TestRunsHoldTheWorkspace(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, base := f.stateWorkspace("write")

	first := decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), cliApply))
	if first.Data.Attributes.Status != "plan_queued" || first.Data.Attributes.Source != "terraform+cloud" || first.Data.Attributes.PlanOnly {
		t.Fatalf("first run: %+v", first.Data.Attributes)
	}
	second := decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), cliApply))
	if second.Data.Attributes.Status != "pending" {
		t.Errorf("second run: %s", second.Data.Attributes.Status)
	}
	spec := decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, true, false), cliApply))
	saved := decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, true), `"auto-apply":false,"save-plan":true`))
	if spec.Data.Attributes.Status != "plan_queued" || !spec.Data.Attributes.PlanOnly || saved.Data.Attributes.Status != "plan_queued" || !saved.Data.Attributes.SavePlan {
		t.Errorf("plan-only %+v, save-plan %+v", spec.Data.Attributes, saved.Data.Attributes)
	}

	var holder string
	var holders int
	if err := f.admin.QueryRow(context.Background(), `SELECT w.current_run_id, (SELECT count(*) FROM runs WHERE workspace_id = w.id AND holds_workspace)
FROM workspaces w WHERE w.id = $1 AND w.locked_by_kind = 'run' AND w.locked_by_id = w.current_run_id`, wsID).Scan(&holder, &holders); err != nil || holder != first.Data.ID || holders != 1 {
		t.Fatalf("workspace held by %q (%d holders), %v", holder, holders, err)
	}
	rec := f.do(http.MethodGet, "/api/v2/organizations/example-org/workspaces/ws-dev", f.dev, "")
	if !strings.Contains(rec.Body.String(), `"current-run":{"data":{"type":"runs","id":"`+first.Data.ID+`"}}`) || !strings.Contains(rec.Body.String(), `"locked":true`) {
		t.Errorf("W-1: %s", rec.Body)
	}

	for name, c := range map[string]struct{ path, token string }{
		"lock":         {base + "/actions/lock", f.dev},
		"unlock":       {base + "/actions/unlock", f.dev},
		"force-unlock": {base + "/actions/force-unlock", f.owner},
	} {
		rec := f.do(http.MethodPost, c.path, c.token, "")
		if rec.Code != http.StatusConflict || (name != "lock" && !strings.Contains(rec.Body.String(), "is locked by Run")) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}

	// R-7: newest first, without the plan-only run.
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Meta struct {
			Pagination struct {
				TotalCount int `json:"total-count"`
			} `json:"pagination"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(f.do(http.MethodGet, base+"/runs", f.dev, "").Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range list.Data {
		got = append(got, d.ID)
	}
	if strings.Join(got, ",") != saved.Data.ID+","+second.Data.ID+","+first.Data.ID || list.Meta.Pagination.TotalCount != 3 {
		t.Errorf("runs listed: %v (%d)", got, list.Meta.Pagination.TotalCount)
	}
	if c := f.do(http.MethodGet, base+"/runs?filter[status]=pending", f.dev, "").Code; c != http.StatusBadRequest {
		t.Errorf("filter: %d", c)
	}
}

func TestRunWaitsForUserLock(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, base := f.stateWorkspace("write")
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")
	run := decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), cliApply))
	if run.Data.Attributes.Status != "pending" {
		t.Errorf("status under a user lock: %s", run.Data.Attributes.Status)
	}
}

func TestCreateRunRules(t *testing.T) {
	f := newFixture(t)
	wsID, _ := f.stateWorkspace("write")
	cv := f.uploadedCV(wsID, false, false)
	if rec := f.createRun(f.dev, wsID, cv, cliApply); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "not configured") {
		t.Errorf("without executor: %d %s", rec.Code, rec.Body)
	}
	f.withExecutor()
	otherWS := f.createWS(wsBody("other", ""))
	pendingCV := id.New("cv")
	f.exec(`INSERT INTO configuration_versions (id, workspace_id, created_by) VALUES ($1, $2, 'system')`, pendingCV, wsID)
	spec, prov := f.uploadedCV(wsID, true, false), f.uploadedCV(wsID, false, true)
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"no workspace":          {`{"data":{"type":"runs","relationships":{"configuration-version":{"data":{"type":"configuration-versions","id":"` + cv + `"}}}}}`, 422},
		"no configuration":      {`{"data":{"type":"runs","relationships":{"workspace":{"data":{"type":"workspaces","id":"` + wsID + `"}}}}}`, 422},
		"other workspace's cv":  {runBody(wsID, f.uploadedCV(otherWS, false, false), cliApply), 422},
		"not uploaded":          {runBody(wsID, pendingCV, cliApply), 422},
		"plan-only mismatch":    {runBody(wsID, cv, `"plan-only":true`), 422},
		"save-plan unprovision": {runBody(wsID, cv, `"save-plan":true`), 422},
		"destroy refresh-only":  {runBody(wsID, cv, `"is-destroy":true,"refresh-only":true`), 422},
		"bad variable":          {runBody(wsID, cv, `"variables":[{"key":"a","value":"1\nb = 2"}]`), 422},
		"variables, no key":     {runBody(wsID, cv, `"variables":[{"key":"a","value":"\"b\""}]`), 503},
		"config generation":     {runBody(wsID, cv, `"allow-config-generation":true`), 422},
		"terraform-version":     {runBody(wsID, spec, `"terraform-version":"1.17.1"`), 422},
		"action addrs":          {runBody(wsID, cv, `"invoke-action-addrs":["action.x.y"]`), 422},
		"empty target":          {runBody(wsID, cv, `"target-addrs":[""]`), 422},
		"control in target":     {runBody(wsID, cv, `"target-addrs":["terraform_data.a\u001b[2J"]`), 422},
		"newline in replace":    {runBody(wsID, cv, `"replace-addrs":["terraform_data.a\nterraform_data.b"]`), 422},
		"wrong type":            {`{"data":{"type":"workspaces"}}`, 409},
		"saved plan":            {runBody(wsID, prov, `"save-plan":true`), 201},
		"targets":               {runBody(wsID, cv, `"target-addrs":["terraform_data.a"],"replace-addrs":["terraform_data.b"]`), 201},
	} {
		if rec := f.do(http.MethodPost, "/api/v2/runs", f.dev, c.body); rec.Code != c.want {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	f.exec("UPDATE workspaces SET execution_mode = 'local' WHERE id = $1", wsID)
	if rec := f.createRun(f.dev, wsID, spec, cliApply); rec.Code != http.StatusConflict {
		t.Errorf("local execution: %d %s", rec.Code, rec.Body)
	}
}

func TestCreateRunPermissions(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, _ := f.stateWorkspace("read")
	spec, apply := f.uploadedCV(wsID, true, false), f.uploadedCV(wsID, false, false)
	if c := f.createRun(f.dev, wsID, spec, cliApply).Code; c != http.StatusForbidden {
		t.Errorf("read, plan-only: %d", c)
	}
	if c := f.createRun(f.outsider, wsID, spec, cliApply).Code; c != http.StatusNotFound {
		t.Errorf("outsider: %d", c)
	}
	f.exec("UPDATE project_team_roles SET role = 'plan' WHERE team_id = 'team-dev'")
	rec := f.createRun(f.dev, wsID, spec, `"auto-apply":true`)
	if rec.Code != http.StatusCreated || decodeRun(t, rec).Data.Attributes.AutoApply {
		t.Errorf("plan, plan-only: %d %s", rec.Code, rec.Body)
	}
	if c := f.createRun(f.dev, wsID, apply, cliApply).Code; c != http.StatusForbidden {
		t.Errorf("plan, apply: %d", c)
	}
	f.exec("UPDATE project_team_roles SET role = 'write' WHERE team_id = 'team-dev'")
	run := decodeRun(t, f.createRun(f.dev, wsID, apply, `"auto-apply":true`))
	a := run.Data.Attributes
	if !a.AutoApply || !a.Permissions["can-apply"] || a.Permissions["can-force-execute"] {
		t.Errorf("write, -auto-approve: %+v", a)
	}
	// A queued run may be canceled, not confirmed or discarded.
	if !a.Actions["is-cancelable"] || a.Actions["is-confirmable"] || a.Actions["is-discardable"] || a.Actions["is-force-cancelable"] {
		t.Errorf("actions of a queued run: %v", a.Actions)
	}
	// Without auto-apply in the request, the workspace's setting applies.
	f.exec("UPDATE workspaces SET auto_apply = true WHERE id = $1", wsID)
	if !decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), `"refresh":true`)).Data.Attributes.AutoApply {
		t.Error("the workspace's auto-apply was not the default")
	}
	var requested, effective int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE (details->>'auto_apply_requested')::bool), count(*) FILTER (WHERE (details->>'auto_apply')::bool)
FROM audit_log WHERE action = 'run.create'`).Scan(&requested, &effective); err != nil || requested != 3 || effective != 2 {
		t.Errorf("audit: %d requested, %d effective, %v", requested, effective, err)
	}
}

func TestReadRun(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, _ := f.stateWorkspace("read")
	f.exec("UPDATE project_team_roles SET role = 'plan' WHERE team_id = 'team-dev'")
	run := decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, true, false), cliApply))
	f.exec("UPDATE project_team_roles SET role = 'read' WHERE team_id = 'team-dev'")
	path := "/api/v2/runs/" + run.Data.ID

	got := decodeRun(t, f.do(http.MethodGet, path+"?include=task_stages", f.dev, ""))
	for _, rel := range []string{"plan", "apply", "workspace", "configuration-version"} {
		if string(got.Data.Relationships[rel].Data) == "null" {
			t.Errorf("relationship %s is empty", rel)
		}
	}
	for _, rel := range []string{"task-stages", "policy-checks", "run-events"} {
		if string(got.Data.Relationships[rel].Data) != "[]" {
			t.Errorf("relationship %s = %s", rel, got.Data.Relationships[rel].Data)
		}
	}
	if string(got.Data.Relationships["cost-estimate"].Data) != "null" {
		t.Error("cost estimate is not empty")
	}
	inc := decodeRun(t, f.do(http.MethodGet, path+"?include=workspace,plan", f.dev, ""))
	if len(inc.Included) != 2 || inc.Included[0].Type != "workspaces" || inc.Included[1].Type != "plans" {
		t.Errorf("included: %+v", inc.Included)
	}
	if rec := f.do(http.MethodGet, path+"?include=created_by", f.dev, ""); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Invalid include parameter") {
		t.Errorf("unknown include: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodGet, path+"/run-events", f.dev, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Errorf("run events: %d %s", rec.Code, rec.Body)
	}
	for _, p := range []string{path, path + "/run-events"} {
		if c := f.do(http.MethodGet, p, f.outsider, "").Code; c != http.StatusNotFound {
			t.Errorf("outsider %s: %d", p, c)
		}
	}
	if rec := f.do(http.MethodGet, "/api/v2/organizations/example-org/runs/queue", f.dev, ""); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"data":[]`) || !strings.Contains(rec.Body.String(), `"total-pages":1`) {
		t.Errorf("queue: %d %s", rec.Code, rec.Body)
	}
	if c := f.do(http.MethodGet, "/api/v2/organizations/example-org/runs/queue", f.outsider, "").Code; c != http.StatusNotFound {
		t.Errorf("outsider queue: %d", c)
	}
}

// Run variables are sealed under the secrets key, bound to the run, and
// never shown: not in the database in the clear, the audit log or R-5.
func TestCreateRunVariables(t *testing.T) {
	f := newFixture(t)
	wsID, _ := f.stateWorkspace("write")
	cv := f.uploadedCV(wsID, false, false)
	q, err := queue.New(f.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	f.handler = NewHandler(f.app, Options{PublicURL: testPublicURL, Queue: q, Secrets: secrets})

	rec := f.createRun(f.dev, wsID, cv, cliApply+`,"variables":[{"key":"pw","value":"\"hunter2\""},{"key":"m","value":"{\n  a = 1\n}"}]`)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "hunter2") {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	runID := decodeRun(t, rec).Data.ID
	var sealed []byte
	var orgID string
	if err := f.admin.QueryRow(context.Background(), `SELECT r.variables_ciphertext, w.organization_id FROM runs r JOIN workspaces w ON w.id = r.workspace_id WHERE r.id = $1`, runID).Scan(&sealed, &orgID); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sealed), "hunter2") {
		t.Error("the value is stored in the clear")
	}
	vars, err := runvars.Open(context.Background(), secrets, orgID, wsID, runID, sealed)
	if err != nil || len(vars) != 2 || vars[0].Key != "m" || vars[1] != (runvars.Var{Key: "pw", Value: `"hunter2"`}) {
		t.Errorf("sealed variables = %+v, %v", vars, err)
	}
	var details string
	if err := f.admin.QueryRow(context.Background(), `SELECT details::text FROM audit_log WHERE action = 'run.create' AND target_id = $1`, runID).Scan(&details); err != nil ||
		strings.Contains(details, "hunter2") || !strings.Contains(details, `"variables": 2`) {
		t.Errorf("audit details %s, %v", details, err)
	}
	if rec := f.do(http.MethodGet, "/api/v2/runs/"+runID, f.dev, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "hunter2") {
		t.Errorf("R-5: %d %s", rec.Code, rec.Body)
	}
	// A run without variables stores none.
	cv2 := f.uploadedCV(wsID, true, false)
	rec = f.createRun(f.dev, wsID, cv2, `"variables":[]`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("no variables: %d %s", rec.Code, rec.Body)
	}
	var none []byte
	if err := f.admin.QueryRow(context.Background(), `SELECT variables_ciphertext FROM runs WHERE id = $1`, decodeRun(t, rec).Data.ID).Scan(&none); err != nil || none != nil {
		t.Errorf("variables of a run without them: %v, %v", none, err)
	}
}

// A confirmed saved plan waits for the workspace like a pending run: a new
// run does not take the workspace before it.
func TestNewRunWaitsBehindConfirmedSavedPlan(t *testing.T) {
	f := newFixture(t)
	wsID, _ := f.stateWorkspace("write")
	f.withExecutor()
	saved, savedCV := id.New("run"), f.uploadedCV(wsID, false, true)
	f.exec(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, save_plan, terraform_version, created_by)
VALUES ($1, $2, $3, 'confirmed', true, '1.17.1', 'system')`, saved, wsID, savedCV)
	rec := f.createRun(f.dev, wsID, f.uploadedCV(wsID, false, false), cliApply)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if got := decodeRun(t, rec).Data.Attributes.Status; got != "pending" {
		t.Errorf("new run is %s, want pending behind the saved plan", got)
	}
}

// A run cannot use an archived configuration version, whose archive is
// gone; R-3 shows the status.
func TestCreateRunArchivedConfig(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, _ := f.stateWorkspace("write")
	cvID := f.uploadedCV(wsID, false, false)
	f.exec(`UPDATE configuration_versions SET status = 'archived', object_key = NULL WHERE id = $1`, cvID)
	if rec := f.createRun(f.dev, wsID, cvID, cliApply); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "not uploaded") {
		t.Errorf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodGet, "/api/v2/configuration-versions/"+cvID, f.dev, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"archived"`) {
		t.Errorf("show: %d %s", rec.Code, rec.Body)
	}
}

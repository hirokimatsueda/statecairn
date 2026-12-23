package runnerapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runner"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
	"github.com/hirokimatsueda/statecairn/internal/runvars"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/wsvars"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// tokens authenticates "Bearer <token>" from a fixed table.
type tokens map[string]Identity

func (t tokens) Authenticate(r *http.Request) (Identity, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if id, found := t[tok]; ok && found {
		return id, nil
	}
	return Identity{}, ErrUnauthenticated
}

type fixture struct {
	t       *testing.T
	admin   *pgx.Conn
	app     *pgxpool.Pool
	s3      *fakeaws.S3
	store   *statestore.Store
	secrets *envelope.Envelope
	auth    tokens
	h       http.Handler
	org, ws string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(context.Background(), app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	dbtest.SeedTerraformVersions(t, admin, "1.17.1")
	kms := fakeaws.NewKMS()
	f := &fixture{t: t, admin: admin, app: app, s3: fakeaws.NewS3(), auth: tokens{}, org: boot.OrganizationID, ws: id.New("ws")}
	sealer, err := envelope.New(kms, fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	if f.secrets, err = envelope.New(kms, fakeaws.SecretsAliasARN); err != nil {
		t.Fatal(err)
	}
	if f.store, err = statestore.New(f.s3, sealer); err != nil {
		t.Fatal(err)
	}
	q, err := queue.New(app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		t.Fatal(err)
	}
	if f.h, err = NewHandler(app, Options{Auth: f.auth, Queue: q, States: f.store, Secrets: f.secrets}); err != nil {
		t.Fatal(err)
	}
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, f.ws, f.org, boot.ProjectID)
	return f
}

func (f *fixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

// run makes a run in status with a stored configuration and returns its
// ID and a token for phase.
func (f *fixture) run(status string, planOnly bool, phase runs.Phase) (runID, token string) {
	f.t.Helper()
	cv := id.New("cv")
	runID = id.New("run")
	f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, speculative, provisional, object_key, size_bytes, sha256, created_by)
VALUES ($1, $2, 'uploaded', $3, false, 'k', 1, decode(repeat('00', 32), 'hex'), 'system')`, cv, f.ws, planOnly)
	if err := f.store.Put(context.Background(), statestore.Object{Org: f.org, Workspace: f.ws, ID: cv, Kind: statestore.Config}, []byte("archive of "+cv)); err != nil {
		f.t.Fatal(err)
	}
	holds := !planOnly
	f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, plan_only, holds_workspace, terraform_version, created_by, started_at, target_addrs)
VALUES ($1, $2, $3, $4, $5, $6, '1.17.1', 'system', now(), '{terraform_data.a}')`, runID, f.ws, cv, status, planOnly, holds)
	planStatus, applyStatus := "running", "pending"
	if phase == runs.ApplyPhase {
		planStatus, applyStatus = "finished", "running"
	}
	f.sql(`INSERT INTO plans (id, run_id, status) VALUES ($1, $2, $3)`, id.New("plan"), runID, planStatus)
	f.sql(`INSERT INTO applies (id, run_id, status) VALUES ($1, $2, $3)`, id.New("apply"), runID, applyStatus)
	if holds {
		f.sql(`UPDATE workspaces SET current_run_id = $2, locked_by_kind = 'run', locked_by_id = $2, locked_at = now() WHERE id = $1`, f.ws, runID)
	}
	token = id.New("tok")
	f.auth[token] = Identity{RunID: runID, Phase: phase}
	return runID, token
}

func (f *fixture) do(method, path, token string, body []byte) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(method, Prefix+path, bytes.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, r)
	return rec
}

func TestJob(t *testing.T) {
	f := newFixture(t)
	runID, tok := f.run("planning", false, runs.PlanPhase)
	vars := []runvars.Var{{Key: "a", Value: `"x"`}}
	sealed, err := runvars.Seal(context.Background(), f.secrets, f.org, f.ws, runID, vars)
	if err != nil {
		t.Fatal(err)
	}
	f.sql(`UPDATE runs SET variables_ciphertext = $2, is_destroy = true WHERE id = $1`, runID, sealed)

	rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil)
	var j runner.Job
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil {
		t.Fatalf("job: %d %s", rec.Code, rec.Body)
	}
	want := sha256.Sum256([]byte("1.17.1")) // as dbtest.SeedTerraformVersions makes it
	if j.RunID != runID || j.Phase != "plan" || j.Speculative || !j.IsDestroy || !j.Refresh || len(j.Targets) != 1 ||
		j.Terraform.Version != "1.17.1" || j.Terraform.SHA256 != hex.EncodeToString(want[:]) || !strings.HasPrefix(j.Terraform.DownloadURL, "https://") ||
		len(j.Variables) != 1 || j.Variables[0] != (runner.Variable{Key: "a", Value: `"x"`}) || j.WorkingDirectory != "" ||
		!j.ProviderLockRequired {
		t.Errorf("job = %+v", j)
	}
	// The workspace's lock file setting is read when the job is.
	f.sql(`UPDATE workspaces SET provider_lock_required = false WHERE id = $1`, f.ws)
	rec = f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil)
	if j = (runner.Job{}); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil || j.ProviderLockRequired {
		t.Errorf("job: %d %+v", rec.Code, j)
	}
	// The configuration version's working directory reaches the runner.
	f.sql(`UPDATE configuration_versions SET working_directory = 'envs/prod' WHERE id = (SELECT configuration_version_id FROM runs WHERE id = $1)`, runID)
	rec = f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil)
	if j = (runner.Job{}); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil || j.WorkingDirectory != "envs/prod" {
		t.Errorf("job: %d %+v", rec.Code, j)
	}
	// The table refuses paths that are not clean and relative.
	for _, wd := range []string{"../x", "/x", "x/", "x//y", "x/./y", "x/..", ".", `x\y`} {
		if _, err := f.admin.Exec(context.Background(), `UPDATE configuration_versions SET working_directory = $1`, wd); err == nil {
			t.Errorf("working directory %q accepted", wd)
		}
	}
	if rec := f.do(http.MethodGet, "/job?os_arch=windows_amd64", tok, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("bad os_arch: %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_arm64", tok, nil); rec.Code != http.StatusConflict {
		t.Errorf("unregistered platform: %d %s", rec.Code, rec.Body)
	}
}

// The job carries the workspace's Terraform variables for the plan and
// its environment variables for both phases, opened.
func TestJobWorkspaceVariables(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	add := func(key, category, value string, hcl bool) {
		t.Helper()
		varID := id.New("var")
		sealed, err := wsvars.Seal(ctx, f.secrets, f.org, f.ws, varID, value)
		if err != nil {
			t.Fatal(err)
		}
		f.sql(`INSERT INTO variables (id, workspace_id, key, category, hcl, value_ciphertext) VALUES ($1, $2, $3, $4, $5, $6)`, varID, f.ws, key, category, hcl, sealed)
	}
	add("region", "terraform", "ap-northeast-1", false)
	add("tags", "terraform", "{ a = 1 }", true)
	add("GREETING", "env", "hi", false)
	// A row stored before its name was forbidden is not passed.
	add("AWS_SECRET_KEY", "env", "static", false)

	runID, tok := f.run("planning", false, runs.PlanPhase)
	var j runner.Job
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil {
		t.Fatalf("plan job: %d %s", rec.Code, rec.Body)
	}
	wantVars := []runner.WorkspaceVariable{{Key: "region", Value: "ap-northeast-1"}, {Key: "tags", Value: "{ a = 1 }", HCL: true}}
	if !slices.Equal(j.WorkspaceVariables, wantVars) || !slices.Equal(j.Env, []runner.Variable{{Key: "GREETING", Value: "hi"}}) {
		t.Errorf("plan job: %+v %+v", j.WorkspaceVariables, j.Env)
	}
	var details string
	if err := f.admin.QueryRow(ctx, `SELECT details::text FROM audit_log WHERE action = 'run.job_read' ORDER BY id DESC LIMIT 1`).Scan(&details); err != nil ||
		!strings.Contains(details, `"env": 1`) || !strings.Contains(details, `"workspace_variables": 2`) || strings.Contains(details, "ap-northeast-1") {
		t.Errorf("audit details %s, %v", details, err)
	}

	// The apply's plan file carries the Terraform variables; a provider
	// may still need the environment: the one the run planned with, not
	// the workspace's now.
	f.sql(`DELETE FROM variables WHERE key = 'GREETING'`)
	add("GREETING", "env", "changed after the approval", false)
	add("AWS_ENDPOINT_URL", "env", "https://elsewhere.example.com", false)
	// The plan's job read again gets what was recorded.
	j = runner.Job{}
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil ||
		!slices.Equal(j.Env, []runner.Variable{{Key: "GREETING", Value: "hi"}}) {
		t.Errorf("plan job again: %d %+v", rec.Code, j.Env)
	}
	f.sql(`UPDATE runs SET status = 'applying' WHERE id = $1`, runID)
	f.sql(`UPDATE plans SET status = 'finished' WHERE run_id = $1`, runID)
	f.sql(`UPDATE applies SET status = 'running' WHERE run_id = $1`, runID)
	tok = id.New("tok")
	f.auth[tok] = Identity{RunID: runID, Phase: runs.ApplyPhase}
	j = runner.Job{}
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil {
		t.Fatalf("apply job: %d %s", rec.Code, rec.Body)
	}
	if len(j.WorkspaceVariables) != 0 || !slices.Equal(j.Env, []runner.Variable{{Key: "GREETING", Value: "hi"}}) {
		t.Errorf("apply job: %+v %+v", j.WorkspaceVariables, j.Env)
	}
	var sealed []byte
	if err := f.admin.QueryRow(ctx, `SELECT env_ciphertext FROM runs WHERE id = $1`, runID).Scan(&sealed); err != nil || bytes.Contains(sealed, []byte("hi")) {
		t.Errorf("recorded environment: %v", err)
	}

	// An apply whose plan recorded nothing (planned before the column
	// existed) does not guess.
	f.sql(`UPDATE runs SET env_recorded = false, env_ciphertext = NULL WHERE id = $1`, runID)
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil); rec.Code != http.StatusConflict {
		t.Errorf("unrecorded apply: %d %s", rec.Code, rec.Body)
	}
	f.sql(`UPDATE runs SET env_recorded = true, env_ciphertext = $2 WHERE id = $1`, runID, sealed)

	// Without the secrets key the variables cannot be opened.
	q, err := queue.New(f.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		t.Fatal(err)
	}
	if f.h, err = NewHandler(f.app, Options{Auth: f.auth, Queue: q, States: f.store}); err != nil {
		t.Fatal(err)
	}
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil); rec.Code != http.StatusConflict {
		t.Errorf("without the secrets key: %d %s", rec.Code, rec.Body)
	}
}

func TestAuthentication(t *testing.T) {
	f := newFixture(t)
	runID, _ := f.run("planning", false, runs.PlanPhase)
	if rec := f.do(http.MethodGet, "/config", "", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("no token: %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/config", "wrong", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", rec.Code)
	}
	// A token for the apply of a run that is planning.
	f.auth["apply-early"] = Identity{RunID: runID, Phase: runs.ApplyPhase}
	if rec := f.do(http.MethodGet, "/config", "apply-early", nil); rec.Code != http.StatusConflict {
		t.Errorf("wrong phase: %d", rec.Code)
	}
	f.auth["gone"] = Identity{RunID: "run-unknown", Phase: runs.PlanPhase}
	if rec := f.do(http.MethodGet, "/config", "gone", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown run: %d", rec.Code)
	}
}

func TestConfigAndState(t *testing.T) {
	f := newFixture(t)
	_, tok := f.run("planning", false, runs.PlanPhase)
	if rec := f.do(http.MethodGet, "/config", tok, nil); rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "archive of cv-") {
		t.Errorf("config: %d %q", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodGet, "/state", tok, nil); rec.Code != http.StatusNoContent {
		t.Errorf("no state: %d", rec.Code)
	}
	sv := id.New("sv")
	f.sql(`INSERT INTO state_versions (id, workspace_id, serial, md5, status, created_by, finalized_at) VALUES ($1, $2, 1, decode(repeat('00', 16), 'hex'), 'finalized', 'system', now())`, sv, f.ws)
	f.sql(`UPDATE workspaces SET current_state_version_id = $2 WHERE id = $1`, f.ws, sv)
	if err := f.store.Put(context.Background(), statestore.Object{Org: f.org, Workspace: f.ws, ID: sv, Kind: statestore.State}, []byte(`{"serial":1}`)); err != nil {
		t.Fatal(err)
	}
	if rec := f.do(http.MethodGet, "/state", tok, nil); rec.Code != http.StatusOK || rec.Body.String() != `{"serial":1}` {
		t.Errorf("state: %d %q", rec.Code, rec.Body)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'state_version.download' AND principal_id = 'runner'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("download audited %d times, %v", n, err)
	}
}

// Each endpoint answers only the phase that needs it (T-1).
func TestPhaseLimits(t *testing.T) {
	f := newFixture(t)
	planRun, planTok := f.run("planning", false, runs.PlanPhase)
	state := []byte(`{"state":"e30=","json_state":"e30="}`)
	if rec := f.do(http.MethodPost, "/state", planTok, state); rec.Code != http.StatusNotFound {
		t.Errorf("plan writes State: %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/plan-file", planTok, nil); rec.Code != http.StatusNotFound {
		t.Errorf("plan reads the plan file: %d", rec.Code)
	}
	// A speculative plan keeps no artifacts.
	// One run holds the workspace at a time: end the first.
	f.sql(`UPDATE runs SET status = 'errored', holds_workspace = false WHERE id = $1`, planRun)
	f.sql(`UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL`)
	specRun, specTok := f.run("planning", true, runs.PlanPhase)
	if rec := f.do(http.MethodPut, "/plan-file", specTok, []byte("plan")); rec.Code != http.StatusNotFound {
		t.Errorf("speculative plan stores a plan file: %d", rec.Code)
	}
	// So does a plan-only run on a version that is not speculative (a
	// push's, started in the UI): the run decides, not its version.
	f.sql(`UPDATE configuration_versions SET speculative = false WHERE id = (SELECT configuration_version_id FROM runs WHERE id = $1)`, specRun)
	var j runner.Job
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", specTok, nil); rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &j) != nil || !j.Speculative {
		t.Errorf("plan-only run's job: %d %+v", rec.Code, j)
	}
	if rec := f.do(http.MethodPut, "/plan-file", specTok, []byte("plan")); rec.Code != http.StatusNotFound {
		t.Errorf("plan-only run on a version that is not speculative stores a plan file: %d", rec.Code)
	}
	_, applyTok := f.run("applying", false, runs.ApplyPhase)
	if rec := f.do(http.MethodPut, "/plan-file", applyTok, []byte("plan")); rec.Code != http.StatusNotFound {
		t.Errorf("apply stores a plan file: %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/result", applyTok, []byte(`{"succeeded":true,"has_changes":true}`)); rec.Code != http.StatusBadRequest {
		t.Errorf("apply reports changes: %d", rec.Code)
	}
}

func TestPlanArtifacts(t *testing.T) {
	f := newFixture(t)
	runID, tok := f.run("planning", false, runs.PlanPhase)
	if rec := f.do(http.MethodPut, "/plan-file", tok, []byte("PLANFILE")); rec.Code != http.StatusNoContent {
		t.Fatalf("plan file: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPut, "/plan-json", tok, []byte(`{"plan":true}`)); rec.Code != http.StatusNoContent {
		t.Fatalf("plan json: %d %s", rec.Code, rec.Body)
	}
	var file, doc bool
	if err := f.admin.QueryRow(context.Background(), `SELECT has_plan_file, has_plan_json FROM plans WHERE run_id = $1`, runID).Scan(&file, &doc); err != nil || !file || !doc {
		t.Errorf("flags %v %v, %v", file, doc, err)
	}
	for key, body := range f.s3.Objects() {
		if strings.HasPrefix(key, "plan/") && bytes.Contains(body, []byte("PLANFILE")) {
			t.Errorf("%s holds plaintext", key)
		}
	}
	// The apply reads the plan file back.
	f.sql(`UPDATE runs SET status = 'applying' WHERE id = $1`, runID)
	f.auth["apply"] = Identity{RunID: runID, Phase: runs.ApplyPhase}
	if rec := f.do(http.MethodGet, "/plan-file", "apply", nil); rec.Code != http.StatusOK || rec.Body.String() != "PLANFILE" {
		t.Errorf("plan file: %d %q", rec.Code, rec.Body)
	}
}

// A plan's summary is taken from any plan, speculative ones included, and
// checked: the runner runs the configuration's code.
func TestPlanSummary(t *testing.T) {
	f := newFixture(t)
	runID, tok := f.run("planning", true, runs.PlanPhase)
	body := `{"additions":1,"changes":0,"destructions":2,"imports":0,"omitted":0,
"resources":[{"address":"aws_s3_bucket.logs[\"a b\"]","action":"replace"},{"address":"aws_iam_role.x","action":"delete"}]}`
	if rec := f.do(http.MethodPut, "/plan-summary", tok, []byte(body)); rec.Code != http.StatusNoContent {
		t.Fatalf("summary: %d %s", rec.Code, rec.Body)
	}
	var add, destroy int
	var list string
	if err := f.admin.QueryRow(context.Background(), `SELECT resource_additions, resource_destructions, resource_list::text FROM plans WHERE run_id = $1`, runID).
		Scan(&add, &destroy, &list); err != nil || add != 1 || destroy != 2 || !strings.Contains(list, `aws_iam_role.x`) {
		t.Errorf("recorded %d %d %s, %v", add, destroy, list, err)
	}

	for name, b := range map[string]string{
		"negative count":   `{"additions":-1,"resources":[]}`,
		"unknown action":   `{"resources":[{"address":"a.b","action":"explode"}]}`,
		"empty address":    `{"resources":[{"address":"","action":"create"}]}`,
		"control in name":  `{"resources":[{"address":"a.b\u001b[31m","action":"create"}]}`,
		"unknown field":    `{"resources":[],"values":{"password":"x"}}`,
		"not JSON":         `nope`,
		"unknown in entry": `{"resources":[{"address":"a.b","action":"create","after":{"x":1}}]}`,
	} {
		if rec := f.do(http.MethodPut, "/plan-summary", tok, []byte(b)); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	// Not after the plan, and not from the apply.
	f.sql(`UPDATE runs SET status = 'planned_and_finished' WHERE id = $1`, runID)
	if rec := f.do(http.MethodPut, "/plan-summary", tok, []byte(body)); rec.Code != http.StatusConflict {
		t.Errorf("after the plan: %d", rec.Code)
	}
	_, applyTok := f.run("applying", false, runs.ApplyPhase)
	if rec := f.do(http.MethodPut, "/plan-summary", applyTok, []byte(body)); rec.Code != http.StatusNotFound {
		t.Errorf("apply: %d", rec.Code)
	}
}

func TestLogsHeartbeatResult(t *testing.T) {
	f := newFixture(t)
	runID, tok := f.run("planning", false, runs.PlanPhase)
	if rec := f.do(http.MethodPost, "/logs?seq=0", tok, []byte("line\n")); rec.Code != http.StatusNoContent {
		t.Errorf("log: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPost, "/logs?seq=0", tok, []byte("line\n")); rec.Code != http.StatusNoContent {
		t.Errorf("log again: %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/logs?seq=2", tok, []byte("gap\n")); rec.Code != http.StatusConflict {
		t.Errorf("log gap: %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/logs?seq=x", tok, []byte("x")); rec.Code != http.StatusBadRequest {
		t.Errorf("bad seq: %d", rec.Code)
	}

	rec := f.do(http.MethodPost, "/heartbeat", tok, nil)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"cancel":false}` {
		t.Errorf("heartbeat: %d %s", rec.Code, rec.Body)
	}
	f.sql(`UPDATE runs SET cancel_requested_at = now() WHERE id = $1`, runID)
	if rec := f.do(http.MethodPost, "/heartbeat", tok, nil); strings.TrimSpace(rec.Body.String()) != `{"cancel":true}` {
		t.Errorf("heartbeat after cancel: %s", rec.Body)
	}
	var beat *time.Time
	if err := f.admin.QueryRow(context.Background(), `SELECT last_heartbeat_at FROM runs WHERE id = $1`, runID).Scan(&beat); err != nil || beat == nil {
		t.Errorf("last heartbeat %v, %v", beat, err)
	}
	f.sql(`UPDATE runs SET cancel_requested_at = NULL WHERE id = $1`, runID)

	for _, bad := range []string{`{"succeeded":false}`, `{"succeeded":false,"reason":"Bad Reason"}`, `{"succeeded":true,"reason":"x"}`, `not json`} {
		if rec := f.do(http.MethodPost, "/result", tok, []byte(bad)); rec.Code != http.StatusBadRequest {
			t.Errorf("result %s: %d", bad, rec.Code)
		}
	}
	if rec := f.do(http.MethodPost, "/result", tok, []byte(`{"succeeded":true,"has_changes":true}`)); rec.Code != http.StatusNoContent {
		t.Fatalf("result: %d %s", rec.Code, rec.Body)
	}
	var status string
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM runs WHERE id = $1`, runID).Scan(&status); err != nil || status != "planned" {
		t.Errorf("status %q, %v", status, err)
	}
	// The run left the phase: the token no longer works for it.
	if rec := f.do(http.MethodPost, "/result", tok, []byte(`{"succeeded":true}`)); rec.Code != http.StatusConflict {
		t.Errorf("second result: %d", rec.Code)
	}
}

func TestPutState(t *testing.T) {
	f := newFixture(t)
	_, tok := f.run("applying", false, runs.ApplyPhase)
	body := func(state, doc string) []byte {
		b, _ := json.Marshal(stateBody{State: base64.StdEncoding.EncodeToString([]byte(state)), JSONState: base64.StdEncoding.EncodeToString([]byte(doc))})
		return b
	}
	const doc = `{"format_version":"1.0","values":{"outputs":{},"root_module":{}}}`
	if rec := f.do(http.MethodPost, "/state", tok, body(`{"serial":2,"lineage":"l"}`, doc)); rec.Code != http.StatusNoContent {
		t.Fatalf("state: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPost, "/state", tok, body(`{"serial":2,"lineage":"l"}`, doc)); rec.Code != http.StatusConflict {
		t.Errorf("same serial: %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/state", tok, body(`not json`, doc)); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("invalid state: %d", rec.Code)
	}
	if rec := f.do(http.MethodPost, "/state", tok, []byte(`{"state":"%%%"}`)); rec.Code != http.StatusBadRequest {
		t.Errorf("bad base64: %d", rec.Code)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM state_versions WHERE workspace_id = $1`, f.ws).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d state versions, %v", n, err)
	}
}

// brokenAuth cannot check credentials, as when the Kubernetes API does not
// answer.
type brokenAuth struct{}

func (brokenAuth) Authenticate(*http.Request) (Identity, error) {
	return Identity{}, errors.New("kube: status 500 InternalError")
}

// Credentials that cannot be checked are not called invalid: 503, so that
// the runner tries again.
func TestAuthenticationUnavailable(t *testing.T) {
	f := newFixture(t)
	q, err := queue.New(f.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		t.Fatal(err)
	}
	if f.h, err = NewHandler(f.app, Options{Auth: brokenAuth{}, Queue: q, States: f.store}); err != nil {
		t.Fatal(err)
	}
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", "anything", nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status %d", rec.Code)
	}
}

// Requests that carry whole objects are limited per run and in all.
func TestHeavyLimits(t *testing.T) {
	l := newLimiter()
	for i := 0; i < maxHeavyPerRun; i++ {
		if !l.acquire("run-a") {
			t.Fatalf("acquire %d refused", i)
		}
	}
	if l.acquire("run-a") {
		t.Error("a run went past its limit")
	}
	n := maxHeavyPerRun
	for i := 0; n < maxHeavy; i++ {
		if !l.acquire(fmt.Sprintf("run-%d", i)) {
			t.Fatalf("acquire for run-%d refused at %d", i, n)
		}
		n++
	}
	if l.acquire("run-z") {
		t.Error("the process went past its limit")
	}
	l.release("run-a")
	if !l.acquire("run-z") {
		t.Error("a released slot was not reused")
	}

	// Through the handler: busy is 503 with Retry-After.
	f := newFixture(t)
	_, tok := f.run("planning", false, runs.PlanPhase)
	runID := f.auth[tok].RunID
	inner := &handler{limits: newLimiter()}
	for i := 0; i < maxHeavyPerRun; i++ {
		inner.limits.acquire(runID)
	}
	rec := httptest.NewRecorder()
	inner.heavy(func(http.ResponseWriter, *http.Request, *call) { t.Error("ran while busy") })(rec, httptest.NewRequest(http.MethodGet, "/", nil), &call{Identity: Identity{RunID: runID}})
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Errorf("busy: %d %v", rec.Code, rec.Header())
	}
}

// An artifact whose body arrives after the plan ended is not recorded, and
// the object is removed when nothing records it.
func TestLateArtifact(t *testing.T) {
	f := newFixture(t)
	runID, tok := f.run("planning", false, runs.PlanPhase)
	f.sql(`UPDATE runs SET status = 'planned' WHERE id = $1`, runID)
	// The phase is checked when the request starts; simulate the end of
	// the phase while the body is read by calling the handler directly.
	c := &call{Identity: f.auth[tok]}
	if err := f.admin.QueryRow(context.Background(), `SELECT w.organization_id, r.workspace_id, p.id FROM runs r JOIN workspaces w ON w.id = r.workspace_id JOIN plans p ON p.run_id = r.id WHERE r.id = $1`, runID).
		Scan(&c.org, &c.ws, &c.planID); err != nil {
		t.Fatal(err)
	}
	inner := &handler{db: f.app, o: Options{States: f.store}, limits: newLimiter()}
	rec := httptest.NewRecorder()
	inner.putArtifact(statestore.PlanFile)(rec, httptest.NewRequest(http.MethodPut, "/", strings.NewReader("LATE")), c)
	if rec.Code != http.StatusConflict {
		t.Errorf("late artifact: %d", rec.Code)
	}
	var has bool
	if err := f.admin.QueryRow(context.Background(), `SELECT has_plan_file FROM plans WHERE id = $1`, c.planID).Scan(&has); err != nil || has {
		t.Errorf("recorded: %v, %v", has, err)
	}
	for key := range f.s3.Objects() {
		if strings.HasPrefix(key, "plan/") {
			t.Errorf("object left: %s", key)
		}
	}
}

// The audit log names the runner Pod, and records the job (with its
// variables) and configuration reads.
func TestRunnerAudit(t *testing.T) {
	f := newFixture(t)
	runID, tok := f.run("planning", false, runs.PlanPhase)
	id := f.auth[tok]
	id.Pod = "pod-1/uid-1"
	f.auth[tok] = id
	if rec := f.do(http.MethodGet, "/job?os_arch=linux_amd64", tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("job: %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, "/config", tok, nil); rec.Code != http.StatusOK {
		t.Fatalf("config: %d", rec.Code)
	}
	for _, action := range []string{"run.job_read", "configuration_version.download"} {
		var pod, run string
		if err := f.admin.QueryRow(context.Background(), `SELECT details->>'pod', details->>'run_id' FROM audit_log WHERE action = $1 AND principal_id = 'runner'`, action).Scan(&pod, &run); err != nil || pod != "pod-1/uid-1" || run != runID {
			t.Errorf("%s: pod %q run %q, %v", action, pod, run, err)
		}
	}
}

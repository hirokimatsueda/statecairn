// Package runnerapi is the API runners talk to, /internal/runner/v1.
// It is served on its own listener, never
// with the CLI-facing API. Every request is for the run and phase its
// credentials name; each endpoint is limited to the phase that needs it
// (threat-model T-1): State is written only in applies, plan artifacts
// only in plans of runs that are not speculative.
package runnerapi

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/idtoken"
	"github.com/hirokimatsueda/statecairn/internal/logs"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runner"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runstate"
	"github.com/hirokimatsueda/statecairn/internal/runvars"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/toolversions"
	"github.com/hirokimatsueda/statecairn/internal/wsvars"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Prefix is where the API is served.
const Prefix = "/internal/runner/v1"

// Principal is the audit log's principal for runners; the run and the
// phase are in the details.
const Principal = "runner"

// Identity is what a runner's credentials name.
type Identity struct {
	RunID string
	Phase runs.Phase
	// Pod is the runner Pod as name/UID, for the audit log; empty when the
	// authenticator has none (the test executor).
	Pod string
}

// ErrUnauthenticated is returned by an Authenticator for credentials it
// does not accept.
var ErrUnauthenticated = errors.New("runnerapi: unauthenticated")

// Authenticator finds the run and phase a request's credentials are for:
// TokenReview of a projected ServiceAccount token in production,
// a per-job token in the test executor.
type Authenticator interface {
	Authenticate(r *http.Request) (Identity, error)
}

// ModuleTokens makes the tokens git clones module repositories with
// (*githubapp.App).
type ModuleTokens interface {
	ContentsReadToken(ctx context.Context, installation int64, ids []int64) (string, time.Time, error)
}

// Tokens issues the tokens runs exchange for Google Cloud credentials
// (*idtoken.Issuer).
type Tokens interface {
	Issue(ctx context.Context, c idtoken.Claims) (idtoken.Token, error)
}

// Options configure the handler. All are required but Secrets,
// ModuleTokens and Tokens.
type Options struct {
	// Tokens signs Google Cloud tokens; nil: runs of workspaces with
	// Google Cloud settings fail (409 at /gcp-credentials).
	Tokens  Tokens
	Auth    Authenticator
	Queue   *queue.Queue
	States  *statestore.Store
	Secrets *envelope.Envelope // nil: runs with variables fail at /job
	// ModuleTokens is the GitHub App; nil: no git credentials are given.
	ModuleTokens ModuleTokens
	Logger       *slog.Logger
}

// Bounds of request bodies.
const (
	maxResult = 4 << 10
	// A State and its JSON form, base64 in one JSON document.
	maxState = 2*statestore.MaxObject*4/3 + 4<<10
)

var (
	osArchPattern = regexp.MustCompile(`^linux_(amd64|arm64)$`)
	reasonPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

type handler struct {
	db     *pgxpool.Pool
	o      Options
	limits *limiter
}

// NewHandler returns the runner API.
func NewHandler(db *pgxpool.Pool, o Options) (http.Handler, error) {
	if db == nil || o.Auth == nil || o.Queue == nil || o.States == nil {
		return nil, errors.New("runnerapi: a database, an authenticator, a queue and state storage are required")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	h := &handler{db: db, o: o, limits: newLimiter()}
	mux := http.NewServeMux()
	for pattern, f := range map[string]func(http.ResponseWriter, *http.Request, *call){
		"GET " + Prefix + "/job":             h.job,
		"GET " + Prefix + "/git-credentials": h.gitCredentials,
		"GET " + Prefix + "/gcp-credentials": h.gcpCredentials,
		"GET " + Prefix + "/config":          h.heavy(h.config),
		"GET " + Prefix + "/state":           h.heavy(h.state),
		"GET " + Prefix + "/plan-file":       h.heavy(h.getPlanFile),
		"POST " + Prefix + "/logs":           h.appendLog,
		"POST " + Prefix + "/heartbeat":      h.heartbeat,
		"PUT " + Prefix + "/plan-file":       h.heavy(h.putArtifact(statestore.PlanFile)),
		"PUT " + Prefix + "/plan-json":       h.heavy(h.putArtifact(statestore.PlanJSON)),
		"PUT " + Prefix + "/plan-summary":    h.putSummary,
		"POST " + Prefix + "/state":          h.heavy(h.putState),
		"POST " + Prefix + "/result":         h.result,
	} {
		mux.Handle(pattern, h.authenticated(f))
	}
	return mux, nil
}

// call is an authenticated request's run.
type call struct {
	Identity
	org, ws, cv, planID, applyID string
	terraformVersion             string
	planOnly                     bool
}

// errorStatus answers with a status and a short message that holds no
// value from the request.
func errorStatus(w http.ResponseWriter, status int, msg string) {
	http.Error(w, msg, status)
}

// authenticated finds the caller's run and checks that it is in the
// caller's phase. Anything else is 404 (or 401 without credentials), so
// that nothing about other runs is told.
func (h *handler) authenticated(f func(http.ResponseWriter, *http.Request, *call)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := h.o.Auth.Authenticate(r)
		if errors.Is(err, ErrUnauthenticated) {
			errorStatus(w, http.StatusUnauthorized, "unauthenticated")
			return
		} else if err != nil {
			// The credentials could not be checked (the Kubernetes API did
			// not answer); the runner may try again.
			h.o.Logger.ErrorContext(r.Context(), "authenticating a runner failed", "err", err)
			errorStatus(w, http.StatusServiceUnavailable, "authentication is unavailable")
			return
		}
		c := &call{Identity: id}
		var status string
		err = h.db.QueryRow(r.Context(), `SELECT w.organization_id, r.workspace_id, r.configuration_version_id, p.id, a.id, r.terraform_version, r.plan_only, r.status
FROM runs r JOIN workspaces w ON w.id = r.workspace_id JOIN plans p ON p.run_id = r.id JOIN applies a ON a.run_id = r.id
WHERE r.id = $1`, id.RunID).Scan(&c.org, &c.ws, &c.cv, &c.planID, &c.applyID, &c.terraformVersion, &c.planOnly, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			errorStatus(w, http.StatusNotFound, "not found")
			return
		} else if err != nil {
			h.internal(w, r, err)
			return
		}
		want := runs.Planning
		if id.Phase == runs.ApplyPhase {
			want = runs.Applying
		}
		if runs.Status(status) != want {
			errorStatus(w, http.StatusConflict, "the run is not in this phase")
			return
		}
		f(w, r, c)
	})
}

func (h *handler) internal(w http.ResponseWriter, r *http.Request, err error) {
	h.o.Logger.ErrorContext(r.Context(), "runner API request failed", "path", r.URL.Path, "err", err)
	errorStatus(w, http.StatusInternalServerError, "internal error")
}

func (h *handler) audit(ctx context.Context, c *call, action, targetType, targetID string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	details["run_id"], details["phase"] = c.RunID, string(c.Phase)
	if c.Pod != "" {
		details["pod"] = c.Pod
	}
	return audit.Record(ctx, h.db, audit.Entry{OrganizationID: c.org, PrincipalID: Principal, Action: action,
		TargetType: targetType, TargetID: targetID, Outcome: audit.Success, Details: details})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeBytes(w http.ResponseWriter, b []byte) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	_, _ = w.Write(b)
}

// job serves GET /job?os_arch=…: what the runner needs to do its phase.
func (h *handler) job(w http.ResponseWriter, r *http.Request, c *call) {
	ctx := r.Context()
	osArch := r.URL.Query().Get("os_arch")
	if !osArchPattern.MatchString(osArch) {
		errorStatus(w, http.StatusBadRequest, "os_arch must be linux_amd64 or linux_arm64")
		return
	}
	j := runner.Job{RunID: c.RunID, Phase: string(c.Phase), Speculative: c.planOnly}
	var sealed []byte
	// The lock file setting is read as it is now, for both phases.
	err := h.db.QueryRow(ctx, `SELECT r.is_destroy, r.refresh, r.refresh_only, r.target_addrs, r.replace_addrs, r.variables_ciphertext, cv.working_directory, w.provider_lock_required
FROM runs r JOIN configuration_versions cv ON cv.id = r.configuration_version_id JOIN workspaces w ON w.id = r.workspace_id WHERE r.id = $1`, c.RunID).
		Scan(&j.IsDestroy, &j.Refresh, &j.RefreshOnly, &j.Targets, &j.Replaces, &sealed, &j.WorkingDirectory, &j.ProviderLockRequired)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	var sum []byte
	err = h.db.QueryRow(ctx, `SELECT download_url, sha256 FROM tool_versions WHERE tool = $1 AND version = $2 AND os_arch = $3 AND enabled`,
		toolversions.Terraform, c.terraformVersion, osArch).Scan(&j.Terraform.DownloadURL, &sum)
	if errors.Is(err, pgx.ErrNoRows) {
		errorStatus(w, http.StatusConflict, "terraform "+c.terraformVersion+" is not registered for "+osArch)
		return
	} else if err != nil {
		h.internal(w, r, err)
		return
	}
	j.Terraform.Version, j.Terraform.SHA256 = c.terraformVersion, hex.EncodeToString(sum)
	// Variables are for the plan; the apply's plan file carries them.
	if sealed != nil && c.Phase == runs.PlanPhase {
		if h.o.Secrets == nil {
			errorStatus(w, http.StatusConflict, "the run has variables but the secrets key is not configured")
			return
		}
		vars, err := runvars.Open(ctx, h.o.Secrets, c.org, c.ws, c.RunID, sealed)
		if err != nil {
			h.internal(w, r, err)
			return
		}
		for _, v := range vars {
			j.Variables = append(j.Variables, runner.Variable{Key: v.Key, Value: v.Value})
		}
	}
	if err := h.workspaceVariables(ctx, c, &j); err != nil {
		var se *statusError
		if errors.As(err, &se) {
			errorStatus(w, se.status, se.msg)
		} else {
			h.internal(w, r, err)
		}
		return
	}
	// The job hands out the decrypted variables.
	if err := h.audit(ctx, c, "run.job_read", "run", c.RunID, map[string]any{"variables": len(j.Variables),
		"workspace_variables": len(j.WorkspaceVariables), "env": len(j.Env), "os_arch": osArch}); err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, j)
}

// gitCredentials serves GET /git-credentials: for each installation with
// module repositories registered for the run's organization, a token that
// may only read those repositories. Both phases run
// terraform init. Without registered repositories, or without the App,
// the list is empty and nothing is audited. The tokens are the main App's,
// so only its installations are taken.
func (h *handler) gitCredentials(w http.ResponseWriter, r *http.Request, c *call) {
	ctx := r.Context()
	type installation struct {
		id    int64
		owner string
		repos []int64
	}
	rows, err := h.db.Query(ctx, `SELECT m.installation_id, i.account_login, array_agg(m.repo_id ORDER BY m.repo_id)
FROM module_repositories m JOIN github_installations i ON i.installation_id = m.installation_id
WHERE m.organization_id = $1 AND i.app IS NULL GROUP BY 1, 2 ORDER BY 1`, c.org)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	insts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (installation, error) {
		var i installation
		return i, row.Scan(&i.id, &i.owner, &i.repos)
	})
	if err != nil {
		h.internal(w, r, err)
		return
	}
	creds := []runner.GitCredential{}
	if len(insts) == 0 {
		writeJSON(w, creds)
		return
	}
	if h.o.ModuleTokens == nil {
		h.o.Logger.WarnContext(ctx, "module repositories are registered but the GitHub App is not configured; runs get no git credentials",
			"organization_id", c.org)
		writeJSON(w, creds)
		return
	}
	var ids []int64
	repos := 0
	for _, i := range insts {
		token, exp, err := h.o.ModuleTokens.ContentsReadToken(ctx, i.id, i.repos)
		if err != nil {
			h.o.Logger.ErrorContext(ctx, "creating a token for module repositories failed", "installation_id", i.id, "err", err)
			errorStatus(w, http.StatusBadGateway, "GitHub did not give a token")
			return
		}
		creds = append(creds, runner.GitCredential{Owner: i.owner, Token: token, ExpiresAt: exp})
		ids = append(ids, i.id)
		repos += len(i.repos)
	}
	// The tokens are handed out; their values are not recorded.
	if err := h.audit(ctx, c, "github.module_token", "run", c.RunID, map[string]any{"installation_ids": ids, "repositories": repos}); err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, creds)
}

// config serves GET /config: the configuration version's archive.
func (h *handler) config(w http.ResponseWriter, r *http.Request, c *call) {
	b, err := h.o.States.Get(r.Context(), statestore.Object{Org: c.org, Workspace: c.ws, ID: c.cv, Kind: statestore.Config})
	if err != nil {
		h.internal(w, r, err)
		return
	}
	if err := h.audit(r.Context(), c, "configuration_version.download", "configuration_version", c.cv, nil); err != nil {
		h.internal(w, r, err)
		return
	}
	writeBytes(w, b)
}

// state serves GET /state: the workspace's current State, or 204.
func (h *handler) state(w http.ResponseWriter, r *http.Request, c *call) {
	ctx := r.Context()
	var svID *string
	if err := h.db.QueryRow(ctx, `SELECT current_state_version_id FROM workspaces WHERE id = $1`, c.ws).Scan(&svID); err != nil {
		h.internal(w, r, err)
		return
	}
	if svID == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	b, err := h.o.States.Get(ctx, statestore.Object{Org: c.org, Workspace: c.ws, ID: *svID, Kind: statestore.State})
	if err != nil {
		h.internal(w, r, err)
		return
	}
	if err := h.audit(ctx, c, "state_version.download", "state_version", *svID, map[string]any{"workspace_id": c.ws}); err != nil {
		h.internal(w, r, err)
		return
	}
	writeBytes(w, b)
}

// getPlanFile serves GET /plan-file to the apply.
func (h *handler) getPlanFile(w http.ResponseWriter, r *http.Request, c *call) {
	ctx := r.Context()
	if c.Phase != runs.ApplyPhase {
		errorStatus(w, http.StatusNotFound, "not found")
		return
	}
	var has bool
	if err := h.db.QueryRow(ctx, `SELECT has_plan_file FROM plans WHERE id = $1`, c.planID).Scan(&has); err != nil {
		h.internal(w, r, err)
		return
	}
	if !has {
		errorStatus(w, http.StatusNotFound, "the plan has no plan file")
		return
	}
	b, err := h.o.States.Get(ctx, statestore.Object{Org: c.org, Workspace: c.ws, ID: c.planID, Kind: statestore.PlanFile})
	if err != nil {
		h.internal(w, r, err)
		return
	}
	writeBytes(w, b)
}

// appendLog serves POST /logs?seq=N: a chunk of the phase's log.
func (h *handler) appendLog(w http.ResponseWriter, r *http.Request, c *call) {
	seq, err := strconv.Atoi(r.URL.Query().Get("seq"))
	if err != nil || seq < 0 {
		errorStatus(w, http.StatusBadRequest, "seq must be a non-negative integer")
		return
	}
	chunk, err := io.ReadAll(http.MaxBytesReader(w, r.Body, logs.MaxChunk))
	if err != nil || len(chunk) == 0 {
		errorStatus(w, http.StatusBadRequest, "the chunk must be 1 byte to 64 KiB")
		return
	}
	logID := c.planID
	if c.Phase == runs.ApplyPhase {
		logID = c.applyID
	}
	switch err := logs.Append(r.Context(), h.db, logID, seq, chunk); {
	case errors.Is(err, logs.ErrSequence):
		errorStatus(w, http.StatusConflict, "chunk out of order")
	case errors.Is(err, logs.ErrEnded):
		errorStatus(w, http.StatusConflict, "the phase has ended")
	case err != nil:
		h.internal(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// heartbeat serves POST /heartbeat: the runner is alive; the answer says
// whether the run is to stop.
func (h *handler) heartbeat(w http.ResponseWriter, r *http.Request, c *call) {
	var cancel bool
	if err := h.db.QueryRow(r.Context(), `UPDATE runs SET last_heartbeat_at = now() WHERE id = $1 RETURNING cancel_requested_at IS NOT NULL`, c.RunID).Scan(&cancel); err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, map[string]bool{"cancel": cancel})
}

// putArtifact serves PUT /plan-file and /plan-json: only plans of runs
// that are not speculative keep artifacts (T-1).
func (h *handler) putArtifact(kind statestore.Kind) func(http.ResponseWriter, *http.Request, *call) {
	return func(w http.ResponseWriter, r *http.Request, c *call) {
		ctx := r.Context()
		if c.Phase != runs.PlanPhase || c.planOnly {
			errorStatus(w, http.StatusNotFound, "not found")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, statestore.MaxObject))
		if err != nil || len(body) == 0 {
			errorStatus(w, http.StatusBadRequest, "the body must be 1 byte to 64 MiB")
			return
		}
		if err := h.o.States.Put(ctx, statestore.Object{Org: c.org, Workspace: c.ws, ID: c.planID, Kind: kind}, body); err != nil {
			h.internal(w, r, err)
			return
		}
		column := "has_plan_file"
		if kind == statestore.PlanJSON {
			column = "has_plan_json"
		}
		// Recorded only while the run still plans: a body that arrives after
		// the phase ended must not mark (or bring back) an artifact. An
		// object nothing records is removed.
		tag, err := h.db.Exec(ctx, `UPDATE plans p SET `+column+` = true, updated_at = now() FROM runs r
WHERE p.id = $1 AND r.id = p.run_id AND r.status = 'planning'`, c.planID)
		if err != nil {
			h.internal(w, r, err)
			return
		}
		if tag.RowsAffected() == 0 {
			var recorded bool
			if err := h.db.QueryRow(ctx, `SELECT `+column+` FROM plans WHERE id = $1`, c.planID).Scan(&recorded); err == nil && !recorded {
				_ = h.o.States.Delete(context.WithoutCancel(ctx), statestore.Object{Org: c.org, Workspace: c.ws, ID: c.planID, Kind: kind})
			}
			errorStatus(w, http.StatusConflict, "the run is not in this phase")
			return
		}
		if err := h.audit(ctx, c, "plan.artifact_store", "plan", c.planID, map[string]any{"kind": string(kind), "bytes": len(body)}); err != nil {
			h.internal(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// Bounds of a plan's summary.
const (
	maxSummaryBody  = 4 << 20
	maxSummaryCount = 10_000_000
	maxAddressLen   = 1024
)

var summaryActions = map[string]bool{
	runner.ActionCreate: true, runner.ActionUpdate: true, runner.ActionDelete: true, runner.ActionReplace: true,
	runner.ActionForget: true, runner.ActionImport: true, runner.ActionMove: true, runner.ActionOther: true,
}

// checkSummary refuses a summary that does not have the documented shape.
// The runner runs the configuration's code, so nothing in it is trusted.
func checkSummary(s runner.PlanSummary) error {
	for _, n := range []int{s.Additions, s.Changes, s.Destructions, s.Imports, s.Omitted} {
		if n < 0 || n > maxSummaryCount {
			return errors.New("a count is out of range")
		}
	}
	if len(s.Resources) > runner.MaxSummaryResources {
		return errors.New("too many resources")
	}
	for _, r := range s.Resources {
		if r.Address == "" || len(r.Address) > maxAddressLen || !utf8.ValidString(r.Address) || strings.ContainsFunc(r.Address, unicode.IsControl) {
			return errors.New("a resource address is empty, too long or not printable")
		}
		if !summaryActions[r.Action] {
			return errors.New("a resource action is unknown")
		}
	}
	return nil
}

// putSummary serves PUT /plan-summary: the plan's counts and changed
// resources, without values, for any
// plan, speculative ones included. It is recorded only while the run plans.
func (h *handler) putSummary(w http.ResponseWriter, r *http.Request, c *call) {
	ctx := r.Context()
	if c.Phase != runs.PlanPhase {
		errorStatus(w, http.StatusNotFound, "not found")
		return
	}
	var s runner.PlanSummary
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSummaryBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		errorStatus(w, http.StatusBadRequest, "the body must be a plan summary of at most 4 MiB")
		return
	}
	if err := checkSummary(s); err != nil {
		errorStatus(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Resources == nil {
		s.Resources = []runner.ResourceChange{}
	}
	list, err := json.Marshal(s.Resources)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	tag, err := h.db.Exec(ctx, `UPDATE plans p SET resource_additions = $2, resource_changes = $3, resource_destructions = $4, resource_imports = $5,
  resource_list = $6, resources_omitted = $7, updated_at = now()
FROM runs r WHERE p.id = $1 AND r.id = p.run_id AND r.status = 'planning'`,
		c.planID, s.Additions, s.Changes, s.Destructions, s.Imports, list, s.Omitted)
	if err != nil {
		h.internal(w, r, err)
		return
	}
	if tag.RowsAffected() == 0 {
		errorStatus(w, http.StatusConflict, "the run is not in this phase")
		return
	}
	if err := h.audit(ctx, c, "plan.summary_store", "plan", c.planID, map[string]any{"additions": s.Additions, "changes": s.Changes,
		"destructions": s.Destructions, "imports": s.Imports, "resources": len(s.Resources), "omitted": s.Omitted}); err != nil {
		h.internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// stateBody is POST /state's body: a State and its JSON form.
type stateBody struct {
	State     string `json:"state"`      // base64
	JSONState string `json:"json_state"` // base64
}

// putState serves POST /state: the apply's State (runstate.Write records
// it in the audit log).
func (h *handler) putState(w http.ResponseWriter, r *http.Request, c *call) {
	if c.Phase != runs.ApplyPhase {
		errorStatus(w, http.StatusNotFound, "not found")
		return
	}
	var in stateBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxState))
	if err := dec.Decode(&in); err != nil {
		errorStatus(w, http.StatusBadRequest, "the body must be a JSON object with state and json_state")
		return
	}
	state, err1 := base64.StdEncoding.DecodeString(in.State)
	jsonState, err2 := base64.StdEncoding.DecodeString(in.JSONState)
	if err1 != nil || err2 != nil || len(state) == 0 || len(jsonState) == 0 {
		errorStatus(w, http.StatusBadRequest, "state and json_state must be base64")
		return
	}
	switch _, err := runstate.Write(r.Context(), h.db, h.o.States, c.RunID, state, jsonState); {
	case errors.Is(err, runstate.ErrSerial):
		errorStatus(w, http.StatusConflict, "the serial must be greater than the serial of the current state")
	case errors.Is(err, runstate.ErrInvalid):
		errorStatus(w, http.StatusUnprocessableEntity, "the state is not valid")
	case errors.Is(err, runstate.ErrNotApplying):
		errorStatus(w, http.StatusConflict, "the run is not applying under its workspace's lock")
	case err != nil:
		h.internal(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// result serves POST /result: how the phase ended (queue.Finish audits
// it as run.phase_finished).
func (h *handler) result(w http.ResponseWriter, r *http.Request, c *call) {
	var in runner.Result
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxResult)).Decode(&in); err != nil {
		errorStatus(w, http.StatusBadRequest, "the body must be a JSON result")
		return
	}
	switch {
	case in.Succeeded && in.Reason != "":
		errorStatus(w, http.StatusBadRequest, "a successful result has no reason")
		return
	case !in.Succeeded && !reasonPattern.MatchString(in.Reason):
		errorStatus(w, http.StatusBadRequest, "a failed result needs a reason such as terraform_failed")
		return
	case in.HasChanges && c.Phase != runs.PlanPhase:
		errorStatus(w, http.StatusBadRequest, "only a plan has changes")
		return
	}
	err := h.o.Queue.Finish(r.Context(), c.RunID, c.Phase, queue.Result{Succeeded: in.Succeeded, HasChanges: in.HasChanges, Reason: in.Reason})
	if errors.Is(err, queue.ErrWrongPhase) {
		errorStatus(w, http.StatusConflict, "the run is not in this phase")
		return
	} else if err != nil {
		h.internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// statusError is an answer other than 500 from a helper of a handler.
type statusError struct {
	status int
	msg    string
}

func (e *statusError) Error() string { return e.msg }

// workspaceVariables adds the workspace's variables to j, opened:
// for the plan, its Terraform variables
// (the apply's plan file carries them) and its environment variables as
// they are now, which the run keeps; for the apply, the environment
// variables the run planned with, so that a change after the plan was
// approved does not reach the apply.
func (h *handler) workspaceVariables(ctx context.Context, c *call, j *runner.Job) error {
	var recorded bool
	var sealedEnv []byte
	if err := h.db.QueryRow(ctx, `SELECT env_recorded, env_ciphertext FROM runs WHERE id = $1`, c.RunID).Scan(&recorded, &sealedEnv); err != nil {
		return err
	}
	if c.Phase != runs.PlanPhase || recorded {
		// The apply, or the plan's job read again: the recorded ones.
		if !recorded {
			return &statusError{http.StatusConflict, "the run's plan did not record its environment variables; start a new run"}
		}
		if c.Phase == runs.PlanPhase {
			if err := h.terraformVariables(ctx, c, j); err != nil {
				return err
			}
		}
		return h.recordedEnv(ctx, c, j, sealedEnv)
	}
	if err := h.terraformVariables(ctx, c, j); err != nil {
		return err
	}
	env, err := h.currentEnv(ctx, c)
	if err != nil {
		return err
	}
	if len(env) > 0 {
		if sealedEnv, err = runvars.SealEnv(ctx, h.o.Secrets, c.org, c.ws, c.RunID, env); err != nil {
			return err
		}
	}
	tag, err := h.db.Exec(ctx, `UPDATE runs SET env_ciphertext = $2, env_recorded = true WHERE id = $1 AND NOT env_recorded`, c.RunID, sealedEnv)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Another read of the job recorded them first: use those.
		if err := h.db.QueryRow(ctx, `SELECT env_ciphertext FROM runs WHERE id = $1`, c.RunID).Scan(&sealedEnv); err != nil {
			return err
		}
		return h.recordedEnv(ctx, c, j, sealedEnv)
	}
	for _, v := range env {
		j.Env = append(j.Env, runner.Variable{Key: v.Key, Value: v.Value})
	}
	return nil
}

// recordedEnv adds the environment variables the run recorded at its plan.
func (h *handler) recordedEnv(ctx context.Context, c *call, j *runner.Job, sealed []byte) error {
	if sealed == nil {
		return nil
	}
	if h.o.Secrets == nil {
		return &statusError{http.StatusConflict, "the run has variables but the secrets key is not configured"}
	}
	env, err := runvars.OpenEnv(ctx, h.o.Secrets, c.org, c.ws, c.RunID, sealed)
	if err != nil {
		return err
	}
	for _, v := range env {
		// Checked again: a name forbidden since the plan does not pass.
		if !wsvars.Forbidden(v.Key) {
			j.Env = append(j.Env, runner.Variable{Key: v.Key, Value: v.Value})
		}
	}
	return nil
}

// currentEnv opens the workspace's environment variables as they are now.
// Names on the denylist are left out, also for rows stored before the name
// was added to it.
func (h *handler) currentEnv(ctx context.Context, c *call) ([]runvars.Var, error) {
	list, err := h.variableRows(ctx, c, wsvars.Env)
	if err != nil {
		return nil, err
	}
	var env []runvars.Var
	for _, v := range list {
		if wsvars.Forbidden(v.key) {
			continue
		}
		value, err := wsvars.Open(ctx, h.o.Secrets, c.org, c.ws, v.id, v.sealed)
		if err != nil {
			return nil, err
		}
		env = append(env, runvars.Var{Key: v.key, Value: value})
	}
	return env, nil
}

// terraformVariables adds the workspace's Terraform variables, for the plan.
func (h *handler) terraformVariables(ctx context.Context, c *call, j *runner.Job) error {
	list, err := h.variableRows(ctx, c, wsvars.Terraform)
	if err != nil {
		return err
	}
	for _, v := range list {
		value, err := wsvars.Open(ctx, h.o.Secrets, c.org, c.ws, v.id, v.sealed)
		if err != nil {
			return err
		}
		j.WorkspaceVariables = append(j.WorkspaceVariables, runner.WorkspaceVariable{Key: v.key, Value: value, HCL: v.hcl})
	}
	return nil
}

type variableRow struct {
	id, key string
	hcl     bool
	sealed  []byte
}

// variableRows reads the workspace's variables of category, sealed. Any
// row needs the secrets key.
func (h *handler) variableRows(ctx context.Context, c *call, category string) ([]variableRow, error) {
	rows, err := h.db.Query(ctx, `SELECT id, key, hcl, value_ciphertext FROM variables WHERE workspace_id = $1 AND category = $2 ORDER BY key`, c.ws, category)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (variableRow, error) {
		var v variableRow
		err := r.Scan(&v.id, &v.key, &v.hcl, &v.sealed)
		return v, err
	})
	if err != nil {
		return nil, err
	}
	if len(list) > 0 && h.o.Secrets == nil {
		return nil, &statusError{http.StatusConflict, "the workspace has variables but the secrets key is not configured"}
	}
	return list, nil
}

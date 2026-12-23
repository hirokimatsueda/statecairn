// Package runner runs one phase of one run: the work of statecairn-runner
// inside a Kubernetes Job. It talks to the API
// only through a Controller, which cmd/statecairn-runner implements over
// the runner API and tests fake.
//
// It must stay small in what it depends on: the runner image holds only
// this binary, and what terraform runs next to it can read its memory.
// In particular it does not import the AWS SDK or OpenPGP.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/configarchive"
)

// The phases.
const (
	PlanPhase  = "plan"
	ApplyPhase = "apply"
)

// OverrideFile is where the local backend is set.
const OverrideFile = "zzzz_statecairn_override.tf"

// Job is what the runner API tells a runner about its phase (GET /job).
type Job struct {
	RunID string `json:"run_id"`
	Phase string `json:"phase"`
	// Speculative runs (plan-only) keep no plan artifacts (T-1).
	Speculative bool     `json:"speculative"`
	IsDestroy   bool     `json:"is_destroy"`
	Refresh     bool     `json:"refresh"`
	RefreshOnly bool     `json:"refresh_only"`
	Targets     []string `json:"target_addrs"`
	Replaces    []string `json:"replace_addrs"`
	Terraform   Binary   `json:"terraform"`
	// Variables are the run variables, HCL expressions already checked by
	// the API.
	Variables []Variable `json:"variables"`
	// WorkspaceVariables are the workspace's Terraform variables, for the
	// plan. Run variables win over them.
	WorkspaceVariables []WorkspaceVariable `json:"workspace_variables"`
	// Env are the workspace's environment variables, for both phases: a
	// provider may need them to apply.
	Env []Variable `json:"env"`
	// WorkingDirectory is where terraform runs, relative to the
	// configuration's root; "" is the root. A configuration from GitHub
	// holds the whole repository, so that modules outside the working
	// directory can be referred to.
	WorkingDirectory string `json:"working_directory,omitempty"`
	// ProviderLockRequired makes terraform init keep the configuration's
	// dependency lock file as it is (-lockfile=readonly), so that a lock
	// file that is missing or lacks a provider fails the phase instead of
	// installing the newest providers the constraints allow.
	ProviderLockRequired bool `json:"provider_lock_required"`
}

// WorkspaceVariable is one Terraform variable of the workspace. Value is
// an HCL expression when HCL is set (checked by the API), and a string
// otherwise.
type WorkspaceVariable struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	HCL   bool   `json:"hcl"`
}

// Binary is the terraform release to run, as registered (tool_versions).
type Binary struct {
	Version     string `json:"version"`
	DownloadURL string `json:"download_url"`
	SHA256      string `json:"sha256"` // hex
}

// Variable is one run variable.
type Variable struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Result is how the phase ended (POST /result).
type Result struct {
	Succeeded  bool   `json:"succeeded"`
	HasChanges bool   `json:"has_changes"`
	Reason     string `json:"reason,omitempty"`
}

// Controller is the runner API as the runner uses it. Every call is for
// the runner's own run and phase; the API decides which those are.
type Controller interface {
	Job(ctx context.Context, osArch string) (Job, error)
	Config(ctx context.Context) ([]byte, error)
	// State returns the workspace's current State; ok is false without one.
	State(ctx context.Context) (state []byte, ok bool, err error)
	PlanFile(ctx context.Context) ([]byte, error)
	AppendLog(ctx context.Context, seq int, chunk []byte) error
	// Heartbeat reports that the runner is alive; cancel is true when the
	// run should stop.
	Heartbeat(ctx context.Context) (cancel bool, err error)
	PutPlanFile(ctx context.Context, plan []byte) error
	PutPlanJSON(ctx context.Context, plan []byte) error
	PutPlanSummary(ctx context.Context, s PlanSummary) error
	PutState(ctx context.Context, state, jsonState []byte) error
	Result(ctx context.Context, r Result) error
	// GitCredentials returns the tokens for the organization's private
	// module repositories, if any.
	GitCredentials(ctx context.Context) ([]GitCredential, error)
	// GCPCredential returns the token for Google Cloud, or nil when the
	// workspace has no Google Cloud settings.
	GCPCredential(ctx context.Context) (*GCPCredential, error)
}

// Options configure a run.
type Options struct {
	// WorkDir holds bin/, config/, state/, vars/ and plan.bin; Home is
	// terraform's HOME. Both must exist and be empty.
	WorkDir, Home string
	// OSArch is the platform of the terraform release, such as linux_amd64.
	OSArch string
	// Fetch downloads the terraform zip (NewHTTPFetch in production).
	Fetch func(ctx context.Context, url string, max int64) ([]byte, error)
	// Env is added to terraform's environment: what AllowedEnv kept of the
	// runner's own.
	Env []string
	// Self is the runner's own executable, which git runs as its
	// credential helper; empty: git gets no credentials.
	Self string
	// Stop delivers the signals that ask the run to stop (SIGTERM). The
	// first stops terraform gracefully, the second kills it.
	Stop <-chan os.Signal
	// CancelGrace is how long terraform may take to stop before it is
	// killed; zero takes 60 s for plans and 600 s for applies.
	CancelGrace time.Duration
	// Intervals; zero takes the defaults (30 s, 5 s, 30 s).
	HeartbeatInterval, StatePollInterval, StateMinInterval time.Duration
	// StateRetryInterval spaces the tries of sending the final State; zero
	// takes 5 s (stateRetries tries in all).
	StateRetryInterval time.Duration
}

func (o *Options) defaults() {
	if o.HeartbeatInterval <= 0 {
		o.HeartbeatInterval = 30 * time.Second
	}
	if o.StatePollInterval <= 0 {
		o.StatePollInterval = 5 * time.Second
	}
	if o.StateMinInterval <= 0 {
		o.StateMinInterval = 30 * time.Second
	}
	if o.StateRetryInterval <= 0 {
		o.StateRetryInterval = 5 * time.Second
	}
}

// Reasons a phase failed, reported in Result.
const (
	ReasonSetup         = "setup_failed"
	ReasonChecksum      = "terraform_checksum_mismatch"
	ReasonOverride      = "override_file_conflict"
	ReasonTerraform     = "terraform_failed"
	ReasonCanceled      = "canceled"
	ReasonStateWrite    = "state_write_failed"
	ReasonArtifactWrite = "plan_artifact_write_failed"
)

// Run does the phase and reports its result. The error is returned only
// when the result could not be reported, or the job not read.
func Run(ctx context.Context, c Controller, o Options) error {
	o.defaults()
	job, err := c.Job(ctx, o.OSArch)
	if err != nil {
		return fmt.Errorf("reading the job: %w", err)
	}
	if o.CancelGrace <= 0 {
		o.CancelGrace = time.Minute
		if job.Phase == ApplyPhase {
			o.CancelGrace = 10 * time.Minute
		}
	}
	r := &run{c: c, o: o, job: job, out: newLogWriter(ctx, c)}
	r.paths()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// One heartbeat at once, so that a slow start (pulling the image,
	// scaling nodes) counts from now.
	if cancel, err := c.Heartbeat(ctx); err == nil && cancel {
		r.cancel()
	}
	// A stop signal that came before now is handled here, before terraform
	// can start. Left to watchSignals, it could still be waiting in the
	// channel while the first commands start.
	select {
	case <-o.Stop:
		r.signaled()
	default:
	}
	go r.heartbeat(ctx)
	go r.watchSignals(ctx)

	res := r.do(ctx)
	r.out.Close()
	return c.Result(context.WithoutCancel(ctx), res)
}

type run struct {
	c   Controller
	o   Options
	job Job
	out *logWriter

	bin, config, stateDir, statePath, varsPath, wsVarsPath, planPath string
	// dir is where terraform runs: config, or the working directory in it.
	dir string
	// gitHelper is git's credential helper command, or "" for none.
	gitHelper string
	// gcpEnv points the Google auth libraries at the run's credentials;
	// empty without Google Cloud settings.
	gcpEnv []string

	mu       sync.Mutex
	canceled bool
	signals  int
	proc     *os.Process // terraform running now
}

func (r *run) paths() {
	w := r.o.WorkDir
	r.bin = filepath.Join(w, "bin", "terraform")
	r.config = filepath.Join(w, "config")
	r.dir = r.config
	r.stateDir = filepath.Join(w, "state")
	r.statePath = filepath.Join(r.stateDir, "terraform.tfstate")
	r.varsPath = filepath.Join(w, "vars", "statecairn.tfvars")
	r.wsVarsPath = filepath.Join(w, "vars", "workspace.tfvars")
	r.planPath = filepath.Join(w, "plan.bin")
}

func failed(reason string) Result { return Result{Reason: reason} }

func (r *run) logf(format string, args ...any) {
	fmt.Fprintf(r.out, "statecairn: "+format+"\n", args...)
}

func (r *run) do(ctx context.Context) Result {
	if r.job.Phase == ApplyPhase {
		// The CLI skips the first three lines of an apply log.
		fmt.Fprintf(r.out, "statecairn: applying run %s\nstatecairn: terraform %s\n\n", r.job.RunID, r.job.Terraform.Version)
	} else if r.job.Phase != PlanPhase {
		r.logf("unknown phase")
		return failed(ReasonSetup)
	}
	if res, ok := r.prepare(ctx); !ok {
		return res
	}
	if r.job.Phase == PlanPhase {
		return r.plan(ctx)
	}
	return r.apply(ctx)
}

// prepare installs terraform, extracts the configuration, writes the
// override file and places the current State.
func (r *run) prepare(ctx context.Context) (Result, bool) {
	for _, d := range []string{filepath.Dir(r.bin), r.config, r.stateDir, filepath.Dir(r.varsPath)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			r.logf("preparing the work directory failed")
			return failed(ReasonSetup), false
		}
	}
	if err := installTerraform(ctx, r.o.Fetch, r.job.Terraform, r.bin); err != nil {
		r.logf("installing terraform %s failed: %v", r.job.Terraform.Version, err)
		if errors.Is(err, errChecksum) {
			return failed(ReasonChecksum), false
		}
		return failed(ReasonSetup), false
	}
	archive, err := r.c.Config(ctx)
	if err != nil {
		r.logf("reading the configuration failed")
		return failed(ReasonSetup), false
	}
	if err := configarchive.Extract(bytes.NewReader(archive), r.config, configarchive.DefaultLimits()); err != nil {
		r.logf("extracting the configuration failed: %v", err)
		return failed(ReasonSetup), false
	}
	dir, err := workingDir(r.config, r.job.WorkingDirectory)
	if err != nil {
		r.logf("the working directory %q is not a directory of the configuration", r.job.WorkingDirectory)
		return failed(ReasonSetup), false
	}
	r.dir = dir
	if name, err := laterOverride(r.dir); err != nil {
		r.logf("reading the configuration failed")
		return failed(ReasonSetup), false
	} else if name != "" {
		r.logf("the configuration's override file %s would be applied after %s, which sets the backend; rename it so that it sorts before", name, OverrideFile)
		return failed(ReasonOverride), false
	}
	override := fmt.Sprintf("terraform {\n  backend \"local\" {\n    path = %q\n  }\n}\n", r.statePath)
	if err := os.WriteFile(filepath.Join(r.dir, OverrideFile), []byte(override), 0o600); err != nil {
		r.logf("writing the override file failed")
		return failed(ReasonSetup), false
	}
	state, ok, err := r.c.State(ctx)
	if err != nil {
		r.logf("reading the state failed")
		return failed(ReasonSetup), false
	}
	if ok {
		if err := os.WriteFile(r.statePath, state, 0o600); err != nil {
			r.logf("placing the state failed")
			return failed(ReasonSetup), false
		}
	}
	r.gitHelper = r.gitCredentials(ctx)
	if r.gcpEnv, err = r.gcpCredentials(ctx); err != nil {
		r.logf("%s", err.Error())
		return failed(ReasonSetup), false
	}
	initArgs := []string{"init", "-input=false"}
	if r.job.ProviderLockRequired {
		// terraform's own error tells to run init without the flag,
		// which the user cannot do here.
		r.logf("%s", LockRequiredNotice)
		initArgs = append(initArgs, "-lockfile=readonly")
	}
	if code := r.terraform(nil, initArgs...); code != 0 {
		return r.terraformFailed(), false
	}
	return Result{}, true
}

// LockRequiredNotice is the log line before terraform init when the
// workspace requires the dependency lock file.
const LockRequiredNotice = "this workspace requires the dependency lock file (.terraform.lock.hcl) in the working directory: terraform init runs with -lockfile=readonly. Commit the lock file that terraform init writes, with the checksums of the runners' platforms (linux_amd64, linux_arm64)"

// terraformFailed is the result of a terraform command that failed: a
// cancel if one was asked.
func (r *run) terraformFailed() Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.canceled {
		return failed(ReasonCanceled)
	}
	return failed(ReasonTerraform)
}

func (r *run) plan(ctx context.Context) Result {
	args := []string{"plan", "-input=false", "-detailed-exitcode", "-out=" + r.planPath}
	if r.job.IsDestroy {
		args = append(args, "-destroy")
	}
	if r.job.RefreshOnly {
		args = append(args, "-refresh-only")
	}
	if !r.job.Refresh {
		args = append(args, "-refresh=false")
	}
	for _, a := range r.job.Targets {
		args = append(args, "-target="+a)
	}
	for _, a := range r.job.Replaces {
		args = append(args, "-replace="+a)
	}
	// Both files are outside the configuration, so that its *.auto.tfvars
	// cannot win. The run variables come last: of
	// several -var-file options the last wins, so they win over the
	// workspace's.
	if len(r.job.WorkspaceVariables) > 0 {
		if err := os.WriteFile(r.wsVarsPath, workspaceVarsFile(r.job.WorkspaceVariables), 0o600); err != nil {
			r.logf("writing the variables failed")
			return failed(ReasonSetup)
		}
		args = append(args, "-var-file="+r.wsVarsPath)
	}
	if len(r.job.Variables) > 0 {
		if err := os.WriteFile(r.varsPath, varsFile(r.job.Variables), 0o600); err != nil {
			r.logf("writing the variables failed")
			return failed(ReasonSetup)
		}
		args = append(args, "-var-file="+r.varsPath)
	}
	switch code := r.terraform(nil, args...); code {
	case 0:
		r.putSummary(ctx, PlanSummary{Resources: []ResourceChange{}})
		return Result{Succeeded: true}
	case 2:
	default:
		return r.terraformFailed()
	}
	var doc bytes.Buffer
	if code := r.terraform(&doc, "show", "-json", r.planPath); code != 0 {
		return r.terraformFailed()
	}
	if s, err := summarize(doc.Bytes()); err != nil {
		r.logf("reading the JSON plan for its summary failed")
	} else {
		r.putSummary(ctx, s)
	}
	if r.job.Speculative {
		return Result{Succeeded: true, HasChanges: true}
	}
	plan, err := os.ReadFile(r.planPath)
	if err != nil {
		r.logf("reading the plan file failed")
		return failed(ReasonSetup)
	}
	if err := r.c.PutPlanFile(ctx, plan); err != nil {
		r.logf("storing the plan file failed")
		return failed(ReasonArtifactWrite)
	}
	if err := r.c.PutPlanJSON(ctx, doc.Bytes()); err != nil {
		r.logf("storing the JSON plan failed")
		return failed(ReasonArtifactWrite)
	}
	return Result{Succeeded: true, HasChanges: true}
}

// putSummary sends the plan's summary. Without it the plan still counts:
// the check run and the UI only lack the counts.
func (r *run) putSummary(ctx context.Context, s PlanSummary) {
	if err := r.c.PutPlanSummary(ctx, s); err != nil {
		r.logf("storing the plan's summary failed")
	}
}

func (r *run) apply(ctx context.Context) Result {
	plan, err := r.c.PlanFile(ctx)
	if err != nil {
		r.logf("reading the plan file failed")
		return failed(ReasonSetup)
	}
	if err := os.WriteFile(r.planPath, plan, 0o600); err != nil {
		r.logf("placing the plan file failed")
		return failed(ReasonSetup)
	}
	sent, _ := os.ReadFile(r.statePath) // the placed State, if any
	w := &stateWatcher{r: r, sent: sent}
	watchCtx, stopWatch := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.watch(watchCtx)
	}()
	code := r.terraform(nil, "apply", "-input=false", r.planPath)
	stopWatch()
	<-done
	// The final State is sent however the apply ended: a failed or
	// canceled apply may have changed resources.
	if err := w.sendFinal(context.WithoutCancel(ctx)); err != nil {
		r.logf("storing the state failed")
		return failed(ReasonStateWrite)
	}
	if code != 0 {
		return r.terraformFailed()
	}
	return Result{Succeeded: true}
}

// varsFile is the tfvars file of the run variables: one assignment each.
func varsFile(vars []Variable) []byte {
	var b bytes.Buffer
	for _, v := range vars {
		fmt.Fprintf(&b, "%s = %s\n", v.Key, v.Value)
	}
	return b.Bytes()
}

// workspaceVarsFile is the tfvars file of the workspace's Terraform
// variables. A value that is not HCL is written as a quoted string.
func workspaceVarsFile(vars []WorkspaceVariable) []byte {
	var b bytes.Buffer
	for _, v := range vars {
		value := v.Value
		if !v.HCL {
			value = hclString(v.Value)
		}
		fmt.Fprintf(&b, "%s = %s\n", v.Key, value)
	}
	return b.Bytes()
}

// hclString quotes s as an HCL string literal whose value is s: the
// escapes of the HCL native syntax, and $${ and %%{ for the template
// sequences, which would otherwise be interpolated.
func hclString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i, c := range s {
		switch {
		case c == '"':
			b.WriteString(`\"`)
		case c == '\\':
			b.WriteString(`\\`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\u%04x`, c)
		case (c == '$' || c == '%') && strings.HasPrefix(s[i+1:], "{"):
			b.WriteRune(c)
			b.WriteRune(c)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// heartbeat tells the API the runner is alive, and stops the run when the
// API says it is canceled.
func (r *run) heartbeat(ctx context.Context) {
	t := time.NewTicker(r.o.HeartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if cancel, err := r.c.Heartbeat(ctx); err == nil && cancel {
			r.cancel()
		}
	}
}

func (r *run) watchSignals(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.o.Stop:
			r.signaled()
		}
	}
}

// cancel asks terraform to stop the operation gracefully (SIGINT) and
// kills it if it has not stopped after the grace. Asking again does
// nothing more.
func (r *run) cancel() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.canceled {
		return
	}
	r.canceled = true
	if r.proc != nil {
		_ = r.proc.Signal(os.Interrupt)
	}
	time.AfterFunc(r.o.CancelGrace, r.kill)
}

func (r *run) kill() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.proc != nil {
		_ = r.proc.Kill()
	}
}

// signaled handles a stop signal: the first cancels, the second kills.
func (r *run) signaled() {
	r.mu.Lock()
	r.signals++
	n := r.signals
	r.mu.Unlock()
	if n == 1 {
		r.cancel()
	} else {
		r.kill()
	}
}

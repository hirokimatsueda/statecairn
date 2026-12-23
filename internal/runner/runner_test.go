package runner

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeTerraform stands in for terraform. It appends its arguments to
// $FAKE_LOG and acts by subcommand; FAKE_PLAN_EXIT sets plan's exit code,
// FAKE_APPLY_WAIT makes apply wait for SIGINT, writing the State then.
const fakeTerraform = `#!/bin/sh
echo "$*" >> "$FAKE_LOG"
case "$1" in
init) echo "fake init" ;;
plan)
  for a in "$@"; do case "$a" in -out=*) echo PLANFILE > "${a#-out=}" ;; esac; done
  echo "fake plan"
  env | grep -q STATECAIRN && echo "leaked environment"
  [ -n "$FAKE_ENV_OUT" ] && env > "$FAKE_ENV_OUT"
  exit "${FAKE_PLAN_EXIT:-2}" ;;
show)
  case "$3" in *plan.bin) echo '{"plan":true,"resource_changes":[{"address":"terraform_data.a","mode":"managed","change":{"actions":["create"],"after":{"secret":"value"}}}]}' ;; *) echo '{"format_version":"1.0","from":"'"$(cat "$3")"'"}' ;; esac ;;
apply)
  if [ -n "$FAKE_APPLY_WAIT" ]; then
    trap 'echo "{\"serial\":3}" > "$FAKE_STATE"; echo "fake apply interrupted"; exit 1' INT
    echo "{\"serial\":2}" > "$FAKE_STATE"
    echo "fake apply waiting"
    while :; do sleep 0.1; done
  fi
  echo "{\"serial\":2}" > "$FAKE_STATE"
  echo "fake apply complete" ;;
esac
`

// fakeController records what the runner sent.
type fakeController struct {
	job       Job
	config    []byte
	state     []byte
	planFile  []byte
	cancel    bool
	putStateE error
	putStateN int
	gitCreds  []GitCredential
	gitCredsE error
	gcpCred   *GCPCredential
	gcpCredE  error

	mu        sync.Mutex
	logs      map[int][]byte
	plan      []byte
	planJSON  []byte
	summary   *PlanSummary
	states    [][2][]byte
	result    *Result
	heartbeat int
}

func (f *fakeController) Job(context.Context, string) (Job, error) { return f.job, nil }
func (f *fakeController) Config(context.Context) ([]byte, error)   { return f.config, nil }
func (f *fakeController) State(context.Context) ([]byte, bool, error) {
	return f.state, f.state != nil, nil
}
func (f *fakeController) PlanFile(context.Context) ([]byte, error) { return f.planFile, nil }
func (f *fakeController) AppendLog(_ context.Context, seq int, chunk []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs[seq] = chunk
	return nil
}
func (f *fakeController) Heartbeat(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heartbeat++
	return f.cancel, nil
}
func (f *fakeController) PutPlanFile(_ context.Context, b []byte) error { f.plan = b; return nil }
func (f *fakeController) PutPlanJSON(_ context.Context, b []byte) error { f.planJSON = b; return nil }
func (f *fakeController) PutPlanSummary(_ context.Context, s PlanSummary) error {
	f.summary = &s
	return nil
}
func (f *fakeController) PutState(_ context.Context, s, j []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putStateN++
	if f.putStateE != nil {
		return f.putStateE
	}
	f.states = append(f.states, [2][]byte{s, j})
	return nil
}
func (f *fakeController) Result(_ context.Context, r Result) error { f.result = &r; return nil }
func (f *fakeController) GCPCredential(context.Context) (*GCPCredential, error) {
	return f.gcpCred, f.gcpCredE
}
func (f *fakeController) GitCredentials(context.Context) ([]GitCredential, error) {
	return f.gitCreds, f.gitCredsE
}

func (f *fakeController) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for i := 0; i < len(f.logs); i++ {
		b.Write(f.logs[i])
	}
	return b.String()
}

// configArchive is a tar.gz of files.
func configArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// release is a zip holding the fake terraform, and its SHA-256.
func release(t *testing.T) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "terraform", Method: zip.Deflate})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(fakeTerraform)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

type setup struct {
	c     *fakeController
	o     Options
	log   string // the fake terraform's argument log
	work  string
	stop  chan os.Signal
	fetch int
}

func newSetup(t *testing.T, phase string) *setup {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the runner and its fake terraform run on Linux")
	}
	zipped, sum := release(t)
	dir := t.TempDir()
	s := &setup{work: filepath.Join(dir, "work"), log: filepath.Join(dir, "args.log"), stop: make(chan os.Signal, 2)}
	for _, d := range []string{s.work, filepath.Join(dir, "home")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.c = &fakeController{
		job: Job{RunID: "run-1", Phase: phase, Refresh: true,
			Terraform: Binary{Version: "1.17.1", DownloadURL: "https://releases.example.com/terraform.zip", SHA256: sum}},
		config: configArchive(t, map[string]string{"main.tf": "# config\n"}),
		logs:   map[int][]byte{},
	}
	s.o = Options{
		WorkDir: s.work, Home: filepath.Join(dir, "home"), OSArch: "linux_amd64",
		Fetch: func(_ context.Context, url string, max int64) ([]byte, error) {
			s.fetch++
			if url != s.c.job.Terraform.DownloadURL {
				return nil, errors.New("unexpected URL")
			}
			return zipped, nil
		},
		Env:                []string{"FAKE_LOG=" + s.log, "FAKE_STATE=" + filepath.Join(s.work, "state", "terraform.tfstate")},
		Stop:               s.stop,
		CancelGrace:        5 * time.Second,
		HeartbeatInterval:  50 * time.Millisecond,
		StatePollInterval:  20 * time.Millisecond,
		StateMinInterval:   time.Hour,
		StateRetryInterval: time.Millisecond,
	}
	return s
}

func (s *setup) run(t *testing.T) Result {
	t.Helper()
	if err := Run(context.Background(), s.c, s.o); err != nil {
		t.Fatal(err)
	}
	if s.c.result == nil {
		t.Fatal("no result")
	}
	return *s.c.result
}

func (s *setup) commands(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(s.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestPlan(t *testing.T) {
	s := newSetup(t, PlanPhase)
	s.c.job.IsDestroy = true
	s.c.job.Targets = []string{"terraform_data.a"}
	s.c.job.Variables = []Variable{{Key: "a", Value: `"x"`}, {Key: "m", Value: "{\n  k = 1\n}"}}
	s.c.state = []byte(`{"serial":1}`)

	res := s.run(t)
	if !res.Succeeded || !res.HasChanges {
		t.Fatalf("result = %+v\n%s", res, s.c.log())
	}
	cmds := s.commands(t)
	if len(cmds) != 3 || cmds[0] != "init -input=false" || !strings.HasPrefix(cmds[2], "show -json ") {
		t.Fatalf("commands = %q", cmds)
	}
	varsPath := filepath.Join(s.work, "vars", "statecairn.tfvars")
	for _, want := range []string{"plan -input=false -detailed-exitcode -out=" + filepath.Join(s.work, "plan.bin"), "-destroy", "-target=terraform_data.a", "-var-file=" + varsPath} {
		if !strings.Contains(cmds[1], want) {
			t.Errorf("plan %q lacks %q", cmds[1], want)
		}
	}
	if strings.Contains(cmds[1], "-refresh=false") {
		t.Errorf("plan %q", cmds[1])
	}
	if b, _ := os.ReadFile(varsPath); string(b) != "a = \"x\"\nm = {\n  k = 1\n}\n" {
		t.Errorf("vars file = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(s.work, "state", "terraform.tfstate")); string(b) != `{"serial":1}` {
		t.Errorf("state = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(s.work, "config", OverrideFile)); !strings.Contains(string(b), `backend "local"`) {
		t.Errorf("override = %q", b)
	}
	if string(s.c.plan) != "PLANFILE\n" || !strings.HasPrefix(string(s.c.planJSON), "{\"plan\":true,") {
		t.Errorf("artifacts %q %q", s.c.plan, s.c.planJSON)
	}
	if log := s.c.log(); !strings.Contains(log, "fake plan") || strings.Contains(log, "leaked environment") {
		t.Errorf("log:\n%s", log)
	}
}

// The workspace's Terraform variables go in a file of their own before the
// run variables', so that the run's win; its environment
// variables are added to terraform's environment, except the names the
// runner sets itself.
func TestPlanWorkspaceVariables(t *testing.T) {
	s := newSetup(t, PlanPhase)
	envOut := filepath.Join(t.TempDir(), "env")
	s.o.Env = append(s.o.Env, "AWS_REGION=ap-northeast-1")
	s.c.job.Variables = []Variable{{Key: "a", Value: `"run"`}}
	s.c.job.WorkspaceVariables = []WorkspaceVariable{
		{Key: "a", Value: "workspace"},
		{Key: "s", Value: "q\"\\\n${x}%{y}$z"},
		{Key: "m", Value: "{ k = 1 }", HCL: true},
	}
	s.c.job.Env = []Variable{{Key: "FAKE_ENV_OUT", Value: envOut}, {Key: "GREETING", Value: "hi there"}, {Key: "AWS_REGION", Value: "eu-west-1"},
		{Key: "home", Value: "/evil"}, {Key: "HOME", Value: "/evil"}, {Key: "aws_container_credentials_full_uri", Value: "http://evil"},
		{Key: "git_config_count", Value: "9"}, {Key: "GIT_CONFIG_VALUE_0", Value: "/evil"}, {Key: "GIT_SSH_COMMAND", Value: "/evil"}}

	if res := s.run(t); !res.Succeeded {
		t.Fatalf("result = %+v\n%s", res, s.c.log())
	}
	plan := s.commands(t)[1]
	wsFile, runFile := filepath.Join(s.work, "vars", "workspace.tfvars"), filepath.Join(s.work, "vars", "statecairn.tfvars")
	i, j := strings.Index(plan, "-var-file="+wsFile), strings.Index(plan, "-var-file="+runFile)
	if i < 0 || j < 0 || i > j {
		t.Errorf("plan %q: the workspace's file must come before the run's", plan)
	}
	want := "a = \"workspace\"\ns = \"q\\\"\\\\\\n$${x}%%{y}$z\"\nm = { k = 1 }\n"
	if b, _ := os.ReadFile(wsFile); string(b) != want {
		t.Errorf("workspace vars file = %q, want %q", b, want)
	}
	b, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	env := "\n" + string(b)
	// git's settings are the runner's.
	for _, want := range []string{"\nGREETING=hi there\n", "\nAWS_REGION=eu-west-1\n", "\nHOME=" + s.o.Home + "\n",
		"\nGIT_TERMINAL_PROMPT=0\n", "\nGIT_CONFIG_COUNT=2\n", "\nGIT_CONFIG_KEY_0=url.https://github.com/.insteadOf\n",
		"\nGIT_CONFIG_VALUE_0=git@github.com:\n", "\nGIT_CONFIG_VALUE_1=ssh://git@github.com/\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("environment lacks %q:\n%s", want, b)
		}
	}
	for _, bad := range []string{"/evil", "ap-northeast-1", "=9\n", "GIT_SSH_COMMAND"} {
		if strings.Contains(env, bad) {
			t.Errorf("environment holds %q:\n%s", bad, b)
		}
	}
}

func TestHCLString(t *testing.T) {
	for in, want := range map[string]string{
		"":            `""`,
		"plain":       `"plain"`,
		"a\tb\rc\x01": `"a\tb\rc\u0001"`,
		"${a} %{b}":   `"$${a} %%{b}"`,
		"$$ %% $ { %": `"$$ %% $ { %"`,
		"日本語":         `"日本語"`,
		"end with $":  `"end with $"`,
		"\x7f":        `"\u007f"`,
	} {
		if got := hclString(in); got != want {
			t.Errorf("hclString(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestPlanWithoutArtifacts(t *testing.T) {
	// A speculative plan keeps no artifacts (T-1).
	s := newSetup(t, PlanPhase)
	s.c.job.Speculative = true
	if res := s.run(t); !res.Succeeded || !res.HasChanges || s.c.plan != nil || s.c.planJSON != nil || len(s.commands(t)) != 3 {
		t.Errorf("speculative: %+v, plan %q, commands %q", res, s.c.plan, s.commands(t))
	}
	// Only its summary, without values, leaves the runner.
	if sum := s.c.summary; sum == nil || sum.Additions != 1 || len(sum.Resources) != 1 || sum.Resources[0] != (ResourceChange{"terraform_data.a", ActionCreate}) {
		t.Errorf("summary %+v", s.c.summary)
	}
	// Nor does a plan without changes; its summary is empty.
	s = newSetup(t, PlanPhase)
	s.o.Env = append(s.o.Env, "FAKE_PLAN_EXIT=0")
	if res := s.run(t); !res.Succeeded || res.HasChanges || s.c.plan != nil || s.c.summary == nil || s.c.summary.Additions != 0 {
		t.Errorf("no changes: %+v, summary %+v", res, s.c.summary)
	}
	// A failed plan fails the phase.
	s = newSetup(t, PlanPhase)
	s.o.Env = append(s.o.Env, "FAKE_PLAN_EXIT=1")
	if res := s.run(t); res.Succeeded || res.Reason != ReasonTerraform {
		t.Errorf("failed plan: %+v", res)
	}
}

func TestChecksumMismatch(t *testing.T) {
	s := newSetup(t, PlanPhase)
	s.c.job.Terraform.SHA256 = strings.Repeat("00", 32)
	res := s.run(t)
	if res.Succeeded || res.Reason != ReasonChecksum || s.commands(t) != nil {
		t.Errorf("result %+v, commands %q", res, s.commands(t))
	}
	if _, err := os.Stat(filepath.Join(s.work, "bin", "terraform")); err == nil {
		t.Error("terraform was installed")
	}
}

func TestOverrideConflict(t *testing.T) {
	s := newSetup(t, PlanPhase)
	s.c.config = configArchive(t, map[string]string{"main.tf": "", "zzzzzz_override.tf": "terraform {}\n"})
	if res := s.run(t); res.Reason != ReasonOverride || s.commands(t) != nil || !strings.Contains(s.c.log(), "zzzzzz_override.tf") {
		t.Errorf("result %+v\n%s", res, s.c.log())
	}
	// An override file that sorts before statecairn's is fine.
	s = newSetup(t, PlanPhase)
	s.c.config = configArchive(t, map[string]string{"main.tf": "", "a_override.tf": "", "override.tf": ""})
	if res := s.run(t); !res.Succeeded {
		t.Errorf("result %+v\n%s", res, s.c.log())
	}
}

// A configuration from GitHub holds the whole repository; terraform runs
// in the working directory, where the override file goes and is checked
// for.
func TestWorkingDirectory(t *testing.T) {
	s := newSetup(t, PlanPhase)
	envOut := filepath.Join(t.TempDir(), "env")
	s.o.Env = append(s.o.Env, "FAKE_ENV_OUT="+envOut)
	s.c.job.WorkingDirectory = "envs/prod"
	s.c.config = configArchive(t, map[string]string{"envs/prod/main.tf": "", "modules/vpc/main.tf": "", "zzzzzz_override.tf": ""})
	if res := s.run(t); !res.Succeeded {
		t.Fatalf("result %+v\n%s", res, s.c.log())
	}
	if _, err := os.Stat(filepath.Join(s.work, "config", "envs", "prod", OverrideFile)); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(s.work, "config", OverrideFile)); err == nil {
		t.Error("the override file was written at the root")
	}
	env, _ := os.ReadFile(envOut)
	if !strings.Contains(string(env), "PWD="+filepath.Join(s.work, "config", "envs", "prod")+"\n") {
		t.Errorf("terraform ran elsewhere:\n%s", env)
	}

	// A later override file in the working directory still stops the run.
	s = newSetup(t, PlanPhase)
	s.c.job.WorkingDirectory = "envs/prod"
	s.c.config = configArchive(t, map[string]string{"envs/prod/main.tf": "", "envs/prod/zzzzzz_override.tf": ""})
	if res := s.run(t); res.Reason != ReasonOverride {
		t.Errorf("result %+v\n%s", res, s.c.log())
	}
}

func TestWorkingDirectoryRefused(t *testing.T) {
	for _, wd := range []string{"missing", "main.tf", "../work", "/etc", "envs/../envs", "envs/", "link", "link/prod", `envs\prod`} {
		s := newSetup(t, PlanPhase)
		s.c.job.WorkingDirectory = wd
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for _, h := range []*tar.Header{
			{Name: "main.tf", Mode: 0o644, Typeflag: tar.TypeReg},
			{Name: "envs/prod/main.tf", Mode: 0o644, Typeflag: tar.TypeReg},
			{Name: "link", Linkname: "envs", Mode: 0o777, Typeflag: tar.TypeSymlink},
		} {
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
		}
		_ = tw.Close()
		_ = gz.Close()
		s.c.config = buf.Bytes()
		if res := s.run(t); res.Reason != ReasonSetup || s.commands(t) != nil {
			t.Errorf("%q: result %+v\n%s", wd, res, s.c.log())
		}
	}
}

func TestOverrideFiles(t *testing.T) {
	for name, want := range map[string]bool{
		"override.tf": true, "override.tf.json": true, "x_override.tf": true, "x_override.tf.json": true,
		"main.tf": false, "override.tfvars": false, "xoverride.tf": false,
	} {
		if isOverrideFile(name) != want {
			t.Errorf("isOverrideFile(%q) != %v", name, want)
		}
	}
	// The order is the byte order of names.
	if !("zzzzz_override.tf" > OverrideFile) || "zzzz_a_override.tf" > OverrideFile {
		t.Error("unexpected order")
	}
}

// A workspace that requires the dependency lock file has terraform init
// keep it as it is, in both phases, and the log says why before init.
func TestProviderLockRequired(t *testing.T) {
	for _, phase := range []string{PlanPhase, ApplyPhase} {
		t.Run(phase, func(t *testing.T) {
			s := newSetup(t, phase)
			s.c.job.ProviderLockRequired = true
			s.c.planFile = []byte("PLANFILE\n")
			if res := s.run(t); !res.Succeeded {
				t.Fatalf("result %+v\n%s", res, s.c.log())
			}
			if cmds := s.commands(t); len(cmds) < 2 || cmds[0] != "init -input=false -lockfile=readonly" {
				t.Errorf("commands = %q", cmds)
			}
			log := s.c.log()
			notice := strings.Index(log, "statecairn: "+LockRequiredNotice+"\n")
			if notice < 0 || notice > strings.Index(log, "fake ") {
				t.Errorf("log:\n%s", log)
			}
			if phase == ApplyPhase && !strings.HasPrefix(log, "statecairn: applying run run-1\nstatecairn: terraform 1.17.1\n\n") {
				t.Errorf("the first three lines of the apply log changed (RA4):\n%s", log)
			}
		})
	}
}

func TestApply(t *testing.T) {
	s := newSetup(t, ApplyPhase)
	s.c.state = []byte(`{"serial":1}`)
	s.c.planFile = []byte("PLANFILE\n")
	res := s.run(t)
	if !res.Succeeded {
		t.Fatalf("result %+v\n%s", res, s.c.log())
	}
	cmds := s.commands(t)
	if len(cmds) < 2 || cmds[1] != "apply -input=false "+filepath.Join(s.work, "plan.bin") {
		t.Errorf("commands = %q", cmds)
	}
	// The CLI skips the first three lines of an apply log.
	lines := strings.SplitN(s.c.log(), "\n", 4)
	if len(lines) != 4 || lines[0] != "statecairn: applying run run-1" || lines[1] != "statecairn: terraform 1.17.1" || lines[2] != "" || !strings.Contains(lines[3], "fake apply complete") {
		t.Errorf("log:\n%s", s.c.log())
	}
	if len(s.c.states) != 1 || strings.TrimSpace(string(s.c.states[0][0])) != `{"serial":2}` || !strings.Contains(string(s.c.states[0][1]), `"format_version"`) {
		t.Errorf("states = %q", s.c.states)
	}
}

func TestApplyStateWriteFails(t *testing.T) {
	s := newSetup(t, ApplyPhase)
	s.c.planFile = []byte("PLANFILE\n")
	s.c.putStateE = errors.New("refused")
	if res := s.run(t); res.Succeeded || res.Reason != ReasonStateWrite {
		t.Errorf("result %+v", res)
	}
}

func TestIntermediateState(t *testing.T) {
	s := newSetup(t, ApplyPhase)
	s.c.planFile = []byte("PLANFILE\n")
	s.o.Env = append(s.o.Env, "FAKE_APPLY_WAIT=1")
	s.o.StateMinInterval = time.Millisecond
	go func() {
		// Stop once the intermediate State has been sent.
		for {
			s.c.mu.Lock()
			n := len(s.c.states)
			s.c.mu.Unlock()
			if n > 0 {
				s.stop <- syscall.SIGTERM
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	res := s.run(t)
	if res.Succeeded || res.Reason != ReasonCanceled {
		t.Errorf("result %+v\n%s", res, s.c.log())
	}
	var serials []string
	for _, st := range s.c.states {
		serials = append(serials, strings.TrimSpace(string(st[0])))
	}
	// The intermediate State, then the one written on SIGINT.
	if !slices.Equal(serials, []string{`{"serial":2}`, `{"serial":3}`}) {
		t.Errorf("states = %q\n%s", serials, s.c.log())
	}
}

func TestHeartbeatCancel(t *testing.T) {
	s := newSetup(t, ApplyPhase)
	s.c.planFile = []byte("PLANFILE\n")
	s.o.Env = append(s.o.Env, "FAKE_APPLY_WAIT=1")
	go func() {
		// Cancel once the apply is under way (it has written a State).
		for {
			if _, err := os.Stat(filepath.Join(s.work, "state", "terraform.tfstate")); err == nil {
				s.c.mu.Lock()
				s.c.cancel = true
				s.c.mu.Unlock()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	res := s.run(t)
	if res.Reason != ReasonCanceled || !strings.Contains(s.c.log(), "fake apply interrupted") {
		t.Errorf("result %+v\n%s", res, s.c.log())
	}
	// The final State is sent after the cancel.
	if len(s.c.states) == 0 || strings.TrimSpace(string(s.c.states[len(s.c.states)-1][0])) != `{"serial":3}` {
		t.Errorf("states = %q", s.c.states)
	}
}

func TestCancelBeforeTerraform(t *testing.T) {
	s := newSetup(t, PlanPhase)
	s.stop <- syscall.SIGTERM
	res := s.run(t)
	if res.Succeeded {
		t.Errorf("result %+v", res)
	}
	for _, c := range s.commands(t) {
		if strings.HasPrefix(c, "plan") {
			t.Errorf("plan ran after the cancel: %q", s.commands(t))
		}
	}
}

// A workspace's variable cannot replace the role, token or session that
// the Job gives for web identity, in any case.
func TestProtectedWebIdentityEnv(t *testing.T) {
	for _, k := range []string{"AWS_ROLE_ARN", "aws_web_identity_token_file", "AWS_Role_Session_Name"} {
		if !protectedEnv(k) {
			t.Errorf("%s is not protected", k)
		}
	}
	if protectedEnv("AWS_REGION") {
		t.Error("AWS_REGION is protected")
	}
}

func TestAllowedEnv(t *testing.T) {
	got := AllowedEnv([]string{
		"AWS_CONTAINER_CREDENTIALS_FULL_URI=http://169.254.170.23/v1/credentials",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE=/var/run/secrets/pods.eks.amazonaws.com/serviceaccount/eks-pod-identity-token",
		"AWS_REGION=ap-northeast-1",
		"AWS_ROLE_ARN=arn:aws:iam::111122223333:role/sc-runner-sc-p-x-plan",
		"AWS_WEB_IDENTITY_TOKEN_FILE=/var/run/secrets/statecairn-aws/token",
		"AWS_ROLE_SESSION_NAME=run-1-plan",
		"STATECAIRN_API=https://runner-api.example.com",
		"AWS_ACCESS_KEY_ID=AKIAEXAMPLE",
		"HOME=/root",
		"PATH=/usr/local/bin",
		"NO_PROXY=10.0.0.0/8",
	})
	want := []string{
		"AWS_CONTAINER_CREDENTIALS_FULL_URI=http://169.254.170.23/v1/credentials",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE=/var/run/secrets/pods.eks.amazonaws.com/serviceaccount/eks-pod-identity-token",
		"AWS_REGION=ap-northeast-1",
		"AWS_ROLE_ARN=arn:aws:iam::111122223333:role/sc-runner-sc-p-x-plan",
		"AWS_WEB_IDENTITY_TOKEN_FILE=/var/run/secrets/statecairn-aws/token",
		"AWS_ROLE_SESSION_NAME=run-1-plan",
		"NO_PROXY=10.0.0.0/8",
	}
	if !slices.Equal(got, want) {
		t.Errorf("AllowedEnv = %q", got)
	}
}

// The final State is tried again while the API cannot take it, but a
// refusal is not. The run sends one heartbeat at
// start.
func TestFinalStateRetries(t *testing.T) {
	// Only the final State is counted: the watcher of intermediate States
	// would add a try when the machine is slow.
	setup := func() *setup {
		s := newSetup(t, ApplyPhase)
		s.c.planFile = []byte("PLANFILE\n")
		s.o.StatePollInterval = time.Hour
		return s
	}
	s := setup()
	s.c.putStateE = errors.New("connection refused")
	if res := s.run(t); res.Reason != ReasonStateWrite || s.c.putStateN != stateRetries {
		t.Errorf("unreachable API: %+v after %d tries", res, s.c.putStateN)
	}
	if s.c.heartbeat < 1 {
		t.Error("no heartbeat at start")
	}
	s = setup()
	s.c.putStateE = &statusError{path: "/state", status: 409}
	if res := s.run(t); res.Reason != ReasonStateWrite || s.c.putStateN != 1 {
		t.Errorf("refused: %+v after %d tries", res, s.c.putStateN)
	}
	s = setup()
	s.c.putStateE = &statusError{path: "/state", status: 503}
	if res := s.run(t); res.Reason != ReasonStateWrite || s.c.putStateN != stateRetries {
		t.Errorf("server error: %+v after %d tries", res, s.c.putStateN)
	}
}

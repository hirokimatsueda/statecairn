//go:build compat

package compattest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/api"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/logs"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runnerapi"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runs/procexec"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var update = flag.Bool("update", false, "rewrite golden files under testdata/")

// Set by TestMain: the terraform the CLI tests run, the release archive it
// came from (installTerraform sets it) and the statecairn-runner binary.
var terraformBin, terraformZip, runnerBin string

func TestMain(m *testing.M) {
	flag.Parse()
	dir, err := os.MkdirTemp("", "statecairn-terraform-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	terraformBin, err = installTerraform(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "install terraform:", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	runnerBin = filepath.Join(dir, "statecairn-runner")
	if out, err := exec.Command("go", "build", "-o", runnerBin, "github.com/hirokimatsueda/statecairn/cmd/statecairn-runner").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build statecairn-runner: %v\n%s", err, out)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// env is one test's server and terraform environment.
type env struct {
	t        *testing.T
	host     string // hostname[:port] for the cloud block
	dir      string // terraform working directory
	cliEnv   []string
	recorder *recorder

	// The database behind the server. admin has the migration role's
	// privileges, for setting up and inspecting rows; app is what the
	// server uses.
	admin *pgx.Conn
	app   *pgxpool.Pool
	// boot is the organization example-org, created as by the bootstrap
	// command. Its owner team's token is in the CLI configuration until
	// useToken replaces it.
	boot      *bootstrap.Result
	cliConfig string
	home      string // HOME of the terraform process

	// The fake KMS and S3 behind the server's State storage.
	kms *fakeaws.KMS
	s3  *fakeaws.S3
	// opts are the handler's options, for tests that change them.
	opts api.Options
	// The test executor and the queue that dispatches runs to it.
	exec      *runstest.Executor
	behavior  *testBehavior
	queue     *queue.Queue
	stopQueue func() // stops the queue's loop and waits for it
}

// startQueue runs q's loop until the returned function is called.
func startQueue(q *queue.Queue) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		q.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

// useTerraformExecutor makes the server run phases with the
// statecairn-runner binary as child processes (internal/runs/procexec),
// talking to the runner API over TLS, instead of the test executor. The
// runner downloads terraform from the executor's server and checks it
// against the registered SHA-256. Call it before running terraform.
func (e *env) useTerraformExecutor() {
	e.t.Helper()
	e.stopQueue()
	zipped, err := os.ReadFile(terraformZip)
	if err != nil {
		e.t.Fatal(err)
	}
	zipName := filepath.Base(terraformZip)
	pe := procexec.New(runnerBin, e.t.TempDir(), map[string][]byte{zipName: zipped})
	q, err := queue.New(e.app, queue.Config{Executor: pe, Artifacts: e.opts.States, HeartbeatTimeout: 2 * time.Minute})
	if err != nil {
		e.t.Fatal(err)
	}
	h, err := runnerapi.NewHandler(e.app, runnerapi.Options{Auth: pe, Queue: q, States: e.opts.States, Secrets: e.opts.Secrets})
	if err != nil {
		e.t.Fatal(err)
	}
	base, err := pe.Serve(h)
	if err != nil {
		e.t.Fatal(err)
	}
	// The release is registered as sync-tool-versions would, with the
	// executor's server as the mirror.
	platform := runtime.GOOS + "_" + runtime.GOARCH
	if _, err := e.admin.Exec(context.Background(), `INSERT INTO tool_versions (tool, version, os_arch, download_url, sha256, created_by)
VALUES ('terraform', $1, $2, $3, decode($4, 'hex'), 'system')
ON CONFLICT (tool, version, os_arch) DO UPDATE SET download_url = EXCLUDED.download_url, sha256 = EXCLUDED.sha256, enabled = true`,
		terraformVersion, platform, base+"/files/"+zipName, terraformZipSHA256[platform]); err != nil {
		e.t.Fatal(err)
	}
	stop := startQueue(q)
	e.queue, e.exec = q, nil
	e.stopQueue = func() {
		stop()
		pe.Close()
	}
	e.withOptions(func(o *api.Options) { o.Queue = q })
}

// holdPhases makes the executor leave phases running until the test
// finishes them with e.finishPhase.
func (e *env) holdPhases() { e.behavior.hold.Store(true) }

// holdApplies makes the executor finish plans but leave applies running.
func (e *env) holdApplies() { e.behavior.holdApplies.Store(true) }

// planChanges makes the executor's plans report changes.
func (e *env) planChanges() { e.behavior.changes.Store(true) }

// testBehavior is what the test executor does when a phase starts.
type testBehavior struct {
	hold, holdApplies, changes atomic.Bool
}

func (b *testBehavior) onStart(t *testing.T, db *pgxpool.Pool, q *queue.Queue) func(runs.Job) {
	return func(job runs.Job) {
		if b.hold.Load() || (job.Phase == runs.ApplyPhase && b.holdApplies.Load()) {
			return
		}
		res := queue.Result{Succeeded: true, HasChanges: job.Phase == runs.PlanPhase && b.changes.Load()}
		if err := finishPhase(db, q, job.RunID, job.Phase, res); err != nil {
			t.Errorf("finishing %s: %v", job.Name, err)
		}
	}
}

// testLog is what the test executor writes for a plan, in two chunks.
var testLog = []string{"statecairn test executor: phase started\n", "No changes. Your infrastructure matches the configuration.\n"}

// testApplyLog is what it writes for an apply. The CLI skips the first
// three lines of an apply log.
var testApplyLog = []string{"statecairn: applying (test executor)\n", "statecairn: terraform (none)\n", "\n",
	"Apply complete! Resources: 0 added, 0 changed, 0 destroyed.\n"}

// finishPhase writes the test log to the phase's log and finishes the
// phase with res; a failure writes one line.
func finishPhase(db *pgxpool.Pool, q *queue.Queue, runID string, phase runs.Phase, res queue.Result) error {
	ctx := context.Background()
	table, lines := "plans", testLog
	if phase == runs.ApplyPhase {
		table, lines = "applies", testApplyLog
	}
	if !res.Succeeded {
		lines = []string{"statecairn test executor: stopped\n"}
	}
	var logID string
	if err := db.QueryRow(ctx, `SELECT id FROM `+table+` WHERE run_id = $1`, runID).Scan(&logID); err != nil {
		return err
	}
	for i, chunk := range lines {
		if err := logs.Append(ctx, db, logID, i, []byte(chunk)); err != nil {
			return err
		}
	}
	return q.Finish(ctx, runID, phase, res)
}

// finishPhase finishes a held phase as a success without changes.
func (e *env) finishPhase(runID string, phase runs.Phase) {
	e.t.Helper()
	if err := finishPhase(e.app, e.queue, runID, phase, queue.Result{Succeeded: true}); err != nil {
		e.t.Fatal(err)
	}
}

// withOptions replaces the server's handler with one built from opts as
// changed by change. Call it before running terraform.
func (e *env) withOptions(change func(*api.Options)) {
	e.t.Helper()
	change(&e.opts)
	e.recorder.next = api.NewHandler(e.app, e.opts)
}

// newEnv creates a database with the organization example-org, starts the
// API server on it over TLS with a fresh test CA, and prepares a terraform
// working directory and CLI configuration for it.
func newEnv(t *testing.T) *env {
	t.Helper()
	// The default differs from the CLI's version, so that the CLI has to
	// change it (W-4).
	return newEnvVersions(t, []string{"1.17.0", terraformVersion})
}

// newEnvVersions is newEnv with the Terraform versions the server offers;
// the first is the default for new workspaces.
func newEnvVersions(t *testing.T, terraformVersions []string) *env {
	t.Helper()
	root := t.TempDir()

	caPEM, cert := newTestCertificates(t)
	caFile := filepath.Join(root, "ca.pem")
	writeFile(t, caFile, caPEM)

	admin, app := dbtest.Migrated(t)
	// The versions are registered as sync-tool-versions would.
	dbtest.SeedTerraformVersions(t, admin, terraformVersions...)
	boot, err := bootstrap.Run(context.Background(), app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}

	// The listener exists before the server starts, so the handler can be
	// given the server's own URL for capability URLs.
	rec := &recorder{}
	srv := httptest.NewUnstartedServer(rec)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	host := "localhost:" + port

	// State is kept in memory, sealed with a fake KMS that checks the
	// encryption context like KMS does.
	kms, s3 := fakeaws.NewKMS(), fakeaws.NewS3()
	sealer, err := envelope.New(kms, fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := envelope.New(kms, fakeaws.SecretsAliasARN)
	if err != nil {
		t.Fatal(err)
	}
	states, err := statestore.New(s3, sealer)
	if err != nil {
		t.Fatal(err)
	}
	// Runs are dispatched by the real queue. The executor runs nothing: it
	// writes a fixed log and finishes every phase at once as a success
	// (with changes if the test asks, env.planChanges), unless a test
	// holds it (env.holdPhases, env.holdApplies). A cancel ends the phase
	// as a runner would after SIGINT. env.useTerraformExecutor runs
	// terraform instead.
	exec := runstest.NewExecutor()
	runQueue, err := queue.New(app, queue.Config{Executor: exec})
	if err != nil {
		t.Fatal(err)
	}
	behavior := &testBehavior{}
	exec.SetOnStart(behavior.onStart(t, app, runQueue))
	exec.SetOnCancel(func(name string) {
		var runID, status string
		if err := app.QueryRow(context.Background(), `SELECT id, status FROM runs WHERE job_name = $1`, name).Scan(&runID, &status); err != nil {
			t.Errorf("canceling %s: %v", name, err)
			return
		}
		phase := runs.PlanPhase
		if status == string(runs.Applying) {
			phase = runs.ApplyPhase
		}
		if err := finishPhase(app, runQueue, runID, phase, queue.Result{Reason: "canceled"}); err != nil {
			t.Errorf("canceling %s: %v", name, err)
		}
	})
	stopQueue := startQueue(runQueue)
	opts := api.Options{PublicURL: "https://" + host, States: states, Secrets: secrets, Queue: runQueue}
	rec.next = api.NewHandler(app, opts)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	home := filepath.Join(root, "home")
	dir := filepath.Join(root, "work")
	for _, d := range []string{home, dir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e := &env{
		t:         t,
		host:      host,
		dir:       dir,
		recorder:  rec,
		admin:     admin,
		app:       app,
		boot:      boot,
		cliConfig: filepath.Join(root, "terraformrc"),
		home:      home,
		kms:       kms,
		s3:        s3,
		opts:      opts,
		exec:      exec,
		behavior:  behavior,
		queue:     runQueue,
		stopQueue: stopQueue,
		// The environment is built from scratch so that nothing from the
		// developer or CI environment (TF_*, proxies, credentials) reaches
		// terraform.
		cliEnv: []string{
			"HOME=" + home,
			"TF_CLI_CONFIG_FILE=" + filepath.Join(root, "terraformrc"),
			"SSL_CERT_FILE=" + caFile,
			"CHECKPOINT_DISABLE=1",
			"TF_IN_AUTOMATION=1",
			"TF_INPUT=0",
		},
	}
	t.Cleanup(func() { e.stopQueue() })
	e.useToken(boot.Token)
	return e
}

// useToken writes token to the CLI configuration. The recorder shows it
// as auth=token; any other Authorization header as auth=other.
func (e *env) useToken(token string) {
	e.t.Helper()
	writeFile(e.t, e.cliConfig, []byte(fmt.Sprintf("credentials %q {\n  token = %q\n}\n", e.host, token)))
	e.recorder.mu.Lock()
	e.recorder.token = token
	e.recorder.mu.Unlock()
}

// writeConfig writes main.tf. The placeholder HOSTNAME is replaced with
// the server's hostname and port.
func (e *env) writeConfig(tf string) {
	e.t.Helper()
	writeFile(e.t, filepath.Join(e.dir, "main.tf"), []byte(strings.ReplaceAll(tf, "HOSTNAME", e.host)))
}

// result is the outcome of one terraform command.
type result struct {
	exitCode int
	stdout   string
	stderr   string
}

func (e *env) terraform(args ...string) result {
	e.t.Helper()
	return e.terraformInput(nil, nil, args...)
}

// answer is a line to type once prompt has appeared on standard output.
type answer struct{ prompt, line string }

// terraformInput runs terraform with the extra environment variables env,
// which override the defaults, and types answers on its standard input.
func (e *env) terraformInput(answers []answer, env []string, args ...string) result {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, terraformBin, args...)
	cmd.Dir = e.dir
	cmd.Env = append(slices.Clone(e.cliEnv), env...)
	var stdout syncBuffer
	var stderr bytes.Buffer
	cmd.Stdin = &promptedInput{ctx: ctx, out: &stdout, answers: answers}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr) && ctx.Err() == nil:
	default:
		e.t.Fatalf("terraform %s: %v\nstderr:\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return result{exitCode: cmd.ProcessState.ExitCode(), stdout: stdout.String(), stderr: stderr.String()}
}

// checkGolden compares the recorded requests with testdata/<name>.golden.
func (e *env) checkGolden(name string) {
	e.t.Helper()
	got := e.recorder.String()
	path := filepath.Join("testdata", name+".golden")
	if *update {
		writeFile(e.t, path, []byte(got))
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		e.t.Fatalf("%v (run with -update to create it)", err)
	}
	if got != string(want) {
		e.t.Errorf("requests differ from %s\n--- got\n%s--- want\n%s", path, got, want)
	}
}

// recorder records every request in arrival order. Only properties that
// are stable across runs are kept; the Authorization header is reduced to
// whether it carried the configured token.
type recorder struct {
	next http.Handler

	mu    sync.Mutex
	token string
	lines []string
	ids   map[string]string // generated ID -> placeholder
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	req.Body = io.NopCloser(bytes.NewReader(body))
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	r.next.ServeHTTP(sw, req)

	r.mu.Lock()
	token := r.token
	r.mu.Unlock()
	auth := "none"
	switch v := req.Header.Get("Authorization"); {
	case token != "" && v == "Bearer "+token:
		auth = "token"
	case v != "":
		auth = "other"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", req.Method, req.URL.Path)
	if q := req.URL.Query(); len(q) > 0 {
		fmt.Fprintf(&b, "?%s", canonicalQuery(q))
	}
	fmt.Fprintf(&b, " -> %d\n", sw.status)
	fmt.Fprintf(&b, "  auth=%s", auth)
	for _, h := range []string{"Accept", "Content-Type", "Terraform-Version", "X-Terraform-Integration"} {
		if v := req.Header.Get(h); v != "" {
			fmt.Fprintf(&b, " %s=%s", strings.ToLower(h), url.QueryEscape(v))
		}
	}
	if bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
		// A configuration archive (gzip). Its size depends on main.tf,
		// which holds the server's random port.
		b.WriteString(" body=gzip\n")
	} else {
		fmt.Fprintf(&b, " body=%dB\n", len(body))
	}

	r.mu.Lock()
	r.lines = append(r.lines, r.stableIDs(b.String()))
	r.mu.Unlock()
}

func (r *recorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The CLI uploads the State and the JSON State at the same time
	// (tfe:state_version.go:308-318), so neighbouring uploads are put in a
	// stable order.
	lines := slices.Clone(r.lines)
	for i := 0; i < len(lines); {
		j := i
		for j < len(lines) && strings.HasPrefix(lines[j], "PUT /capability/") {
			j++
		}
		if j > i {
			sort.Strings(lines[i:j])
			i = j
		} else {
			i++
		}
	}
	return strings.Join(collapseLogReads(lines), "")
}

// logRead matches a read of a log URL (R-11) at a later offset.
var logRead = regexp.MustCompile(`^(GET /capability/v1/<token>\?limit=\d+&offset=)(\d+)( -> )`)

// collapseLogReads makes the reading of a log independent of timing. The
// CLI reads the log URL (R-11) from offset 0 and on, and between reads
// that return nothing it reads the plan or apply again (R-10, R-13); how
// often depends on how the runner's chunks arrive. Each such stretch is
// recorded as the first read, one later read (offset masked) and one
// read of the plan or apply.
func collapseLogReads(lines []string) []string {
	var out []string
	for i := 0; i < len(lines); {
		l := lines[i]
		if !strings.HasPrefix(l, "GET /capability/") || !strings.Contains(l, "&offset=0 ") {
			out = append(out, l)
			i++
			continue
		}
		out = append(out, l)
		var later, phase string
		j := i + 1
		for ; j < len(lines); j++ {
			switch m := logRead.FindStringSubmatch(lines[j]); {
			case m != nil && m[2] != "0":
				later = logRead.ReplaceAllString(lines[j], "${1}<n>${3}")
			case strings.HasPrefix(lines[j], "GET /api/v2/plans/") || strings.HasPrefix(lines[j], "GET /api/v2/applies/"):
				phase = lines[j]
			default:
				goto done
			}
		}
	done:
		for _, s := range []string{later, phase} {
			if s != "" {
				out = append(out, s)
			}
		}
		i = j
	}
	return out
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// newTestCertificates returns a throwaway CA certificate in PEM form and a
// server certificate signed by it for localhost and 127.0.0.1.
func newTestCertificates(t *testing.T) ([]byte, tls.Certificate) {
	t.Helper()
	now := time.Now()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "statecairn compat test CA"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), cert
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// generatedID matches the random IDs of internal/id.
var generatedID = regexp.MustCompile(`\b(org|prj|ws|team|at|sv|wsout|cv|run|plan|apply)-[0-9A-Za-z]{16}\b`)

// capabilityToken matches the token of a capability URL
// (internal/capability), which is random on every run.
var capabilityToken = regexp.MustCompile(`/capability/v1/[A-Za-z0-9_-]{43}\b`)

// stableIDs replaces generated IDs with placeholders numbered by first
// appearance, such as <ws-1>, and capability tokens with <token>. The
// caller holds r.mu.
func (r *recorder) stableIDs(s string) string {
	s = capabilityToken.ReplaceAllString(s, "/capability/v1/<token>")
	return generatedID.ReplaceAllStringFunc(s, func(id string) string {
		if r.ids == nil {
			r.ids = map[string]string{}
		}
		p, ok := r.ids[id]
		if !ok {
			prefix, _, _ := strings.Cut(id, "-")
			n := 1
			for _, v := range r.ids {
				if strings.HasPrefix(v, "<"+prefix+"-") {
					n++
				}
			}
			p = fmt.Sprintf("<%s-%d>", prefix, n)
			r.ids[id] = p
		}
		return p
	})
}

var taggedParam = regexp.MustCompile(`^filter\[tagged\]\[([0-9]+)\]\[(key|value)\]$`)

// canonicalQuery encodes q with a stable order. The CLI builds the tag
// filters (filter[tagged][i][...]) from a map, so their numbering changes
// from run to run; they are sorted by key and value and renumbered.
// Repeated values of other parameters are sorted too.
func canonicalQuery(q url.Values) string {
	tags := map[string][2]string{}
	out := url.Values{}
	for k, vs := range q {
		if m := taggedParam.FindStringSubmatch(k); m != nil {
			t := tags[m[1]]
			if m[2] == "key" {
				t[0] = vs[0]
			} else {
				t[1] = vs[0]
			}
			tags[m[1]] = t
			continue
		}
		vs = slices.Clone(vs)
		sort.Strings(vs)
		out[k] = vs
	}
	sorted := make([][2]string, 0, len(tags))
	for _, t := range tags {
		sorted = append(sorted, t)
	}
	slices.SortFunc(sorted, func(a, b [2]string) int { return strings.Compare(a[0]+"\x00"+a[1], b[0]+"\x00"+b[1]) })
	for i, t := range sorted {
		out.Set(fmt.Sprintf("filter[tagged][%d][key]", i), t[0])
		out.Set(fmt.Sprintf("filter[tagged][%d][value]", i), t[1])
	}
	return out.Encode()
}

// syncBuffer is a bytes.Buffer that may be read while terraform writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// promptedInput gives terraform one answer at a time, each after its
// prompt has been printed. The CLI reads every prompt through a new
// buffered reader (tf:internal/command/ui_input.go), so input written
// ahead of time would be swallowed by the first prompt.
type promptedInput struct {
	ctx     context.Context
	out     *syncBuffer
	answers []answer
	seen    int // bytes of output already matched
}

func (p *promptedInput) Read(b []byte) (int, error) {
	if len(p.answers) == 0 {
		return 0, io.EOF
	}
	a := p.answers[0]
	for {
		out := p.out.String()
		if i := strings.Index(out[p.seen:], a.prompt); i >= 0 {
			p.seen += i + len(a.prompt)
			break
		}
		select {
		case <-p.ctx.Done():
			return 0, p.ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	p.answers = p.answers[1:]
	return copy(b, a.line+"\n"), nil
}

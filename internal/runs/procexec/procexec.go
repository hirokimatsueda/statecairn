// Package procexec runs each phase with the statecairn-runner binary as a
// child process, for the compatibility tests only.
// It stands in for the Kubernetes executor: it serves the
// runner API over TLS on a local port, gives each job a random token the
// way a Pod gets a projected token, and cancels a job with SIGTERM the way
// deleting a Job does. Production code must not import it.
package procexec

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/hirokimatsueda/statecairn/internal/runnerapi"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

// Executor runs jobs as runner processes.
type Executor struct {
	binary, dir string
	files       map[string][]byte

	mu     sync.Mutex
	srv    *httptest.Server
	caFile string
	jobs   map[string]*job
	tokens map[string]runnerapi.Identity
	wg     sync.WaitGroup
}

type job struct {
	state runs.JobState
	cmd   *exec.Cmd
	token string
}

// New returns an executor that runs binary with one directory per job
// under dir. files are served at /files/<name> on the same TLS server as
// the runner API (the terraform release, as a mirror would).
func New(binary, dir string, files map[string][]byte) *Executor {
	return &Executor{binary: binary, dir: dir, files: files, jobs: map[string]*job{}, tokens: map[string]runnerapi.Identity{}}
}

// Serve starts the TLS server with the runner API h and returns its URL.
func (e *Executor) Serve(h http.Handler) (string, error) {
	mux := http.NewServeMux()
	mux.Handle(runnerapi.Prefix+"/", h)
	mux.HandleFunc("GET /files/{name}", func(w http.ResponseWriter, r *http.Request) {
		b, ok := e.files[r.PathValue("name")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.StartTLS()
	caFile := filepath.Join(e.dir, "ca.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, cert, 0o600); err != nil {
		srv.Close()
		return "", err
	}
	e.mu.Lock()
	e.srv, e.caFile = srv, caFile
	e.mu.Unlock()
	return srv.URL, nil
}

// Authenticate implements runnerapi.Authenticator: a job's token is valid
// while its process runs, as a projected token is while its Pod exists.
func (e *Executor) Authenticate(r *http.Request) (runnerapi.Identity, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	e.mu.Lock()
	defer e.mu.Unlock()
	id, found := e.tokens[tok]
	if !ok || !found {
		return runnerapi.Identity{}, runnerapi.ErrUnauthenticated
	}
	return id, nil
}

// Start runs the job's runner; a job of the same name runs once.
func (e *Executor) Start(_ context.Context, j runs.Job) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.srv == nil {
		return errors.New("procexec: not serving")
	}
	if _, ok := e.jobs[j.Name]; ok {
		return nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	token := hex.EncodeToString(b)
	// The work directory has the same path in both phases of a run, as
	// /work in a Job: the plan file records the State's path. It is empty
	// at the start of each job, as an emptyDir.
	root := filepath.Join(e.dir, j.Name)
	work := filepath.Join(e.dir, j.RunID, "work")
	home, tokenFile := filepath.Join(root, "home"), filepath.Join(root, "token")
	if err := os.RemoveAll(work); err != nil {
		return err
	}
	for _, d := range []string{work, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		return err
	}
	cmd := exec.Command(e.binary)
	cmd.Env = []string{
		"STATECAIRN_RUNNER_API=" + e.srv.URL,
		"STATECAIRN_RUNNER_TOKEN_FILE=" + tokenFile,
		"STATECAIRN_RUNNER_CA_FILE=" + e.caFile,
		"STATECAIRN_RUNNER_WORK_DIR=" + work,
		"HOME=" + home,
	}
	out, err := os.Create(filepath.Join(root, "runner.log"))
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		out.Close()
		return err
	}
	jb := &job{state: runs.JobRunning, cmd: cmd, token: token}
	e.jobs[j.Name] = jb
	e.tokens[token] = runnerapi.Identity{RunID: j.RunID, Phase: j.Phase}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		err := cmd.Wait()
		out.Close()
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.tokens, token)
		jb.state = runs.JobSucceeded
		if err != nil {
			jb.state = runs.JobFailed
		}
	}()
	return nil
}

// List reports the jobs.
func (e *Executor) List(context.Context) ([]runs.JobStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]runs.JobStatus, 0, len(e.jobs))
	for name, j := range e.jobs {
		out = append(out, runs.JobStatus{Name: name, State: j.state})
	}
	return out, nil
}

// Cancel sends SIGTERM to the runner, as deleting a Job does.
func (e *Executor) Cancel(_ context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if j, ok := e.jobs[name]; ok && j.state == runs.JobRunning {
		return j.cmd.Process.Signal(syscall.SIGTERM)
	}
	return nil
}

// Delete kills the runner and forgets the job.
func (e *Executor) Delete(_ context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if j, ok := e.jobs[name]; ok {
		if j.state == runs.JobRunning {
			_ = j.cmd.Process.Kill()
		}
		delete(e.tokens, j.token)
		delete(e.jobs, name)
	}
	return nil
}

// Close kills the runners, waits for them and stops the server.
func (e *Executor) Close() {
	e.mu.Lock()
	for _, j := range e.jobs {
		if j.state == runs.JobRunning {
			_ = j.cmd.Process.Kill()
		}
	}
	srv := e.srv
	e.mu.Unlock()
	e.wg.Wait()
	if srv != nil {
		srv.Close()
	}
}

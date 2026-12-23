// Package runstest provides an executor for tests. Production code must
// not import it.
package runstest

import (
	"context"
	"errors"
	"sync"

	"github.com/hirokimatsueda/statecairn/internal/runs"
)

// Executor records the jobs it is given and runs none of them. Tests set
// job states, count starts, and may react to each start (SetOnStart).
type Executor struct {
	mu        sync.Mutex
	onStart   func(runs.Job)
	onCancel  func(string)
	cancels   []string
	jobs      map[string]runs.JobStatus
	starts    map[string]int
	startErr  error
	deleteErr error
}

// NewExecutor returns an executor with no jobs.
func NewExecutor() *Executor {
	return &Executor{jobs: map[string]runs.JobStatus{}, starts: map[string]int{}}
}

// Start records job as running; a job of the same name is kept once, as
// with Kubernetes names.
func (e *Executor) Start(_ context.Context, job runs.Job) error {
	e.mu.Lock()
	if e.startErr != nil {
		err := e.startErr
		e.mu.Unlock()
		return err
	}
	e.starts[job.Name]++
	_, exists := e.jobs[job.Name]
	if !exists {
		e.jobs[job.Name] = runs.JobStatus{Name: job.Name, State: runs.JobRunning}
	}
	hook := e.onStart
	e.mu.Unlock()
	if !exists && hook != nil {
		hook(job)
	}
	return nil
}

// SetOnStart sets a function called after each new job is recorded,
// outside the executor's lock (to finish the phase, for example); nil
// removes it.
func (e *Executor) SetOnStart(f func(runs.Job)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onStart = f
}

// List returns the recorded jobs.
func (e *Executor) List(context.Context) ([]runs.JobStatus, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]runs.JobStatus, 0, len(e.jobs))
	for _, j := range e.jobs {
		out = append(out, j)
	}
	return out, nil
}

// Delete forgets the job, or fails as set by FailDeletes.
func (e *Executor) Delete(_ context.Context, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.deleteErr != nil {
		return e.deleteErr
	}
	delete(e.jobs, name)
	return nil
}

// FailDeletes makes Delete fail with err; nil lets it succeed again.
func (e *Executor) FailDeletes(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deleteErr = err
}

// Cancel records the request and calls the function set by SetOnCancel,
// outside the executor's lock (to end the phase as a runner would).
func (e *Executor) Cancel(_ context.Context, name string) error {
	e.mu.Lock()
	e.cancels = append(e.cancels, name)
	hook := e.onCancel
	e.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	return nil
}

// SetOnCancel sets the function Cancel calls; nil removes it.
func (e *Executor) SetOnCancel(f func(name string)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onCancel = f
}

// Cancels returns the names Cancel was called with, in order.
func (e *Executor) Cancels() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.cancels...)
}

// Starts returns how many times each job name was handed to Start.
func (e *Executor) Starts() map[string]int {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]int, len(e.starts))
	for k, v := range e.starts {
		out[k] = v
	}
	return out
}

// SetState sets a job's state, as if it had ended.
func (e *Executor) SetState(name string, s runs.JobState) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.jobs[name]; !ok {
		return errors.New("runstest: no such job")
	}
	e.jobs[name] = runs.JobStatus{Name: name, State: s}
	return nil
}

// Forget drops a job without a trace, as if it had vanished.
func (e *Executor) Forget(name string) { _ = e.Delete(context.Background(), name) }

// FailStarts makes every later Start return err (nil restores them).
func (e *Executor) FailStarts(err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.startErr = err
}

// Has reports whether the executor knows the job.
func (e *Executor) Has(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.jobs[name]
	return ok
}

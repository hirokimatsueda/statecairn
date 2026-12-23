package runnerapi

import (
	"net/http"
	"sync"
)

// Limits of requests that carry a whole object (a configuration, a State,
// a plan file: up to 64 MiB, held sealed and opened at once). Without them
// the code of one plan could exhaust the API Pod's memory and the KMS
// quota through its Pod's token.
const (
	maxHeavyPerRun = 2
	maxHeavy       = 6
)

type limiter struct {
	mu     sync.Mutex
	total  int
	perRun map[string]int
}

func newLimiter() *limiter { return &limiter{perRun: map[string]int{}} }

func (l *limiter) acquire(runID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= maxHeavy || l.perRun[runID] >= maxHeavyPerRun {
		return false
	}
	l.total++
	l.perRun[runID]++
	return true
}

func (l *limiter) release(runID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	if l.perRun[runID]--; l.perRun[runID] <= 0 {
		delete(l.perRun, runID)
	}
}

// heavy runs f within the limits, or answers 503 so that the runner tries
// again.
func (h *handler) heavy(f func(http.ResponseWriter, *http.Request, *call)) func(http.ResponseWriter, *http.Request, *call) {
	return func(w http.ResponseWriter, r *http.Request, c *call) {
		if !h.limits.acquire(c.RunID) {
			w.Header().Set("Retry-After", "2")
			errorStatus(w, http.StatusServiceUnavailable, "busy, try again")
			return
		}
		defer h.limits.release(c.RunID)
		f(w, r, c)
	}
}

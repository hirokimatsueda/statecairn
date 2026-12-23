package api

import (
	"net/http"
	"sync"

	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
)

// defaultBodyBudget bounds the memory that State uploads and downloads may
// hold at once in one process. A body is held whole,
// with its sealed or opened copy, so each request reserves twice its size;
// a 64 MiB State takes half of the budget.
const defaultBodyBudget = 256 << 20

// byteBudget is a counter of reserved bytes. It never waits: a request that
// does not fit is refused, so that slow clients cannot queue up memory.
type byteBudget struct {
	mu   sync.Mutex
	used int64
	max  int64
}

func newByteBudget(max int64) *byteBudget { return &byteBudget{max: max} }

// tryAcquire reserves n bytes if they fit.
func (b *byteBudget) tryAcquire(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 0 || n > b.max-b.used {
		return false
	}
	b.used += n
	return true
}

func (b *byteBudget) release(n int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.used -= n
}

// errBusy answers a State upload or download that does not fit in the
// budget. 503 says the condition is temporary.
var errBusy = &jsonapi.Error{Status: http.StatusServiceUnavailable, Title: "service unavailable",
	Detail: "the server is handling too much State data at once; retry later"}

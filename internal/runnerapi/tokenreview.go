package runnerapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/kube"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

// Audience is the audience of the runner's projected token.
const Audience = "statecairn-runner"

// The labels the Kubernetes executor puts on a runner Pod.
const (
	LabelRun   = "statecairn.hirokimatsueda.github.io/run"
	LabelPhase = "statecairn.hirokimatsueda.github.io/phase"
)

// cacheTTL is how long an accepted token is trusted without asking the API
// server again. A runner sends a log chunk every second; a Pod deleted
// within this time keeps its token working until it expires here. A
// refused token is remembered as long, so that sending it again does not
// ask the API server again.
const cacheTTL = 30 * time.Second

// Reviews are limited to reviewRate a second, in bursts of reviewBurst:
// unknown tokens cannot make the API server work without bound.
// Past the limit the request is answered 503.
const (
	reviewRate  = 10
	reviewBurst = 30
)

// errReviewLimit is returned when too many tokens are being reviewed.
var errReviewLimit = errors.New("runnerapi: too many token reviews")

// TokenReviewAuth authenticates runners by their projected ServiceAccount
// token. The token must be valid for Audience
// and bound to a Pod in Namespace that still exists with the same UID, is
// owned by the Job of its run and phase, and carries their labels.
type TokenReviewAuth struct {
	Kube      *kube.Client
	Namespace string
	// JobName is the Job name for a run and phase (queue.JobName).
	JobName func(runID string, phase runs.Phase) string
	now     func() time.Time

	mu     sync.Mutex
	cache  map[[sha256.Size]byte]cached
	tokens float64   // review budget left
	filled time.Time // when tokens was last topped up
}

type cached struct {
	id      Identity
	refused bool
	expires time.Time
}

// Authenticate implements Authenticator.
func (a *TokenReviewAuth) Authenticate(r *http.Request) (Identity, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return Identity{}, ErrUnauthenticated
	}
	now := time.Now
	if a.now != nil {
		now = a.now
	}
	key := sha256.Sum256([]byte(token))
	a.mu.Lock()
	if c, ok := a.cache[key]; ok && now().Before(c.expires) {
		a.mu.Unlock()
		if c.refused {
			return Identity{}, ErrUnauthenticated
		}
		return c.id, nil
	}
	if !a.take(now()) {
		a.mu.Unlock()
		return Identity{}, errReviewLimit
	}
	a.mu.Unlock()

	id, err := a.review(r.Context(), token)
	if err != nil && !errors.Is(err, ErrUnauthenticated) {
		return Identity{}, err // not cached: the API server may answer later
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cache == nil {
		a.cache = map[[sha256.Size]byte]cached{}
	}
	for k, c := range a.cache {
		if !now().Before(c.expires) {
			delete(a.cache, k)
		}
	}
	a.cache[key] = cached{id: id, refused: err != nil, expires: now().Add(cacheTTL)}
	return id, err
}

// take spends one review from the budget; the caller holds mu.
func (a *TokenReviewAuth) take(now time.Time) bool {
	if a.filled.IsZero() {
		a.tokens, a.filled = reviewBurst, now
	}
	a.tokens = min(reviewBurst, a.tokens+now.Sub(a.filled).Seconds()*reviewRate)
	a.filled = now
	if a.tokens < 1 {
		return false
	}
	a.tokens--
	return true
}

// review checks a token with TokenReview and the Pod it is bound to. Any
// failure is ErrUnauthenticated, except when the API server cannot be
// asked.
func (a *TokenReviewAuth) review(ctx context.Context, token string) (Identity, error) {
	st, err := a.Kube.TokenReview(ctx, token, Audience)
	if err != nil {
		return Identity{}, err
	}
	if !st.Authenticated || !slices.Contains(st.Audiences, Audience) {
		return Identity{}, ErrUnauthenticated
	}
	// system:serviceaccount:<namespace>:<name>
	if !strings.HasPrefix(st.User.Username, "system:serviceaccount:"+a.Namespace+":") {
		return Identity{}, ErrUnauthenticated
	}
	podName, podUID := first(st.User.Extra[kube.ExtraPodName]), first(st.User.Extra[kube.ExtraPodUID])
	if podName == "" || podUID == "" {
		return Identity{}, ErrUnauthenticated // not a token bound to a Pod
	}
	pod, err := a.Kube.Pod(ctx, a.Namespace, podName)
	if kube.IsNotFound(err) {
		return Identity{}, ErrUnauthenticated
	} else if err != nil {
		return Identity{}, err
	}
	if pod.Metadata.UID != podUID {
		return Identity{}, ErrUnauthenticated
	}
	id := Identity{RunID: pod.Metadata.Labels[LabelRun], Phase: runs.Phase(pod.Metadata.Labels[LabelPhase]), Pod: podName + "/" + podUID}
	if id.RunID == "" || (id.Phase != runs.PlanPhase && id.Phase != runs.ApplyPhase) {
		return Identity{}, ErrUnauthenticated
	}
	// The Pod must belong to the Job statecairn created for that run and
	// phase, so that labels on another Pod name nothing.
	want := a.JobName(id.RunID, id.Phase)
	owned := false
	for _, o := range pod.Metadata.OwnerReferences {
		if o.Kind == "Job" && o.APIVersion == "batch/v1" && o.Name == want && o.Controller != nil && *o.Controller {
			owned = true
		}
	}
	if !owned {
		return Identity{}, ErrUnauthenticated
	}
	return id, nil
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}

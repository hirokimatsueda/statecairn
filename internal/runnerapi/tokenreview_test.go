package runnerapi

import (
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/kube"
	"github.com/hirokimatsueda/statecairn/internal/runs"
)

const runnerNS = "statecairn-runners"

func jobName(runID string, phase runs.Phase) string { return "sc-" + runID + "-" + string(phase) }

// fakeKube answers TokenReviews and Pod reads from tables.
type fakeKube struct {
	mu      sync.Mutex
	reviews map[string]kube.TokenReviewStatus // by token
	pods    map[string]kube.Pod               // by name
	fail    bool
	asked   int
}

func (f *fakeKube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer api-token" {
		http.Error(w, `{"reason":"Unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if f.fail {
		http.Error(w, `{"reason":"InternalError","message":"secret detail"}`, http.StatusInternalServerError)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/apis/authentication.k8s.io/v1/tokenreviews":
		f.asked++
		var in struct {
			Spec struct {
				Token     string   `json:"token"`
				Audiences []string `json:"audiences"`
			} `json:"spec"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Spec.Audiences) != 1 || in.Spec.Audiences[0] != Audience {
			http.Error(w, "{}", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": f.reviews[in.Spec.Token]})
	default:
		pod, ok := f.pods[path.Base(r.URL.Path)]
		if r.Method != http.MethodGet || path.Dir(r.URL.Path) != "/api/v1/namespaces/"+runnerNS+"/pods" || !ok {
			http.Error(w, `{"reason":"NotFound"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(pod)
	}
}

func newAuth(t *testing.T) (*TokenReviewAuth, *fakeKube) {
	t.Helper()
	f := &fakeKube{reviews: map[string]kube.TokenReviewStatus{}, pods: map[string]kube.Pod{}}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	ca, token := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "token")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("api-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := kube.New(srv.URL, ca, token)
	if err != nil {
		t.Fatal(err)
	}
	return &TokenReviewAuth{Kube: k, Namespace: runnerNS, JobName: jobName}, f
}

// runnerPod registers a valid token and its Pod for run-1's plan.
func (f *fakeKube) runnerPod(token, pod string) {
	st := kube.TokenReviewStatus{Authenticated: true, Audiences: []string{Audience}}
	st.User.Username = "system:serviceaccount:" + runnerNS + ":sc-ws-1"
	st.User.Extra = map[string][]string{kube.ExtraPodName: {pod}, kube.ExtraPodUID: {"uid-" + pod}}
	f.reviews[token] = st
	yes := true
	f.pods[pod] = kube.Pod{Metadata: kube.ObjectMeta{Name: pod, Namespace: runnerNS, UID: "uid-" + pod,
		Labels:          map[string]string{LabelRun: "run-1", LabelPhase: "plan"},
		OwnerReferences: []kube.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: jobName("run-1", runs.PlanPhase), Controller: &yes}}}}
}

func request(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, Prefix+"/job", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func TestTokenReview(t *testing.T) {
	a, f := newAuth(t)
	f.runnerPod("tok", "pod-1")
	clock := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return clock }

	id, err := a.Authenticate(request("tok"))
	if err != nil || id != (Identity{RunID: "run-1", Phase: runs.PlanPhase, Pod: "pod-1/uid-pod-1"}) {
		t.Fatalf("Authenticate = %+v, %v", id, err)
	}
	// Cached for a while, then asked again.
	if _, err := a.Authenticate(request("tok")); err != nil || f.asked != 1 {
		t.Errorf("cached: %v, asked %d", err, f.asked)
	}
	clock = clock.Add(cacheTTL + time.Second)
	if _, err := a.Authenticate(request("tok")); err != nil || f.asked != 2 {
		t.Errorf("after the TTL: %v, asked %d", err, f.asked)
	}
	// A Pod that is gone takes its token with it, once the cache expires.
	delete(f.pods, "pod-1")
	clock = clock.Add(cacheTTL + time.Second)
	if _, err := a.Authenticate(request("tok")); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("deleted Pod: %v", err)
	}
}

func TestTokenReviewRefuses(t *testing.T) {
	cases := map[string]func(f *fakeKube){
		"unknown token": func(f *fakeKube) { delete(f.reviews, "tok") },
		"not authenticated": func(f *fakeKube) {
			st := f.reviews["tok"]
			st.Authenticated = false
			f.reviews["tok"] = st
		},
		"other audience": func(f *fakeKube) {
			st := f.reviews["tok"]
			st.Audiences = []string{"https://kubernetes.default.svc"}
			f.reviews["tok"] = st
		},
		"other namespace": func(f *fakeKube) {
			st := f.reviews["tok"]
			st.User.Username = "system:serviceaccount:statecairn:statecairn-api"
			f.reviews["tok"] = st
		},
		"not bound to a Pod": func(f *fakeKube) {
			st := f.reviews["tok"]
			st.User.Extra = nil
			f.reviews["tok"] = st
		},
		"Pod gone": func(f *fakeKube) { delete(f.pods, "pod-1") },
		"Pod replaced": func(f *fakeKube) {
			p := f.pods["pod-1"]
			p.Metadata.UID = "uid-other"
			f.pods["pod-1"] = p
		},
		"no run label": func(f *fakeKube) { delete(f.pods["pod-1"].Metadata.Labels, LabelRun) },
		"bad phase":    func(f *fakeKube) { f.pods["pod-1"].Metadata.Labels[LabelPhase] = "destroy" },
		"labels of another run": func(f *fakeKube) {
			f.pods["pod-1"].Metadata.Labels[LabelRun] = "run-2"
		},
		"not owned by a Job": func(f *fakeKube) {
			p := f.pods["pod-1"]
			p.Metadata.OwnerReferences = nil
			f.pods["pod-1"] = p
		},
		"owner not controller": func(f *fakeKube) {
			p := f.pods["pod-1"]
			p.Metadata.OwnerReferences[0].Controller = nil
			f.pods["pod-1"] = p
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			a, f := newAuth(t)
			f.runnerPod("tok", "pod-1")
			change(f)
			if _, err := a.Authenticate(request("tok")); !errors.Is(err, ErrUnauthenticated) {
				t.Errorf("err = %v", err)
			}
		})
	}
	a, _ := newAuth(t)
	if _, err := a.Authenticate(request("")); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("no token: %v", err)
	}
}

// When the API server cannot answer, the runner is not told it is
// unauthenticated (the handler answers 503), and nothing is cached.
func TestTokenReviewUnavailable(t *testing.T) {
	a, f := newAuth(t)
	f.runnerPod("tok", "pod-1")
	f.fail = true
	_, err := a.Authenticate(request("tok"))
	var se *kube.StatusError
	if err == nil || errors.Is(err, ErrUnauthenticated) || !errors.As(err, &se) || se.Code != 500 || se.Reason != "InternalError" {
		t.Fatalf("err = %v", err)
	}
	if err.Error() != "kube: status 500 InternalError" {
		t.Errorf("the message carries the API server's text: %v", err)
	}
	f.fail = false
	if _, err := a.Authenticate(request("tok")); err != nil || f.asked != 1 {
		t.Errorf("after recovery: %v, asked %d", err, f.asked)
	}
}

func TestKubeNew(t *testing.T) {
	for _, base := range []string{"http://10.0.0.1:443", "https://10.0.0.1/api", "https://u:p@10.0.0.1"} {
		if _, err := kube.New(base, "/nonexistent", "/nonexistent"); err == nil {
			t.Errorf("%s accepted", base)
		}
	}
	if _, err := kube.InCluster(func(string) string { return "" }); err == nil {
		t.Error("InCluster outside a cluster")
	}
}

// A refused token is remembered, and reviews are limited: unknown tokens
// cannot make the API server work without bound.
func TestTokenReviewLimits(t *testing.T) {
	a, f := newAuth(t)
	clock := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return clock }
	for i := 0; i < 3; i++ {
		if _, err := a.Authenticate(request("unknown")); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("unknown token: %v", err)
		}
	}
	if f.asked != 1 {
		t.Errorf("the refused token was reviewed %d times", f.asked)
	}
	// Many different tokens at once run out of the budget: 503, not 401.
	var limited error
	for i := 0; i < reviewBurst+5 && limited == nil; i++ {
		if _, err := a.Authenticate(request(fmt.Sprintf("other-%d", i))); !errors.Is(err, ErrUnauthenticated) {
			limited = err
		}
	}
	if !errors.Is(limited, errReviewLimit) {
		t.Fatalf("no limit: %v", limited)
	}
	// The budget comes back with time.
	clock = clock.Add(time.Second)
	f.runnerPod("tok", "pod-1")
	if _, err := a.Authenticate(request("tok")); err != nil {
		t.Errorf("after a second: %v", err)
	}
}

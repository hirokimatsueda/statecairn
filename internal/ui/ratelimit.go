package ui

import (
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
)

// Sign-in is limited per client address, because each attempt makes the
// server call GitHub with the App's credentials; unlimited attempts could
// get the App throttled and lock everyone out.
// The limit is per process: with two API replicas, a client gets up
// to twice as many. Other routes rely on the load balancer or WAF
// (threat-model RR-11).
const (
	loginBurst    = 10          // attempts allowed at once
	loginInterval = time.Minute // and one more per this interval
	// limiterMaxKeys bounds the memory: beyond it, addresses with a full
	// bucket are forgotten first.
	limiterMaxKeys = 10000
)

// limiter is a token bucket per key.
type limiter struct {
	mu       sync.Mutex
	burst    float64
	interval time.Duration
	now      func() time.Time
	buckets  map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(burst int, interval time.Duration) *limiter {
	return &limiter{burst: float64(burst), interval: interval, now: time.Now, buckets: map[string]*bucket{}}
}

// allow takes a token for key. When none is left it returns false and how
// long until the next one.
func (l *limiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= limiterMaxKeys {
			l.prune(now)
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens = min(l.burst, b.tokens+float64(now.Sub(b.last))/float64(l.interval))
	b.last = now
	if b.tokens < 1 {
		return false, time.Duration((1 - b.tokens) * float64(l.interval))
	}
	b.tokens--
	return true, 0
}

// prune forgets buckets that have refilled. If all are still in use, it
// forgets all of them rather than grow without bound.
func (l *limiter) prune(now time.Time) {
	for k, b := range l.buckets {
		if b.tokens+float64(now.Sub(b.last))/float64(l.interval) >= l.burst {
			delete(l.buckets, k)
		}
	}
	if len(l.buckets) >= limiterMaxKeys {
		clear(l.buckets)
	}
}

// limited wraps a sign-in handler with the per-address limit. The address
// is the one the API layer determined (trusting X-Forwarded-For only from
// trusted proxies); without it, the peer address.
func (h *handler) limited(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := audit.ClientIP(r.Context())
		if key == "" {
			key, _, _ = net.SplitHostPort(r.RemoteAddr)
		}
		if ok, wait := h.loginLimit.allow(key); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
			h.render(w, r, http.StatusTooManyRequests, "error", pageData{Message: "Too many sign-in attempts. Wait a while, then try again."})
			return
		}
		next(w, r)
	}
}

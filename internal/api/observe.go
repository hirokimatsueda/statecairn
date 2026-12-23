package api

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/capability"
)

// RequestIDHeader carries the request ID in every response, so that a user
// can quote it and an operator can find the matching log and audit
// entries.
const RequestIDHeader = "X-Request-Id"

// observe gives every request an ID and a client address for audit
// entries, and logs one line per request when it ends.
//
// The log line has the method, the path, the status, the response size,
// the duration, the client address and the request ID. It never has
// headers or the query string: Authorization carries tokens. Capability
// URLs carry their token in the path,
// which is replaced by capability.RedactPath.
func (s *server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := newRequestID()
		ip := clientIP(r, s.trustedProxies)
		w.Header().Set(RequestIDHeader, id)
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(sw, r.WithContext(audit.WithSource(r.Context(), id, ip)))

		s.logger.LogAttrs(r.Context(), slog.LevelInfo, "request",
			slog.String("request_id", id),
			slog.String("method", r.Method),
			slog.String("path", capability.RedactPath(r.URL.Path)),
			slog.Int("status", sw.status),
			slog.Int64("bytes", sw.bytes),
			slog.Int64("duration_ms", time.Since(start).Milliseconds()),
			slog.String("client_ip", ip),
		)
	})
}

func newRequestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails (Go 1.24 and later)
	return hex.EncodeToString(b)
}

// clientIP returns the client's address.
// X-Forwarded-For is read only when the peer is a trusted proxy, so a
// request that reaches the server directly cannot claim another address.
// Then the entries are walked from the
// right, past the addresses of trusted proxies, and the first other address
// is the client. An entry that is not an address stops the walk at the last
// trusted hop.
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	peer, ok := parseAddr(r.RemoteAddr, true)
	if !ok {
		return ""
	}
	if !inPrefixes(peer, trusted) {
		return peer.String()
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	last := peer
	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseAddr(strings.TrimSpace(hops[i]), false)
		if !ok {
			break
		}
		if !inPrefixes(a, trusted) {
			return a.String()
		}
		last = a
	}
	return last.String()
}

// parseAddr reads an IP address, or host:port when withPort is set.
func parseAddr(s string, withPort bool) (netip.Addr, bool) {
	if withPort {
		host, _, err := net.SplitHostPort(s)
		if err != nil {
			return netip.Addr{}, false
		}
		s = host
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

func inPrefixes(a netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// statusWriter records the status and size of a response.
type statusWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

package notify

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// at returns a destination that sends to a test server. LoadDestinations
// would refuse its URL, which is why tests build it directly.
func at(srv *httptest.Server) *Destination {
	return &Destination{name: "team-a", url: srv.URL + "/services/T0001/B0002/" + secretPart}
}

// TestSendRequest: the request is a POST of the payload as JSON to the
// webhook's path.
func TestSendRequest(t *testing.T) {
	var got struct {
		method, path, contentType, body string
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.path, got.contentType, got.body = r.Method, r.URL.Path, r.Header.Get("Content-Type"), string(b)
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	res := NewClient().Send(context.Background(), at(srv), []byte(`{"text":"hello"}`))
	if res.Outcome != Sent || res.Error != "" {
		t.Errorf("result: %+v", res)
	}
	if got.method != http.MethodPost || got.path != "/services/T0001/B0002/"+secretPart || got.contentType != "application/json" || got.body != `{"text":"hello"}` {
		t.Errorf("request: %+v", got)
	}
}

// TestSendAnswers covers each kind of answer, with answers in the form of
// Slack's documentation (status, an error code as the body).
func TestSendAnswers(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		retryAfter string
		body       string
		outcome    Outcome
		after      time.Duration
		err        string
	}{
		{"ok", 200, "", "ok", Sent, 0, ""},
		{"other 2xx", 204, "", "", Sent, 0, ""},
		{"rate limited", 429, "30", "", RateLimited, 30 * time.Second, "http 429"},
		{"rate limited without Retry-After", 429, "", "", RateLimited, time.Minute, "http 429"},
		{"rate limited with a date", 429, "Wed, 21 Oct 2026 07:28:00 GMT", "", RateLimited, time.Minute, "http 429"},
		{"rate limited for zero seconds", 429, "0", "", RateLimited, time.Second, "http 429"},
		{"rate limited for a day", 429, "86400", "", RateLimited, time.Hour, "http 429"},
		{"rate limited negative", 429, "-5", "", RateLimited, time.Minute, "http 429"},
		{"server error", 500, "", "", Retry, 0, "http 500"},
		{"unavailable", 503, "", "service_unavailable", Retry, 0, "http 503 service_unavailable"},
		{"invalid payload", 400, "", "invalid_payload", Failed, 0, "http 400 invalid_payload"},
		{"action prohibited", 403, "", "action_prohibited", Failed, 0, "http 403 action_prohibited"},
		{"channel not found", 404, "", "channel_not_found\n", Failed, 0, "http 404 channel_not_found"},
		{"archived", 410, "", "channel_is_archived", Failed, 0, "http 410 channel_is_archived"},
		{"no service", 404, "", "no_service", Failed, 0, "http 404 no_service"},
		{"HTML body is not recorded", 404, "", "<html>Not Found " + secretPart + "</html>", Failed, 0, "http 404"},
		{"long body is not recorded", 400, "", strings.Repeat("a", 65), Failed, 0, "http 400"},
		{"redirect is not followed", 302, "", "", Failed, 0, "http 302"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) > 1 {
					t.Error("the client sent a second request")
				}
				if c.retryAfter != "" {
					w.Header().Set("Retry-After", c.retryAfter)
				}
				if c.status == 302 {
					w.Header().Set("Location", "/elsewhere")
				}
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			defer srv.Close()
			res := NewClient().Send(context.Background(), at(srv), []byte(`{}`))
			if res.Outcome != c.outcome || res.After != c.after || res.Error != c.err {
				t.Errorf("got %v %v %q, want %v %v %q", res.Outcome, res.After, res.Error, c.outcome, c.after, c.err)
			}
		})
	}
}

// TestSendTransportErrors: failures to get an answer are retried, and the
// record names only their kind: the *url.Error from net/http contains the
// URL.
func TestSendTransportErrors(t *testing.T) {
	// A listener that is closed: the connection is refused.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := &Destination{name: "team-a", url: "http://" + l.Addr().String() + "/services/T/B/" + secretPart}
	l.Close()

	// The handler answers only when the test ends; the server does not
	// see the client go away while the handler waits.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)

	c := NewClient()
	if res := c.Send(context.Background(), refused, []byte(`{}`)); res.Outcome != Retry || res.Error != "transport: connection failed" {
		t.Errorf("refused: %+v", res)
	}

	c.http.Timeout = 50 * time.Millisecond
	if res := c.Send(context.Background(), at(slow), []byte(`{}`)); res.Outcome != Retry || res.Error != "transport: timeout" {
		t.Errorf("timeout: %+v", res)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if res := c.Send(ctx, at(slow), []byte(`{}`)); res.Outcome != Retry || res.Error != "transport: canceled" {
		t.Errorf("canceled: %+v", res)
	}
}

func TestSendRefusesLargePayload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a request was sent")
	}))
	defer srv.Close()
	res := NewClient().Send(context.Background(), at(srv), make([]byte, MaxPayload+1))
	if res.Outcome != Failed || res.Error != "message too large" {
		t.Errorf("%+v", res)
	}
}

func TestNewClientDoesNotFollowRedirects(t *testing.T) {
	c := NewClient()
	if c.http.Timeout != requestTimeout || c.http.CheckRedirect == nil {
		t.Errorf("client: %+v", c.http)
	}
}

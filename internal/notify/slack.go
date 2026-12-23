package notify

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Outcome is what a sender does with a delivery after one attempt.
type Outcome int

const (
	// Sent: Slack accepted the message.
	Sent Outcome = iota
	// Retry: a server error or a failure to connect; try again later.
	Retry
	// RateLimited: Slack answered 429. Wait Result.After before sending
	// anything else to the destination; the attempt does not count.
	RateLimited
	// Failed: an answer that sending again will not change (another 4xx,
	// a redirect); the operator has to fix the destination.
	Failed
)

func (o Outcome) String() string {
	switch o {
	case Sent:
		return "sent"
	case Retry:
		return "retry"
	case RateLimited:
		return "rate-limited"
	case Failed:
		return "failed"
	}
	return "unknown"
}

// Result is the result of one attempt.
type Result struct {
	Outcome Outcome
	// After is how long to wait, for RateLimited.
	After time.Duration
	// Error describes a failure for the record (deliveries.last_error):
	// the status code and Slack's error code, or the kind of transport
	// failure. It never contains the URL or the body of an answer other
	// than an error code.
	Error string
}

// Bounds on Retry-After.
const (
	minRetryAfter     = time.Second
	maxRetryAfter     = time.Hour
	defaultRetryAfter = time.Minute
)

// requestTimeout bounds one attempt, connection and answer together.
const requestTimeout = 10 * time.Second

// maxAnswerBytes is how much of an answer is read: enough for "ok" or an
// error code such as channel_is_archived.
const maxAnswerBytes = 1 << 10

// errorCode is what an answer's body must look like to be recorded:
// Slack's error codes are lower case words joined by "_".
var errorCode = regexp.MustCompile(`^[a-z_]{1,64}$`)

// MaxPayload bounds the body of a message. Slack recommends text under
// 4,000 characters (chat.postMessage); a message here is a few lines.
const MaxPayload = 16 << 10

// Client sends messages to destinations. It is safe for concurrent use.
type Client struct {
	http *http.Client
}

// NewClient returns a client whose requests time out after 10 seconds and
// do not follow redirects. A proxy from the environment is used, as
// the default transport does.
func NewClient() *Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	return &Client{http: &http.Client{
		Transport: t,
		Timeout:   requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// Send posts payload, a JSON message, to d once and says what to do next.
func (c *Client) Send(ctx context.Context, d *Destination, payload []byte) Result {
	if len(payload) > MaxPayload {
		return Result{Outcome: Failed, Error: "message too large"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(payload))
	if err != nil {
		// The URL passed the checks of LoadDestinations, so only a bad
		// context or method can get here; err may contain the URL.
		return Result{Outcome: Failed, Error: "request not built"}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return Result{Outcome: Retry, Error: transportError(ctx, err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	return classify(resp.StatusCode, resp.Header.Get("Retry-After"), body)
}

// classify turns an answer into a Result.
func classify(status int, retryAfter string, body []byte) Result {
	desc := fmt.Sprintf("http %d", status)
	if code := strings.TrimSpace(string(body)); errorCode.MatchString(code) && code != "ok" {
		desc += " " + code
	}
	switch {
	case status >= 200 && status < 300:
		return Result{Outcome: Sent}
	case status == http.StatusTooManyRequests:
		return Result{Outcome: RateLimited, After: parseRetryAfter(retryAfter), Error: desc}
	case status >= 500 && status < 600:
		return Result{Outcome: Retry, Error: desc}
	}
	return Result{Outcome: Failed, Error: desc}
}

// parseRetryAfter reads Retry-After as seconds (Slack's "Rate limits"),
// kept between a second and an hour. A missing or unreadable value means a
// minute.
func parseRetryAfter(v string) time.Duration {
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || n < 0 {
		return defaultRetryAfter
	}
	if n > int64(maxRetryAfter/time.Second) {
		return maxRetryAfter
	}
	return max(time.Duration(n)*time.Second, minRetryAfter)
}

// transportError names the kind of a failure to get an answer. The error
// from net/http is a *url.Error, whose text contains the URL, so it is
// never used as is.
func transportError(ctx context.Context, err error) string {
	var ne net.Error
	switch {
	case ctx.Err() != nil:
		return "transport: canceled"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		return "transport: timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "transport: name not resolved"
	}
	return "transport: connection failed"
}

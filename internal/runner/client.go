package runner

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Prefix is the runner API's path (internal/runnerapi).
const Prefix = "/internal/runner/v1"

// Bounds of what the runner reads from the API.
const (
	maxJob    = 1 << 20
	maxObject = 64 << 20 // a configuration, a State, a plan file
	// requestTimeout bounds one request; bodies are up to maxObject.
	requestTimeout = 5 * time.Minute
)

// Client is the Controller over the runner API. It sends the token read
// from TokenFile on every request, as a projected ServiceAccount token is
// renewed in place.
type Client struct {
	base      string
	tokenFile string
	http      *http.Client
	fetchTLS  *tls.Config // for the terraform download
	// busyWait spaces the tries of a request the API answered 503 (busy,
	// or authentication unavailable) or did not answer.
	busyWait time.Duration
}

// busyTries bounds the tries of one request.
const busyTries = 4

// NewClient returns a Client for the API at base (https://…). caFile, if
// set, holds the PEM certificates of the CA that issued the API's
// certificate: the API is then trusted by that CA alone, not by the
// system's (threat-model §6.5). The terraform download
// (TLSConfig) trusts the system's CAs and that CA, for a mirror inside
// the organization.
func NewClient(base, tokenFile, caFile string) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.User != nil {
		return nil, errors.New("the runner API must be an https URL")
	}
	if tokenFile == "" {
		return nil, errors.New("the token file is required")
	}
	system, err := x509.SystemCertPool()
	if err != nil {
		system = x509.NewCertPool()
	}
	apiPool, fetchPool := system, system
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		apiPool = x509.NewCertPool()
		fetchPool = system.Clone()
		if !apiPool.AppendCertsFromPEM(pem) || !fetchPool.AppendCertsFromPEM(pem) {
			return nil, errors.New("the CA file holds no certificate")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: apiPool, MinVersion: tls.VersionTLS12}
	transport.Proxy = nil // the API is inside the cluster
	return &Client{
		base:      strings.TrimSuffix(base, "/") + Prefix,
		tokenFile: tokenFile,
		http: &http.Client{
			Transport:     transport,
			Timeout:       requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		fetchTLS: &tls.Config{RootCAs: fetchPool, MinVersion: tls.VersionTLS12},
		busyWait: 2 * time.Second,
	}, nil
}

// statusError is an answer other than the one expected. The API's
// messages hold no values, but only the status is kept.
type statusError struct {
	path   string
	status int
}

func (e *statusError) Error() string { return fmt.Sprintf("%s: status %d", e.path, e.status) }

func (c *Client) do(ctx context.Context, method, path string, body []byte, contentType string, want ...int) (*http.Response, error) {
	var err error
	for try := 0; try < busyTries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(c.busyWait):
			}
		}
		var resp *http.Response
		resp, err = c.once(ctx, method, path, body, contentType, want...)
		var se *statusError
		if err == nil || (errors.As(err, &se) && se.status != http.StatusServiceUnavailable) {
			return resp, err
		}
	}
	return nil, err
}

// once sends a request once.
func (c *Client) once(ctx context.Context, method, path string, body []byte, contentType string, want ...int) (*http.Response, error) {
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return nil, errors.New("reading the token failed")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	for _, s := range want {
		if resp.StatusCode == s {
			return resp, nil
		}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	p, _, _ := strings.Cut(path, "?")
	return nil, &statusError{path: p, status: resp.StatusCode}
}

func (c *Client) get(ctx context.Context, path string, max int64) ([]byte, int, error) {
	resp, err := c.do(ctx, http.MethodGet, path, nil, "", http.StatusOK, http.StatusNoContent)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, 0, err
	}
	if int64(len(b)) > max {
		return nil, 0, fmt.Errorf("%s: larger than %d bytes", path, max)
	}
	return b, resp.StatusCode, nil
}

func (c *Client) send(ctx context.Context, method, path string, body []byte, contentType string) error {
	resp, err := c.do(ctx, method, path, body, contentType, http.StatusNoContent, http.StatusOK)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return resp.Body.Close()
}

// Job implements Controller.
func (c *Client) Job(ctx context.Context, osArch string) (Job, error) {
	b, _, err := c.get(ctx, "/job?os_arch="+url.QueryEscape(osArch), maxJob)
	if err != nil {
		return Job{}, err
	}
	var j Job
	if err := json.Unmarshal(b, &j); err != nil {
		return Job{}, errors.New("the job is not valid JSON")
	}
	return j, nil
}

// Config implements Controller.
func (c *Client) Config(ctx context.Context) ([]byte, error) {
	b, _, err := c.get(ctx, "/config", maxObject)
	return b, err
}

// State implements Controller.
func (c *Client) State(ctx context.Context) ([]byte, bool, error) {
	b, status, err := c.get(ctx, "/state", maxObject)
	if err != nil || status == http.StatusNoContent {
		return nil, false, err
	}
	return b, true, nil
}

// PlanFile implements Controller.
func (c *Client) PlanFile(ctx context.Context) ([]byte, error) {
	b, _, err := c.get(ctx, "/plan-file", maxObject)
	return b, err
}

// AppendLog implements Controller.
func (c *Client) AppendLog(ctx context.Context, seq int, chunk []byte) error {
	return c.send(ctx, http.MethodPost, "/logs?seq="+strconv.Itoa(seq), chunk, "application/octet-stream")
}

// Heartbeat implements Controller.
func (c *Client) Heartbeat(ctx context.Context) (bool, error) {
	resp, err := c.do(ctx, http.MethodPost, "/heartbeat", nil, "", http.StatusOK)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var out struct {
		Cancel bool `json:"cancel"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&out); err != nil {
		return false, err
	}
	return out.Cancel, nil
}

// PutPlanFile implements Controller.
func (c *Client) PutPlanFile(ctx context.Context, plan []byte) error {
	return c.send(ctx, http.MethodPut, "/plan-file", plan, "application/octet-stream")
}

// PutPlanJSON implements Controller.
func (c *Client) PutPlanJSON(ctx context.Context, plan []byte) error {
	return c.send(ctx, http.MethodPut, "/plan-json", plan, "application/json")
}

// PutPlanSummary implements Controller.
func (c *Client) PutPlanSummary(ctx context.Context, s PlanSummary) error {
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return c.send(ctx, http.MethodPut, "/plan-summary", body, "application/json")
}

// GitCredentials implements Controller.
func (c *Client) GitCredentials(ctx context.Context) ([]GitCredential, error) {
	b, _, err := c.get(ctx, "/git-credentials", maxJob)
	if err != nil {
		return nil, err
	}
	var creds []GitCredential
	if err := json.Unmarshal(b, &creds); err != nil {
		return nil, errors.New("the git credentials are not valid JSON")
	}
	return creds, nil
}

// GCPCredential implements Controller: 204 means the workspace has no
// Google Cloud settings.
func (c *Client) GCPCredential(ctx context.Context) (*GCPCredential, error) {
	b, status, err := c.get(ctx, "/gcp-credentials", maxJob)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	var g GCPCredential
	if err := json.Unmarshal(b, &g); err != nil {
		return nil, errors.New("the Google Cloud credentials are not valid JSON")
	}
	return &g, nil
}

// PutState implements Controller.
func (c *Client) PutState(ctx context.Context, state, jsonState []byte) error {
	body, err := json.Marshal(map[string]string{
		"state":      base64.StdEncoding.EncodeToString(state),
		"json_state": base64.StdEncoding.EncodeToString(jsonState),
	})
	if err != nil {
		return err
	}
	return c.send(ctx, http.MethodPost, "/state", body, "application/json")
}

// Result implements Controller. It is tried a few times: without it the
// run waits for the reconciler.
func (c *Client) Result(ctx context.Context, r Result) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		err = c.send(ctx, http.MethodPost, "/result", body, "application/json")
		var se *statusError
		if err == nil || errors.As(err, &se) || attempt == 2 {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(2 * time.Second):
		}
	}
}

// TLSConfig returns the Client's TLS settings (its trusted roots), for
// the terraform download.
func (c *Client) TLSConfig() *tls.Config { return c.fetchTLS.Clone() }

// Package kube calls the few Kubernetes API endpoints statecairn needs,
// with net/http only (no client-go). The
// API server's CA is pinned and the ServiceAccount token is read again for
// every request, as it is renewed in place.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// The in-cluster ServiceAccount files (Kubernetes "Access the API from a
// Pod").
const (
	TokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	CAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

const (
	requestTimeout = 30 * time.Second
	maxResponse    = 4 << 20
)

// Client calls the Kubernetes API.
type Client struct {
	base      string
	tokenFile string
	http      *http.Client
}

// New returns a client for the API server at base (https://…), trusting
// only the CA in caFile and presenting the token in tokenFile.
func New(base, caFile, tokenFile string) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" || u.User != nil {
		return nil, errors.New("kube: the API server must be an https URL without a path")
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("kube: reading the CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("kube: the CA file holds no certificate")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	transport.Proxy = nil
	return &Client{base: base, tokenFile: tokenFile, http: &http.Client{
		Transport:     transport,
		Timeout:       requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// InCluster returns a client for the cluster the process runs in.
func InCluster(getenv func(string) string) (*Client, error) {
	host := getenv("KUBERNETES_SERVICE_HOST")
	port := getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	if port == "" {
		port = getenv("KUBERNETES_SERVICE_PORT")
	}
	if host == "" || port == "" {
		return nil, errors.New("kube: not running in a cluster (KUBERNETES_SERVICE_HOST is not set)")
	}
	return New("https://"+net.JoinHostPort(host, port), CAFile, TokenFile)
}

// StatusError is an answer other than the expected one. Only the status
// and the Status object's reason are kept, not its message.
type StatusError struct {
	Code   int
	Reason string
}

func (e *StatusError) Error() string { return fmt.Sprintf("kube: status %d %s", e.Code, e.Reason) }

// IsNotFound reports whether err is a 404.
func IsNotFound(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusNotFound
}

// Do sends in as JSON (when not nil) and decodes a 2xx answer into out
// (when not nil).
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	token, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return errors.New("kube: reading the token failed")
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(b) > maxResponse {
		return errors.New("kube: the answer is too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var status struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(b, &status)
		return &StatusError{Code: resp.StatusCode, Reason: status.Reason}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// TokenReviewStatus is what a TokenReview says of a token.
type TokenReviewStatus struct {
	Authenticated bool     `json:"authenticated"`
	Audiences     []string `json:"audiences"`
	User          struct {
		Username string              `json:"username"`
		Extra    map[string][]string `json:"extra"`
	} `json:"user"`
}

// The extra keys of a token bound to a Pod (Kubernetes "Managing Service
// Accounts").
const (
	ExtraPodName = "authentication.kubernetes.io/pod-name"
	ExtraPodUID  = "authentication.kubernetes.io/pod-uid"
)

// TokenReview asks the API server whether token is valid for audience.
func (c *Client) TokenReview(ctx context.Context, token, audience string) (TokenReviewStatus, error) {
	in := map[string]any{
		"apiVersion": "authentication.k8s.io/v1",
		"kind":       "TokenReview",
		"spec":       map[string]any{"token": token, "audiences": []string{audience}},
	}
	var out struct {
		Status TokenReviewStatus `json:"status"`
	}
	if err := c.Do(ctx, http.MethodPost, "/apis/authentication.k8s.io/v1/tokenreviews", in, &out); err != nil {
		return TokenReviewStatus{}, err
	}
	return out.Status, nil
}

// OwnerReference is one owner of an object.
type OwnerReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Controller *bool  `json:"controller"`
}

// ObjectMeta is the part of an object's metadata statecairn reads.
type ObjectMeta struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace"`
	UID             string            `json:"uid"`
	Labels          map[string]string `json:"labels"`
	OwnerReferences []OwnerReference  `json:"ownerReferences"`
}

// Pod is the part of a Pod statecairn reads.
type Pod struct {
	Metadata ObjectMeta `json:"metadata"`
}

// Pod reads a Pod.
func (c *Client) Pod(ctx context.Context, namespace, name string) (Pod, error) {
	var p Pod
	err := c.Do(ctx, http.MethodGet, "/api/v1/namespaces/"+url.PathEscape(namespace)+"/pods/"+url.PathEscape(name), nil, &p)
	return p, err
}

// IsAlreadyExists reports whether err is a 409 for an object that exists.
func IsAlreadyExists(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusConflict && se.Reason == "AlreadyExists"
}

// JobStatus is the part of a Job's status statecairn reads.
type JobStatus struct {
	Active     int32 `json:"active"`
	Succeeded  int32 `json:"succeeded"`
	Failed     int32 `json:"failed"`
	Conditions []struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	} `json:"conditions"`
}

// Job is the part of a Job statecairn reads.
type Job struct {
	Metadata ObjectMeta `json:"metadata"`
	Status   JobStatus  `json:"status"`
}

func jobsPath(namespace string) string {
	return "/apis/batch/v1/namespaces/" + url.PathEscape(namespace) + "/jobs"
}

// CreateJob creates a Job. Unknown or duplicate fields are refused
// (fieldValidation=Strict), so that a mistake in the manifest is not
// silently dropped.
func (c *Client) CreateJob(ctx context.Context, namespace string, job any) error {
	return c.Do(ctx, http.MethodPost, jobsPath(namespace)+"?fieldValidation=Strict", job, nil)
}

// ListJobs lists the Jobs matching a label selector.
func (c *Client) ListJobs(ctx context.Context, namespace, selector string) ([]Job, error) {
	var out struct {
		Items []Job `json:"items"`
	}
	err := c.Do(ctx, http.MethodGet, jobsPath(namespace)+"?labelSelector="+url.QueryEscape(selector), nil, &out)
	return out.Items, err
}

// DeleteJob deletes a Job and its Pods (propagationPolicy=Background).
// With grace nil the Pods get their terminationGracePeriodSeconds; a Job
// that does not exist counts as deleted.
func (c *Client) DeleteJob(ctx context.Context, namespace, name string, grace *int64) error {
	q := url.Values{"propagationPolicy": {"Background"}}
	if grace != nil {
		q.Set("gracePeriodSeconds", strconv.FormatInt(*grace, 10))
	}
	err := c.Do(ctx, http.MethodDelete, jobsPath(namespace)+"/"+url.PathEscape(name)+"?"+q.Encode(), nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

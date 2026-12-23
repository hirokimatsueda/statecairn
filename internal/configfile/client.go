package configfile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls statecairn's API with a team's token, for config-vars:
// the variables are sealed by the API, which
// alone may use the secrets key.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

// maxResponse bounds a response read: a workspace has at most 100
// variables of at most 64 KiB each, which JSON escapes to at most six
// bytes a byte (\u0000), about 38 MiB in all.
const maxResponse = 48 << 20

// NewClient checks address, the API's URL: https, or http to this
// machine (for tests and port forwarding), with no path, query or user.
func NewClient(address, token string) (*Client, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, errors.New("-address is not a URL")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && loopback(u.Hostname()):
	default:
		return nil, errors.New("-address must be an https URL (http only to localhost)")
	}
	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("-address must be the API's URL, like https://statecairn.example.com")
	}
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("the token file must hold one token")
	}
	return &Client{base: &url.URL{Scheme: u.Scheme, Host: u.Host}, token: token, http: &http.Client{
		Timeout: 30 * time.Second,
		// The token goes only to the address given.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// APIError is an answer other than the one expected. Its message has the
// API's title and detail, which never quote a variable's value.
type APIError struct {
	Status int
	Text   string
}

func (e *APIError) Error() string { return fmt.Sprintf("%d %s", e.Status, e.Text) }

// do sends a request with body (nil for none) and decodes the answer into
// out (nil to discard it). want is the status expected.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any, want int, out any) error {
	u := *c.base
	u.Path = path
	u.RawQuery = query.Encode()
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.api+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/vnd.api+json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return err
	}
	if len(data) > maxResponse {
		return fmt.Errorf("%s %s: the answer is larger than %d bytes", method, path, maxResponse)
	}
	if resp.StatusCode != want {
		return fmt.Errorf("%s %s: %w", method, path, apiError(resp.StatusCode, data))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	return nil
}

// apiError reads a JSON:API error document.
func apiError(status int, data []byte) *APIError {
	var doc struct {
		Errors []struct{ Title, Detail string }
	}
	_ = json.Unmarshal(data, &doc)
	var parts []string
	for _, e := range doc.Errors {
		s := e.Title
		if e.Detail != "" {
			s += ": " + e.Detail
		}
		parts = append(parts, s)
	}
	text := strings.Join(parts, "; ")
	if text == "" {
		text = http.StatusText(status)
	}
	// One line, of a bounded length: the text comes from the server.
	text = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, text)
	if len(text) > 500 {
		text = text[:500] + "…"
	}
	return &APIError{Status: status, Text: text}
}

// remoteVar is a variable as the API shows it.
type remoteVar struct {
	ID         string `json:"id"`
	Attributes struct {
		Key          string  `json:"key"`
		Value        *string `json:"value"`
		Description  string  `json:"description"`
		Sensitive    bool    `json:"sensitive"`
		Category     string  `json:"category"`
		HCL          bool    `json:"hcl"`
		ValueVersion *int    `json:"statecairn-value-version"`
	} `json:"attributes"`
}

// workspaceID finds the workspace name of the organization, and checks
// that it is in the project named project.
func (c *Client) workspaceID(ctx context.Context, org, project, name string) (string, error) {
	var ws struct {
		Data struct {
			ID            string `json:"id"`
			Relationships struct {
				Project struct {
					Data struct{ ID string } `json:"data"`
				} `json:"project"`
			} `json:"relationships"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v2/organizations/"+url.PathEscape(org)+"/workspaces/"+url.PathEscape(name), nil, nil, http.StatusOK, &ws); err != nil {
		return "", err
	}
	var projects struct {
		Data []struct {
			ID         string                `json:"id"`
			Attributes struct{ Name string } `json:"attributes"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v2/organizations/"+url.PathEscape(org)+"/projects", url.Values{"filter[names]": {project}}, nil, http.StatusOK, &projects); err != nil {
		return "", err
	}
	for _, p := range projects.Data {
		// The exact name, as config-plan reads it.
		if p.Attributes.Name == project {
			if p.ID != ws.Data.Relationships.Project.Data.ID {
				return "", errors.New("the workspace is in another project")
			}
			return ws.Data.ID, nil
		}
	}
	return "", errors.New("no such project")
}

func (c *Client) variables(ctx context.Context, wsID string) ([]remoteVar, error) {
	var list struct {
		Data []remoteVar `json:"data"`
	}
	err := c.do(ctx, http.MethodGet, "/api/v2/workspaces/"+url.PathEscape(wsID)+"/vars", nil, nil, http.StatusOK, &list)
	return list.Data, err
}

// varAttrs are the attributes config-vars sends.
type varAttrs struct {
	Key          *string `json:"key,omitempty"`
	Value        *string `json:"value,omitempty"`
	Description  *string `json:"description,omitempty"`
	Category     *string `json:"category,omitempty"`
	HCL          *bool   `json:"hcl,omitempty"`
	Sensitive    *bool   `json:"sensitive,omitempty"`
	ValueVersion *int    `json:"statecairn-value-version,omitempty"`
}

type varDocument struct {
	Data struct {
		Type       string   `json:"type"`
		ID         string   `json:"id,omitempty"`
		Attributes varAttrs `json:"attributes"`
	} `json:"data"`
}

func document(id string, a varAttrs) varDocument {
	var d varDocument
	d.Data.Type, d.Data.ID, d.Data.Attributes = "vars", id, a
	return d
}

func (c *Client) createVar(ctx context.Context, wsID string, a varAttrs) error {
	return c.do(ctx, http.MethodPost, "/api/v2/workspaces/"+url.PathEscape(wsID)+"/vars", nil, document("", a), http.StatusCreated, nil)
}

func (c *Client) updateVar(ctx context.Context, wsID, varID string, a varAttrs) error {
	return c.do(ctx, http.MethodPatch, "/api/v2/workspaces/"+url.PathEscape(wsID)+"/vars/"+url.PathEscape(varID), nil, document(varID, a), http.StatusOK, nil)
}

func (c *Client) deleteVar(ctx context.Context, wsID, varID string) error {
	return c.do(ctx, http.MethodDelete, "/api/v2/workspaces/"+url.PathEscape(wsID)+"/vars/"+url.PathEscape(varID), nil, nil, http.StatusNoContent, nil)
}

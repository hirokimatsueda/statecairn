package githubapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultWebURL is where users authorize the App.
const DefaultWebURL = "https://github.com"

// OAuthConfig configures the user authorization of the App (GitHub
// "Generating a user access token for a GitHub App", web application
// flow).
type OAuthConfig struct {
	ClientID     string
	ClientSecret string
	// WebURL and APIURL default to github.com and api.github.com. Tests
	// use a local server.
	WebURL, APIURL string
	HTTPClient     *http.Client
}

// OAuth signs users in with the App's user authorization.
type OAuth struct {
	clientID, clientSecret string
	webURL, apiURL         string
	http                   *http.Client
}

// NewOAuth checks the configuration.
func NewOAuth(c OAuthConfig) (*OAuth, error) {
	if c.ClientID == "" || c.ClientSecret == "" {
		return nil, errors.New("githubapp: OAuth needs the client ID and client secret")
	}
	o := &OAuth{clientID: c.ClientID, clientSecret: c.ClientSecret, webURL: c.WebURL, apiURL: c.APIURL, http: c.HTTPClient}
	if o.webURL == "" {
		o.webURL = DefaultWebURL
	}
	if o.apiURL == "" {
		o.apiURL = DefaultBaseURL
	}
	o.webURL, o.apiURL = strings.TrimSuffix(o.webURL, "/"), strings.TrimSuffix(o.apiURL, "/")
	if o.http == nil {
		o.http = &http.Client{Timeout: 10 * time.Second}
	}
	return o, nil
}

// AuthorizeURL is where the browser is sent to sign in. challenge is the
// PKCE S256 challenge, the only method GitHub supports.
func (o *OAuth) AuthorizeURL(redirectURI, state, challenge string) string {
	q := url.Values{
		"client_id":             {o.clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	return o.webURL + "/login/oauth/authorize?" + q.Encode()
}

// Exchange trades the callback's code for a user access token. The
// parameters go in a form body (RFC 6749 §4.1.3) rather than the URL, so
// that the client secret cannot end up in an error message or log.
//
// How GitHub formats the response and reports errors in the web flow is
// not documented. JSON is requested; any
// response without a bearer access token is an error.
func (o *OAuth) Exchange(ctx context.Context, code, verifier, redirectURI string) (string, error) {
	form := url.Values{
		"client_id":     {o.clientID},
		"client_secret": {o.clientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.webURL+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "statecairn")
	client := *o.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("githubapp: exchange code: request failed")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(data) > maxResponse {
		return "", errors.New("githubapp: exchange code: could not read the response")
	}
	if resp.StatusCode != http.StatusOK {
		return "", &StatusError{Op: "exchange code", Status: resp.StatusCode}
	}
	var r struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return "", errors.New("githubapp: exchange code: the response is not JSON")
	}
	if r.Error != "" {
		// The error code is safe to show (for example
		// incorrect_client_credentials or redirect_uri_mismatch).
		return "", fmt.Errorf("githubapp: exchange code: %s", r.Error)
	}
	if r.AccessToken == "" || !strings.EqualFold(r.TokenType, "bearer") {
		return "", errors.New("githubapp: exchange code: no bearer access token in the response")
	}
	return r.AccessToken, nil
}

// User is a GitHub account. ID is the stable key; Login can be renamed.
type User struct {
	ID    int64
	Login string
}

// User returns the account of a user access token (GET /user).
func (o *OAuth) User(ctx context.Context, token string) (User, error) {
	a := &App{baseURL: o.apiURL, http: o.http}
	var u struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if _, err := a.do(ctx, "get the authenticated user", http.MethodGet, "/user", token, nil, &u, http.StatusOK); err != nil {
		return User{}, err
	}
	if u.ID <= 0 || checkNames(u.Login) != nil {
		return User{}, errors.New("githubapp: get the authenticated user: unexpected id or login")
	}
	return User{ID: u.ID, Login: u.Login}, nil
}

// WebOrigin is the origin of AuthorizeURL, which the login page's CSP must
// allow as a form target: browsers apply form-action to the redirect that
// follows a form post.
func (o *OAuth) WebOrigin() string {
	u, err := url.Parse(o.webURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

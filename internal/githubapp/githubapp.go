// Package githubapp calls the GitHub REST API as a GitHub App, with the
// standard library only.
//
// The App authenticates with a short-lived JWT signed by its private key,
// and exchanges it for installation tokens limited to the permissions each
// call needs. Tokens are kept in memory only and never logged.
package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the GitHub REST API.
const DefaultBaseURL = "https://api.github.com"

// apiVersion is sent in X-GitHub-Api-Version (GitHub "API versions").
const apiVersion = "2026-03-10"

const (
	// jwtLifetime stays below GitHub's limit of 10 minutes; iat is set 60
	// seconds in the past against clock drift (GitHub "Generating a JWT
	// for a GitHub App").
	jwtLifetime = 9 * time.Minute
	jwtBackdate = 60 * time.Second
	// Installation tokens live one hour; one is reused until this long
	// before it expires.
	tokenRenewBefore = 5 * time.Minute
	// maxResponse bounds the response bodies read from GitHub.
	maxResponse = 1 << 20
)

// Config configures an App.
type Config struct {
	// ClientID is the App's client ID, used as the JWT issuer.
	ClientID string
	// PrivateKeyPEM is the App's private key in PEM form (PKCS #1 or
	// PKCS #8, RSA).
	PrivateKeyPEM []byte
	// BaseURL is the REST API's URL; empty means DefaultBaseURL. Tests use
	// a local server.
	BaseURL string
	// HTTPClient is used for every call; nil means a client with a 10
	// second timeout.
	HTTPClient *http.Client
}

// App is a GitHub App. It is safe for concurrent use.
type App struct {
	clientID string
	key      *rsa.PrivateKey
	baseURL  string
	http     *http.Client
	now      func() time.Time

	mu            sync.Mutex
	installations map[Org]int64 // organization (login and ID) -> installation ID, checked to belong to Org.ID
	tokens        map[string]cachedToken
}

type cachedToken struct {
	token   string
	expires time.Time
}

// New checks the configuration and returns an App.
func New(c Config) (*App, error) {
	if c.ClientID == "" {
		return nil, errors.New("githubapp: client ID is empty")
	}
	key, err := ParsePrivateKey(c.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	hc := c.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &App{
		clientID: c.ClientID, key: key, baseURL: strings.TrimSuffix(base, "/"), http: hc, now: time.Now,
		installations: map[Org]int64{}, tokens: map[string]cachedToken{},
	}, nil
}

// ParsePrivateKey reads an RSA private key of at least 2048 bits from PEM
// in PKCS #1 or PKCS #8 form. Which form GitHub issues is not documented,
// so both are accepted.
func ParsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("githubapp: private key is not PEM")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	} else if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("githubapp: private key is not RSA")
		}
		key = rk
	} else {
		return nil, errors.New("githubapp: private key is neither PKCS #1 nor PKCS #8")
	}
	if key.N.BitLen() < 2048 {
		return nil, errors.New("githubapp: private key is shorter than 2048 bits")
	}
	return key, nil
}

// jwt returns a JWT for the App: RS256, iat 60 seconds ago, exp in 9
// minutes, iss the client ID.
func (a *App) jwt() (string, error) {
	now := a.now()
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-jwtBackdate).Unix(),
		"exp": now.Add(jwtLifetime).Unix(),
		"iss": a.clientID,
	})
	enc := base64.RawURLEncoding
	signed := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signed + "." + enc.EncodeToString(sig), nil
}

// StatusError is a response from GitHub with an unexpected status. The
// body is not kept: it may echo request data.
type StatusError struct {
	Op     string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("githubapp: %s: unexpected status %d", e.Op, e.Status)
}

// do sends a request with the credential and decodes a JSON response
// into out (if not nil) when the status is one of ok. Redirects are not
// followed. It returns the status.
func (a *App) do(ctx context.Context, op, method, path, credential string, body any, out any, ok ...int) (int, error) {
	return a.doLimit(ctx, op, maxResponse, method, path, credential, body, out, ok...)
}

// errTooLarge reports a response body larger than the caller's limit.
var errTooLarge = errors.New("githubapp: response too large")

// doLimit is do with a limit of limit bytes on the response body.
func (a *App) doLimit(ctx context.Context, op string, limit int64, method, path, credential string, body any, out any, ok ...int) (int, error) {
	resp, err := a.send(ctx, op, method, path, credential, body)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("githubapp: %s: read response: %w", op, err)
	}
	if int64(len(data)) > limit {
		return resp.StatusCode, fmt.Errorf("githubapp: %s: response larger than %d bytes: %w", op, limit, errTooLarge)
	}
	for _, s := range ok {
		if resp.StatusCode == s {
			if out != nil && s >= 200 && s < 300 && s != http.StatusNoContent {
				if err := json.Unmarshal(data, out); err != nil {
					return s, fmt.Errorf("githubapp: %s: decode response: %w", op, err)
				}
			}
			return s, nil
		}
	}
	return resp.StatusCode, &StatusError{Op: op, Status: resp.StatusCode}
}

// send sends a request with the credential, without following redirects.
// The caller closes the response body.
func (a *App) send(ctx context.Context, op, method, path, credential string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "statecairn")
	req.Header.Set("Authorization", "Bearer "+credential)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// A redirect (for example the 302 of a membership check) is an answer
	// to inspect, not to follow with our credential.
	client := *a.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		// The error names the URL, which holds no secrets.
		return nil, fmt.Errorf("githubapp: %s: %w", op, err)
	}
	return resp, nil
}

// Org is a GitHub organization: its login, which can change, and its
// numeric ID, which does not.
type Org struct {
	Login string
	ID    int64
}

// ParseOrg reads "login:id", as in STATECAIRN_GITHUB_ALLOWED_ORGS.
func ParseOrg(s string) (Org, error) {
	login, id, ok := strings.Cut(s, ":")
	n, err := strconv.ParseInt(id, 10, 64)
	if !ok || err != nil || n <= 0 || checkNames(login) != nil {
		return Org{}, fmt.Errorf("githubapp: %q is not an organization as login:id (for example example-org:123456)", s)
	}
	return Org{Login: login, ID: n}, nil
}

// installationID returns the App's installation on the organization
// (GET /orgs/{org}/installation, with the JWT), after checking that the
// installation's account is the organization with org.ID: an organization
// renamed and its old login taken by someone else does not match.
func (a *App) installationID(ctx context.Context, org Org) (int64, error) {
	a.mu.Lock()
	id, ok := a.installations[org]
	a.mu.Unlock()
	if ok {
		return id, nil
	}
	jwt, err := a.jwt()
	if err != nil {
		return 0, err
	}
	var inst struct {
		ID      int64 `json:"id"`
		Account struct {
			ID int64 `json:"id"`
		} `json:"account"`
	}
	if _, err := a.do(ctx, "get installation", http.MethodGet, "/orgs/"+url.PathEscape(org.Login)+"/installation", jwt, nil, &inst, http.StatusOK); err != nil {
		return 0, err
	}
	if inst.ID <= 0 {
		return 0, errors.New("githubapp: get installation: no installation ID")
	}
	if inst.Account.ID != org.ID {
		return 0, fmt.Errorf("githubapp: the installation on %s belongs to account %d, not %d", org.Login, inst.Account.ID, org.ID)
	}
	a.mu.Lock()
	a.installations[org] = inst.ID
	a.mu.Unlock()
	return inst.ID, nil
}

// forgetInstallation drops a cached installation, for example after the
// App was reinstalled.
func (a *App) forgetInstallation(org Org) {
	a.mu.Lock()
	delete(a.installations, org)
	a.mu.Unlock()
}

// InstallationToken returns a token of the App's installation on the
// organization, limited to permissions (for example {"members": "read"}).
// A token is reused until five minutes before it expires. When GitHub
// refuses to make a token for the cached installation, the installation is
// looked up again once.
func (a *App) InstallationToken(ctx context.Context, org Org, permissions map[string]string) (string, error) {
	if err := checkNames(org.Login); err != nil {
		return "", err
	}
	if len(permissions) == 0 {
		// Without permissions GitHub grants all of the App's; every call
		// must name what it needs.
		return "", errors.New("githubapp: installation token without permissions")
	}
	key := cacheKey(org, permissions)
	a.mu.Lock()
	c, ok := a.tokens[key]
	a.mu.Unlock()
	if ok && a.now().Before(c.expires.Add(-tokenRenewBefore)) {
		return c.token, nil
	}

	var resp struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	for attempt := 0; ; attempt++ {
		id, err := a.installationID(ctx, org)
		if err != nil {
			return "", err
		}
		jwt, err := a.jwt()
		if err != nil {
			return "", err
		}
		path := fmt.Sprintf("/app/installations/%d/access_tokens", id)
		_, err = a.do(ctx, "create installation token", http.MethodPost, path, jwt, map[string]any{"permissions": permissions}, &resp, http.StatusCreated)
		var se *StatusError
		if attempt == 0 && errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Status == http.StatusUnauthorized || se.Status == http.StatusForbidden) {
			a.forgetInstallation(org)
			continue
		}
		if err != nil {
			return "", err
		}
		break
	}
	if resp.Token == "" {
		return "", errors.New("githubapp: create installation token: no token")
	}
	// The format of expires_at is not documented; a value that does not
	// parse as RFC 3339 means the token is not reused.
	if exp, err := time.Parse(time.RFC3339, resp.ExpiresAt); err == nil {
		a.mu.Lock()
		a.tokens[key] = cachedToken{token: resp.Token, expires: exp}
		a.mu.Unlock()
	}
	return resp.Token, nil
}

func cacheKey(org Org, permissions map[string]string) string {
	keys := make([]string, 0, len(permissions))
	for k, v := range permissions {
		keys = append(keys, k+"="+v)
	}
	sort.Strings(keys)
	return org.Login + "\x00" + strconv.FormatInt(org.ID, 10) + "\x00" + strings.Join(keys, ",")
}

var membersRead = map[string]string{"members": "read"}

// namePattern is the characters of logins and team slugs. Names are
// checked before they go into a path, so that "." or ".." cannot change it.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)

func checkNames(names ...string) error {
	for _, n := range names {
		if !namePattern.MatchString(n) || strings.Contains(n, "..") {
			return fmt.Errorf("githubapp: invalid name %q", n)
		}
	}
	return nil
}

// IsOrgMember tells whether user is a member of the organization
// (GET /orgs/{org}/members/{username}, with an installation token limited
// to members: read). GitHub answers 204 for a member and 404 for a
// non-member (confirmed for members); every
// other answer is an error and the caller must treat it as "not allowed".
func (a *App) IsOrgMember(ctx context.Context, org Org, user string) (bool, error) {
	if err := checkNames(org.Login, user); err != nil {
		return false, err
	}
	token, err := a.InstallationToken(ctx, org, membersRead)
	if err != nil {
		return false, err
	}
	status, err := a.do(ctx, "check organization membership", http.MethodGet,
		"/orgs/"+url.PathEscape(org.Login)+"/members/"+url.PathEscape(user), token, nil, nil, http.StatusNoContent, http.StatusNotFound)
	if err != nil {
		return false, err
	}
	return status == http.StatusNoContent, nil
}

// Team is a GitHub team. ID does not change; Slug follows the name.
type Team struct {
	ID   int64
	Slug string
	Name string
}

// TeamBySlug looks a team up by slug (GET /orgs/{org}/teams/{team_slug}),
// to record its ID when linking it.
func (a *App) TeamBySlug(ctx context.Context, org Org, slug string) (Team, error) {
	if err := checkNames(org.Login, slug); err != nil {
		return Team{}, err
	}
	token, err := a.InstallationToken(ctx, org, membersRead)
	if err != nil {
		return Team{}, err
	}
	var t struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	if _, err := a.do(ctx, "get team", http.MethodGet, "/orgs/"+url.PathEscape(org.Login)+"/teams/"+url.PathEscape(slug), token, nil, &t, http.StatusOK); err != nil {
		return Team{}, err
	}
	if t.ID <= 0 || t.Slug != slug {
		return Team{}, errors.New("githubapp: get team: unexpected id or slug")
	}
	return Team{ID: t.ID, Slug: t.Slug, Name: t.Name}, nil
}

// IsActiveTeamMember tells whether user is an active member of the team,
// addressed by the numeric IDs of the organization and the team
// (GET /organizations/{org_id}/team/{team_id}/memberships/{username}), so
// that a team deleted and recreated under the same slug does not match.
// A pending membership does not count.
func (a *App) IsActiveTeamMember(ctx context.Context, org Org, teamID int64, user string) (bool, error) {
	if err := checkNames(org.Login, user); err != nil {
		return false, err
	}
	if teamID <= 0 {
		return false, errors.New("githubapp: invalid team ID")
	}
	token, err := a.InstallationToken(ctx, org, membersRead)
	if err != nil {
		return false, err
	}
	var m struct {
		State string `json:"state"`
	}
	status, err := a.do(ctx, "get team membership", http.MethodGet,
		fmt.Sprintf("/organizations/%d/team/%d/memberships/%s", org.ID, teamID, url.PathEscape(user)), token, nil, &m, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return false, err
	}
	return status == http.StatusOK && m.State == "active", nil
}

// Installation is the App's installation that covers a repository.
type Installation struct {
	ID           int64
	AccountLogin string
	AccountID    int64
}

// RepoInstallation returns the App's installation on the repository
// owner/repo (GET /repos/{owner}/{repo}/installation, with the JWT).
func (a *App) RepoInstallation(ctx context.Context, owner, repo string) (Installation, error) {
	if err := checkNames(owner, repo); err != nil {
		return Installation{}, err
	}
	jwt, err := a.jwt()
	if err != nil {
		return Installation{}, err
	}
	var inst struct {
		ID      int64 `json:"id"`
		Account struct {
			Login string `json:"login"`
			ID    int64  `json:"id"`
		} `json:"account"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/installation"
	if _, err := a.do(ctx, "get repository installation", http.MethodGet, path, jwt, nil, &inst, http.StatusOK); err != nil {
		return Installation{}, err
	}
	if inst.ID <= 0 || inst.Account.ID <= 0 || inst.Account.Login == "" {
		return Installation{}, errors.New("githubapp: get repository installation: incomplete answer")
	}
	return Installation{ID: inst.ID, AccountLogin: inst.Account.Login, AccountID: inst.Account.ID}, nil
}

// Repository is a repository as statecairn records it: matched by its
// numeric ID, which does not change with its name.
type Repository struct {
	ID       int64
	FullName string
	// DefaultBranch is the repository's default branch (REST "Get a
	// repository": default_branch, required); project administrators may
	// link only that one.
	DefaultBranch string
}

// Repository reads owner/repo through installation (GET /repos/{owner}/{repo})
// with a token limited to that repository's metadata.
func (a *App) Repository(ctx context.Context, installation int64, owner, repo string) (Repository, error) {
	if err := checkNames(owner, repo); err != nil {
		return Repository{}, err
	}
	jwt, err := a.jwt()
	if err != nil {
		return Repository{}, err
	}
	var tok struct {
		Token string `json:"token"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installation)
	body := map[string]any{"repositories": []string{repo}, "permissions": map[string]string{"metadata": "read"}}
	if _, err := a.do(ctx, "create installation token", http.MethodPost, path, jwt, body, &tok, http.StatusCreated); err != nil {
		return Repository{}, err
	}
	if tok.Token == "" {
		return Repository{}, errors.New("githubapp: create installation token: no token")
	}
	var r struct {
		ID            int64  `json:"id"`
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
	}
	if _, err := a.do(ctx, "get repository", http.MethodGet, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo), tok.Token, nil, &r, http.StatusOK); err != nil {
		return Repository{}, err
	}
	if r.ID <= 0 || r.FullName == "" {
		return Repository{}, errors.New("githubapp: get repository: incomplete answer")
	}
	return Repository{ID: r.ID, FullName: r.FullName, DefaultBranch: r.DefaultBranch}, nil
}

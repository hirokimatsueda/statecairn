package githubapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Calls for a pull request's plan.
// Each one goes through an installation token
// limited to the one repository (by its numeric ID) and to the permission
// that call needs.

var (
	pullRequestsRead = map[string]string{"pull_requests": "read"}
	contentsRead     = map[string]string{"contents": "read"}
	checksWrite      = map[string]string{"checks": "write"}
)

// Repo is a repository of an installation: tokens are limited to its ID,
// paths are made of its full name (owner/name).
type Repo struct {
	Installation int64
	ID           int64
	FullName     string
}

// path returns "/repos/{owner}/{repo}" after checking the names.
func (r Repo) path() (string, error) {
	owner, name, ok := strings.Cut(r.FullName, "/")
	if !ok || r.Installation <= 0 || r.ID <= 0 {
		return "", fmt.Errorf("githubapp: invalid repository %q", r.FullName)
	}
	if err := checkNames(owner, name); err != nil {
		return "", err
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

// RepoToken returns a token of the installation limited to the repository
// (repository_ids) and to permissions. A token is reused until five
// minutes before it expires.
func (a *App) RepoToken(ctx context.Context, repo Repo, permissions map[string]string) (string, error) {
	if _, err := repo.path(); err != nil {
		return "", err
	}
	token, _, err := a.reposToken(ctx, repo.Installation, []int64{repo.ID}, permissions)
	return token, err
}

// MaxTokenRepos is how many repositories one installation token may be
// limited to (GitHub Docs, "Authenticating as a GitHub App
// installation": up to 500 repositories).
const MaxTokenRepos = 500

// ContentsReadToken returns a token of the installation that may only
// read the contents of the repositories ids, and when it expires: the
// token git uses to clone a module's repository.
// A token is reused until five minutes
// before it expires.
func (a *App) ContentsReadToken(ctx context.Context, installation int64, ids []int64) (string, time.Time, error) {
	if installation <= 0 || len(ids) == 0 || len(ids) > MaxTokenRepos {
		return "", time.Time{}, fmt.Errorf("githubapp: a token needs an installation and 1 to %d repositories", MaxTokenRepos)
	}
	for _, id := range ids {
		if id <= 0 {
			return "", time.Time{}, errors.New("githubapp: invalid repository ID")
		}
	}
	return a.reposToken(ctx, installation, ids, contentsRead)
}

// reposToken returns a token of the installation limited to the
// repositories (repository_ids) and to permissions, and its expiry (zero
// if GitHub did not give a readable one).
func (a *App) reposToken(ctx context.Context, installation int64, ids []int64, permissions map[string]string) (string, time.Time, error) {
	if len(permissions) == 0 {
		return "", time.Time{}, errors.New("githubapp: installation token without permissions")
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	key := fmt.Sprintf("repo\x00%d\x00%v\x00%s", installation, sorted, cacheKey(Org{}, permissions))
	a.mu.Lock()
	c, ok := a.tokens[key]
	a.mu.Unlock()
	if ok && a.now().Before(c.expires.Add(-tokenRenewBefore)) {
		return c.token, c.expires, nil
	}
	jwt, err := a.jwt()
	if err != nil {
		return "", time.Time{}, err
	}
	var resp struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", installation)
	body := map[string]any{"repository_ids": sorted, "permissions": permissions}
	if _, err := a.do(ctx, "create installation token", http.MethodPost, path, jwt, body, &resp, http.StatusCreated); err != nil {
		return "", time.Time{}, err
	}
	if resp.Token == "" {
		return "", time.Time{}, errors.New("githubapp: create installation token: no token")
	}
	exp, err := time.Parse(time.RFC3339, resp.ExpiresAt)
	if err == nil {
		a.mu.Lock()
		a.tokens[key] = cachedToken{token: resp.Token, expires: exp}
		a.mu.Unlock()
	} else {
		exp = time.Time{}
	}
	return resp.Token, exp, nil
}

// shaPattern is a commit ID: SHA-1, or SHA-256 for repositories that use
// it.
var shaPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// PullRequest is what the plan of a pull request reads of it.
type PullRequest struct {
	Number       int
	State        string // open or closed
	Draft        bool
	HeadSHA      string
	HeadRef      string
	HeadRepoID   *int64 // nil when head.repo is null
	HeadRepoFork bool
	BaseRef      string
	BaseRepoID   int64
	AuthorID     int64
	AuthorLogin  string
}

// FromFork tells whether the pull request comes from another repository,
// or may: its head repository differs from the base, is gone, or is a
// fork. A fork's pull request is not planned.
func (p PullRequest) FromFork() bool {
	return p.HeadRepoID == nil || *p.HeadRepoID != p.BaseRepoID || p.HeadRepoFork
}

// PullRequest reads pull request number of repo again from GitHub
// (GET /repos/{owner}/{repo}/pulls/{pull_number}, pull_requests: read), so
// that the fork check and the commit planned do not rest on the webhook's
// body. The answer must be of the same repository.
func (a *App) PullRequest(ctx context.Context, repo Repo, number int) (PullRequest, error) {
	base, err := repo.path()
	if err != nil {
		return PullRequest{}, err
	}
	if number <= 0 {
		return PullRequest{}, errors.New("githubapp: invalid pull request number")
	}
	token, err := a.RepoToken(ctx, repo, pullRequestsRead)
	if err != nil {
		return PullRequest{}, err
	}
	var pr struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		User   *struct {
			ID    int64  `json:"id"`
			Login string `json:"login"`
		} `json:"user"`
		Head struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo *struct {
				ID   int64 `json:"id"`
				Fork bool  `json:"fork"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				ID int64 `json:"id"`
			} `json:"repo"`
		} `json:"base"`
	}
	if _, err := a.do(ctx, "get pull request", http.MethodGet, base+"/pulls/"+strconv.Itoa(number), token, nil, &pr, http.StatusOK); err != nil {
		return PullRequest{}, err
	}
	switch {
	case pr.Number != number || pr.Base.Repo.ID != repo.ID:
		return PullRequest{}, errors.New("githubapp: get pull request: the answer is of another pull request")
	case !shaPattern.MatchString(pr.Head.SHA):
		return PullRequest{}, errors.New("githubapp: get pull request: invalid head SHA")
	case pr.User == nil || pr.User.ID <= 0 || pr.Base.Ref == "":
		return PullRequest{}, errors.New("githubapp: get pull request: incomplete answer")
	}
	p := PullRequest{Number: pr.Number, State: pr.State, Draft: pr.Draft, HeadSHA: pr.Head.SHA, HeadRef: pr.Head.Ref,
		BaseRef: pr.Base.Ref, BaseRepoID: pr.Base.Repo.ID, AuthorID: pr.User.ID, AuthorLogin: pr.User.Login}
	if pr.Head.Repo != nil {
		id := pr.Head.Repo.ID
		p.HeadRepoID, p.HeadRepoFork = &id, pr.Head.Repo.Fork
	}
	return p, nil
}

// branchSegment is one element of the branch names statecairn reads. Git
// allows more; how GitHub's path takes other characters, and slashes, is
// not documented, so other names are refused rather than guessed.
var branchSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}$`)

// CheckBranch refuses branch names outside branchSegment elements joined
// by "/", and names Git itself refuses (".." or ".lock").
func CheckBranch(branch string) error {
	if branch == "" || len(branch) > 255 || strings.Contains(branch, "..") || strings.HasSuffix(branch, ".lock") {
		return fmt.Errorf("githubapp: unsupported branch name %q", branch)
	}
	for _, s := range strings.Split(branch, "/") {
		if !branchSegment.MatchString(s) {
			return fmt.Errorf("githubapp: unsupported branch name %q", branch)
		}
	}
	return nil
}

// BranchHead returns the commit at the head of branch now
// (GET /repos/{owner}/{repo}/git/ref/heads/{branch}, contents: read), so
// that a push is applied only while it is the branch's head.
// The answer must name exactly refs/heads/<branch>, so that a name GitHub
// read otherwise cannot pass. found is false when there is no such ref.
func (a *App) BranchHead(ctx context.Context, repo Repo, branch string) (sha string, found bool, err error) {
	base, err := repo.path()
	if err != nil {
		return "", false, err
	}
	if err := CheckBranch(branch); err != nil {
		return "", false, err
	}
	token, err := a.RepoToken(ctx, repo, contentsRead)
	if err != nil {
		return "", false, err
	}
	segs := strings.Split(branch, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"object"`
	}
	status, err := a.do(ctx, "get reference", http.MethodGet, base+"/git/ref/heads/"+strings.Join(segs, "/"), token, nil, &ref, http.StatusOK, http.StatusNotFound)
	if err != nil {
		return "", false, err
	}
	if status == http.StatusNotFound {
		return "", false, nil
	}
	if ref.Ref != "refs/heads/"+branch || ref.Object.Type != "commit" || !shaPattern.MatchString(ref.Object.SHA) {
		return "", false, errors.New("githubapp: get reference: the answer is not the branch's head commit")
	}
	return ref.Object.SHA, true, nil
}

// MaxPullRequestFiles is the most files GitHub lists for a pull request.
const MaxPullRequestFiles = 3000

const (
	filesPerPage = 100
	// maxFilesPage bounds one page of files, which carries each file's
	// patch.
	maxFilesPage = 16 << 20
)

// PullRequestFiles lists the paths a pull request changes
// (GET /repos/{owner}/{repo}/pulls/{pull_number}/files, pull_requests:
// read), with the former path of a renamed file. complete is false
// when the list may lack files: it reached GitHub's limit of 3000, or a
// page was too large to read; the caller then plans every workspace of
// the repository.
func (a *App) PullRequestFiles(ctx context.Context, repo Repo, number int) (paths []string, complete bool, err error) {
	base, err := repo.path()
	if err != nil {
		return nil, false, err
	}
	if number <= 0 {
		return nil, false, errors.New("githubapp: invalid pull request number")
	}
	token, err := a.RepoToken(ctx, repo, pullRequestsRead)
	if err != nil {
		return nil, false, err
	}
	files := 0
	for page := 1; files < MaxPullRequestFiles; page++ {
		var list []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
		}
		path := fmt.Sprintf("%s/pulls/%d/files?per_page=%d&page=%d", base, number, filesPerPage, page)
		if _, err := a.doLimit(ctx, "list pull request files", maxFilesPage, http.MethodGet, path, token, nil, &list, http.StatusOK); err != nil {
			if errors.Is(err, errTooLarge) {
				return paths, false, nil
			}
			return nil, false, err
		}
		for _, f := range list {
			paths = append(paths, f.Filename)
			if f.PreviousFilename != "" {
				paths = append(paths, f.PreviousFilename)
			}
		}
		files += len(list)
		if len(list) < filesPerPage {
			return paths, files < MaxPullRequestFiles, nil
		}
	}
	return paths, false, nil
}

// ErrArchiveTooLarge reports a repository archive larger than the limit.
var ErrArchiveTooLarge = errors.New("githubapp: repository archive exceeds the size limit")

// archiveTimeout bounds the download of a repository archive.
const archiveTimeout = 2 * time.Minute

// Tarball downloads the repository archive of commit sha
// (GET /repos/{owner}/{repo}/tarball/{ref}, contents: read). GitHub answers
// 302 with a temporary URL in Location, which is fetched without the
// token (the URL itself grants access) and without following further
// redirects. The archive is read up to max bytes.
func (a *App) Tarball(ctx context.Context, repo Repo, sha string, max int64) ([]byte, error) {
	base, err := repo.path()
	if err != nil {
		return nil, err
	}
	if !shaPattern.MatchString(sha) {
		return nil, errors.New("githubapp: invalid commit SHA")
	}
	token, err := a.RepoToken(ctx, repo, contentsRead)
	if err != nil {
		return nil, err
	}
	resp, err := a.send(ctx, "get repository archive", http.MethodGet, base+"/tarball/"+sha, token, nil)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return nil, &StatusError{Op: "get repository archive", Status: resp.StatusCode}
	}
	loc, err := resp.Location()
	if err != nil {
		return nil, errors.New("githubapp: get repository archive: no Location")
	}
	// The archive's URL must be HTTPS; a test server's plain HTTP is taken
	// only when the API itself is plain HTTP.
	if loc.Scheme != "https" && !(loc.Scheme == "http" && strings.HasPrefix(a.baseURL, "http://")) || loc.Host == "" {
		return nil, errors.New("githubapp: get repository archive: the Location is not an HTTPS URL")
	}
	ctx, cancel := context.WithTimeout(ctx, archiveTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "statecairn")
	client := *a.http
	client.Timeout = 0 // the context bounds the download
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	dl, err := client.Do(req)
	if err != nil {
		// The URL grants access to the archive; it is not put in the error.
		return nil, errors.New("githubapp: download repository archive: request failed")
	}
	defer dl.Body.Close()
	if dl.StatusCode != http.StatusOK {
		return nil, &StatusError{Op: "download repository archive", Status: dl.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(dl.Body, max+1))
	if err != nil {
		return nil, errors.New("githubapp: download repository archive: read failed")
	}
	if int64(len(data)) > max {
		return nil, ErrArchiveTooLarge
	}
	return data, nil
}

// MaxCheckRunText is the most characters of a check run's summary and
// text.
const MaxCheckRunText = 65535

// Check run statuses and conclusions statecairn sets.
const (
	CheckQueued     = "queued"
	CheckInProgress = "in_progress"
	CheckCompleted  = "completed"

	ConclusionSuccess   = "success"
	ConclusionFailure   = "failure"
	ConclusionNeutral   = "neutral"
	ConclusionCancelled = "cancelled"
)

var conclusions = map[string]bool{ConclusionSuccess: true, ConclusionFailure: true, ConclusionNeutral: true, ConclusionCancelled: true}

// CheckRun is a check run as statecairn writes it. Name and HeadSHA
// are needed to create one. Conclusion is set with status completed only.
// Title and Summary make the output, with Text if any; Summary and Text
// longer than MaxCheckRunText are cut, and the cut is stated.
type CheckRun struct {
	Name       string
	HeadSHA    string
	Status     string
	Conclusion string
	DetailsURL string
	ExternalID string
	Title      string
	Summary    string
	Text       string
}

func (c CheckRun) body(create bool) (map[string]any, error) {
	b := map[string]any{}
	if create {
		if c.Name == "" || !shaPattern.MatchString(c.HeadSHA) {
			return nil, errors.New("githubapp: a check run needs a name and a head SHA")
		}
		b["name"], b["head_sha"] = c.Name, c.HeadSHA
	}
	switch c.Status {
	case CheckQueued, CheckInProgress:
		if c.Conclusion != "" {
			return nil, errors.New("githubapp: a conclusion needs status completed")
		}
	case CheckCompleted:
		if !conclusions[c.Conclusion] {
			return nil, fmt.Errorf("githubapp: invalid conclusion %q", c.Conclusion)
		}
		b["conclusion"] = c.Conclusion
	default:
		return nil, fmt.Errorf("githubapp: invalid check run status %q", c.Status)
	}
	b["status"] = c.Status
	if c.DetailsURL != "" {
		b["details_url"] = c.DetailsURL
	}
	if c.ExternalID != "" {
		b["external_id"] = c.ExternalID
	}
	if c.Title != "" {
		out := map[string]string{"title": c.Title, "summary": cut(c.Summary)}
		if c.Text != "" {
			out["text"] = cut(c.Text)
		}
		b["output"] = out
	}
	return b, nil
}

// cut shortens s to MaxCheckRunText characters, saying so at the end.
func cut(s string) string {
	if utf8.RuneCountInString(s) <= MaxCheckRunText {
		return s
	}
	const note = "\n\n(truncated)"
	r := []rune(s)
	return string(r[:MaxCheckRunText-utf8.RuneCountInString(note)]) + note
}

// CreateCheckRun creates a check run (POST /repos/{owner}/{repo}/check-runs,
// checks: write) and returns its ID.
func (a *App) CreateCheckRun(ctx context.Context, repo Repo, c CheckRun) (int64, error) {
	base, err := repo.path()
	if err != nil {
		return 0, err
	}
	body, err := c.body(true)
	if err != nil {
		return 0, err
	}
	token, err := a.RepoToken(ctx, repo, checksWrite)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if _, err := a.do(ctx, "create check run", http.MethodPost, base+"/check-runs", token, body, &out, http.StatusCreated); err != nil {
		return 0, err
	}
	if out.ID <= 0 {
		return 0, errors.New("githubapp: create check run: no ID")
	}
	return out.ID, nil
}

// UpdateCheckRun updates check run id
// (PATCH /repos/{owner}/{repo}/check-runs/{check_run_id}, checks: write).
// Name and HeadSHA are not sent.
func (a *App) UpdateCheckRun(ctx context.Context, repo Repo, id int64, c CheckRun) error {
	base, err := repo.path()
	if err != nil {
		return err
	}
	if id <= 0 {
		return errors.New("githubapp: invalid check run ID")
	}
	body, err := c.body(false)
	if err != nil {
		return err
	}
	token, err := a.RepoToken(ctx, repo, checksWrite)
	if err != nil {
		return err
	}
	_, err = a.do(ctx, "update check run", http.MethodPatch, base+"/check-runs/"+strconv.FormatInt(id, 10), token, body, nil, http.StatusOK)
	return err
}

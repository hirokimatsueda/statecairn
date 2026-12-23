package githubapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	headSHA   = "0123456789abcdef0123456789abcdef01234567"
	repoToken = "ghs_repo-token-value"
	archiveID = "download-grant"
)

// fakeRepoAPI answers the repository endpoints of a pull request's plan
// the way GitHub documents them (REST "Pulls", "Repository contents",
// "Check runs"), and records what it was sent.
type fakeRepoAPI struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	tokens      []map[string]any // bodies of token requests
	pr          string           // body of GET pulls/7
	files       int              // number of files of pull request 7
	filesStatus int
	archiveAuth string // Authorization sent to the archive's URL
	location    string // overrides the archive's Location
	ref         string // body of GET git/ref/heads/…; "" means 404
	refPath     string
	checkRuns   []map[string]any
	patches     []map[string]any
}

func (f *fakeRepoAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if r.URL.Path != "/download/archive.tar.gz" && strings.HasPrefix(r.URL.Path, "/repos/") && auth != repoToken {
		f.t.Errorf("%s %s sent %q, want the repository token", r.Method, r.URL.Path, auth)
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/app/installations/9/access_tokens":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			f.t.Error(err)
		}
		f.tokens = append(f.tokens, body)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": repoToken, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	case r.Method == http.MethodGet && r.URL.Path == "/repos/example-org/infra/pulls/7":
		_, _ = io.WriteString(w, f.pr)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/example-org/infra/pulls/7/files":
		if f.filesStatus != 0 {
			w.WriteHeader(f.filesStatus)
			return
		}
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		// GitHub lists at most 3000 files.
		total := min(f.files, MaxPullRequestFiles)
		var list []map[string]any
		for i := (page - 1) * per; i < page*per && i < total; i++ {
			e := map[string]any{"filename": fmt.Sprintf("dir%d/main.tf", i), "status": "modified", "patch": "@@ -1 +1 @@"}
			if i == 0 {
				e["status"], e["previous_filename"] = "renamed", "old/main.tf"
			}
			list = append(list, e)
		}
		if list == nil {
			list = []map[string]any{}
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodGet && r.URL.Path == "/repos/example-org/infra/tarball/"+headSHA:
		loc := f.srv.URL + "/download/archive.tar.gz?grant=" + archiveID
		if f.location != "" {
			loc = f.location
		}
		w.Header().Set("Location", loc)
		w.WriteHeader(http.StatusFound)
	case r.Method == http.MethodGet && r.URL.Path == "/download/archive.tar.gz":
		f.archiveAuth = r.Header.Get("Authorization")
		if r.URL.Query().Get("grant") != archiveID {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, "archive-bytes")
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/example-org/infra/git/ref/heads/"):
		f.refPath = r.URL.EscapedPath()
		if f.ref == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, f.ref)
	case r.Method == http.MethodPost && r.URL.Path == "/repos/example-org/infra/check-runs":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.checkRuns = append(f.checkRuns, body)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id": 4242, "status": "queued"}`)
	case r.Method == http.MethodPatch && r.URL.Path == "/repos/example-org/infra/check-runs/4242":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.patches = append(f.patches, body)
		_, _ = io.WriteString(w, `{"id": 4242}`)
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

var infra = Repo{Installation: 9, ID: 555, FullName: "example-org/infra"}

func newRepoApp(t *testing.T) (*App, *fakeRepoAPI) {
	t.Helper()
	f := &fakeRepoAPI{t: t}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	app, err := New(Config{ClientID: "Iv1.client-id", PrivateKeyPEM: pkcs1PEM(testKey), BaseURL: f.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return app, f
}

func prBody(headRepo string) string {
	return `{"number": 7, "state": "open", "draft": false, "user": {"login": "octocat", "id": 31},
"head": {"sha": "` + headSHA + `", "ref": "feature", "repo": ` + headRepo + `},
"base": {"sha": "fedcba9876543210fedcba9876543210fedcba98", "ref": "main", "repo": {"id": 555, "fork": false}},
"title": "secret title", "body": "secret body"}`
}

func TestRepoTokenIsLimited(t *testing.T) {
	app, f := newRepoApp(t)
	f.pr = prBody(`{"id": 555, "fork": false}`)
	ctx := context.Background()
	for range 2 {
		if _, err := app.PullRequest(ctx, infra, 7); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := app.CreateCheckRun(ctx, infra, CheckRun{Name: "statecairn/ws", HeadSHA: headSHA, Status: CheckQueued}); err != nil {
		t.Fatal(err)
	}
	// One token per permission, reused; each limited to the repository's ID.
	if len(f.tokens) != 2 {
		t.Fatalf("tokens issued: %v", f.tokens)
	}
	want := []string{`{"permissions":{"pull_requests":"read"},"repository_ids":[555]}`, `{"permissions":{"checks":"write"},"repository_ids":[555]}`}
	for i, body := range f.tokens {
		got, _ := json.Marshal(body)
		if string(got) != want[i] {
			t.Errorf("token request %d = %s, want %s", i, got, want[i])
		}
	}
}

func TestPullRequest(t *testing.T) {
	app, f := newRepoApp(t)
	ctx := context.Background()
	f.pr = prBody(`{"id": 555, "fork": false}`)
	pr, err := app.PullRequest(ctx, infra, 7)
	if err != nil {
		t.Fatal(err)
	}
	if pr.HeadSHA != headSHA || pr.BaseRef != "main" || pr.AuthorID != 31 || pr.AuthorLogin != "octocat" || pr.State != "open" || pr.FromFork() {
		t.Errorf("pull request %+v", pr)
	}

	for name, headRepo := range map[string]string{
		"other repository": `{"id": 556, "fork": false}`,
		"head repo null":   `null`,
		"fork flag":        `{"id": 555, "fork": true}`,
	} {
		f.pr = prBody(headRepo)
		pr, err := app.PullRequest(ctx, infra, 7)
		if err != nil || !pr.FromFork() {
			t.Errorf("%s: fork %v, err %v", name, pr.FromFork(), err)
		}
	}

	for name, body := range map[string]string{
		"another base repository": strings.Replace(prBody(`{"id": 555}`), `"id": 555, "fork": false}`, `"id": 999}`, 1),
		"invalid SHA":             strings.Replace(prBody(`{"id": 555}`), headSHA, "HEAD", 1),
		"no author":               strings.Replace(prBody(`{"id": 555}`), `"user": {"login": "octocat", "id": 31},`, "", 1),
		"another number":          strings.Replace(prBody(`{"id": 555}`), `"number": 7`, `"number": 8`, 1),
	} {
		f.pr = body
		if _, err := app.PullRequest(ctx, infra, 7); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRepoNamesAreChecked(t *testing.T) {
	app, _ := newRepoApp(t)
	ctx := context.Background()
	for _, r := range []Repo{
		{Installation: 9, ID: 555, FullName: "example-org/.."},
		{Installation: 9, ID: 555, FullName: "example-org"},
		{Installation: 9, ID: 0, FullName: "example-org/infra"},
		{Installation: 0, ID: 555, FullName: "example-org/infra"},
	} {
		if _, err := app.PullRequest(ctx, r, 7); err == nil {
			t.Errorf("%+v: accepted", r)
		}
	}
	if _, err := app.Tarball(ctx, infra, "main", 1<<20); err == nil {
		t.Error("a ref that is not a SHA was accepted")
	}
}

func TestPullRequestFiles(t *testing.T) {
	app, f := newRepoApp(t)
	ctx := context.Background()

	f.files = 150
	paths, complete, err := app.PullRequestFiles(ctx, infra, 7)
	if err != nil || !complete {
		t.Fatalf("complete %v, err %v", complete, err)
	}
	// The former name of the renamed file counts too.
	if len(paths) != 151 || paths[0] != "dir0/main.tf" || paths[1] != "old/main.tf" || paths[150] != "dir149/main.tf" {
		t.Errorf("paths: %d %v", len(paths), paths[:3])
	}

	f.files = 100 // exactly one full page: the next page is empty
	if paths, complete, err := app.PullRequestFiles(ctx, infra, 7); err != nil || !complete || len(paths) != 101 {
		t.Errorf("one page: %d paths, complete %v, err %v", len(paths), complete, err)
	}

	f.files = 5000 // GitHub stops at 3000
	if paths, complete, err := app.PullRequestFiles(ctx, infra, 7); err != nil || complete || len(paths) != 3001 {
		t.Errorf("at the limit: %d paths, complete %v, err %v", len(paths), complete, err)
	}

	f.filesStatus = http.StatusInternalServerError
	if _, _, err := app.PullRequestFiles(ctx, infra, 7); err == nil {
		t.Error("an error answer was accepted")
	}
}

func TestTarball(t *testing.T) {
	app, f := newRepoApp(t)
	ctx := context.Background()
	data, err := app.Tarball(ctx, infra, headSHA, 1<<20)
	if err != nil || string(data) != "archive-bytes" {
		t.Fatalf("data %q, err %v", data, err)
	}
	if f.archiveAuth != "" {
		t.Errorf("the archive's URL was sent Authorization %q", f.archiveAuth)
	}
	if got, _ := json.Marshal(f.tokens[0]); string(got) != `{"permissions":{"contents":"read"},"repository_ids":[555]}` {
		t.Errorf("token request %s", got)
	}

	if _, err := app.Tarball(ctx, infra, headSHA, 5); !errors.Is(err, ErrArchiveTooLarge) {
		t.Errorf("larger than the limit: %v", err)
	}

	for _, loc := range []string{"ftp://example.com/archive", "https:///no-host"} {
		f.location = loc
		if _, err := app.Tarball(ctx, infra, headSHA, 1<<20); err == nil {
			t.Errorf("Location %q accepted", loc)
		}
	}
}

func TestTarballDoesNotLeakTheURL(t *testing.T) {
	app, f := newRepoApp(t)
	f.location = "http://127.0.0.1:1/download?grant=" + archiveID // nothing listens
	_, err := app.Tarball(context.Background(), infra, headSHA, 1<<20)
	if err == nil || strings.Contains(err.Error(), archiveID) {
		t.Errorf("error %v", err)
	}
}

func TestBranchHead(t *testing.T) {
	app, f := newRepoApp(t)
	ctx := context.Background()
	refBody := func(ref, typ, sha string) string {
		return `{"ref": "` + ref + `", "node_id": "x", "url": "https://api.github.com/x", "object": {"type": "` + typ + `", "sha": "` + sha + `", "url": "https://api.github.com/y"}}`
	}
	f.ref = refBody("refs/heads/release/v1.2", "commit", headSHA)
	sha, found, err := app.BranchHead(ctx, infra, "release/v1.2")
	if err != nil || !found || sha != headSHA || f.refPath != "/repos/example-org/infra/git/ref/heads/release/v1.2" {
		t.Fatalf("sha %q found %v err %v path %q", sha, found, err, f.refPath)
	}
	if got, _ := json.Marshal(f.tokens[0]); string(got) != `{"permissions":{"contents":"read"},"repository_ids":[555]}` {
		t.Errorf("token request %s", got)
	}

	f.ref = ""
	if _, found, err := app.BranchHead(ctx, infra, "main"); err != nil || found {
		t.Errorf("missing branch: found %v err %v", found, err)
	}
	// An answer for another ref, or not a commit, is not taken.
	for _, body := range []string{refBody("refs/heads/main-old", "commit", headSHA), refBody("refs/heads/main", "tag", headSHA), refBody("refs/heads/main", "commit", "HEAD")} {
		f.ref = body
		if _, _, err := app.BranchHead(ctx, infra, "main"); err == nil {
			t.Errorf("%s: accepted", body)
		}
	}
	// Names whose path form is not documented are refused before asking.
	f.refPath = ""
	for _, b := range []string{"", "a//b", "/main", "main/", "a..b", "x.lock", ".hidden", "feat ure", "feat%2Fx", "日本語", "a?b"} {
		if _, _, err := app.BranchHead(ctx, infra, b); err == nil {
			t.Errorf("branch %q accepted", b)
		}
	}
	if f.refPath != "" {
		t.Errorf("asked for %q", f.refPath)
	}
}

func TestCheckRuns(t *testing.T) {
	app, f := newRepoApp(t)
	ctx := context.Background()
	id, err := app.CreateCheckRun(ctx, infra, CheckRun{Name: "statecairn/ws", HeadSHA: headSHA, Status: CheckQueued,
		DetailsURL: "https://statecairn.example.com/app/runs/run-1", ExternalID: "run-1"})
	if err != nil || id != 4242 {
		t.Fatalf("id %d, err %v", id, err)
	}
	got, _ := json.Marshal(f.checkRuns[0])
	if want := `{"details_url":"https://statecairn.example.com/app/runs/run-1","external_id":"run-1","head_sha":"` + headSHA + `","name":"statecairn/ws","status":"queued"}`; string(got) != want {
		t.Errorf("create body %s", got)
	}

	long := strings.Repeat("あ", MaxCheckRunText+10)
	err = app.UpdateCheckRun(ctx, infra, id, CheckRun{Status: CheckCompleted, Conclusion: ConclusionSuccess, Title: "Plan: 1 to add", Summary: "summary", Text: long})
	if err != nil {
		t.Fatal(err)
	}
	p := f.patches[0]
	out, _ := p["output"].(map[string]any)
	text, _ := out["text"].(string)
	if p["status"] != "completed" || p["conclusion"] != "success" || p["name"] != nil || p["head_sha"] != nil ||
		out["title"] != "Plan: 1 to add" || out["summary"] != "summary" {
		t.Errorf("update body %v", p)
	}
	if n := len([]rune(text)); n != MaxCheckRunText || !strings.HasSuffix(text, "(truncated)") {
		t.Errorf("text has %d characters, ends %q", n, text[len(text)-20:])
	}

	for name, c := range map[string]CheckRun{
		"no conclusion":           {Status: CheckCompleted},
		"conclusion while queued": {Status: CheckQueued, Conclusion: ConclusionSuccess},
		"unknown status":          {Status: "waiting"},
		"unknown conclusion":      {Status: CheckCompleted, Conclusion: "maybe"},
	} {
		if err := app.UpdateCheckRun(ctx, infra, id, c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := app.CreateCheckRun(ctx, infra, CheckRun{Name: "x", HeadSHA: "main", Status: CheckQueued}); err == nil {
		t.Error("a check run on a ref that is not a SHA was accepted")
	}
}

// A token for cloning modules may only read contents, of the repositories
// given; it is reused for the same set in any order.
func TestContentsReadToken(t *testing.T) {
	app, f := newRepoApp(t)
	ctx := context.Background()
	token, exp, err := app.ContentsReadToken(ctx, 9, []int64{700, 555})
	if err != nil || token != repoToken || time.Until(exp) < 50*time.Minute {
		t.Fatalf("token %q expires %v, %v", token, exp, err)
	}
	if _, _, err := app.ContentsReadToken(ctx, 9, []int64{555, 700}); err != nil {
		t.Fatal(err)
	}
	if len(f.tokens) != 1 {
		t.Fatalf("tokens issued: %v", f.tokens)
	}
	if got, _ := json.Marshal(f.tokens[0]); string(got) != `{"permissions":{"contents":"read"},"repository_ids":[555,700]}` {
		t.Errorf("token request %s", got)
	}
	for _, tc := range []struct {
		inst int64
		ids  []int64
	}{{0, []int64{1}}, {9, nil}, {9, []int64{0}}, {9, make([]int64, MaxTokenRepos+1)}} {
		if _, _, err := app.ContentsReadToken(ctx, tc.inst, tc.ids); err == nil {
			t.Errorf("installation %d, %d repositories accepted", tc.inst, len(tc.ids))
		}
	}
}

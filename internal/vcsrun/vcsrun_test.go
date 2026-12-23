package vcsrun

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/webhook"
	"github.com/jackc/pgx/v5"
)

const (
	sha1st = "1111111111111111111111111111111111111111"
	sha2nd = "2222222222222222222222222222222222222222"
)

// fakeGitHub answers as githubapp does for one repository (555) and its
// pull request 7.
type fakeGitHub struct {
	mu       sync.Mutex
	pr       githubapp.PullRequest
	files    []string
	complete bool
	archive  []byte
	tarballs int
	head     string // main's head; "" means no such branch
	// branchReads counts BranchHead calls.
	branchReads int
	created     []githubapp.CheckRun
	updates     map[int64][]githubapp.CheckRun
	updateErr   error
	nextID      int64
}

func (f *fakeGitHub) PullRequest(_ context.Context, repo githubapp.Repo, n int) (githubapp.PullRequest, error) {
	// The name is the linked one, not the webhook's.
	if repo.ID != 555 || repo.FullName != "example-org/infra" || n != 7 {
		return githubapp.PullRequest{}, errors.New("unexpected pull request")
	}
	return f.pr, nil
}

func (f *fakeGitHub) PullRequestFiles(context.Context, githubapp.Repo, int) ([]string, bool, error) {
	return f.files, f.complete, nil
}

func (f *fakeGitHub) BranchHead(_ context.Context, repo githubapp.Repo, branch string) (string, bool, error) {
	f.branchReads++
	if repo.ID != 555 || branch != "main" || f.head == "" {
		return "", false, nil
	}
	return f.head, true, nil
}

func (f *fakeGitHub) Tarball(_ context.Context, _ githubapp.Repo, sha string, max int64) ([]byte, error) {
	f.tarballs++
	if sha != f.pr.HeadSHA {
		return nil, errors.New("unexpected commit")
	}
	if int64(len(f.archive)) > max {
		return nil, githubapp.ErrArchiveTooLarge
	}
	return f.archive, nil
}

func (f *fakeGitHub) CreateCheckRun(_ context.Context, _ githubapp.Repo, c githubapp.CheckRun) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, c)
	f.nextID++
	return f.nextID, nil
}

func (f *fakeGitHub) UpdateCheckRun(_ context.Context, _ githubapp.Repo, id int64, c githubapp.CheckRun) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updateErr != nil {
		return f.updateErr
	}
	if f.updates == nil {
		f.updates = map[int64][]githubapp.CheckRun{}
	}
	f.updates[id] = append(f.updates[id], c)
	return nil
}

// repoArchive is a repository archive under one top-level directory.
func repoArchive(t *testing.T, extra ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	hdrs := append([]*tar.Header{
		{Name: "top/", Typeflag: tar.TypeDir, Mode: 0o755},
		{Name: "top/modules/vpc/main.tf", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "top/envs/prod/main.tf", Typeflag: tar.TypeReg, Mode: 0o644},
		{Name: "top/envs/dev/main.tf", Typeflag: tar.TypeReg, Mode: 0o644},
	}, extra...)
	for _, h := range hdrs {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = zw.Close()
	return buf.Bytes()
}

type fixture struct {
	t     *testing.T
	admin *pgx.Conn
	p     *Processor
	gh    *fakeGitHub
	exec  *runstest.Executor
	store *statestore.Store
	org   string
	prod  string // workspace linked with working directory envs/prod
	dev   string // workspace linked with working directory envs/dev

	project, writers string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	store, err := statestore.New(fakeaws.NewS3(), sealer)
	if err != nil {
		t.Fatal(err)
	}
	exec := runstest.NewExecutor()
	q, err := queue.New(app, queue.Config{Executor: exec})
	if err != nil {
		t.Fatal(err)
	}
	gh := &fakeGitHub{complete: true, files: []string{"envs/prod/main.tf"}, archive: repoArchive(t)}
	gh.pr = githubapp.PullRequest{Number: 7, State: "open", HeadSHA: sha1st, HeadRef: "feature", BaseRef: "main", BaseRepoID: 555,
		HeadRepoID: ptr(int64(555)), AuthorID: 31, AuthorLogin: "octocat"}
	f := &fixture{t: t, admin: admin, gh: gh, exec: exec, store: store, org: boot.OrganizationID, prod: id.New("ws"), dev: id.New("ws")}
	f.p = &Processor{DB: app, GitHub: gh, States: store, Queue: q, Limits: configarchive.DefaultLimits(), RunsPerMinute: 30,
		PublicURL: "https://statecairn.example.com"}
	f.sql(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (9, 'example-org', 1001)`)
	for ws, dir := range map[string]string{f.prod: "envs/prod", f.dev: "envs/dev"} {
		f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, $4, '1.17.1')`,
			ws, f.org, boot.ProjectID, "ws-"+dir[5:])
		f.sql(`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch, working_directory, trigger_prefixes)
VALUES ($1, 9, 555, 'example-org/infra', 'main', $2, '{modules}')`, ws, dir)
	}
	// octocat may plan through a team with the plan role on the project.
	team := id.New("team")
	f.sql(`INSERT INTO teams (id, organization_id, name) VALUES ($1, $2, 'devs')`, team, f.org)
	f.sql(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, $2, 'plan')`, boot.ProjectID, team)
	f.sql(`INSERT INTO users (id, github_id, github_login) VALUES ('user-octo', 31, 'octocat'), ('user-reader', 32, 'reader')`)
	f.sql(`INSERT INTO team_members (team_id, user_id) VALUES ($1, 'user-octo')`, team)
	// writer may apply through a team with the write role.
	writers := id.New("team")
	f.sql(`INSERT INTO teams (id, organization_id, name) VALUES ($1, $2, 'writers')`, writers, f.org)
	f.sql(`INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, $2, 'write')`, boot.ProjectID, writers)
	f.sql(`INSERT INTO users (id, github_id, github_login) VALUES ('user-writer', 33, 'writer')`)
	f.sql(`INSERT INTO team_members (team_id, user_id) VALUES ($1, 'user-writer')`, writers)
	f.project, f.writers = boot.ProjectID, writers
	gh.head = sha1st
	return f
}

// push processes a push of sha1st to main by the GitHub user sender.
func (f *fixture) push(sender int64, forced bool) {
	f.t.Helper()
	e := f.pushEvent()
	e.Forced, e.SenderID = forced, sender
	if err := f.p.Process(context.Background(), "push", e); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) pushEvent() webhook.Event {
	return webhook.Event{InstallationID: 9, RepoID: 555, RepoFullName: "example-org/infra", Ref: "refs/heads/main", After: sha1st,
		SenderID: 33, SenderLogin: "pusher", DeliveryID: "d-1"}
}

type pushRun struct {
	ws, status, senderUser  string
	planOnly, autoReq, auto bool
	holds, forced           bool
	approvals               *int
}

func (f *fixture) pushRuns() map[string]pushRun {
	f.t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT workspace_id, status, coalesce(vcs_sender_user_id, ''), plan_only, auto_apply_requested,
  auto_apply_effective, holds_workspace, vcs_forced, approvals_required FROM runs WHERE vcs_pr_number IS NULL`)
	if err != nil {
		f.t.Fatal(err)
	}
	got := map[string]pushRun{}
	for rows.Next() {
		var r pushRun
		if err := rows.Scan(&r.ws, &r.status, &r.senderUser, &r.planOnly, &r.autoReq, &r.auto, &r.holds, &r.forced, &r.approvals); err != nil {
			f.t.Fatal(err)
		}
		got[r.ws] = r
	}
	return got
}

func ptr[T any](v T) *T { return &v }

func (f *fixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) process() { f.processBy(31) }

// processBy processes pull request 7's synchronize sent by the GitHub user
// sender (who pushed to its branch). The body names another repository:
// the linked name is used.
func (f *fixture) processBy(sender int64) {
	f.t.Helper()
	e := webhook.Event{InstallationID: 9, RepoID: 555, RepoFullName: "example-org/renamed", Action: "synchronize", PRNumber: 7,
		HeadSHA: "ffffffffffffffffffffffffffffffffffffffff", SenderID: sender, SenderLogin: "sender", DeliveryID: "d-pr"}
	if err := f.p.Process(context.Background(), "pull_request", e); err != nil {
		f.t.Fatal(err)
	}
}

type runInfo struct {
	id, ws, status, source, sha, sender, cvStatus, workdir string
	checkRun                                               *int64
}

func (f *fixture) runs() []runInfo {
	f.t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT r.id, r.workspace_id, r.status, r.source, r.vcs_commit_sha, r.vcs_sender_login, cv.status,
  cv.working_directory, r.check_run_id
FROM runs r JOIN configuration_versions cv ON cv.id = r.configuration_version_id ORDER BY r.created_at`)
	if err != nil {
		f.t.Fatal(err)
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (runInfo, error) {
		var i runInfo
		err := r.Scan(&i.id, &i.ws, &i.status, &i.source, &i.sha, &i.sender, &i.cvStatus, &i.workdir, &i.checkRun)
		return i, err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return list
}

func TestPullRequestPlans(t *testing.T) {
	f := newFixture(t)
	f.process()
	got := f.runs()
	if len(got) != 1 {
		t.Fatalf("runs %+v", got)
	}
	r := got[0]
	// The commit planned is the API's head SHA, not the webhook's.
	if r.ws != f.prod || r.status != "plan_queued" || r.source != "github" || r.sha != sha1st || r.sender != "octocat" ||
		r.cvStatus != "uploaded" || r.workdir != "envs/prod" || r.checkRun == nil {
		t.Errorf("run %+v", r)
	}
	if len(f.gh.created) != 1 {
		t.Fatalf("check runs %+v", f.gh.created)
	}
	c := f.gh.created[0]
	if c.Name != "statecairn/ws-prod" || c.HeadSHA != sha1st || c.Status != githubapp.CheckQueued || c.ExternalID != r.id ||
		c.DetailsURL != "https://statecairn.example.com/app/runs/"+r.id {
		t.Errorf("check run %+v", c)
	}
	// The stored configuration is the whole repository, as the runner
	// extracts it.
	var cv string
	if err := f.admin.QueryRow(context.Background(), `SELECT configuration_version_id FROM runs WHERE id = $1`, r.id).Scan(&cv); err != nil {
		t.Fatal(err)
	}
	data, err := f.store.Get(context.Background(), statestore.Object{Org: f.org, Workspace: f.prod, ID: cv, Kind: statestore.Config})
	if err != nil {
		t.Fatal(err)
	}
	if err := configarchive.Extract(bytes.NewReader(data), t.TempDir(), configarchive.DefaultLimits()); err != nil {
		t.Error(err)
	}

	// The same event again (or another delivery of it) makes nothing new.
	f.process()
	if len(f.runs()) != 1 || len(f.gh.created) != 1 || f.gh.tarballs != 1 {
		t.Errorf("repeated: %d runs, %d check runs, %d tarballs", len(f.runs()), len(f.gh.created), f.gh.tarballs)
	}
}

func TestChangedFilesSelectWorkspaces(t *testing.T) {
	cases := map[string]struct {
		files    []string
		complete bool
		want     int
	}{
		"outside every directory":   {[]string{"README.md", "envs/production/main.tf"}, true, 0},
		"trigger prefix":            {[]string{"modules/vpc/main.tf"}, true, 2},
		"renamed out of dev":        {[]string{"archive/main.tf", "envs/dev/main.tf"}, true, 1},
		"incomplete list plans all": {[]string{"README.md"}, false, 2},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.gh.files, f.gh.complete = c.files, c.complete
			f.process()
			if n := len(f.runs()); n != c.want {
				t.Errorf("%d runs, want %d", n, c.want)
			}
		})
	}
}

func TestNotPlanned(t *testing.T) {
	cases := map[string]func(f *fixture){
		"fork":            func(f *fixture) { f.gh.pr.HeadRepoID = ptr(int64(556)) },
		"head repo gone":  func(f *fixture) { f.gh.pr.HeadRepoID = nil },
		"unknown author":  func(f *fixture) { f.gh.pr.AuthorID = 99 },
		"author can read": func(f *fixture) { f.gh.pr.AuthorID = 32 },
		"disabled author": func(f *fixture) { f.sql(`UPDATE users SET is_disabled = true WHERE id = 'user-octo'`) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			setup(f)
			f.process()
			if len(f.runs()) != 0 || f.gh.tarballs != 0 {
				t.Errorf("planned: %+v", f.runs())
			}
			if len(f.gh.created) != 1 || f.gh.created[0].Conclusion != githubapp.ConclusionNeutral || f.gh.created[0].Summary == "" {
				t.Errorf("check runs %+v", f.gh.created)
			}
			var n int
			if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'run.create' AND outcome = 'denied'`).Scan(&n); err != nil || n != 1 {
				t.Errorf("audited %d, %v", n, err)
			}
		})
	}
}

func TestClosedPullRequest(t *testing.T) {
	f := newFixture(t)
	f.gh.pr.State = "closed"
	f.process()
	if len(f.runs()) != 0 || len(f.gh.created) != 0 {
		t.Error("a closed pull request was planned")
	}
}

func TestRateLimit(t *testing.T) {
	f := newFixture(t)
	f.p.RunsPerMinute = 1
	f.gh.files = []string{"modules/vpc/main.tf"} // both workspaces
	f.process()
	if n := len(f.runs()); n != 1 {
		t.Fatalf("%d runs", n)
	}
	var neutral int
	for _, c := range f.gh.created {
		if c.Conclusion == githubapp.ConclusionNeutral && c.Summary == reasonRateLimit {
			neutral++
		}
	}
	if neutral != 1 {
		t.Errorf("check runs %+v", f.gh.created)
	}
}

func TestRefusedArchive(t *testing.T) {
	f := newFixture(t)
	f.gh.archive = repoArchive(t, &tar.Header{Name: "top/envs/prod/escape", Typeflag: tar.TypeSymlink, Linkname: "../../../../etc", Mode: 0o777})
	f.process()
	var status, message string
	if err := f.admin.QueryRow(context.Background(), `SELECT status, error_message FROM configuration_versions`).Scan(&status, &message); err != nil {
		t.Fatal(err)
	}
	if status != "errored" || len(f.runs()) != 0 {
		t.Errorf("version %s %q", status, message)
	}
	if len(f.gh.created) != 1 || f.gh.created[0].Conclusion != githubapp.ConclusionFailure || f.gh.created[0].Summary != message {
		t.Errorf("check runs %+v", f.gh.created)
	}
	// Tried again, the refused commit is not fetched again.
	f.process()
	if f.gh.tarballs != 1 || len(f.gh.created) != 1 {
		t.Errorf("tried again: %d tarballs, %d check runs", f.gh.tarballs, len(f.gh.created))
	}

	f = newFixture(t)
	f.p.Limits.MaxCompressed = 10
	f.process()
	if len(f.gh.created) != 1 || f.gh.created[0].Conclusion != githubapp.ConclusionFailure {
		t.Errorf("too large: %+v", f.gh.created)
	}
}

func TestNewerCommitCancelsOlder(t *testing.T) {
	f := newFixture(t)
	f.process()
	f.gh.pr.HeadSHA = sha2nd
	f.process()
	got := f.runs()
	if len(got) != 2 || got[0].status != "canceled" || got[1].status != "plan_queued" || got[1].sha != sha2nd {
		t.Errorf("runs %+v", got)
	}
}

func TestSync(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.process()
	r := f.runs()[0]
	check := *r.checkRun
	if n, err := f.p.Sync(ctx); err != nil || n != 0 {
		t.Fatalf("nothing to report: %d %v", n, err)
	}

	f.sql(`UPDATE runs SET status = 'planning' WHERE id = $1`, r.id)
	if n, err := f.p.Sync(ctx); err != nil || n != 1 {
		t.Fatalf("planning: %d %v", n, err)
	}
	f.sql(`UPDATE plans SET resource_additions = 1, resource_changes = 0, resource_destructions = 2, resource_imports = 0, resources_omitted = 0,
  resource_list = '[{"address":"aws_s3_bucket.logs","action":"replace"},{"address":"aws_iam_role.x","action":"delete"}]' WHERE run_id = $1`, r.id)
	f.sql(`UPDATE runs SET status = 'planned_and_finished', has_changes = true WHERE id = $1`, r.id)
	if _, err := f.p.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := f.p.Sync(ctx); err != nil || n != 0 {
		t.Errorf("reported twice: %d %v", n, err)
	}
	got := f.gh.updates[check]
	statuses := []string{}
	for _, c := range got {
		statuses = append(statuses, c.Status+"/"+c.Conclusion)
	}
	if !slices.Equal(statuses, []string{"in_progress/", "completed/success"}) || got[1].Title != "Plan: 1 to add, 0 to change, 2 to destroy." ||
		!strings.Contains(got[1].Text, "replace  aws_s3_bucket.logs\n") || !strings.Contains(got[1].Text, "delete   aws_iam_role.x\n") ||
		got[1].DetailsURL != "https://statecairn.example.com/app/runs/"+r.id {
		t.Errorf("updates %+v", got)
	}

	// A failure is tried again; GitHub refusing it is given up.
	f.sql(`UPDATE runs SET status = 'errored' WHERE id = $1`, r.id)
	f.gh.updateErr = errors.New("connection reset")
	if n, _ := f.p.Sync(ctx); n != 0 {
		t.Error("a failed report counted")
	}
	var state string
	if err := f.admin.QueryRow(ctx, `SELECT check_run_state FROM runs WHERE id = $1`, r.id).Scan(&state); err != nil || state != "planned_and_finished" {
		t.Errorf("state %q %v", state, err)
	}
	f.gh.updateErr = &githubapp.StatusError{Op: "update check run", Status: 404}
	_, _ = f.p.Sync(ctx)
	if err := f.admin.QueryRow(ctx, `SELECT check_run_state FROM runs WHERE id = $1`, r.id).Scan(&state); err != nil || state != "errored" {
		t.Errorf("state %q %v", state, err)
	}
}

package queue

import (
	"context"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
)

// A drift check queued first still waits behind a plan queued after it in
// the same pool.
func TestDriftChecksGoLast(t *testing.T) {
	f := newFixture(t, Config{MaxRuns: 2, MaxSpeculative: 1})
	drift := f.run(f.workspace(), planOnly)
	f.sql(`UPDATE runs SET source = 'drift' WHERE id = $1`, drift)
	cli := f.run(f.workspace(), planOnly)
	f.dispatch()
	f.want(cli, "planning")
	f.want(drift, "plan_queued")
	f.finish(cli, runs.PlanPhase, Result{Succeeded: true})
	f.dispatch()
	f.want(drift, "planning")
}

// The latest push to a linked workspace's tracked branch is kept however
// old, though newer pull request plans were uploaded after it.
func TestArchiveKeepsLatestPush(t *testing.T) {
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	store, err := statestore.New(fakeaws.NewS3(), env)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, Config{Artifacts: store, ConfigRetention: 30 * 24 * time.Hour, KeepApplied: 1})
	ws := f.workspace()
	f.sql(`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (9, 'example-org', 1001)`)
	f.sql(`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ($1, 9, 555, 'example-org/infra', 'main')`, ws)
	// version adds a version from GitHub made days ago, of pull request
	// pr (0 for a push), with an errored run.
	version := func(days, pr int) string {
		t.Helper()
		cvID := id.New("cv")
		f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, source, speculative, object_key, size_bytes, sha256, created_by, created_at,
  vcs_repo_id, vcs_repo_full_name, vcs_branch, vcs_commit_sha, vcs_pr_number)
VALUES ($1, $2, 'uploaded', 'github', $4 > 0, 'k', 7, decode(repeat('ab', 32), 'hex'), 'system', now() - make_interval(days => $3),
  555, 'example-org/infra', 'main', repeat('1', 40), nullif($4, 0))`, cvID, ws, days, pr)
		f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, plan_only, terraform_version, created_by)
VALUES ($1, $2, $3, 'errored', $4 > 0, '1.17.1', 'system')`, id.New("run"), ws, cvID, pr)
		return cvID
	}
	olderPush := version(50, 0)
	push := version(45, 0)
	pr := version(40, 7)
	newest := version(35, 8)
	f.reconcile()
	for _, c := range []struct{ name, id, want string }{
		{"older push", olderPush, "archived"}, {"latest push", push, "uploaded"},
		{"pull request plan", pr, "archived"}, {"newest version", newest, "uploaded"},
	} {
		var s string
		if err := f.admin.QueryRow(context.Background(), `SELECT status FROM configuration_versions WHERE id = $1`, c.id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s != c.want {
			t.Errorf("%s: %s, want %s", c.name, s, c.want)
		}
	}
}

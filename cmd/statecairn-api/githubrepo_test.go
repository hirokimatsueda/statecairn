package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

// stubRepos answers like the App for example-org/infra only.
type stubRepos struct{}

func (stubRepos) RepoInstallation(_ context.Context, owner, repo string) (githubapp.Installation, error) {
	if owner+"/"+repo != "example-org/infra" {
		return githubapp.Installation{}, &githubapp.StatusError{Op: "get repository installation", Status: 404}
	}
	return githubapp.Installation{ID: 42, AccountLogin: "example-org", AccountID: 1001}, nil
}

func (stubRepos) Repository(_ context.Context, installation int64, owner, repo string) (githubapp.Repository, error) {
	if installation != 42 {
		return githubapp.Repository{}, errors.New("wrong installation")
	}
	return githubapp.Repository{ID: 555, FullName: "Example-Org/infra"}, nil
}

func TestGitHubRepoCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	old := newApp
	newApp = func() (gitHubRepos, error) { return stubRepos{}, nil }
	t.Cleanup(func() { newApp = old })
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	link := []string{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra", "-branch", "main", "-working-directory", "envs/prod",
		"-trigger-prefix", "modules", "-trigger-prefix", "shared/vars", "-no-apply-on-merge"}
	if err := run(ctx, link, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM workspace_vcs WHERE workspace_id = $1 AND installation_id = 42 AND repo_id = 555 AND repo_full_name = 'Example-Org/infra'
  AND branch = 'main' AND working_directory = 'envs/prod' AND trigger_prefixes = '{modules,shared/vars}' AND pr_plans_enabled AND NOT apply_on_merge`, ws); n != 1 {
		t.Error("the link is not stored as given")
	}
	if count(`SELECT count(*) FROM github_installations WHERE installation_id = 42 AND account_id = 1001`) != 1 {
		t.Error("the installation is not recorded (GI1)")
	}
	// Linking again replaces the settings.
	if err := run(ctx, []string{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra", "-branch", "release"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM workspace_vcs WHERE branch = 'release' AND working_directory = '' AND apply_on_merge`) != 1 {
		t.Error("linking again did not replace the settings")
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'workspace.vcs_link' AND target_id = $1`, ws); n != 2 {
		t.Errorf("%d links audited", n)
	}

	var out strings.Builder
	if err := run(ctx, []string{"list-github-repos", "-organization", "example-org"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), ws+" w repo=Example-Org/infra (555) branch=release") {
		t.Errorf("list:\n%s", out.String())
	}

	for _, args := range [][]string{
		{"link-github-repo", "-workspace", ws, "-repo", "example-org/missing", "-branch", "main"},
		{"link-github-repo", "-workspace", ws, "-repo", "infra", "-branch", "main"},
		{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra"},
		{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra", "-branch", "main", "-working-directory", "../x"},
		{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra", "-branch", "main", "-working-directory", "/abs"},
		{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra", "-branch", "main", "-trigger-prefix", "a/./b"},
		{"link-github-repo", "-workspace", "ws-missing", "-repo", "example-org/infra", "-branch", "main"},
		{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra", "-branch", "feat ure"},
		{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra", "-branch", "a..b"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}

	if err := run(ctx, []string{"unlink-github-repo", "-workspace", ws}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if count(`SELECT count(*) FROM workspace_vcs`) != 0 || count(`SELECT count(*) FROM audit_log WHERE action = 'workspace.vcs_unlink'`) != 1 {
		t.Error("unlink")
	}

	// An installation recorded as a project App's is never taken as the
	// main App's, for workspaces and module
	// repositories alike.
	if _, err := admin.Exec(ctx, `UPDATE github_installations SET app = 'team-a' WHERE installation_id = 42`); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"link-github-repo", "-workspace", ws, "-repo", "example-org/infra", "-branch", "main"},
		{"add-module-repo", "-organization", "example-org", "-repo", "example-org/infra"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), `project App "team-a"`) {
			t.Errorf("%q: %v", args, err)
		}
	}
	if count(`SELECT count(*) FROM workspace_vcs`) != 0 || count(`SELECT count(*) FROM module_repositories`) != 0 {
		t.Error("a project App's installation was linked through the main App")
	}
	if err := run(ctx, []string{"unlink-github-repo", "-workspace", ws}, io.Discard, io.Discard); err == nil {
		t.Error("unlinking twice succeeded")
	}
}

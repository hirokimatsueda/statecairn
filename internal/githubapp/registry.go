package githubapp

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// InstallationApp says which App an installation belongs to: "" for the
// main App (the one of sign-in), or a project App's name
// (github_installations.app).
type InstallationApp func(ctx context.Context, installation int64) (string, error)

// Registry calls GitHub as the App that each repository's installation
// belongs to. An installation of a project App that is not in the
// file fails: the main App never speaks for it.
type Registry struct {
	main   *App
	apps   *ProjectApps
	lookup InstallationApp

	mu    sync.Mutex
	known map[int64]*App // an installation's App does not change
}

// NewRegistry returns a Registry. apps may be nil when no project App is
// configured.
func NewRegistry(main *App, apps *ProjectApps, lookup InstallationApp) (*Registry, error) {
	if main == nil || lookup == nil {
		return nil, errors.New("githubapp: a registry needs the main App and a lookup")
	}
	return &Registry{main: main, apps: apps, lookup: lookup, known: map[int64]*App{}}, nil
}

// For returns the App of the installation.
func (r *Registry) For(ctx context.Context, installation int64) (*App, error) {
	r.mu.Lock()
	a, ok := r.known[installation]
	r.mu.Unlock()
	if ok {
		return a, nil
	}
	name, err := r.lookup(ctx, installation)
	if err != nil {
		return nil, fmt.Errorf("githubapp: the App of installation %d: %w", installation, err)
	}
	a = r.main
	if name != "" {
		p, ok := r.apps.Lookup(name)
		if !ok {
			return nil, fmt.Errorf("githubapp: installation %d belongs to the project App %q, which is not in the project Apps file", installation, name)
		}
		a = p.App()
	}
	r.mu.Lock()
	r.known[installation] = a
	r.mu.Unlock()
	return a, nil
}

// PullRequest is App.PullRequest as the repository's App.
func (r *Registry) PullRequest(ctx context.Context, repo Repo, number int) (PullRequest, error) {
	a, err := r.For(ctx, repo.Installation)
	if err != nil {
		return PullRequest{}, err
	}
	return a.PullRequest(ctx, repo, number)
}

// PullRequestFiles is App.PullRequestFiles as the repository's App.
func (r *Registry) PullRequestFiles(ctx context.Context, repo Repo, number int) ([]string, bool, error) {
	a, err := r.For(ctx, repo.Installation)
	if err != nil {
		return nil, false, err
	}
	return a.PullRequestFiles(ctx, repo, number)
}

// BranchHead is App.BranchHead as the repository's App.
func (r *Registry) BranchHead(ctx context.Context, repo Repo, branch string) (string, bool, error) {
	a, err := r.For(ctx, repo.Installation)
	if err != nil {
		return "", false, err
	}
	return a.BranchHead(ctx, repo, branch)
}

// Tarball is App.Tarball as the repository's App.
func (r *Registry) Tarball(ctx context.Context, repo Repo, sha string, max int64) ([]byte, error) {
	a, err := r.For(ctx, repo.Installation)
	if err != nil {
		return nil, err
	}
	return a.Tarball(ctx, repo, sha, max)
}

// CreateCheckRun is App.CreateCheckRun as the repository's App.
func (r *Registry) CreateCheckRun(ctx context.Context, repo Repo, c CheckRun) (int64, error) {
	a, err := r.For(ctx, repo.Installation)
	if err != nil {
		return 0, err
	}
	return a.CreateCheckRun(ctx, repo, c)
}

// UpdateCheckRun is App.UpdateCheckRun as the repository's App.
func (r *Registry) UpdateCheckRun(ctx context.Context, repo Repo, id int64, c CheckRun) error {
	a, err := r.For(ctx, repo.Installation)
	if err != nil {
		return err
	}
	return a.UpdateCheckRun(ctx, repo, id, c)
}

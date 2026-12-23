// Package vcslink writes the links of workspaces to GitHub repositories,
// for the owners' commands and
// for the UI of project administrators.
// Callers find the installation and the repository through the App
// first, so that a repository is always matched by its numeric ID, and
// audit the change themselves.
package vcslink

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/jackc/pgx/v5"
)

// MaxTriggerPrefixes bounds the paths of a link besides its working
// directory; each is at most MaxPathBytes.
const (
	MaxTriggerPrefixes = 32
	MaxPathBytes       = 1024
)

// Settings are what a link says besides the repository.
type Settings struct {
	Branch           string
	WorkingDirectory string
	TriggerPrefixes  []string
	PRPlans          bool
	ApplyOnMerge     bool
}

// Check checks the branch and the paths.
func (s Settings) Check() error {
	// The branch's head is read again before a push is applied; names
	// whose form there is not documented could never be applied.
	if len(s.Branch) > 255 {
		return errors.New("the branch name is longer than 255 bytes")
	}
	if err := githubapp.CheckBranch(s.Branch); err != nil {
		return fmt.Errorf("branch: %w", err)
	}
	return s.CheckPaths()
}

// CheckPaths checks the working directory and the trigger paths.
func (s Settings) CheckPaths() error {
	if len(s.TriggerPrefixes) > MaxTriggerPrefixes {
		return fmt.Errorf("at most %d trigger paths", MaxTriggerPrefixes)
	}
	for _, p := range append([]string{s.WorkingDirectory}, s.TriggerPrefixes...) {
		if err := RepoPath(p); err != nil {
			return err
		}
	}
	return nil
}

// RepoPath checks a path inside the repository: relative, clean, no "..".
// "" is the repository's root.
func RepoPath(p string) error {
	if p == "" {
		return nil
	}
	if len(p) > MaxPathBytes || strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "." || strings.Contains("/"+p+"/", "/../") || strings.ContainsAny(p, "\\\x00") {
		return fmt.Errorf("%q is not a clean relative path in the repository", p)
	}
	return nil
}

// ParseRepo reads OWNER/NAME.
func ParseRepo(s string) (owner, name string, err error) {
	owner, name, ok := strings.Cut(s, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", "", errors.New("the repository must be given as OWNER/NAME")
	}
	return owner, name, nil
}

// RecordInstallation records an installation of app (nil for the main
// App, the one of sign-in). An installation already recorded as another
// App's is refused: a delivery or a token of one App must never move
// another App's links, and GitHub does not
// document that installation IDs are unique across Apps.
func RecordInstallation(ctx context.Context, tx pgx.Tx, inst githubapp.Installation, app *string) error {
	var got *string
	err := tx.QueryRow(ctx, `INSERT INTO github_installations (installation_id, account_login, account_id, app) VALUES ($1, $2, $3, $4)
ON CONFLICT (installation_id) DO UPDATE SET account_login = EXCLUDED.account_login RETURNING app`,
		inst.ID, inst.AccountLogin, inst.AccountID, app).Scan(&got)
	if err != nil {
		return err
	}
	if (got == nil) != (app == nil) || (got != nil && *got != *app) {
		return fmt.Errorf("installation %d is recorded as %s, not %s", inst.ID, appName(got), appName(app))
	}
	return nil
}

func appName(app *string) string {
	if app == nil {
		return "the main App's"
	}
	return fmt.Sprintf("the project App %q's", *app)
}

// Write links the workspace to the repository through the installation,
// replacing any link it has.
func Write(ctx context.Context, tx pgx.Tx, workspaceID string, installation int64, repo githubapp.Repository, s Settings) error {
	prefixes := s.TriggerPrefixes
	if prefixes == nil {
		prefixes = []string{}
	}
	_, err := tx.Exec(ctx, `INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch, working_directory,
  trigger_prefixes, pr_plans_enabled, apply_on_merge) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (workspace_id) DO UPDATE SET installation_id = EXCLUDED.installation_id, repo_id = EXCLUDED.repo_id,
  repo_full_name = EXCLUDED.repo_full_name, branch = EXCLUDED.branch, working_directory = EXCLUDED.working_directory,
  trigger_prefixes = EXCLUDED.trigger_prefixes, pr_plans_enabled = EXCLUDED.pr_plans_enabled, apply_on_merge = EXCLUDED.apply_on_merge,
  updated_at = now()`,
		workspaceID, installation, repo.ID, repo.FullName, s.Branch, s.WorkingDirectory, prefixes, s.PRPlans, s.ApplyOnMerge)
	return err
}

// AuditDetails are the details of a workspace.vcs_link entry.
func AuditDetails(installation int64, repo githubapp.Repository, s Settings, source string) map[string]any {
	prefixes := s.TriggerPrefixes
	if prefixes == nil {
		prefixes = []string{}
	}
	return map[string]any{"installation_id": installation, "repo_id": repo.ID, "repo": repo.FullName, "branch": s.Branch,
		"working_directory": s.WorkingDirectory, "trigger_prefixes": prefixes, "pr_plans": s.PRPlans, "apply_on_merge": s.ApplyOnMerge,
		"source": source}
}

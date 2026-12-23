package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/server"
	"github.com/hirokimatsueda/statecairn/internal/vcslink"
	"github.com/jackc/pgx/v5"
)

// Linking workspaces to GitHub repositories is statecairn's own setting:
// the owners run these
// commands, which look the repository up through the App so that it is
// matched by its numeric ID, and audit every change.

// gitHubRepos is what the commands need of the App; tests replace newApp.
type gitHubRepos interface {
	RepoInstallation(ctx context.Context, owner, repo string) (githubapp.Installation, error)
	Repository(ctx context.Context, installation int64, owner, repo string) (githubapp.Repository, error)
}

// newApp makes the App from the same settings as serve: the client ID and
// the private key file.
var newApp = func() (gitHubRepos, error) {
	id, keyFile := os.Getenv(server.EnvGitHubClientID), os.Getenv(server.EnvGitHubPrivateKeyFile)
	if id == "" || keyFile == "" {
		return nil, fmt.Errorf("set %s and %s", server.EnvGitHubClientID, server.EnvGitHubPrivateKeyFile)
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", server.EnvGitHubPrivateKeyFile, err)
	}
	return githubapp.New(githubapp.Config{ClientID: id, PrivateKeyPEM: key})
}

// stringList is a flag that may be given more than once.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

func runLinkGitHubRepo(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("link-github-repo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	repo := fs.String("repo", "", "the repository as OWNER/NAME")
	branch := fs.String("branch", "", "the branch whose pushes are applied (for example main)")
	dir := fs.String("working-directory", "", "the configuration's directory in the repository")
	var prefixes stringList
	fs.Var(&prefixes, "trigger-prefix", "another path whose changes plan the workspace (repeatable)")
	noPRPlans := fs.Bool("no-pr-plans", false, "do not plan pull requests")
	noApply := fs.Bool("no-apply-on-merge", false, "do not apply pushes to the branch by themselves")
	if err := fs.Parse(args); err != nil {
		return err
	}
	owner, name, err := vcslink.ParseRepo(*repo)
	if *ws == "" || err != nil || *branch == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	s := vcslink.Settings{Branch: *branch, WorkingDirectory: *dir, TriggerPrefixes: prefixes, PRPlans: !*noPRPlans, ApplyOnMerge: !*noApply}
	if err := s.Check(); err != nil {
		return err
	}
	app, err := newApp()
	if err != nil {
		return err
	}
	inst, err := app.RepoInstallation(ctx, owner, name)
	if err != nil {
		return fmt.Errorf("the App is not installed on %s, or cannot be asked: %w", *repo, err)
	}
	r, err := app.Repository(ctx, inst.ID, owner, name)
	if err != nil {
		return err
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var orgID string
		err := tx.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1 FOR UPDATE`, *ws).Scan(&orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no workspace %s", *ws)
		} else if err != nil {
			return err
		}
		// These commands use the main App's key: its installation only.
		if err := vcslink.RecordInstallation(ctx, tx, inst, nil); err != nil {
			return err
		}
		if err := vcslink.Write(ctx, tx, *ws, inst.ID, r, s); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "workspace.vcs_link",
			TargetType: "workspace", TargetID: *ws, Outcome: audit.Success, Details: vcslink.AuditDetails(inst.ID, r, s, "cli")})
	})
}

func runUnlinkGitHubRepo(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("unlink-github-repo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ws == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var orgID, repo string
		var repoID int64
		err := tx.QueryRow(ctx, `DELETE FROM workspace_vcs v USING workspaces w WHERE v.workspace_id = $1 AND w.id = v.workspace_id
RETURNING w.organization_id, v.repo_full_name, v.repo_id`, *ws).Scan(&orgID, &repo, &repoID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s is not linked to a repository", *ws)
		} else if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "workspace.vcs_unlink",
			TargetType: "workspace", TargetID: *ws, Outcome: audit.Success, Details: map[string]any{"repo_id": repoID, "repo": repo, "source": "cli"}})
	})
}

func runListGitHubRepos(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-github-repos", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT v.workspace_id, w.name, v.repo_full_name, v.repo_id, v.branch, v.working_directory, v.pr_plans_enabled, v.apply_on_merge
FROM workspace_vcs v JOIN workspaces w ON w.id = v.workspace_id JOIN organizations o ON o.id = w.organization_id WHERE o.name = $1 ORDER BY w.name`, *org)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var wsID, wsName, repo, branch, dir string
		var repoID int64
		var prPlans, apply bool
		if err := rows.Scan(&wsID, &wsName, &repo, &repoID, &branch, &dir, &prPlans, &apply); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s %s repo=%s (%d) branch=%s dir=%q pr-plans=%t apply-on-merge=%t\n", wsID, wsName, repo, repoID, branch, dir, prPlans, apply)
	}
	return rows.Err()
}

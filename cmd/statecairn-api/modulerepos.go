package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/vcslink"
	"github.com/jackc/pgx/v5"
)

// The repositories of an organization's Terraform modules:
// a runner of the organization's
// runs may read these, and only these, to clone private modules. The
// owners run these commands; every change is audited.

// splitRepo reads OWNER/NAME.
func splitRepo(repo string) (owner, name string, ok bool) {
	owner, name, ok = strings.Cut(repo, "/")
	return owner, name, ok && owner != "" && name != "" && !strings.Contains(name, "/")
}

// organizationID finds an organization by name.
func organizationID(ctx context.Context, tx pgx.Tx, name string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id FROM organizations WHERE name = $1`, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("no organization %s", name)
	}
	return id, err
}

func runAddModuleRepo(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("add-module-repo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	repo := fs.String("repo", "", "the module repository as OWNER/NAME")
	if err := fs.Parse(args); err != nil {
		return err
	}
	owner, name, ok := splitRepo(*repo)
	if *org == "" || !ok || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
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
		orgID, err := organizationID(ctx, tx, *org)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM organizations WHERE id = $1 FOR UPDATE`, orgID); err != nil {
			return err
		}
		// One token covers an installation's repositories, up to GitHub's
		// limit.
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM module_repositories WHERE organization_id = $1 AND installation_id = $2 AND repo_id <> $3`,
			orgID, inst.ID, r.ID).Scan(&n); err != nil {
			return err
		}
		if n >= githubapp.MaxTokenRepos {
			return fmt.Errorf("the organization already has %d module repositories of this installation", githubapp.MaxTokenRepos)
		}
		if err := vcslink.RecordInstallation(ctx, tx, inst, nil); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO module_repositories (organization_id, repo_id, installation_id, repo_full_name) VALUES ($1, $2, $3, $4)
ON CONFLICT (organization_id, repo_id) DO UPDATE SET installation_id = EXCLUDED.installation_id, repo_full_name = EXCLUDED.repo_full_name`,
			orgID, r.ID, inst.ID, r.FullName); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "organization.module_repo_add",
			TargetType: "organization", TargetID: orgID, Outcome: audit.Success,
			Details: map[string]any{"installation_id": inst.ID, "repo_id": r.ID, "repo": r.FullName, "source": "cli"}})
	})
}

func runRemoveModuleRepo(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("remove-module-repo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	repo := fs.String("repo", "", "the module repository as OWNER/NAME, as list-module-repos shows it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if _, _, ok := splitRepo(*repo); *org == "" || !ok || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		orgID, err := organizationID(ctx, tx, *org)
		if err != nil {
			return err
		}
		var repoID int64
		err = tx.QueryRow(ctx, `DELETE FROM module_repositories WHERE organization_id = $1 AND lower(repo_full_name) = lower($2) RETURNING repo_id`,
			orgID, *repo).Scan(&repoID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s is not a module repository of %s", *repo, *org)
		} else if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "organization.module_repo_remove",
			TargetType: "organization", TargetID: orgID, Outcome: audit.Success,
			Details: map[string]any{"repo_id": repoID, "repo": *repo, "source": "cli"}})
	})
}

func runListModuleRepos(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-module-repos", flag.ContinueOnError)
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
	rows, err := conn.Query(ctx, `SELECT m.repo_full_name, m.repo_id, m.installation_id FROM module_repositories m
JOIN organizations o ON o.id = m.organization_id WHERE o.name = $1 ORDER BY lower(m.repo_full_name)`, *org)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var repoID, inst int64
		if err := rows.Scan(&name, &repoID, &inst); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(stdout, "%s repo_id=%d installation=%d\n", name, repoID, inst); err != nil {
			return err
		}
	}
	return rows.Err()
}

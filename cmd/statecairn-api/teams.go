package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/githubapp"
	"github.com/hirokimatsueda/statecairn/internal/server"
	"github.com/jackc/pgx/v5"
)

// runLinkTeam links a statecairn team to a GitHub team: it looks the team
// up with the GitHub App and records the numeric IDs, which sign-in then
// uses to synchronize memberships.
func runLinkTeam(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("link-team", flag.ContinueOnError)
	fs.SetOutput(stderr)
	team := fs.String("team", "", "ID of the statecairn team (team-…)")
	orgFlag := fs.String("org", "", "GitHub organization as login:id, one of "+server.EnvGitHubAllowedOrgs)
	slug := fs.String("github-team", "", "slug of the GitHub team")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *team == "" || *orgFlag == "" || *slug == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	org, err := githubapp.ParseOrg(*orgFlag)
	if err != nil {
		return err
	}
	key, err := os.ReadFile(os.Getenv(server.EnvGitHubPrivateKeyFile))
	if err != nil {
		return fmt.Errorf("read %s: %w", server.EnvGitHubPrivateKeyFile, err)
	}
	app, err := githubapp.New(githubapp.Config{ClientID: os.Getenv(server.EnvGitHubClientID), PrivateKeyPEM: key})
	if err != nil {
		return err
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	gt, removed, err := linkTeam(ctx, conn, app, *team, org, *slug)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "linked %s to %s/%s (team ID %d); removed %d members, who are added back at their next sign-in\n",
		*team, org.Login, gt.Slug, gt.ID, removed)
	return nil
}

// linkTeam records the GitHub team's IDs on the statecairn team. When the
// link changes, the team's members are removed: they belonged by the old
// link, and sign-in adds back those who belong by the new one.
func linkTeam(ctx context.Context, conn *pgx.Conn, app *githubapp.App, teamID string, org githubapp.Org, slug string) (githubapp.Team, int, error) {
	gt, err := app.TeamBySlug(ctx, org, slug)
	if err != nil {
		return gt, 0, err
	}
	removed := 0
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var orgID string
		var oldTeamID *int64
		err := tx.QueryRow(ctx, `SELECT organization_id, github_team_id FROM teams WHERE id = $1 FOR UPDATE`, teamID).Scan(&orgID, &oldTeamID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no team %s", teamID)
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE teams SET github_org = $2, github_org_id = $3, github_team_slug = $4, github_team_id = $5 WHERE id = $1`,
			teamID, org.Login, org.ID, gt.Slug, gt.ID); err != nil {
			return err
		}
		if oldTeamID == nil || *oldTeamID != gt.ID {
			tag, err := tx.Exec(ctx, `DELETE FROM team_members WHERE team_id = $1`, teamID)
			if err != nil {
				return err
			}
			removed = int(tag.RowsAffected())
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "team.link", TargetType: "team", TargetID: teamID,
			Outcome: audit.Success, Details: map[string]any{"github_org_id": org.ID, "github_team_id": gt.ID, "members_removed": removed, "source": "cli"}})
	})
	return gt, removed, err
}

// runUnlinkTeam removes a team's GitHub link and its members, who were
// kept in step with GitHub and would otherwise stay forever.
func runUnlinkTeam(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("unlink-team", flag.ContinueOnError)
	fs.SetOutput(stderr)
	team := fs.String("team", "", "ID of the statecairn team (team-…)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *team == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	removed := 0
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var orgID string
		err := tx.QueryRow(ctx, `UPDATE teams SET github_org = NULL, github_org_id = NULL, github_team_slug = NULL, github_team_id = NULL
WHERE id = $1 RETURNING organization_id`, *team).Scan(&orgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no team %s", *team)
		} else if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM team_members WHERE team_id = $1`, *team)
		if err != nil {
			return err
		}
		removed = int(tag.RowsAffected())
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "team.unlink", TargetType: "team", TargetID: *team,
			Outcome: audit.Success, Details: map[string]any{"members_removed": removed, "source": "cli"}})
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "unlinked %s and removed %d members\n", *team, removed)
	return nil
}

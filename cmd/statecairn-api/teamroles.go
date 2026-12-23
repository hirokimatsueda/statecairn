package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/teams"
	"github.com/jackc/pgx/v5"
)

// The operator manages teams and their roles with these commands;
// internal/teams does the work and
// the auditing.

// flags parses a command's flags, requiring every name in required to be
// set and no arguments to remain.
func flags(fs *flag.FlagSet, args []string, required ...*string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	for _, v := range required {
		if *v == "" {
			fs.Usage()
			return errUsage
		}
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	return nil
}

// withConn runs f on a new connection with the application role.
func withConn(ctx context.Context, f func(*pgx.Conn) error) error {
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return f(conn)
}

func runCreateTeam(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("create-team", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	name := fs.String("name", "", "name of the team: 1 to 40 letters, digits, - and _")
	if err := flags(fs, args, org, name); err != nil {
		return err
	}
	return withConn(ctx, func(conn *pgx.Conn) error {
		teamID, err := teams.Create(ctx, conn, *org, *name)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, teamID)
		fmt.Fprintf(stderr, "created team %s in %s; give it roles with set-project-role, members with link-team, tokens with create-team-token\n", *name, *org)
		return nil
	})
}

func runDeleteTeam(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("delete-team", flag.ContinueOnError)
	fs.SetOutput(stderr)
	team := fs.String("team", "", "ID of the team (team-…)")
	if err := flags(fs, args, team); err != nil {
		return err
	}
	return withConn(ctx, func(conn *pgx.Conn) error {
		revoked, err := teams.Delete(ctx, conn, *team)
		if err != nil {
			return err
		}
		fmt.Fprintf(stderr, "deleted team %s with its roles and members; revoked %d tokens\n", *team, revoked)
		return nil
	})
}

func runListTeams(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-teams", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	if err := flags(fs, args, org); err != nil {
		return err
	}
	return withConn(ctx, func(conn *pgx.Conn) error {
		list, err := teams.List(ctx, conn, *org)
		if err != nil {
			return err
		}
		for _, t := range list {
			var extra []string
			if t.Owner {
				extra = append(extra, "owner")
			}
			if t.GitHubTeam != "" {
				extra = append(extra, "github="+t.GitHubTeam)
			}
			fmt.Fprintf(stdout, "%s %s members=%d active-tokens=%d %s\n", t.ID, t.Name, t.Members, t.ActiveTokens, strings.Join(extra, " "))
		}
		return nil
	})
}

// roleCommand runs set-project-role and the like: target is -project or
// -workspace, and role is empty for the remove commands.
func roleCommand(ctx context.Context, name, target, targetHelp string, roles []string, args []string, stderr io.Writer,
	apply func(ctx context.Context, conn *pgx.Conn, targetID, teamID, role string) error) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	targetID := fs.String(target, "", targetHelp)
	team := fs.String("team", "", "ID of the team (team-…)")
	required := []*string{targetID, team}
	role := new(string)
	if roles != nil {
		role = fs.String("role", "", "one of "+strings.Join(roles, ", "))
		required = append(required, role)
	}
	if err := flags(fs, args, required...); err != nil {
		return err
	}
	return withConn(ctx, func(conn *pgx.Conn) error { return apply(ctx, conn, *targetID, *team, *role) })
}

func runSetProjectRole(ctx context.Context, args []string, stderr io.Writer) error {
	return roleCommand(ctx, "set-project-role", "project", "ID of the project (prj-…)", teams.ProjectRoles, args, stderr,
		func(ctx context.Context, conn *pgx.Conn, prj, team, role string) error {
			return teams.SetProjectRole(ctx, conn, prj, team, role)
		})
}

func runRemoveProjectRole(ctx context.Context, args []string, stderr io.Writer) error {
	return roleCommand(ctx, "remove-project-role", "project", "ID of the project (prj-…)", nil, args, stderr,
		func(ctx context.Context, conn *pgx.Conn, prj, team, _ string) error {
			return teams.RemoveProjectRole(ctx, conn, prj, team)
		})
}

func runSetWorkspaceRole(ctx context.Context, args []string, stderr io.Writer) error {
	return roleCommand(ctx, "set-workspace-role", "workspace", "ID of the workspace (ws-…)", teams.WorkspaceRoles, args, stderr,
		func(ctx context.Context, conn *pgx.Conn, ws, team, role string) error {
			return teams.SetWorkspaceRole(ctx, conn, ws, team, role)
		})
}

func runRemoveWorkspaceRole(ctx context.Context, args []string, stderr io.Writer) error {
	return roleCommand(ctx, "remove-workspace-role", "workspace", "ID of the workspace (ws-…)", nil, args, stderr,
		func(ctx context.Context, conn *pgx.Conn, ws, team, _ string) error {
			return teams.RemoveWorkspaceRole(ctx, conn, ws, team)
		})
}

func runListRoles(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-roles", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	team := fs.String("team", "", "only this team (team-…)")
	if err := flags(fs, args, org); err != nil {
		return err
	}
	return withConn(ctx, func(conn *pgx.Conn) error {
		roles, err := teams.Roles(ctx, conn, *org, *team)
		if err != nil {
			return err
		}
		for _, r := range roles {
			fmt.Fprintf(stdout, "%s %s (%s) %s (%s) %s\n", r.Kind, r.TargetID, r.TargetName, r.TeamID, r.TeamName, r.Role)
		}
		return nil
	})
}

// runCreateTeamToken issues a token of a team:
// its permissions are the team's roles. The token goes to stdout
// once; everything else to stderr.
func runCreateTeamToken(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("create-team-token", flag.ContinueOnError)
	fs.SetOutput(stderr)
	team := fs.String("team", "", "ID of the team (team-…)")
	ttl := fs.Duration("ttl", auth.DefaultTokenTTL, "lifetime of the token (at most 8760h)")
	desc := fs.String("description", "", "what the token is for, up to 100 characters on one line")
	if err := flags(fs, args, team); err != nil {
		return err
	}
	if *ttl <= 0 || *ttl > auth.MaxTeamTokenTTL {
		return fmt.Errorf("-ttl must be between 1s and %s", auth.MaxTeamTokenTTL)
	}
	if utf8.RuneCountInString(*desc) > 100 || !utf8.ValidString(*desc) || strings.ContainsAny(*desc, "\x00\r\n") {
		return errors.New("-description takes up to 100 characters on one line")
	}
	return withConn(ctx, func(conn *pgx.Conn) error {
		var token, tokenID, name string
		var expires time.Time
		var owner bool
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `SELECT name, EXISTS (SELECT 1 FROM org_owners WHERE team_id = t.id) FROM teams t WHERE id = $1`, *team).Scan(&name, &owner)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("no team %s", *team)
			} else if err != nil {
				return err
			}
			token, tokenID, expires, err = auth.IssueTokenWithDetails(ctx, tx, auth.Team, *team, audit.System, *desc, *ttl, cliDetails)
			return err
		})
		if err != nil {
			return err
		}
		if owner {
			fmt.Fprintf(stderr, "warning: %s owns its organization: this token is an administrator of the whole organization\n", name)
		}
		fmt.Fprintf(stderr, "issued %s for team %s, expires %s\n", tokenID, name, expires.UTC().Format(time.RFC3339))
		fmt.Fprintln(stdout, token)
		return nil
	})
}

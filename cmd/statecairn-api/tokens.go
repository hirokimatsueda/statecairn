package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/jackc/pgx/v5"
)

// cliDetails marks audit entries made from these commands, whose principal
// is "system": the operator acts through the database credentials, not as
// a statecairn user.
var cliDetails = map[string]any{"source": "cli"}

// runListTokens prints tokens, never their values.
func runListTokens(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-tokens", flag.ContinueOnError)
	fs.SetOutput(stderr)
	owner := fs.String("owner", "", "list only the tokens of this user or team ID (user-… or team-…)")
	inactive := fs.Bool("inactive", false, "also list revoked and expired tokens")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	tokens, err := auth.ListTokens(ctx, conn, *owner, *inactive)
	if err != nil {
		return err
	}
	now := time.Now()
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tOWNER\tSTATE\tEXPIRES\tLAST USED\tCREATED BY\tDESCRIPTION")
	for _, t := range tokens {
		state := "active"
		switch {
		case t.RevokedAt != nil:
			state = "revoked"
		case !t.Active(now):
			state = "expired"
		}
		lastUsed := "-"
		if t.LastUsedAt != nil {
			lastUsed = t.LastUsedAt.UTC().Format(time.RFC3339)
		}
		// Descriptions come from users: keep them on one line.
		desc := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(t.Description)
		fmt.Fprintf(tw, "%s\t%s %s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.OwnerKind, t.OwnerID, state,
			t.ExpiresAt.UTC().Format(time.RFC3339), lastUsed, t.CreatedBy, desc)
	}
	return tw.Flush()
}

// runRevokeToken revokes one token by ID, whoever owns it.
func runRevokeToken(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("revoke-token", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "ID of the token to revoke (at-…, from list-tokens)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		return auth.RevokeToken(ctx, tx, *id, "", audit.System, cliDetails)
	})
	if errors.Is(err, auth.ErrNoSuchToken) {
		return fmt.Errorf("no unrevoked token %s", *id)
	} else if err != nil {
		return err
	}
	fmt.Fprintln(stderr, "revoked", *id)
	return nil
}

// runRevokeSessions signs a user out of the UI everywhere and, with
// -tokens, revokes all of their API tokens too.
func runRevokeSessions(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("revoke-sessions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	user := fs.String("user", "", "ID of the user (user-…)")
	tokens := fs.Bool("tokens", false, "also revoke all of the user's API tokens")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !strings.HasPrefix(*user, "user-") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var sessions int
	var revoked []string
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id = $1)`, *user).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("no user %s", *user)
		}
		var err error
		if sessions, err = auth.EndSessions(ctx, tx, *user, audit.System, cliDetails); err != nil {
			return err
		}
		if *tokens {
			revoked, err = auth.RevokeOwnerTokens(ctx, tx, auth.User, *user, audit.System, cliDetails)
		}
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "ended %d sessions of %s", sessions, *user)
	if *tokens {
		fmt.Fprintf(stderr, " and revoked %d tokens", len(revoked))
	}
	fmt.Fprintln(stderr)
	return nil
}

// runRevokeAllTokens revokes every API token, of users and teams, at once
// (incident-response.md §4.1). Without -confirm it only says how many it
// would revoke. Afterwards the operator issues new tokens, such as the
// owner team's with create-team-token.
func runRevokeAllTokens(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("revoke-all-tokens", flag.ContinueOnError)
	fs.SetOutput(stderr)
	confirm := fs.Bool("confirm", false, "revoke them; without it, only count them")
	sessions := fs.Bool("sessions", false, "also end every UI session")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if !*confirm {
		var tokens, users int
		if err := conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM api_tokens WHERE revoked_at IS NULL AND expires_at > now()),
  (SELECT count(DISTINCT user_id) FROM sessions)`).Scan(&tokens, &users); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "would revoke %d active tokens", tokens)
		if *sessions {
			fmt.Fprintf(stderr, " and end the sessions of %d users", users)
		}
		fmt.Fprintln(stderr, "; run again with -confirm to do it")
		return errors.New("nothing revoked without -confirm")
	}
	details := map[string]any{"source": "cli", "all": true}
	var revoked []string
	var ended int
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var err error
		if revoked, err = auth.RevokeAllTokens(ctx, tx, audit.System, details); err != nil {
			return err
		}
		if *sessions {
			ended, err = auth.EndAllSessions(ctx, tx, audit.System, details)
		}
		return err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "revoked %d tokens", len(revoked))
	if *sessions {
		fmt.Fprintf(stderr, " and ended %d sessions", ended)
	}
	fmt.Fprintln(stderr, "; issue new ones as needed (create-team-token for the owner team)")
	return nil
}

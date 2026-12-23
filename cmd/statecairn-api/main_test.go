package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/toolversions"
	"github.com/jackc/pgx/v5"
)

func TestRunArguments(t *testing.T) {
	t.Setenv(envDatabaseURL, "")
	for _, args := range [][]string{
		nil,
		{"serve-everything"},
		{"migrate", "extra"},
		{"serve", "extra"},
		{"bootstrap"},
		{"bootstrap", "-organization", "example-org", "extra"},
		{"sync-tool-versions", "extra"},
		{"list-tool-versions", "extra"},
	} {
		if err := run(context.Background(), args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%q: err = %v, want usage error", args, err)
		}
	}
	for _, args := range [][]string{{"migrate"}, {"bootstrap", "-organization", "example-org"}, {"serve"}, {"list-tool-versions"}} {
		err := run(context.Background(), args, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), envDatabaseURL) {
			t.Errorf("%q without %s: err = %v", args, envDatabaseURL, err)
		}
	}
}

// dbURL is a connection string for the test database of cfg.
func dbURL(cfg *pgx.ConnConfig) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(cfg.User, cfg.Password), Host: net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))), Path: "/" + cfg.Database, RawQuery: "sslmode=disable"}
	return u.String()
}

func TestTokenCommands(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	res, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "INSERT INTO users (id, github_id, github_login) VALUES ('user-1', 1, 'octocat')"); err != nil {
		t.Fatal(err)
	}
	userTok, _, _, err := auth.IssueToken(ctx, app, auth.User, "user-1", "user-1", "laptop\twith tab", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "INSERT INTO sessions (id_sha256, user_id, csrf_secret, expires_at) VALUES (sha256('s'), 'user-1', sha256('c'), now() + interval '1 hour')"); err != nil {
		t.Fatal(err)
	}

	var out, errOut strings.Builder
	if err := run(ctx, []string{"list-tokens"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), res.TokenID) || !strings.Contains(out.String(), "team "+res.TeamID) || strings.Contains(out.String(), res.Token) || strings.Contains(out.String(), userTok) {
		t.Errorf("list-tokens:\n%s", out.String())
	}
	if strings.Count(out.String(), "\n") != 3 {
		t.Errorf("list-tokens has a description split over lines:\n%s", out.String())
	}

	if err := run(ctx, []string{"revoke-token", "-id", res.TokenID}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, app, "Bearer "+res.Token); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Error("the bootstrap token still works")
	}
	if err := run(ctx, []string{"revoke-token", "-id", res.TokenID}, io.Discard, io.Discard); err == nil {
		t.Error("revoking twice succeeded")
	}
	out.Reset()
	if err := run(ctx, []string{"list-tokens", "-owner", res.TeamID, "-inactive"}, &out, io.Discard); err != nil || !strings.Contains(out.String(), "revoked") {
		t.Errorf("list-tokens -inactive: %v\n%s", err, out.String())
	}

	if err := run(ctx, []string{"revoke-sessions", "-user", "user-1", "-tokens"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authenticate(ctx, app, "Bearer "+userTok); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Error("the user's token still works")
	}
	var sessions, cli int
	if err := admin.QueryRow(ctx, "SELECT (SELECT count(*) FROM sessions), (SELECT count(*) FROM audit_log WHERE principal_id = 'system' AND details->>'source' = 'cli')").Scan(&sessions, &cli); err != nil || sessions != 0 || cli != 3 {
		t.Errorf("sessions %d, cli audit entries %d, %v", sessions, cli, err)
	}

	for _, args := range [][]string{{"revoke-token"}, {"revoke-sessions"}, {"revoke-sessions", "-user", "team-x"}, {"list-tokens", "extra"}} {
		if err := run(ctx, args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%q: %v, want usage error", args, err)
		}
	}
	if err := run(ctx, []string{"revoke-sessions", "-user", "user-missing"}, io.Discard, io.Discard); err == nil {
		t.Error("revoke-sessions of a missing user succeeded")
	}
}

// sync-tool-versions checks its configuration before it connects or
// fetches anything.
func TestSyncToolVersionsConfig(t *testing.T) {
	t.Setenv(envDatabaseURL, "")
	t.Setenv(toolversions.EnvVersions, "")
	err := run(context.Background(), []string{"sync-tool-versions"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), toolversions.EnvVersions) {
		t.Errorf("without versions: %v", err)
	}
	t.Setenv(toolversions.EnvVersions, "1.17.1")
	t.Setenv(toolversions.EnvBaseURL, "http://releases.example.com")
	err = run(context.Background(), []string{"sync-tool-versions"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), toolversions.EnvBaseURL) {
		t.Errorf("plain http: %v", err)
	}
}

// revoke-all-tokens revokes every active token, of users and teams, and
// with -sessions ends every session; without -confirm it changes nothing.
func TestRevokeAllTokens(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	res, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for i, u := range []string{"user-1", "user-2"} {
		if _, err := admin.Exec(ctx, "INSERT INTO users (id, github_id, github_login) VALUES ($1, $2, $1)", u, i+1); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, "INSERT INTO sessions (id_sha256, user_id, csrf_secret, expires_at) VALUES (sha256($2), $1, sha256('c'), now() + interval '1 hour')", u, []byte(u)); err != nil {
			t.Fatal(err)
		}
	}
	userTok, _, _, err := auth.IssueToken(ctx, app, auth.User, "user-1", "user-1", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tokens := []string{res.Token, userTok}
	active := func() (n int) {
		t.Helper()
		if err := admin.QueryRow(ctx, "SELECT count(*) FROM api_tokens WHERE revoked_at IS NULL").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	var errOut strings.Builder
	if err := run(ctx, []string{"revoke-all-tokens", "-sessions"}, io.Discard, &errOut); err == nil {
		t.Error("revoked without -confirm")
	}
	if !strings.Contains(errOut.String(), "would revoke 2 active tokens and end the sessions of 2 users") || active() != 2 {
		t.Errorf("dry run: %q, active %d", errOut.String(), active())
	}

	if err := run(ctx, []string{"revoke-all-tokens", "-sessions", "-confirm"}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, tok := range tokens {
		if _, err := auth.Authenticate(ctx, app, "Bearer "+tok); err == nil {
			t.Error("a token still works")
		}
	}
	var sessions, revokes, ends int
	if err := admin.QueryRow(ctx, `SELECT (SELECT count(*) FROM sessions),
  (SELECT count(*) FROM audit_log WHERE action = 'api_token.revoke' AND details->>'all' = 'true' AND details->>'source' = 'cli'),
  (SELECT count(*) FROM audit_log WHERE action = 'session.end_all' AND details->>'all' = 'true')`).Scan(&sessions, &revokes, &ends); err != nil {
		t.Fatal(err)
	}
	if active() != 0 || sessions != 0 || revokes != 2 || ends != 2 {
		t.Errorf("active %d, sessions %d, revoke entries %d, session entries %d", active(), sessions, revokes, ends)
	}

	// A new owner token can be issued afterwards.
	if err := run(ctx, []string{"create-team-token", "-team", res.TeamID}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"revoke-all-tokens", "extra"}, io.Discard, io.Discard); err == nil {
		t.Error("extra argument accepted")
	}
}

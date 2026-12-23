package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/toolversions"
	"github.com/hirokimatsueda/statecairn/internal/toolversions/pgpverify"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// runSyncToolVersions registers the terraform versions listed in the
// environment, after verifying the signature of each release's SHA256SUMS.
// It runs as a Job on every deploy.
// This is the only path that uses OpenPGP; serve never reaches it.
func runSyncToolVersions(ctx context.Context, args []string, stderr io.Writer) error {
	if len(args) != 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}
	cfg, err := toolversions.ConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	conn, err := connectWait(ctx, stderr)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if err := waitTables(ctx, conn, waitFor, waitEvery, stderr); err != nil {
		return err
	}
	verify := func(sums, sig []byte) (string, error) { return pgpverify.Verify(sums, sig, time.Now()) }
	changes, err := toolversions.Sync(ctx, conn, cfg, toolversions.NewHTTPFetcher(), verify)
	if err != nil {
		return err
	}
	for _, c := range changes {
		fmt.Fprintln(stderr, c)
	}
	if len(changes) == 0 {
		fmt.Fprintln(stderr, "tool versions are up to date")
	}
	return nil
}

// waitTables waits until the tables sync uses exist and this connection
// may use them. On the first deploy, kubectl apply starts this Job together
// with migrate, which creates the tables
// and, in a later migration, grants them to the role sync connects as.
// Only "undefined table" and
// "insufficient privilege" are waited on; a role that still lacks the
// privileges when the wait ends, for example because it is not a member of
// statecairn_toolsync, fails then. Any other failure is returned at once.
func waitTables(ctx context.Context, conn *pgx.Conn, total, every time.Duration, stderr io.Writer) error {
	_, err := waitWhile(ctx, total, every, waitTry, notMigrated, func(ctx context.Context) (struct{}, error) {
		_, err := conn.Exec(ctx, `SELECT 1 FROM tool_versions, tool_default_versions LIMIT 0`)
		return struct{}{}, err
	}, func(err error) {
		fmt.Fprintln(stderr, "tables not created or granted yet (migrate still running?), trying again:", err)
	})
	return err
}

// notMigrated reports whether err is Postgres's undefined_table or
// insufficient_privilege.
func notMigrated(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42501")
}

// runListToolVersions prints the registered versions.
func runListToolVersions(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) != 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	regs, def, err := toolversions.List(ctx, conn)
	if err != nil {
		return err
	}
	for _, r := range regs {
		mark := ""
		if r.Version == def {
			mark = " default"
		}
		state := "enabled"
		if !r.Enabled {
			state = "disabled"
		}
		fmt.Fprintf(stdout, "terraform %s %s %s sha256:%s %s%s\n", r.Version, r.OSArch, state, r.SHA256, r.DownloadURL, mark)
	}
	return nil
}

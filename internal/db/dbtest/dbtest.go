// Package dbtest creates throwaway Postgres databases for tests.
//
// Set STATECAIRN_TEST_DATABASE_URL to a connection string for a user that
// may create databases and roles (for example the postgres user of a local
// container). Each call to New creates a new database and drops it when the
// test ends. Without the variable the test is skipped, except in CI (when
// CI is set), where a missing database is an error.
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/db/migrate"
	"github.com/hirokimatsueda/statecairn/migrations"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// EnvURL names the environment variable with the administrative connection
// string.
const EnvURL = "STATECAIRN_TEST_DATABASE_URL"

// AppRole is the role the application's privileges are granted to
// (migrations/0001_initial.sql).
const AppRole = "statecairn_app"

// ToolSyncRole is the role sync-tool-versions connects as, the only one
// that may register terraform versions
// (migrations/0001_initial.sql).
const ToolSyncRole = "statecairn_toolsync"

// New creates an empty database and returns a configuration for it. The
// roles AppRole and ToolSyncRole exist afterwards, without the LOGIN
// attribute.
func New(t *testing.T) *pgx.ConnConfig {
	t.Helper()
	url := os.Getenv(EnvURL)
	if url == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is not set", EnvURL)
		}
		t.Skipf("%s is not set; skipping a test that needs Postgres", EnvURL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect to %s: %v", EnvURL, err)
	}
	defer admin.Close(ctx)

	// Roles are shared by the whole server, so creating one must tolerate
	// another test package doing the same at the same time.
	for _, role := range []string{AppRole, ToolSyncRole} {
		if _, err := admin.Exec(ctx, `DO $$
BEGIN
  CREATE ROLE `+role+` NOLOGIN;
EXCEPTION WHEN duplicate_object OR unique_violation THEN
  NULL;
END
$$`); err != nil {
			t.Fatalf("create role %s: %v", role, err)
		}
	}

	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	name := "statecairn_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		c, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Errorf("drop database %s: %v", name, err)
			return
		}
		defer c.Close(ctx)
		if _, err := c.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
	})

	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Database = name
	return cfg
}

// Migrated creates a database with every migration applied. admin has the
// privileges of the migration role; app is a connection pool with only
// those of AppRole, like the API server, so tests that use it also check
// the grants.
func Migrated(t *testing.T) (admin *pgx.Conn, app *pgxpool.Pool) {
	t.Helper()
	cfg := New(t)
	admin = Connect(t, cfg)
	ctx := context.Background()
	if _, err := migrate.Apply(ctx, admin, migrations.FS); err != nil {
		t.Fatal(err)
	}
	poolCfg, err := pgxpool.ParseConfig("")
	if err != nil {
		t.Fatal(err)
	}
	poolCfg.ConnConfig = cfg.Copy()
	poolCfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET ROLE "+AppRole)
		return err
	}
	app, err = pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	return admin, app
}

// Connect opens a connection to the database described by cfg and closes
// it when the test ends.
func Connect(t *testing.T, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

// ConnectAs opens another connection to the database of conn (admin from
// Migrated) with only the privileges of role, and closes it when the test
// ends.
func ConnectAs(t *testing.T, conn *pgx.Conn, role string) *pgx.Conn {
	t.Helper()
	c := Connect(t, conn.Config())
	if _, err := c.Exec(context.Background(), "SET ROLE "+role); err != nil {
		t.Fatal(err)
	}
	return c
}

// SeedTerraformVersions registers terraform versions as sync-tool-versions
// would, for linux_amd64 with a made-up SHA-256; the first is the default.
// conn needs the migration role (admin from Migrated) or ToolSyncRole.
func SeedTerraformVersions(t *testing.T, conn db.Querier, versions ...string) {
	t.Helper()
	ctx := context.Background()
	for _, v := range versions {
		if _, err := conn.Exec(ctx, `INSERT INTO tool_versions (tool, version, os_arch, download_url, sha256, created_by)
VALUES ('terraform', $1::text, 'linux_amd64', 'https://releases.example.com/terraform.zip', sha256(convert_to($1::text, 'UTF8')), 'system')`, v); err != nil {
			t.Fatal(err)
		}
	}
	if len(versions) > 0 {
		if _, err := conn.Exec(ctx, `INSERT INTO tool_default_versions (tool, version) VALUES ('terraform', $1)
ON CONFLICT (tool) DO UPDATE SET version = EXCLUDED.version`, versions[0]); err != nil {
			t.Fatal(err)
		}
	}
}

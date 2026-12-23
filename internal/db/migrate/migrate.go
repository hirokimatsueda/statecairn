// Package migrate applies the SQL files in migrations/ to a database.
//
// Files are named NNNN_description.sql and are applied in order, each in
// its own transaction together with its row in schema_migrations. Only
// forward migrations exist. The SHA-256 of
// every applied file is recorded, and Apply refuses to run when an applied
// file has changed or when the database has a migration this binary does
// not know.
package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// lockKey serializes concurrent Apply calls through pg_advisory_lock. The
// value is arbitrary but must not be reused for another purpose.
const lockKey int64 = 0x5c_0001

var fileName = regexp.MustCompile(`^([0-9]{4})_[a-z0-9_]+\.sql$`)

// Migration is one SQL file.
type Migration struct {
	Version int
	Name    string
	SQL     string
	SHA256  string
}

// Load reads and validates the migrations in the root of fsys. Every file
// must match NNNN_description.sql, and versions must start at 1 and have
// no gaps, so a missing or misnamed file is an error rather than skipped.
func Load(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var ms []Migration
	for _, e := range entries {
		if e.IsDir() {
			return nil, fmt.Errorf("migrations: unexpected directory %q", e.Name())
		}
		m := fileName.FindStringSubmatch(e.Name())
		if m == nil {
			return nil, fmt.Errorf("migrations: file %q does not match NNNN_description.sql", e.Name())
		}
		v, _ := strconv.Atoi(m[1])
		b, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(b)
		ms = append(ms, Migration{Version: v, Name: e.Name(), SQL: string(b), SHA256: hex.EncodeToString(sum[:])})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].Version < ms[j].Version })
	for i, m := range ms {
		if m.Version != i+1 {
			return nil, fmt.Errorf("migrations: expected version %04d, found %s", i+1, m.Name)
		}
	}
	return ms, nil
}

// Apply applies the migrations in fsys that the database does not have yet
// and returns the names of the files it applied.
func Apply(ctx context.Context, conn *pgx.Conn, fsys fs.FS) (applied []string, err error) {
	ms, err := Load(fsys)
	if err != nil {
		return nil, err
	}

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockKey); err != nil {
		return nil, fmt.Errorf("migrations: lock: %w", err)
	}
	defer func() {
		// Use a fresh context so the lock is released even when ctx is done.
		if _, uerr := conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", lockKey); uerr != nil && err == nil {
			err = fmt.Errorf("migrations: unlock: %w", uerr)
		}
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
  version    integer PRIMARY KEY,
  name       text NOT NULL,
  sha256     text NOT NULL,
  applied_at timestamptz NOT NULL DEFAULT now()
)`); err != nil {
		return nil, fmt.Errorf("migrations: create schema_migrations: %w", err)
	}

	done, err := appliedVersions(ctx, conn)
	if err != nil {
		return nil, err
	}
	if err := checkApplied(ms, done); err != nil {
		return nil, err
	}

	for _, m := range ms {
		if _, ok := done[m.Version]; ok {
			continue
		}
		if err := applyOne(ctx, conn, m); err != nil {
			return applied, err
		}
		applied = append(applied, m.Name)
	}
	return applied, nil
}

type appliedRow struct {
	name   string
	sha256 string
}

func appliedVersions(ctx context.Context, conn *pgx.Conn) (map[int]appliedRow, error) {
	rows, err := conn.Query(ctx, "SELECT version, name, sha256 FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("migrations: read schema_migrations: %w", err)
	}
	defer rows.Close()
	done := map[int]appliedRow{}
	for rows.Next() {
		var v int
		var r appliedRow
		if err := rows.Scan(&v, &r.name, &r.sha256); err != nil {
			return nil, err
		}
		done[v] = r
	}
	return done, rows.Err()
}

// checkApplied rejects a database whose history does not match the files.
func checkApplied(ms []Migration, done map[int]appliedRow) error {
	byVersion := map[int]Migration{}
	for _, m := range ms {
		byVersion[m.Version] = m
	}
	for v, r := range done {
		m, ok := byVersion[v]
		if !ok {
			return fmt.Errorf("migrations: database has version %04d (%s), which this binary does not know", v, r.name)
		}
		if m.SHA256 != r.sha256 || m.Name != r.name {
			return fmt.Errorf("migrations: %s was changed after it was applied", m.Name)
		}
	}
	return nil
}

func applyOne(ctx context.Context, conn *pgx.Conn, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Without arguments, pgx sends the SQL with the simple query protocol,
	// which allows several statements in one file.
	if _, err := tx.Exec(ctx, m.SQL); err != nil {
		return fmt.Errorf("migrations: %s: %w", m.Name, err)
	}
	if _, err := tx.Exec(ctx,
		"INSERT INTO schema_migrations (version, name, sha256) VALUES ($1, $2, $3)",
		m.Version, m.Name, m.SHA256); err != nil {
		return fmt.Errorf("migrations: record %s: %w", m.Name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("migrations: commit %s: %w", m.Name, err)
	}
	return nil
}

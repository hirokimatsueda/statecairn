package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/db/migrate"
	"github.com/hirokimatsueda/statecairn/migrations"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestMissingTable(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"undefined table", &pgconn.PgError{Code: "42P01"}, true},
		{"wrapped", fmt.Errorf("x: %w", &pgconn.PgError{Code: "42P01"}), true},
		{"insufficient privilege", &pgconn.PgError{Code: "42501"}, true},
		{"undefined column", &pgconn.PgError{Code: "42703"}, false},
		{"other", errors.New("connection reset"), false},
	} {
		if got := notMigrated(c.err); got != c.want {
			t.Errorf("%s: notMigrated(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

// syncBuffer is a writer that the waiting goroutine and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The first deploy starts sync-tool-versions together with migrate: sync
// waits until migrate has created its tables.
func TestWaitTablesWhileMigrating(t *testing.T) {
	cfg := dbtest.New(t)
	conn := dbtest.Connect(t, cfg)
	admin := dbtest.Connect(t, cfg)
	ctx := context.Background()

	migrated := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, err := migrate.Apply(ctx, admin, migrations.FS)
		migrated <- err
	}()

	var log syncBuffer
	if err := waitTables(ctx, conn, 30*time.Second, 50*time.Millisecond, &log); err != nil {
		t.Fatalf("waitTables: %v", err)
	}
	if err := <-migrated; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "tables not created or granted yet") {
		t.Errorf("no retry was logged: %q", log.String())
	}
}

func TestWaitTablesGivesUp(t *testing.T) {
	cfg := dbtest.New(t)
	conn := dbtest.Connect(t, cfg)
	start := time.Now()
	err := waitTables(context.Background(), conn, 200*time.Millisecond, 20*time.Millisecond, &syncBuffer{})
	if !notMigrated(err) {
		t.Fatalf("err = %v, want undefined_table", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("gave up after %v", time.Since(start))
	}
}

func TestWaitTablesReady(t *testing.T) {
	admin, _ := dbtest.Migrated(t)
	var log syncBuffer
	if err := waitTables(context.Background(), admin, time.Second, 10*time.Millisecond, &log); err != nil {
		t.Fatal(err)
	}
	if log.String() != "" {
		t.Errorf("unexpected log: %q", log.String())
	}
}

// Migrate grants the tables to statecairn_toolsync after creating them, so
// sync also waits while it may not read them yet.
func TestWaitTablesWhileGranting(t *testing.T) {
	admin, _ := dbtest.Migrated(t)
	ctx := context.Background()
	if _, err := admin.Exec(ctx, "REVOKE SELECT ON tool_default_versions FROM "+dbtest.ToolSyncRole); err != nil {
		t.Fatal(err)
	}
	conn := dbtest.ConnectAs(t, admin, dbtest.ToolSyncRole)

	granted := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, err := admin.Exec(ctx, "GRANT SELECT ON tool_default_versions TO "+dbtest.ToolSyncRole)
		granted <- err
	}()

	var log syncBuffer
	if err := waitTables(ctx, conn, 30*time.Second, 50*time.Millisecond, &log); err != nil {
		t.Fatalf("waitTables: %v", err)
	}
	if err := <-granted; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "42501") {
		t.Errorf("no retry was logged: %q", log.String())
	}
}

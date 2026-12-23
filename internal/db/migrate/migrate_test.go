package migrate_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/db/migrate"
	"github.com/hirokimatsueda/statecairn/migrations"
	"github.com/jackc/pgx/v5"
)

func file(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

func TestLoadRejectsBadSets(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"bad name":          {"0001_Initial.sql": file("")},
		"no number":         {"initial.sql": file("")},
		"other extension":   {"0001_initial.txt": file("")},
		"gap":               {"0001_a.sql": file(""), "0003_c.sql": file("")},
		"not starting at 1": {"0002_b.sql": file("")},
		"duplicate version": {"0001_a.sql": file(""), "0001_b.sql": file("")},
		"directory":         {"0001_a.sql": file(""), "sub/0002_b.sql": file("")},
	}
	for name, fsys := range cases {
		if _, err := migrate.Load(fsys); err == nil {
			t.Errorf("%s: Load succeeded, want error", name)
		}
	}
}

func TestLoadRealMigrations(t *testing.T) {
	ms, err := migrate.Load(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) == 0 || ms[0].Name != "0001_initial.sql" {
		t.Fatalf("unexpected migrations: %+v", ms)
	}
}

func TestApplyIsIdempotent(t *testing.T) {
	conn := dbtest.Connect(t, dbtest.New(t))
	ctx := context.Background()

	first, err := migrate.Apply(ctx, conn, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) == 0 {
		t.Fatal("first Apply applied nothing")
	}
	second, err := migrate.Apply(ctx, conn, migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 0 {
		t.Errorf("second Apply applied %v, want nothing", second)
	}
	if n := count(t, conn, "SELECT count(*) FROM schema_migrations"); n != len(first) {
		t.Errorf("schema_migrations has %d rows, want %d", n, len(first))
	}
}

func TestApplyRejectsChangedFile(t *testing.T) {
	conn := dbtest.Connect(t, dbtest.New(t))
	ctx := context.Background()

	if _, err := migrate.Apply(ctx, conn, fstest.MapFS{"0001_a.sql": file("CREATE TABLE a (x int);")}); err != nil {
		t.Fatal(err)
	}
	_, err := migrate.Apply(ctx, conn, fstest.MapFS{"0001_a.sql": file("CREATE TABLE a (x bigint);")})
	if err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("err = %v, want a changed-file error", err)
	}
}

func TestApplyRejectsUnknownVersion(t *testing.T) {
	conn := dbtest.Connect(t, dbtest.New(t))
	ctx := context.Background()

	two := fstest.MapFS{"0001_a.sql": file("CREATE TABLE a (x int);"), "0002_b.sql": file("CREATE TABLE b (x int);")}
	if _, err := migrate.Apply(ctx, conn, two); err != nil {
		t.Fatal(err)
	}
	_, err := migrate.Apply(ctx, conn, fstest.MapFS{"0001_a.sql": two["0001_a.sql"]})
	if err == nil || !strings.Contains(err.Error(), "does not know") {
		t.Fatalf("err = %v, want an unknown-version error", err)
	}
}

// A failing file must leave neither its earlier statements nor its
// schema_migrations row behind. The file also checks that several
// statements in one file are executed.
func TestApplyRollsBackFailedMigration(t *testing.T) {
	conn := dbtest.Connect(t, dbtest.New(t))
	ctx := context.Background()

	fsys := fstest.MapFS{
		"0001_a.sql": file("CREATE TABLE a (x int);\nINSERT INTO a VALUES (1);"),
		"0002_b.sql": file("CREATE TABLE b (x int);\nSELECT 1/0;"),
	}
	applied, err := migrate.Apply(ctx, conn, fsys)
	if err == nil {
		t.Fatal("Apply succeeded, want error")
	}
	if len(applied) != 1 || applied[0] != "0001_a.sql" {
		t.Errorf("applied = %v, want [0001_a.sql]", applied)
	}
	if n := count(t, conn, "SELECT count(*) FROM a"); n != 1 {
		t.Errorf("table a has %d rows, want 1", n)
	}
	if n := count(t, conn, "SELECT count(*) FROM pg_tables WHERE tablename = 'b'"); n != 0 {
		t.Error("table b exists after its migration failed")
	}
	if n := count(t, conn, "SELECT count(*) FROM schema_migrations"); n != 1 {
		t.Errorf("schema_migrations has %d rows, want 1", n)
	}
}

// Two processes (for example two API replicas) may start migrations at the
// same time; each file must still be applied once.
func TestApplyConcurrently(t *testing.T) {
	cfg := dbtest.New(t)
	conns := []*pgx.Conn{dbtest.Connect(t, cfg), dbtest.Connect(t, cfg)}

	var wg sync.WaitGroup
	results := make([][]string, len(conns))
	errs := make([]error, len(conns))
	for i, c := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = migrate.Apply(context.Background(), c, migrations.FS)
		}()
	}
	wg.Wait()

	total := 0
	for i := range conns {
		if errs[i] != nil {
			t.Errorf("Apply %d: %v", i, errs[i])
		}
		total += len(results[i])
	}
	ms, _ := migrate.Load(migrations.FS)
	if total != len(ms) {
		t.Errorf("applied %d files in total, want %d", total, len(ms))
	}
}

func count(t *testing.T, conn *pgx.Conn, query string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(context.Background(), query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

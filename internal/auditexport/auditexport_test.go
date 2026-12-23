package auditexport_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auditexport"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
)

// Transaction IDs are shared by the whole Postgres server, and tests of
// other packages run on it at the same time: their open transactions hold
// the snapshot's xmin back, which delays an export but never skips a row.
// The tests therefore check what must hold whatever else is running: a
// row of an open transaction is never exported, and in the end every row
// is exported exactly once.

// bucket records the objects written and can be made to fail.
type bucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	fail    error
	// lockErr is returned by CheckComplianceLock; checks counts calls.
	lockErr error
	checks  int
}

func (b *bucket) CheckComplianceLock(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checks++
	return b.lockErr
}

func (b *bucket) Put(_ context.Context, key string, body []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail != nil {
		return b.fail
	}
	if b.objects == nil {
		b.objects = map[string][]byte{}
	}
	if _, ok := b.objects[key]; ok {
		// With Object Lock a second write is a new version; record it.
		key += "#again"
	}
	b.objects[key] = append([]byte(nil), body...)
	return nil
}

func (b *bucket) setFail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail = err
}

// actions returns the actions of every exported row, with repetitions.
func (b *bucket) actions(t *testing.T) []string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for k, body := range b.objects {
		sc := bufio.NewScanner(bytes.NewReader(body))
		for sc.Scan() {
			var r struct {
				ID     int64  `json:"id"`
				Action string `json:"action"`
				XactID string `json:"xact_id"`
			}
			if err := json.Unmarshal(sc.Bytes(), &r); err != nil || r.ID == 0 || r.Action == "" || r.XactID == "" {
				t.Fatalf("%s: line %q: %v", k, sc.Text(), err)
			}
			out = append(out, r.Action)
		}
	}
	sort.Strings(out)
	return out
}

func (b *bucket) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.objects)
}

func record(t *testing.T, q db.Querier, action string) {
	t.Helper()
	if err := audit.Record(context.Background(), q, audit.Entry{PrincipalID: "system", Action: action, TargetType: "test", TargetID: "x", Outcome: audit.Success}); err != nil {
		t.Fatal(err)
	}
}

// exportUntil exports until the bucket holds exactly want (sorted), and
// fails if it ever holds more or never gets there.
func exportUntil(t *testing.T, e *auditexport.Exporter, b *bucket, want []string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := e.ExportOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		got := b.actions(t)
		if strings.Join(got, ",") == strings.Join(want, ",") {
			return
		}
		if len(got) > len(want) || time.Now().After(deadline) {
			t.Fatalf("exported %v, want %v", got, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestExportOnceAndNoRepeat(t *testing.T) {
	_, app := dbtest.Migrated(t)
	for _, a := range []string{"one", "two", "three"} {
		record(t, app, a)
	}
	b := &bucket{}
	e := auditexport.New(app, b, nil)
	exportUntil(t, e, b, []string{"one", "three", "two"})
	for k := range b.objects {
		if !strings.HasPrefix(k, "audit/") || !strings.HasSuffix(k, ".jsonl") {
			t.Errorf("key %q", k)
		}
	}
	// Nothing new: nothing written.
	objects := b.count()
	if n, err := e.ExportOnce(context.Background()); err != nil || n != 0 || b.count() != objects {
		t.Fatalf("export with nothing new: %d, %v", n, err)
	}
	record(t, app, "four")
	exportUntil(t, e, b, []string{"four", "one", "three", "two"})
}

// A row written by a transaction that is still open is not exported, even
// when later transactions have committed rows; once it commits, it is
// exported, and no row is skipped or repeated.
func TestLateCommitIsNotSkipped(t *testing.T) {
	_, app := dbtest.Migrated(t)
	ctx := context.Background()
	record(t, app, "before")
	open, err := app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Rollback(ctx) }()
	record(t, open, "open")
	record(t, app, "after") // committed, with a greater transaction ID

	b := &bucket{}
	e := auditexport.New(app, b, nil)
	exportUntil(t, e, b, []string{"before"})
	for i := 0; i < 3; i++ {
		if _, err := e.ExportOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := b.actions(t); strings.Join(got, ",") != "before" {
		t.Fatalf("exported %v while a transaction was open", got)
	}
	if err := open.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	exportUntil(t, e, b, []string{"after", "before", "open"})
}

// A failed write leaves the bound where it was; a later export writes the
// rows.
func TestWriteFailureRetries(t *testing.T) {
	_, app := dbtest.Migrated(t)
	record(t, app, "one")
	b := &bucket{}
	b.setFail(errors.New("access denied"))
	e := auditexport.New(app, b, nil)
	deadline := time.Now().Add(20 * time.Second)
	for {
		_, err := e.ExportOnce(context.Background())
		if err != nil {
			break // the row was due and the write failed
		}
		if time.Now().After(deadline) {
			t.Fatal("the write never failed")
		}
		time.Sleep(100 * time.Millisecond)
	}
	b.setFail(nil)
	exportUntil(t, e, b, []string{"one"})
}

// Exporters running at once (the API's replicas) never write a row twice,
// and in the end every row is written.
func TestConcurrentExporters(t *testing.T) {
	_, app := dbtest.Migrated(t)
	b := &bucket{}
	var wg sync.WaitGroup
	for w := 0; w < 3; w++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				record(t, app, "write")
			}
		}()
		go func() {
			defer wg.Done()
			e := auditexport.New(app, b, nil)
			for i := 0; i < 10; i++ {
				if _, err := e.ExportOnce(context.Background()); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	want := make([]string, 60)
	for i := range want {
		want[i] = "write"
	}
	exportUntil(t, auditexport.New(app, b, nil), b, want)
}

func TestKeyOrder(t *testing.T) {
	if a, b := auditexport.Key(9, 10), auditexport.Key(10, 100); a >= b {
		t.Errorf("keys out of order: %q, %q", a, b)
	}
}

// exported is one line of an object, with the object's key.
type exported struct {
	key    string
	id     int64
	action string
	xact   string
}

func (b *bucket) lines(t *testing.T) []exported {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []exported
	for k, body := range b.objects {
		sc := bufio.NewScanner(bytes.NewReader(body))
		for sc.Scan() {
			var r struct {
				ID     int64  `json:"id"`
				Action string `json:"action"`
				XactID string `json:"xact_id"`
			}
			if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
				t.Fatal(err)
			}
			out = append(out, exported{k, r.ID, r.Action, r.XactID})
		}
	}
	return out
}

// recordTx records n rows in one transaction.
func recordTx(t *testing.T, q db.Querier, action string, n int) {
	t.Helper()
	ctx := context.Background()
	tx, err := q.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for i := 0; i < n; i++ {
		record(t, tx, action)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// An export writes at most MaxRows rows, never splits a transaction's rows
// between objects (a transaction with more rows gets an object of its own),
// and the keys follow on from each other without gaps from the first bound
// (R-1, R-10).
func TestRowCapAndKeyChain(t *testing.T) {
	_, app := dbtest.Migrated(t)
	sizes := map[string]int{"a": 2, "b": 2, "c": 5, "d": 1, "e": 3}
	var want []string
	for _, a := range []string{"a", "b", "c", "d", "e"} {
		recordTx(t, app, a, sizes[a])
		for i := 0; i < sizes[a]; i++ {
			want = append(want, a)
		}
	}
	sort.Strings(want)
	b := &bucket{}
	e := auditexport.New(app, b, nil)
	auditexport.SetLimits(e, 3, 0, 0, 0)
	exportUntil(t, e, b, want)

	perKey := map[string][]exported{}
	keyOf := map[string]string{} // transaction -> key
	for _, l := range b.lines(t) {
		perKey[l.key] = append(perKey[l.key], l)
		if k, ok := keyOf[l.xact]; ok && k != l.key {
			t.Errorf("transaction %s split between %s and %s", l.xact, k, l.key)
		}
		keyOf[l.xact] = l.key
	}
	for k, ls := range perKey {
		if len(ls) > 3 && ls[0].action != "c" {
			t.Errorf("%s holds %d rows", k, len(ls))
		}
	}
	if len(perKey) < 5 { // {a a} {b b} {c×5} {d} {e e e}, or more when xmin cuts earlier
		t.Errorf("objects: %d", len(perKey))
	}
	keys := make([]string, 0, len(perKey))
	for k := range perKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	prev := strings.Repeat("0", 20)
	for _, k := range keys {
		from, to, ok := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(k, "audit/"), ".jsonl"), "-")
		if !ok || from != prev || to <= from {
			t.Fatalf("keys do not follow on: %v", keys)
		}
		prev = to
	}
}

// Run exports nothing until the bucket passes the Object Lock check, and
// keeps checking until it does (R-11).
func TestRunWaitsForObjectLock(t *testing.T) {
	_, app := dbtest.Migrated(t)
	record(t, app, "one")
	b := &bucket{lockErr: errors.New("no Object Lock")}
	e := auditexport.New(app, b, nil)
	auditexport.SetLimits(e, auditexport.MaxRows, 0, 10*time.Millisecond, 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(20 * time.Second)
	for {
		b.mu.Lock()
		checks := b.checks
		b.mu.Unlock()
		if checks >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the lock was not checked again")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b.count() != 0 {
		t.Fatal("exported to a bucket without Object Lock")
	}
	b.mu.Lock()
	b.lockErr = nil
	b.mu.Unlock()
	for strings.Join(b.actions(t), ",") != "one" {
		if time.Now().After(deadline) {
			t.Fatalf("exported %v", b.actions(t))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

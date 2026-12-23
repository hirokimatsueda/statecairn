package maintenance_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/maintenance"
)

func TestOnOff(t *testing.T) {
	_, app := dbtest.Migrated(t)
	ctx := context.Background()

	if s, err := maintenance.Get(ctx, app); err != nil || s.Enabled || s.Reason != "" || !s.Since.IsZero() {
		t.Fatalf("initially %+v, %v", s, err)
	}
	for _, reason := range []string{"", strings.Repeat("é", maintenance.MaxReason+1)} {
		if _, err := maintenance.On(ctx, app, reason); !errors.Is(err, maintenance.ErrReason) {
			t.Errorf("reason of %d characters: err = %v", len([]rune(reason)), err)
		}
	}
	// The limit counts characters, as the table does.
	long := strings.Repeat("é", maintenance.MaxReason)
	if changed, err := maintenance.On(ctx, app, long); err != nil || !changed {
		t.Fatalf("on: %v, %v", changed, err)
	}
	if changed, err := maintenance.On(ctx, app, "other"); err != nil || changed {
		t.Errorf("on again: %v, %v", changed, err)
	}
	s, err := maintenance.Get(ctx, app)
	if err != nil || !s.Enabled || s.Reason != long || time.Since(s.Since) > time.Minute {
		t.Errorf("on: %+v, %v", s, err)
	}
	if on, err := maintenance.Enabled(ctx, app); err != nil || !on {
		t.Errorf("Enabled = %v, %v", on, err)
	}
	if changed, _, err := maintenance.Off(ctx, app, maintenance.Unchosen); err != nil || !changed {
		t.Fatalf("off: %v, %v", changed, err)
	}
	if changed, _, err := maintenance.Off(ctx, app, maintenance.Unchosen); err != nil || changed {
		t.Errorf("off again: %v, %v", changed, err)
	}
	if s, err := maintenance.Get(ctx, app); err != nil || s.Enabled || s.Reason != "" {
		t.Errorf("off: %+v, %v", s, err)
	}
}

// On waits for a transaction that read the flag with EnabledShared, so
// that what the transaction does commits before the mode is on.
func TestOnWaitsForSharedReaders(t *testing.T) {
	_, app := dbtest.Migrated(t)
	ctx := context.Background()
	tx, err := app.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if on, err := maintenance.EnabledShared(ctx, tx); err != nil || on {
		t.Fatalf("EnabledShared = %v, %v", on, err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := maintenance.On(ctx, app, "x")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("On returned while a reader held the row: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("On did not return after the reader committed")
	}
}

// While GitHub events are held, Off needs a choice; dropping marks them
// dropped, processing leaves them pending. The audit entry says which and
// how many.
func TestOffWithHeldEvents(t *testing.T) {
	admin, app := dbtest.Migrated(t)
	ctx := context.Background()
	event := func(delivery, status string) {
		t.Helper()
		if _, err := admin.Exec(ctx, `INSERT INTO github_deliveries (delivery_id, event, outcome) VALUES ($1, 'push', 'queued')`, delivery); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, `INSERT INTO github_events (delivery_id, event, payload, status) VALUES ($1, 'push', '{}', $2)`, delivery, status); err != nil {
			t.Fatal(err)
		}
	}
	statuses := func() (s string) {
		t.Helper()
		if err := admin.QueryRow(ctx, `SELECT string_agg(status, ',' ORDER BY id) FROM github_events`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	if _, err := maintenance.On(ctx, app, "x"); err != nil {
		t.Fatal(err)
	}
	event("d-1", "done")
	event("d-2", "pending")
	event("d-3", "pending")
	if n, err := maintenance.Held(ctx, app); err != nil || n != 2 {
		t.Errorf("Held = %d, %v", n, err)
	}
	var heldErr *maintenance.HeldError
	if changed, _, err := maintenance.Off(ctx, app, maintenance.Unchosen); changed || !errors.As(err, &heldErr) || heldErr.N != 2 {
		t.Fatalf("off without a choice: %v, %v", changed, err)
	}
	if on, _ := maintenance.Enabled(ctx, app); !on {
		t.Fatal("turned off without a choice")
	}
	if changed, n, err := maintenance.Off(ctx, app, maintenance.DropHeld); err != nil || !changed || n != 2 {
		t.Fatalf("off, dropping: %v %d %v", changed, n, err)
	}
	if s := statuses(); s != "done,dropped,dropped" {
		t.Errorf("statuses %s", s)
	}

	if _, err := maintenance.On(ctx, app, "y"); err != nil {
		t.Fatal(err)
	}
	event("d-4", "pending")
	if changed, n, err := maintenance.Off(ctx, app, maintenance.ProcessHeld); err != nil || !changed || n != 1 {
		t.Fatalf("off, processing: %v %d %v", changed, n, err)
	}
	if s := statuses(); s != "done,dropped,dropped,pending" {
		t.Errorf("statuses %s", s)
	}

	rows, err := admin.Query(ctx, `SELECT details->>'held_events' || ' ' || coalesce(details->>'held_events_action', '-') FROM audit_log WHERE action = 'maintenance.off' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if strings.Join(got, "|") != "2 drop|1 process" {
		t.Errorf("audit %q", got)
	}
}

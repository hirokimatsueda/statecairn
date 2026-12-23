package webhook

import (
	"context"
	"testing"
)

// In maintenance mode deliveries are still taken and queued, but the
// worker processes none; old deliveries whose event is held are kept.
// Once the mode is off the events are processed.
func TestWorkerHoldsEventsInMaintenance(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.sql(`UPDATE maintenance SET enabled = true, reason = 'x', since = now()`)
	if rec := f.deliver("pull_request", "w-1", prBody("opened", 11, 31)); rec.Code != 202 {
		t.Fatalf("delivery: %d", rec.Code)
	}
	processed := 0
	w := &Worker{DB: f.app, Process: func(context.Context, string, Event) error { processed++; return nil }}
	if did, err := w.Next(ctx); did || err != nil || processed != 0 {
		t.Fatalf("in maintenance: %v %v, processed %d", did, err, processed)
	}

	f.sql(`UPDATE github_deliveries SET received_at = now() - interval '8 days'`)
	if n, err := w.Clean(ctx); err != nil || n != 0 {
		t.Errorf("Clean = %d, %v", n, err)
	}

	f.sql(`UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`)
	if did, err := w.Next(ctx); !did || err != nil || processed != 1 {
		t.Fatalf("after: %v %v, processed %d", did, err, processed)
	}
	// In maintenance mode not even processed deliveries are removed.
	f.sql(`UPDATE maintenance SET enabled = true, reason = 'x', since = now()`)
	if n, err := w.Clean(ctx); err != nil || n != 0 {
		t.Errorf("Clean of a processed delivery in maintenance = %d, %v", n, err)
	}
	f.sql(`UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`)
	if n, err := w.Clean(ctx); err != nil || n != 1 {
		t.Errorf("Clean after processing = %d, %v", n, err)
	}
}

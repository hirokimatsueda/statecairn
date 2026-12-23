package ui

import (
	"testing"
	"time"
)

func TestRelative(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Minute:          "just now",
		30 * time.Second:      "just now",
		5 * time.Minute:       "5 minutes ago",
		59 * time.Minute:      "59 minutes ago",
		3 * time.Hour:         "3 hours ago",
		2 * 24 * time.Hour:    "2 days ago",
		45 * 24 * time.Hour:   "1 month ago",
		400 * 24 * time.Hour:  "1 year ago",
		1000 * 24 * time.Hour: "2 years ago",
	} {
		if got := relative(d); got != want {
			t.Errorf("relative(%s) = %q, want %q", d, got, want)
		}
	}
}

// ago shows the relative time and keeps the exact UTC time in the
// element.
func TestAgo(t *testing.T) {
	at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.FixedZone("JST", 9*60*60))
	old := now
	now = func() time.Time { return at.Add(3 * time.Hour) }
	t.Cleanup(func() { now = old })
	want := `<time datetime="2026-11-24T03:00:00Z" title="2026-11-24 03:00:00 UTC">3 hours ago</time>`
	if got := string(ago(at)); got != want {
		t.Errorf("ago(time) = %s", got)
	}
	if got := string(ago(&at)); got != want {
		t.Errorf("ago(*time) = %s", got)
	}
	if got := ago((*time.Time)(nil)); got != "" {
		t.Errorf("ago(nil) = %q", got)
	}
}

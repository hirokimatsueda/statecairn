package ui

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// driftView is the overview's "Drift check" section of a workspace with a
// drift check set.
type driftView struct {
	Interval time.Duration
	NextAt   time.Time
	// LastRunID is the last check's run, "" before the first; LastStatus
	// its status.
	LastRunID, LastStatus string
	HasChanges            bool // the last check's plan found changes
	Skip                  string
	SkipAt                *time.Time
}

// StatusLabel explains LastStatus.
func (d driftView) StatusLabel() string { return statusLabels[d.LastStatus] }

// Every says the interval in days or hours where it is a whole number of
// them.
func (d driftView) Every() string {
	switch {
	case d.Interval%(24*time.Hour) == 0:
		return plural(int(d.Interval/(24*time.Hour)), "day")
	case d.Interval%time.Hour == 0:
		return plural(int(d.Interval/time.Hour), "hour")
	}
	return d.Interval.String()
}

// Next is when the next check is due, in UTC.
func (d driftView) Next() string { return d.NextAt.UTC().Format("2006-01-02 15:04 UTC") }

// Result says what the last check found, once its plan has ended.
func (d driftView) Result() string {
	switch d.LastStatus {
	case "planned_and_finished":
		if d.HasChanges {
			return "Changes found"
		}
		return "No changes"
	case "errored":
		return "Failed"
	}
	return ""
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// driftOf reads the section; nil for a workspace without a drift check.
func (h *handler) driftOf(ctx context.Context, wsID string) (*driftView, error) {
	var d driftView
	var secs int
	err := h.db.QueryRow(ctx, `SELECT d.interval_seconds, d.next_at, coalesce(r.id, ''), coalesce(r.status, ''), coalesce(r.has_changes, false),
  coalesce(d.last_skip, ''), d.last_skip_at
FROM workspace_drift_checks d LEFT JOIN runs r ON r.id = d.last_run_id WHERE d.workspace_id = $1`, wsID).
		Scan(&secs, &d.NextAt, &d.LastRunID, &d.LastStatus, &d.HasChanges, &d.Skip, &d.SkipAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	d.Interval = time.Duration(secs) * time.Second
	return &d, nil
}

// driftFound is the condition, on a workspace w, that its last drift
// check's plan found changes: the workspace list marks it.
const driftFound = `EXISTS (SELECT 1 FROM workspace_drift_checks d JOIN runs r ON r.id = d.last_run_id
  WHERE d.workspace_id = w.id AND r.status = 'planned_and_finished' AND r.has_changes)`

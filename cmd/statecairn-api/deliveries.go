package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/jackc/pgx/v5"
)

// deliveryIDPattern is what github_deliveries takes as a delivery ID.
var deliveryIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// maxListedDeliveries bounds list-github-deliveries.
const maxListedDeliveries = 50

// runListGitHubDeliveries prints the newest webhook deliveries that were
// recorded, with what became of them; never their bodies.
// Deliveries are kept for 7 days.
func runListGitHubDeliveries(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-github-deliveries", flag.ContinueOnError)
	fs.SetOutput(stderr)
	failed := fs.Bool("failed", false, "only those whose event failed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT d.delivery_id, d.event, d.outcome, COALESCE(e.status, ''), COALESCE(e.attempts, 0), d.received_at
FROM github_deliveries d LEFT JOIN github_events e ON e.delivery_id = d.delivery_id
WHERE NOT $1 OR e.status = 'failed' ORDER BY d.received_at DESC, d.delivery_id LIMIT $2`, *failed, maxListedDeliveries)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, event, outcome, status string
		var attempts int
		var at time.Time
		if err := rows.Scan(&id, &event, &outcome, &status, &attempts, &at); err != nil {
			return err
		}
		if status == "" {
			status = "-"
		}
		fmt.Fprintf(stdout, "%s %s %s event=%s attempts=%d received=%s\n", id, event, outcome, status, attempts, at.UTC().Format(time.RFC3339))
	}
	return rows.Err()
}

// runForgetGitHubDelivery removes the record of a webhook delivery, so that
// GitHub's redelivery of it is processed again instead of being dropped as
// a duplicate. Only a delivery whose event
// failed, or one that was ignored, is forgotten: redelivering one that was
// processed could make its runs twice.
func runForgetGitHubDelivery(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("forget-github-delivery", flag.ContinueOnError)
	fs.SetOutput(stderr)
	delivery := fs.String("delivery", "", "the delivery ID (X-GitHub-Delivery; list-github-deliveries)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !deliveryIDPattern.MatchString(*delivery) || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var event, outcome, status string
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT d.event, d.outcome, COALESCE(e.status, '') FROM github_deliveries d
LEFT JOIN github_events e ON e.delivery_id = d.delivery_id WHERE d.delivery_id = $1 FOR UPDATE OF d`, *delivery).Scan(&event, &outcome, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no delivery %s is recorded (deliveries are kept for 7 days); a redelivery of it is processed as it is", *delivery)
		} else if err != nil {
			return err
		}
		if outcome != "ignored" && status != "failed" {
			return fmt.Errorf("delivery %s is %s with its event %s; only a failed or ignored delivery is forgotten, as redelivering a processed one could make its runs twice", *delivery, outcome, status)
		}
		// The organization of a processed delivery is in its audit entry; an
		// ignored one matched no workspace and has none.
		var org string
		err = tx.QueryRow(ctx, `SELECT COALESCE(organization_id, '') FROM audit_log WHERE action = 'github.webhook' AND target_id = $1 ORDER BY id LIMIT 1`, *delivery).Scan(&org)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM github_deliveries WHERE delivery_id = $1`, *delivery); err != nil {
			return err
		}
		details := map[string]any{"event": event, "outcome": outcome, "source": "cli"}
		if status != "" {
			details["event_status"] = status
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: org, PrincipalID: audit.System, Action: "github.delivery_forget",
			TargetType: "github_delivery", TargetID: *delivery, Outcome: audit.Success, Details: details})
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Forgot delivery %s (%s). Redeliver it from the GitHub App's settings: Advanced, Recent Deliveries.\n", *delivery, event)
	return nil
}

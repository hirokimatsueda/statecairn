package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/notify"
	"github.com/jackc/pgx/v5"
)

// Notifications to Slack are statecairn's own, with no API:
// the organization's
// owners subscribe projects and workspaces to destinations with these
// commands, and every change is audited. The destinations' URLs are in the
// API's file, which these commands cannot read; test-notification checks a
// destination through the API.

// parseEvents reads -events: event names (notify.Events), separated by commas. Empty takes
// the default events.
func parseEvents(v string, workspace bool) ([]string, error) {
	if strings.TrimSpace(v) == "" {
		return slices.Clone(notify.DefaultEvents), nil
	}
	var out []string
	for _, e := range strings.Split(v, ",") {
		e = strings.TrimSpace(e)
		if !notify.ValidEvent(e) {
			return nil, fmt.Errorf("-events: %q is not one of %s", e, strings.Join(notify.Events, ", "))
		}
		if workspace && e == notify.WorkspaceDeleted {
			return nil, errors.New("-events: workspace_deleted reaches only a project's subscriptions; subscribe the workspace's project")
		}
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	// In the order of notify.Events, so that the same set is stored the same way.
	slices.SortFunc(out, func(a, b string) int { return slices.Index(notify.Events, a) - slices.Index(notify.Events, b) })
	return out, nil
}

// runSetNotification subscribes a project or a workspace to a destination,
// or changes the events of its subscription.
func runSetNotification(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-notification", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	prj := fs.String("project", "", "ID of the project (prj-…)")
	dest := fs.String("destination", "", "name of the destination in the API's "+envSlackWebhooksFile)
	events := fs.String("events", "", "events, separated by commas: "+strings.Join(notify.Events, ", ")+
		" (default "+strings.Join(notify.DefaultEvents, ",")+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*ws == "") == (*prj == "") || *dest == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	if !notify.ValidName(*dest) {
		return errors.New("-destination must be a name of lower case letters, digits and \"-\", as in the destinations file")
	}
	list, err := parseEvents(*events, *ws != "")
	if err != nil {
		return err
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		column, targetID, orgID, err := policyTarget(ctx, tx, *ws, *prj)
		if err != nil {
			return err
		}
		var subID string
		var old []string
		err = tx.QueryRow(ctx, `SELECT id, events FROM notification_subscriptions WHERE `+column+` = $1 AND destination = $2 FOR UPDATE`,
			targetID, *dest).Scan(&subID, &old)
		details := map[string]any{"target_type": column[:len(column)-3], "target_id": targetID, "destination": *dest, "events": list, "source": "cli"}
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			subID = id.New("nsub")
			if _, err := tx.Exec(ctx, `INSERT INTO notification_subscriptions (id, organization_id, `+column+`, destination, events, created_by)
VALUES ($1, $2, $3, $4, $5, $6)`, subID, orgID, targetID, *dest, list, audit.System); err != nil {
				return err
			}
		case err != nil:
			return err
		case slices.Equal(old, list):
			return nil
		default:
			details["from"] = old
			if _, err := tx.Exec(ctx, `UPDATE notification_subscriptions SET events = $2 WHERE id = $1`, subID, list); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "notification.subscription_set",
			TargetType: "notification_subscription", TargetID: subID, Outcome: audit.Success, Details: details})
	})
	if err == nil {
		fmt.Fprintf(stderr, "note: %s must be in the API's %s; send a test with: statecairn-api test-notification -destination %s\n", *dest, envSlackWebhooksFile, *dest)
	}
	return err
}

// runRemoveNotification removes a subscription.
func runRemoveNotification(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("remove-notification", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	prj := fs.String("project", "", "ID of the project (prj-…)")
	dest := fs.String("destination", "", "name of the destination")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*ws == "") == (*prj == "") || *dest == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		column, targetID, orgID, err := policyTarget(ctx, tx, *ws, *prj)
		if err != nil {
			return err
		}
		var subID string
		var old []string
		err = tx.QueryRow(ctx, `DELETE FROM notification_subscriptions WHERE `+column+` = $1 AND destination = $2 RETURNING id, events`,
			targetID, *dest).Scan(&subID, &old)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%s is not subscribed to %s", targetID, *dest)
		} else if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "notification.subscription_removed",
			TargetType: "notification_subscription", TargetID: subID, Outcome: audit.Success,
			Details: map[string]any{"target_type": column[:len(column)-3], "target_id": targetID, "destination": *dest, "from": old, "source": "cli"}})
	})
}

// runListNotifications prints an organization's subscriptions, one a
// line, then the last results of the destinations they name.
func runListNotifications(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-notifications", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT coalesce(s.workspace_id, s.project_id), s.destination, s.events
FROM notification_subscriptions s JOIN organizations o ON o.id = s.organization_id WHERE o.name = $1 ORDER BY 1, 2`, *org)
	if err != nil {
		return err
	}
	var dests []string
	var target, dest string
	var events []string
	if _, err := pgx.ForEachRow(rows, []any{&target, &dest, &events}, func() error {
		fmt.Fprintf(stdout, "%s destination=%s events=%s\n", target, dest, strings.Join(events, ","))
		if !slices.Contains(dests, dest) {
			dests = append(dests, dest)
		}
		return nil
	}); err != nil {
		return err
	}
	// Deliveries are kept 30 days; a destination without any shows
	// no times. The time of the last failure is when that delivery was
	// queued: a retried or expired one failed hours later.
	// Destinations are shared by the whole instance, so the counts include
	// other organizations' deliveries.
	slices.Sort(dests)
	for _, d := range dests {
		var lastSent, lastFailed *time.Time
		var lastError *string
		var pending int
		err := conn.QueryRow(ctx, `SELECT
  (SELECT max(sent_at) FROM notification_deliveries WHERE destination = $1 AND status = 'sent'),
  f.created_at, f.last_error,
  (SELECT count(*) FROM notification_deliveries WHERE destination = $1 AND status = 'pending')
FROM (SELECT 1) AS one LEFT JOIN LATERAL (
  SELECT created_at, last_error FROM notification_deliveries WHERE destination = $1 AND status = 'failed' ORDER BY created_at DESC, id DESC LIMIT 1) f ON true`,
			d).Scan(&lastSent, &lastFailed, &lastError, &pending)
		if err != nil {
			return err
		}
		line := "destination " + d + " last-sent=" + stamp(lastSent) + " last-failed-queued=" + stamp(lastFailed)
		if lastError != nil {
			line += " last-error=" + strings.ReplaceAll(*lastError, " ", "_")
		}
		fmt.Fprintf(stdout, "%s pending=%d\n", line, pending)
	}
	return nil
}

func stamp(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// runTestNotification queues a test message to a destination; the API
// sends it within seconds, and list-notifications shows the result.
func runTestNotification(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("test-notification", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dest := fs.String("destination", "", "name of the destination in the API's "+envSlackWebhooksFile)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dest == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	if !notify.ValidName(*dest) {
		return errors.New("-destination must be a name of lower case letters, digits and \"-\", as in the destinations file")
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if err := notify.QueueTest(ctx, tx, *dest); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{PrincipalID: audit.System, Action: "notification.test_requested",
			TargetType: "notification_destination", TargetID: *dest, Outcome: audit.Success, Details: map[string]any{"source": "cli"}})
	})
	if err == nil {
		fmt.Fprintf(stdout, "queued a test message to %s; the API sends it within seconds (see list-notifications)\n", *dest)
	}
	return err
}

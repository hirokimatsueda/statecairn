package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/maintenance"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// sendLockKey makes one API process at a time decide and send, so that
// two cannot send the same delivery or exceed Slack's rate for a channel
// together. TestAdvisoryLockKeysUnique (internal/db) keeps it apart
// from the other keys.
const sendLockKey int64 = 0x5c_0007

const (
	passEvery   = 5 * time.Second
	decideBatch = 50
	sendBatch   = 50
	// perDestination is Slack's rate for a channel: one message a second
	// ("Rate limits").
	perDestination = time.Second
	// staleAfter: a run that changed longer ago than this is marked as
	// decided without notifications, and a delivery not sent by then
	// fails. Old approvals are not worth sending after an outage.
	staleAfter = 24 * time.Hour
	// keepFor is how long sent and failed deliveries are kept.
	keepFor = 30 * 24 * time.Hour
)

// sendFor bounds the sending of one pass, so that a Slack that does not
// answer cannot hold the lock, and with it the decisions, for minutes: no
// delivery is started after it (one more attempt may still run, up to
// requestTimeout). A variable for tests.
var sendFor = 30 * time.Second

// retryAfter are the waits after the first, second, third and fourth
// failed attempt; the fifth fails the delivery.
var retryAfter = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour}

// Notifier decides the notifications of runs and sends them.
type Notifier struct {
	DB *pgxpool.Pool
	// Destinations are the destinations from the file; nil when the file
	// is not configured. Runs are then still marked as decided, so that
	// configuring the file later does not send their past, and nothing is
	// queued.
	Destinations *Destinations
	Client       *Client
	// PublicURL is the server's URL; the messages link to /app/runs/<id>.
	PublicURL string
	Logger    *slog.Logger

	// until holds, per destination, when this process may send to it
	// again: one second after each message, and for the rest of a pass
	// after a 429. The wait of a 429 itself is kept in the deliveries'
	// next_at, so that every process keeps it. Only the
	// holder of the lock sends, so it needs no mutex.
	until map[string]time.Time
}

func (n *Notifier) logger() *slog.Logger {
	if n.Logger != nil {
		return n.Logger
	}
	return slog.Default()
}

// Run passes every few seconds until ctx is done.
func (n *Notifier) Run(ctx context.Context) {
	t := time.NewTicker(passEvery)
	defer t.Stop()
	for {
		if err := n.Pass(ctx); err != nil && ctx.Err() == nil {
			n.logger().ErrorContext(ctx, "notify: a pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Pass decides the events of the runs that changed, sends the deliveries
// that are due, and removes old ones. It does nothing while another
// process passes, or in maintenance mode.
func (n *Notifier) Pass(ctx context.Context) error {
	conn, err := n.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, sendLockKey).Scan(&got); err != nil || !got {
		return err
	}
	defer func() {
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, sendLockKey); err != nil {
			conn.Conn().Close(context.WithoutCancel(ctx)) // closing the session releases the lock
		}
	}()
	if on, err := maintenance.Enabled(ctx, n.DB); err != nil || on {
		return err
	}
	// Each step goes on when the one before failed: a run that cannot be
	// decided must not stop the sending.
	return errors.Join(n.decide(ctx), n.send(ctx), n.clean(ctx))
}

// changed is a run whose status differs from the one its events were
// decided for.
type changed struct {
	id, status, previous, source string
	planOnly, hasChanges, stale  bool
	approvals                    int
	wsID, projectID              string
	org, project, workspace      string
	creator                      string
	add, change, destroy         *int
}

// decide queues the deliveries of the runs that changed. Each run is
// decided in its own transaction.
func (n *Notifier) decide(ctx context.Context) error {
	rows, err := n.DB.Query(ctx, `SELECT r.id, r.status, coalesce(r.notified_status, ''), r.source, r.plan_only, coalesce(r.has_changes, false),
  r.updated_at < now() - make_interval(secs => $2), coalesce(r.approvals_required, 0),
  w.id, w.project_id, o.name, p.name, w.name,
  COALESCE((SELECT github_login FROM users WHERE id = r.created_by), (SELECT name FROM teams WHERE id = r.created_by),
    CASE WHEN r.source = 'github' THEN r.vcs_sender_login || ' (GitHub)' WHEN r.source = 'drift' THEN 'Drift check' END, r.created_by),
  pl.resource_additions, pl.resource_changes, pl.resource_destructions
FROM runs r JOIN workspaces w ON w.id = r.workspace_id JOIN projects p ON p.id = w.project_id JOIN organizations o ON o.id = w.organization_id
LEFT JOIN plans pl ON pl.run_id = r.id
WHERE r.notified_status IS DISTINCT FROM r.status ORDER BY r.updated_at, r.id LIMIT $1`, decideBatch, staleAfter.Seconds())
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (changed, error) {
		var c changed
		err := r.Scan(&c.id, &c.status, &c.previous, &c.source, &c.planOnly, &c.hasChanges, &c.stale, &c.approvals,
			&c.wsID, &c.projectID, &c.org, &c.project, &c.workspace, &c.creator, &c.add, &c.change, &c.destroy)
		return c, err
	})
	if err != nil {
		return err
	}
	// A run that fails is logged and left undecided, to be tried again in
	// the next pass; the others go on.
	var failed int
	for _, c := range list {
		if err := pgx.BeginFunc(ctx, n.DB, func(tx pgx.Tx) error { return n.decideOne(ctx, tx, c) }); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			n.logger().ErrorContext(ctx, "notify: deciding a run failed", "run", c.id, "err", err)
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("deciding %d of %d runs failed", failed, len(list))
	}
	return nil
}

func (n *Notifier) decideOne(ctx context.Context, tx pgx.Tx, c changed) error {
	// Only this process writes notified_status, under the lock; the
	// condition keeps a second decision of the same change out anyway.
	tag, err := tx.Exec(ctx, `UPDATE runs SET notified_status = $2 WHERE id = $1 AND coalesce(notified_status, '') = $3`, c.id, c.status, c.previous)
	if err != nil || tag.RowsAffected() == 0 || c.stale || n.Destinations == nil {
		return err
	}
	events := eventsFor(runView{previous: c.previous, status: c.status, source: c.source, planOnly: c.planOnly, approvals: c.approvals, hasChanges: c.hasChanges})
	if len(events) == 0 {
		return nil
	}
	subs, err := subscriptions(ctx, tx, c.wsID, c.projectID)
	if err != nil {
		return err
	}
	s := subject{org: c.org, project: c.project, workspace: c.workspace, runID: c.id, creator: c.creator,
		status: c.status, approvals: c.approvals, drift: c.source == "drift"}
	if n.PublicURL != "" {
		s.runURL = strings.TrimSuffix(n.PublicURL, "/") + "/app/runs/" + c.id
	}
	if c.add != nil && c.change != nil && c.destroy != nil {
		s.plan = &planCounts{*c.add, *c.change, *c.destroy}
	}
	for _, e := range events {
		s.event = e
		for _, dest := range subs[e] {
			if err := queue(ctx, tx, dest, &c.id, s); err != nil {
				return err
			}
		}
	}
	return nil
}

// subscriptions returns, per event, the destinations subscribed to it for
// a workspace: its own subscriptions and its project's, each destination
// once. An empty wsID gives the project's only.
func subscriptions(ctx context.Context, tx pgx.Tx, wsID, projectID string) (map[string][]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT e, destination FROM notification_subscriptions, unnest(events) AS e
WHERE workspace_id = $1 OR project_id = $2 ORDER BY 1, 2`, wsID, projectID)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	var e, dest string
	_, err = pgx.ForEachRow(rows, []any{&e, &dest}, func() error {
		out[e] = append(out[e], dest)
		return nil
	})
	return out, err
}

func queue(ctx context.Context, tx pgx.Tx, dest string, runID *string, s subject) error {
	payload, err := s.payload()
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO notification_deliveries (destination, run_id, event, payload) VALUES ($1, $2, $3, $4)`, dest, runID, s.event, payload)
	return err
}

// QueueWorkspaceDeleted queues the workspace_deleted deliveries of a
// workspace about to be deleted in tx by principalID. Only its
// project's subscriptions receive them: its own go with it.
func QueueWorkspaceDeleted(ctx context.Context, tx pgx.Tx, wsID, principalID string) error {
	var s subject
	var projectID string
	err := tx.QueryRow(ctx, `SELECT o.name, p.name, w.name, w.project_id,
  COALESCE((SELECT github_login FROM users WHERE id = $2), (SELECT name FROM teams WHERE id = $2), $2)
FROM workspaces w JOIN projects p ON p.id = w.project_id JOIN organizations o ON o.id = w.organization_id WHERE w.id = $1`,
		wsID, principalID).Scan(&s.org, &s.project, &s.workspace, &projectID, &s.creator)
	if err != nil {
		return err
	}
	subs, err := subscriptions(ctx, tx, "", projectID)
	if err != nil {
		return err
	}
	s.event = WorkspaceDeleted
	for _, dest := range subs[WorkspaceDeleted] {
		if err := queue(ctx, tx, dest, nil, s); err != nil {
			return err
		}
	}
	return nil
}

// QueueTest queues a test message to dest (test-notification).
func QueueTest(ctx context.Context, tx pgx.Tx, dest string) error {
	_, err := tx.Exec(ctx, `INSERT INTO notification_deliveries (destination, event, payload) VALUES ($1, $2, $3)`, dest, Test, TestPayload())
	return err
}

// due is a delivery to send.
type due struct {
	id          int64
	destination string
	event       string
	payload     []byte
	attempts    int
}

// send sends the deliveries that are due, oldest first, at most one a
// second per destination.
func (n *Notifier) send(ctx context.Context) error {
	if n.Destinations == nil {
		return nil
	}
	rows, err := n.DB.Query(ctx, `SELECT id, destination, event, payload, attempts FROM notification_deliveries
WHERE status = 'pending' AND next_at <= now() AND created_at >= now() - make_interval(secs => $2) ORDER BY next_at, id LIMIT $1`,
		sendBatch, staleAfter.Seconds())
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (due, error) {
		var d due
		err := r.Scan(&d.id, &d.destination, &d.event, &d.payload, &d.attempts)
		return d, err
	})
	if err != nil {
		return err
	}
	if n.until == nil {
		n.until = map[string]time.Time{}
	}
	// Destinations that did not answer are left for the rest of the pass:
	// each attempt may wait requestTimeout, and their deliveries are
	// retried later anyway.
	down := map[string]bool{}
	stop := time.Now().Add(sendFor)
	for _, d := range list {
		if down[d.destination] {
			continue
		}
		if time.Now().After(stop) {
			break // the rest are sent in the next pass
		}
		outcome, err := n.sendOne(ctx, d)
		if err != nil {
			return err
		}
		if outcome == Retry {
			down[d.destination] = true
		}
	}
	return nil
}

// sendOne sends d and records the outcome. It answers the outcome of the
// attempt, and Sent when there was none.
func (n *Notifier) sendOne(ctx context.Context, d due) (Outcome, error) {
	dest, ok := n.Destinations.Lookup(d.destination)
	if !ok {
		n.logger().WarnContext(ctx, "notify: the destination is not in the destinations file", "destination", d.destination, "delivery", d.id)
		return Failed, n.record(ctx, d.id, `status = 'failed', last_error = 'unknown destination'`)
	}
	if wait := time.Until(n.until[d.destination]); wait > 0 {
		if wait > perDestination {
			return Sent, nil // held by a 429 in this pass; next_at holds it after
		}
		select {
		case <-ctx.Done():
			return Sent, ctx.Err()
		case <-time.After(wait):
		}
	}
	res := n.Client.Send(ctx, dest, d.payload)
	if ctx.Err() != nil {
		return res.Outcome, ctx.Err() // shutting down: the delivery stays as it was
	}
	n.until[d.destination] = time.Now().Add(perDestination)
	switch res.Outcome {
	case Sent:
		return Sent, n.record(ctx, d.id, `status = 'sent', sent_at = now(), attempts = attempts + 1, last_error = NULL`)
	case RateLimited:
		// Slack asks to wait before sending to this channel again: every
		// delivery to the destination waits, in the database, so that
		// the others are picked in the meantime and the other processes
		// wait too.
		n.until[d.destination] = time.Now().Add(res.After)
		n.logger().WarnContext(ctx, "notify: Slack limits the rate; waiting", "destination", dest, "seconds", int(res.After/time.Second))
		_, err := n.DB.Exec(ctx, `UPDATE notification_deliveries
SET next_at = greatest(next_at, now() + make_interval(secs => $2)), last_error = CASE WHEN id = $3 THEN $4 ELSE last_error END
WHERE destination = $1 AND status = 'pending'`, d.destination, res.After.Seconds(), d.id, res.Error)
		return RateLimited, err
	case Retry:
		if d.attempts < len(retryAfter) {
			n.logger().WarnContext(ctx, "notify: sending failed; trying again", "destination", dest, "delivery", d.id, "event", d.event, "err", res.Error)
			return Retry, n.record(ctx, d.id, `attempts = attempts + 1, next_at = now() + make_interval(secs => $2), last_error = $3`,
				retryAfter[d.attempts].Seconds(), res.Error)
		}
	}
	n.logger().ErrorContext(ctx, "notify: sending failed; giving up", "destination", dest, "delivery", d.id, "event", d.event, "err", res.Error)
	return res.Outcome, n.record(ctx, d.id, `status = 'failed', attempts = attempts + 1, last_error = $2`, res.Error)
}

// record updates delivery id with set, whose parameters start at $2.
func (n *Notifier) record(ctx context.Context, id int64, set string, args ...any) error {
	_, err := n.DB.Exec(ctx, `UPDATE notification_deliveries SET `+set+` WHERE id = $1 AND status = 'pending'`, append([]any{id}, args...)...)
	return err
}

// clean fails the deliveries that waited too long and removes the old
// ones.
func (n *Notifier) clean(ctx context.Context) error {
	tag, err := n.DB.Exec(ctx, `UPDATE notification_deliveries SET status = 'failed', last_error = 'expired'
WHERE status = 'pending' AND created_at < now() - make_interval(secs => $1)`, staleAfter.Seconds())
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		n.logger().WarnContext(ctx, "notify: deliveries expired before they were sent", "count", tag.RowsAffected())
	}
	_, err = n.DB.Exec(ctx, `DELETE FROM notification_deliveries WHERE status <> 'pending' AND created_at < now() - make_interval(secs => $1)`, keepFor.Seconds())
	return err
}

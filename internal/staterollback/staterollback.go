// Package staterollback rolls a workspace's State back to an older state
// version. The administrative command leaves
// a request in the database with Request; a Worker in the API process,
// which alone may use the State key, carries it out: it opens the older
// version, rewrites the serial in its State (statestore.SetSerial), seals
// the result as a new version and makes it current. Versions are only
// added, and serials only grow.
package staterollback

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Timings of requests.
const (
	// RequestTTL is how long a request waits to be taken. A request left
	// while no API process ran is not carried out later than this, at a
	// time the operator did not expect.
	RequestTTL = 10 * time.Minute
	// ProcessingTTL is how long a request may stay in processing; after it
	// the request counts as interrupted.
	ProcessingTTL = 5 * time.Minute
	// processTimeout bounds one rollback, well within ProcessingTTL.
	processTimeout = 3 * time.Minute
	pollEvery      = 5 * time.Second
	// MaxReason bounds the reason of a request, as the table does.
	MaxReason = 256
)

// Status is the state of a request.
type Status string

// Statuses of a request, as in the state_rollback_requests table.
const (
	Requested  Status = "requested"
	Processing Status = "processing"
	Succeeded  Status = "succeeded"
	Failed     Status = "failed"
	Expired    Status = "expired"
)

// Done reports whether s is final.
func (s Status) Done() bool { return s == Succeeded || s == Failed || s == Expired }

// Codes of a failed request. They name the condition only: nothing from
// the State is recorded.
const (
	CodeWorkspaceLocked = "workspace_locked"
	CodeUploadPending   = "upload_pending"
	CodeTargetUnusable  = "target_unusable"
	CodeTargetCorrupt   = "target_corrupt"
	CodeUnsupported     = "unsupported_state"
	CodeStateChanged    = "state_changed"
	CodeInterrupted     = "interrupted"
	CodeInternal        = "internal_error"
)

// Errors of Request.
var (
	ErrNoWorkspace = errors.New("staterollback: no such workspace")
	ErrTarget      = errors.New("staterollback: the version is not a finalized version of the workspace, or is its current version")
	ErrOpen        = errors.New("staterollback: a rollback of the workspace is already requested")
	ErrReason      = fmt.Errorf("staterollback: the reason must be 1 to %d characters", MaxReason)
)

// Beginner starts transactions: *pgx.Conn and *pgxpool.Pool are both one.
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Request records a request to roll workspace back to version and returns
// its ID. It checks what can be checked without the State; the
// worker checks again when it carries the request out.
func Request(ctx context.Context, db Beginner, workspace, version, reason string) (string, error) {
	if n := len([]rune(reason)); n < 1 || n > MaxReason {
		return "", ErrReason
	}
	reqID := id.New("srr")
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var orgID string
		var current *string
		err := tx.QueryRow(ctx, `SELECT organization_id, current_state_version_id FROM workspaces WHERE id = $1`, workspace).Scan(&orgID, &current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoWorkspace
		} else if err != nil {
			return err
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM state_versions WHERE id = $1 AND workspace_id = $2 AND status = 'finalized')`,
			version, workspace).Scan(&ok); err != nil {
			return err
		}
		if !ok || (current != nil && *current == version) {
			return ErrTarget
		}
		_, err = tx.Exec(ctx, `INSERT INTO state_rollback_requests (id, workspace_id, target_version_id, reason) VALUES ($1, $2, $3, $4)`,
			reqID, workspace, version, reason)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrOpen
		} else if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "state_version.rollback_request",
			TargetType: "workspace", TargetID: workspace, Outcome: audit.Success,
			Details: map[string]any{"request_id": reqID, "target_version_id": version, "reason": reason, "source": "cli"}})
	})
	if err != nil {
		return "", err
	}
	return reqID, nil
}

// Result is what became of a request.
type Result struct {
	Status Status
	// NewVersion and Serial are set when the request succeeded.
	NewVersion string
	Serial     int64
	// Error is a Code* when the request failed.
	Error string
}

// Lookup returns the result of a request so far.
func Lookup(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, reqID string) (Result, error) {
	var r Result
	var status string
	var newID, code *string
	var base *int64
	err := db.QueryRow(ctx, `SELECT status, new_version_id, base_serial, error FROM state_rollback_requests WHERE id = $1`, reqID).
		Scan(&status, &newID, &base, &code)
	if err != nil {
		return r, err
	}
	r.Status = Status(status)
	if code != nil {
		r.Error = *code
	}
	if r.Status == Succeeded && newID != nil && base != nil {
		r.NewVersion, r.Serial = *newID, *base+1
	}
	return r, nil
}

// Worker carries out requests in the API process. Every process runs one;
// the row lock (FOR UPDATE SKIP LOCKED) keeps two from taking the same
// request. It takes one request at a time.
type Worker struct {
	DB     *pgxpool.Pool
	Store  *statestore.Store
	Logger *slog.Logger
	// beforeCommit, when set, runs before the new version is committed;
	// tests only.
	beforeCommit func()
}

// Run carries out requests and ends stale ones until ctx is done.
func (w *Worker) Run(ctx context.Context) {
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		if err := w.Expire(ctx); err != nil && ctx.Err() == nil {
			w.logger().ErrorContext(ctx, "state rollback: ending stale requests failed", "err", err)
		}
		for {
			did, err := w.Next(ctx)
			if err != nil && ctx.Err() == nil {
				w.logger().ErrorContext(ctx, "state rollback: taking a request failed", "err", err)
			}
			if !did || err != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w *Worker) logger() *slog.Logger {
	if w.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return w.Logger
}

// job is a request taken by this worker.
type job struct {
	reqID, org, ws, target, newID, reason string
	base                                  int64
}

// Next carries out the oldest waiting request, if any, and reports whether
// there was one. A request that fails is not tried again:
// the operator looks at the versions and asks again.
func (w *Worker) Next(ctx context.Context) (bool, error) {
	var j job
	err := pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT r.id, w.organization_id, r.workspace_id, r.target_version_id, r.reason
FROM state_rollback_requests r JOIN workspaces w ON w.id = r.workspace_id
WHERE r.status = 'requested' AND r.requested_at > now() - make_interval(secs => $1)
ORDER BY r.requested_at, r.id LIMIT 1 FOR UPDATE OF r SKIP LOCKED`, RequestTTL.Seconds()).Scan(&j.reqID, &j.org, &j.ws, &j.target, &j.reason)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(serial), -1) FROM state_versions WHERE workspace_id = $1 AND status <> 'discarded'`, j.ws).Scan(&j.base); err != nil {
			return err
		}
		j.newID = id.New("sv")
		_, err = tx.Exec(ctx, `UPDATE state_rollback_requests SET status = 'processing', started_at = now(), new_version_id = $2, base_serial = $3 WHERE id = $1`,
			j.reqID, j.newID, j.base)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	pctx, cancel := context.WithTimeout(ctx, processTimeout)
	defer cancel()
	serial, code, err := w.process(pctx, j)
	if err != nil {
		w.logger().ErrorContext(ctx, "state rollback failed", "request_id", j.reqID, "workspace_id", j.ws, "err", err)
		code = CodeInternal
	}
	if code == "" {
		w.logger().InfoContext(ctx, "state rolled back", "request_id", j.reqID, "workspace_id", j.ws, "target_version_id", j.target,
			"state_version_id", j.newID, "serial", serial)
		return true, nil
	}
	// Nothing names the new objects: remove them, best effort. Left behind,
	// they cannot be opened as another version's (statestore binds each to
	// its ID).
	dctx := context.WithoutCancel(ctx)
	w.removeObjects(dctx, j.org, j.ws, j.newID)
	return true, w.fail(dctx, j, code)
}

// process carries out j. A code tells why the request
// failed; an error is a failure of the database or of AWS.
func (w *Worker) process(ctx context.Context, j job) (serial int64, code string, err error) {
	if code, err := w.check(ctx, j); code != "" || err != nil {
		return 0, code, err
	}
	var md5sum []byte
	var lineage string
	var hasJSON bool
	var managed *int
	var sealedOutputs []byte
	if err := w.DB.QueryRow(ctx, `SELECT md5, lineage, has_json_state, managed_resources, outputs_ciphertext FROM state_versions WHERE id = $1`,
		j.target).Scan(&md5sum, &lineage, &hasJSON, &managed, &sealedOutputs); err != nil {
		return 0, "", err
	}
	serial = j.base + 1
	if serial >= statestore.MaxSerial {
		return 0, CodeUnsupported, nil
	}

	// One object at a time, so that the worker holds at most a few copies
	// of one body.
	obj := func(id string, k statestore.Kind) statestore.Object {
		return statestore.Object{Org: j.org, Workspace: j.ws, ID: id, Kind: k}
	}
	body, err := w.Store.Get(ctx, obj(j.target, statestore.State))
	if err != nil {
		return 0, "", err
	}
	if sum := md5.Sum(body); !bytes.Equal(sum[:], md5sum) || !lineageIs(body, lineage) {
		return 0, CodeTargetCorrupt, nil
	}
	body, err = statestore.SetSerial(body, serial)
	if errors.Is(err, statestore.ErrStateFormat) {
		return 0, CodeUnsupported, nil
	} else if err != nil {
		return 0, "", err
	}
	if !serialIs(body, serial) || !lineageIs(body, lineage) {
		return 0, "", errors.New("the rewritten State does not read back")
	}
	newMD5, size := md5.Sum(body), len(body)
	if err := w.Store.Put(ctx, obj(j.newID, statestore.State), body); err != nil {
		return 0, "", err
	}
	if hasJSON {
		doc, err := w.Store.Get(ctx, obj(j.target, statestore.JSONState))
		if err != nil {
			return 0, "", err
		}
		if err := w.Store.Put(ctx, obj(j.newID, statestore.JSONState), doc); err != nil {
			return 0, "", err
		}
	}
	var outputs []byte
	if sealedOutputs != nil {
		values, err := w.Store.OpenOutputs(ctx, j.org, j.ws, j.target, sealedOutputs)
		if err != nil {
			return 0, "", err
		}
		if outputs, err = w.Store.SealOutputs(ctx, j.org, j.ws, j.newID, values); err != nil {
			return 0, "", err
		}
	}
	if w.beforeCommit != nil {
		w.beforeCommit()
	}

	err = pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT locked_by_kind IS NOT NULL FROM workspaces WHERE id = $1 FOR UPDATE`, j.ws).Scan(&locked); err != nil {
			return err
		}
		var status string
		var newID *string
		if err := tx.QueryRow(ctx, `SELECT status, new_version_id FROM state_rollback_requests WHERE id = $1 FOR UPDATE`, j.reqID).Scan(&status, &newID); err != nil {
			return err
		}
		if status != string(Processing) || newID == nil || *newID != j.newID {
			return errCode(CodeInterrupted)
		}
		var current int64
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(serial) FILTER (WHERE status <> 'discarded'), -1), bool_or(status = 'pending')
FROM state_versions WHERE workspace_id = $1`, j.ws).Scan(&current, &pending); err != nil {
			return err
		}
		switch {
		case locked:
			return errCode(CodeWorkspaceLocked)
		case pending:
			return errCode(CodeUploadPending)
		case current != j.base:
			return errCode(CodeStateChanged)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO state_versions (id, workspace_id, serial, lineage, md5, status, state_size, has_json_state,
  managed_resources, created_by, finalized_at, outputs_ciphertext, rollback_of)
VALUES ($1, $2, $3, $4, $5, 'finalized', $6, $7, $8, $9, now(), $10, $11)`,
			j.newID, j.ws, serial, lineage, newMD5[:], size, hasJSON, managed, audit.System, outputs, j.target); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT name, sensitive, detailed_type FROM state_version_outputs WHERE state_version_id = $1 ORDER BY name`, j.target)
		if err != nil {
			return err
		}
		type output struct {
			name      string
			sensitive bool
			typ       json.RawMessage
		}
		outs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (output, error) {
			var o output
			return o, row.Scan(&o.name, &o.sensitive, &o.typ)
		})
		if err != nil {
			return err
		}
		for _, o := range outs {
			if _, err := tx.Exec(ctx, `INSERT INTO state_version_outputs (id, state_version_id, name, sensitive, detailed_type) VALUES ($1, $2, $3, $4, $5)`,
				id.New("wsout"), j.newID, o.name, o.sensitive, o.typ); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET current_state_version_id = $2, updated_at = now() WHERE id = $1`, j.ws, j.newID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE state_rollback_requests SET status = 'succeeded', finished_at = now() WHERE id = $1`, j.reqID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: j.org, PrincipalID: audit.System, Action: "state_version.rollback",
			TargetType: "state_version", TargetID: j.newID, Outcome: audit.Success,
			Details: map[string]any{"workspace_id": j.ws, "request_id": j.reqID, "target_version_id": j.target, "serial": serial, "reason": j.reason}})
	})
	var c errCode
	if errors.As(err, &c) {
		return 0, string(c), nil
	}
	return serial, "", err
}

// check runs before any object is read.
func (w *Worker) check(ctx context.Context, j job) (string, error) {
	var locked, pending, usable bool
	err := w.DB.QueryRow(ctx, `SELECT w.locked_by_kind IS NOT NULL,
  EXISTS (SELECT 1 FROM state_versions WHERE workspace_id = w.id AND status = 'pending'),
  EXISTS (SELECT 1 FROM state_versions WHERE id = $2 AND workspace_id = w.id AND status = 'finalized' AND state_size IS NOT NULL)
FROM workspaces w WHERE w.id = $1`, j.ws, j.target).Scan(&locked, &pending, &usable)
	switch {
	case err != nil:
		return "", err
	case locked:
		return CodeWorkspaceLocked, nil
	case pending:
		return CodeUploadPending, nil
	case !usable:
		return CodeTargetUnusable, nil
	}
	return "", nil
}

type errCode string

func (c errCode) Error() string { return string(c) }

// fail records that j failed with code.
func (w *Worker) fail(ctx context.Context, j job, code string) error {
	return pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE state_rollback_requests SET status = 'failed', error = $2, finished_at = now() WHERE id = $1 AND status = 'processing'`,
			j.reqID, code)
		if err != nil || tag.RowsAffected() == 0 {
			return err // already ended by Expire
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: j.org, PrincipalID: audit.System, Action: "state_version.rollback",
			TargetType: "workspace", TargetID: j.ws, Outcome: audit.Error,
			Details: map[string]any{"request_id": j.reqID, "target_version_id": j.target, "error": code, "reason": j.reason}})
	})
}

func (w *Worker) removeObjects(ctx context.Context, org, ws, svID string) {
	for _, k := range []statestore.Kind{statestore.State, statestore.JSONState} {
		o := statestore.Object{Org: org, Workspace: ws, ID: svID, Kind: k}
		if err := w.Store.Delete(ctx, o); err != nil {
			key, _ := o.Key()
			w.logger().ErrorContext(ctx, "state rollback: removing an object failed", "key", key, "err", err)
		}
	}
}

// Expire ends requests that waited longer than RequestTTL, and requests in
// processing longer than ProcessingTTL, whose objects it removes.
func (w *Worker) Expire(ctx context.Context) error {
	type ended struct {
		reqID, org, ws, target, reason, status string
		newID                                  *string
	}
	var done []ended
	err := pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE state_rollback_requests r SET
  status = CASE WHEN r.status = 'requested' THEN 'expired' ELSE 'failed' END,
  error = CASE WHEN r.status = 'requested' THEN NULL ELSE $3 END,
  finished_at = now()
FROM workspaces w WHERE w.id = r.workspace_id AND (
  (r.status = 'requested' AND r.requested_at <= now() - make_interval(secs => $1)) OR
  (r.status = 'processing' AND r.started_at <= now() - make_interval(secs => $2)))
RETURNING r.id, w.organization_id, r.workspace_id, r.target_version_id, r.reason, r.status, r.new_version_id`,
			RequestTTL.Seconds(), ProcessingTTL.Seconds(), CodeInterrupted)
		if err != nil {
			return err
		}
		if done, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (ended, error) {
			var e ended
			return e, row.Scan(&e.reqID, &e.org, &e.ws, &e.target, &e.reason, &e.status, &e.newID)
		}); err != nil {
			return err
		}
		for _, e := range done {
			// RETURNING gives the new status: expired, or failed when
			// interrupted.
			details := map[string]any{"request_id": e.reqID, "target_version_id": e.target, "reason": e.reason, "error": string(Expired)}
			if e.status == string(Failed) {
				details["error"] = CodeInterrupted
			}
			if err := audit.Record(ctx, tx, audit.Entry{OrganizationID: e.org, PrincipalID: audit.System, Action: "state_version.rollback",
				TargetType: "workspace", TargetID: e.ws, Outcome: audit.Error, Details: details}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, e := range done {
		if e.newID != nil {
			w.removeObjects(ctx, e.org, e.ws, *e.newID)
		}
	}
	return nil
}

// stateHead is the part of a State that is read back: the serial and the
// lineage, as internal/runstate reads them.
type stateHead struct {
	Serial  *int64 `json:"serial"`
	Lineage string `json:"lineage"`
}

func readHead(state []byte) (stateHead, bool) {
	var h stateHead
	err := json.Unmarshal(state, &h)
	return h, err == nil
}

func serialIs(state []byte, serial int64) bool {
	h, ok := readHead(state)
	return ok && h.Serial != nil && *h.Serial == serial
}

// lineageIs reports whether the State's lineage is lineage; an empty
// lineage on the version (a CLI that declared none) matches any.
func lineageIs(state []byte, lineage string) bool {
	h, ok := readHead(state)
	return ok && (lineage == "" || h.Lineage == lineage)
}

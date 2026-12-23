// Package stateadopt registers again the state versions a database restore
// lost. Versions written after the backup
// are gone from the database, but their bodies remain in the State bucket
// and the exported audit log names them. The administrative command finds
// them (Collect, Plan) and leaves one request per workspace with Request;
// a Worker in the API process, which alone may open the State,
// reads each body, checks it against the audit log, and registers all the
// versions of the request in one transaction, or none.
//
// The shape follows internal/staterollback: requests wait at most
// RequestTTL, are taken with FOR UPDATE SKIP LOCKED, and fail with short
// codes that carry nothing from the State.
package stateadopt

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/awsapi"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Timings and bounds of requests.
const (
	// RequestTTL is how long a request waits to be taken, as for a
	// rollback.
	RequestTTL = 10 * time.Minute
	// ProcessingTTL is how long a request may stay in processing; after it
	// the request counts as interrupted. A request reads up to MaxVersions
	// bodies, so it is longer than a rollback's.
	ProcessingTTL = 15 * time.Minute
	// processTimeout bounds one request, well within ProcessingTTL.
	processTimeout = 10 * time.Minute
	pollEvery      = 5 * time.Second
	// MaxReason bounds the reason of a request, as the table does.
	MaxReason = 256
	// MaxVersions bounds the versions of one request, as the table does.
	MaxVersions = 100
	// maxLineage is the bound the API puts on a lineage
	// (internal/api/states.go).
	maxLineage = 128
)

// Status is the state of a request.
type Status string

// Statuses of a request, as in the state_adopt_requests table.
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
	CodeStateChanged    = "state_changed"
	CodeBodyMissing     = "body_missing"
	CodeBodyMismatch    = "body_mismatch"
	CodeInterrupted     = "interrupted"
	CodeInternal        = "internal_error"
)

// Errors of Request.
var (
	ErrNoWorkspace = errors.New("stateadopt: no such workspace")
	ErrLocked      = errors.New("stateadopt: the workspace is locked")
	ErrVersions    = fmt.Errorf("stateadopt: the versions must be 1 to %d new version IDs with growing serials above the workspace's", MaxVersions)
	ErrOpen        = errors.New("stateadopt: versions of the workspace are already being adopted")
	ErrReason      = fmt.Errorf("stateadopt: the reason must be 1 to %d characters", MaxReason)
)

// idPattern is the form of the IDs internal/id makes.
var idPattern = regexp.MustCompile(`^[a-z]+-[0-9A-Za-z]{16}$`)

func validID(s, prefix string) bool {
	return idPattern.MatchString(s) && len(s) > len(prefix) && s[:len(prefix)+1] == prefix+"-"
}

// Version is a state version to register: its ID and the serial the audit
// log gives for it.
type Version struct {
	ID     string
	Serial int64
}

// Beginner starts transactions: *pgx.Conn and *pgxpool.Pool are both one.
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Request records a request to register versions, in serial order, in
// workspace, and returns its ID. It checks what can be checked without the
// State; the worker checks again when it carries the request out.
func Request(ctx context.Context, db Beginner, workspace string, versions []Version, reason string) (string, error) {
	if n := len([]rune(reason)); n < 1 || n > MaxReason {
		return "", ErrReason
	}
	if len(versions) < 1 || len(versions) > MaxVersions {
		return "", ErrVersions
	}
	ids, serials := make([]string, len(versions)), make([]int64, len(versions))
	for i, v := range versions {
		if !validID(v.ID, "sv") || v.Serial < 0 || v.Serial >= statestore.MaxSerial || (i > 0 && v.Serial <= serials[i-1]) {
			return "", ErrVersions
		}
		ids[i], serials[i] = v.ID, v.Serial
	}
	reqID := id.New("sar")
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var orgID string
		var locked bool
		err := tx.QueryRow(ctx, `SELECT organization_id, locked_by_kind IS NOT NULL FROM workspaces WHERE id = $1`, workspace).Scan(&orgID, &locked)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoWorkspace
		} else if err != nil {
			return err
		}
		if locked {
			return ErrLocked
		}
		var current int64
		var known bool
		if err := tx.QueryRow(ctx, `SELECT
  coalesce((SELECT max(serial) FROM state_versions WHERE workspace_id = $1 AND status <> 'discarded'), -1),
  EXISTS (SELECT 1 FROM state_versions WHERE id = ANY($2))`, workspace, ids).Scan(&current, &known); err != nil {
			return err
		}
		if known || serials[0] <= current {
			return ErrVersions
		}
		_, err = tx.Exec(ctx, `INSERT INTO state_adopt_requests (id, workspace_id, version_ids, serials, reason) VALUES ($1, $2, $3, $4, $5)`,
			reqID, workspace, ids, serials, reason)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrOpen
		} else if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "state_version.adopt_request",
			TargetType: "workspace", TargetID: workspace, Outcome: audit.Success,
			Details: map[string]any{"request_id": reqID, "version_ids": ids, "reason": reason, "source": "cli"}})
	})
	if err != nil {
		return "", err
	}
	return reqID, nil
}

// Result is what became of a request.
type Result struct {
	Status Status
	// WithoutOutputs are the versions registered without outputs,
	// when the request succeeded.
	WithoutOutputs []string
	// Error is a Code* when the request failed, and ErrorVersion the
	// version it concerns, if one.
	Error, ErrorVersion string
}

// Lookup returns the result of a request so far.
func Lookup(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, reqID string) (Result, error) {
	var r Result
	var status string
	var code, version *string
	err := db.QueryRow(ctx, `SELECT status, coalesce(without_outputs, '{}'), error, error_version_id FROM state_adopt_requests WHERE id = $1`, reqID).
		Scan(&status, &r.WithoutOutputs, &code, &version)
	if err != nil {
		return r, err
	}
	r.Status = Status(status)
	if code != nil {
		r.Error = *code
	}
	if version != nil {
		r.ErrorVersion = *version
	}
	return r, nil
}

// Worker carries out requests in the API process. Every process runs one;
// the row lock (FOR UPDATE SKIP LOCKED) keeps two from taking the same
// request. It takes one request at a time, and works in maintenance too:
// the runbook starts the API in maintenance before adopting.
type Worker struct {
	DB     *pgxpool.Pool
	Store  *statestore.Store
	Logger *slog.Logger
	// beforeCommit, when set, runs before the versions are committed;
	// tests only.
	beforeCommit func()
}

// Run carries out requests and ends stale ones until ctx is done.
func (w *Worker) Run(ctx context.Context) {
	tick := time.NewTicker(pollEvery)
	defer tick.Stop()
	for {
		if err := w.Expire(ctx); err != nil && ctx.Err() == nil {
			w.logger().ErrorContext(ctx, "state adoption: ending stale requests failed", "err", err)
		}
		for {
			did, err := w.Next(ctx)
			if err != nil && ctx.Err() == nil {
				w.logger().ErrorContext(ctx, "state adoption: taking a request failed", "err", err)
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
	reqID, org, ws, reason string
	ids                    []string
	serials                []int64
	base                   int64
}

// codeError is a failure with a code, and the version it concerns.
type codeError struct{ code, version string }

func (e *codeError) Error() string { return e.code }

// Next carries out the oldest waiting request, if any, and reports whether
// there was one. A request that fails is not tried again: the operator
// looks at the list and asks again.
func (w *Worker) Next(ctx context.Context) (bool, error) {
	var j job
	err := pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT r.id, w.organization_id, r.workspace_id, r.version_ids, r.serials, r.reason
FROM state_adopt_requests r JOIN workspaces w ON w.id = r.workspace_id
WHERE r.status = 'requested' AND r.requested_at > now() - make_interval(secs => $1)
ORDER BY r.requested_at, r.id LIMIT 1 FOR UPDATE OF r SKIP LOCKED`, RequestTTL.Seconds()).Scan(&j.reqID, &j.org, &j.ws, &j.ids, &j.serials, &j.reason)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(serial), -1) FROM state_versions WHERE workspace_id = $1 AND status <> 'discarded'`, j.ws).Scan(&j.base); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE state_adopt_requests SET status = 'processing', started_at = now(), base_serial = $2 WHERE id = $1`, j.reqID, j.base)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	pctx, cancel := context.WithTimeout(ctx, processTimeout)
	defer cancel()
	err = w.process(pctx, j)
	var ce *codeError
	switch {
	case err == nil:
		w.logger().InfoContext(ctx, "state versions adopted", "request_id", j.reqID, "workspace_id", j.ws, "state_version_ids", j.ids)
		return true, nil
	case errors.As(err, &ce):
	default:
		w.logger().ErrorContext(ctx, "state adoption failed", "request_id", j.reqID, "workspace_id", j.ws, "err", err)
		ce = &codeError{code: CodeInternal}
	}
	return true, w.fail(context.WithoutCancel(ctx), j, ce)
}

// adopted is what is registered for one version.
type adopted struct {
	id, lineage   string
	serial        int64
	md5           [md5.Size]byte
	size          int
	hasJSON       bool
	managed       *int
	sealedOutputs []byte
	outputs       []statestore.Output
	noOutputs     bool
}

// process carries out j. A *codeError tells why the request failed; any
// other error is a failure of the database or of AWS.
func (w *Worker) process(ctx context.Context, j job) error {
	if err := w.check(ctx, j.ws); err != nil {
		return err
	}
	if j.serials[0] <= j.base {
		return &codeError{code: CodeStateChanged}
	}
	// One body at a time, so that the worker holds at most a few copies of
	// one body, as a rollback does.
	vs := make([]adopted, len(j.ids))
	for i := range j.ids {
		v, err := w.read(ctx, j, j.ids[i], j.serials[i])
		if err != nil {
			return err
		}
		vs[i] = v
	}
	if w.beforeCommit != nil {
		w.beforeCommit()
	}
	var noOutputs []string
	for _, v := range vs {
		if v.noOutputs {
			noOutputs = append(noOutputs, v.id)
		}
	}
	return pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, `SELECT locked_by_kind IS NOT NULL FROM workspaces WHERE id = $1 FOR UPDATE`, j.ws).Scan(&locked); err != nil {
			return err
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM state_adopt_requests WHERE id = $1 FOR UPDATE`, j.reqID).Scan(&status); err != nil {
			return err
		}
		if status != string(Processing) {
			return &codeError{code: CodeInterrupted}
		}
		var current int64
		var pending, known bool
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(serial) FILTER (WHERE status <> 'discarded'), -1), coalesce(bool_or(status = 'pending'), false),
  EXISTS (SELECT 1 FROM state_versions WHERE id = ANY($2))
FROM state_versions WHERE workspace_id = $1`, j.ws, j.ids).Scan(&current, &pending, &known); err != nil {
			return err
		}
		switch {
		case locked:
			return &codeError{code: CodeWorkspaceLocked}
		case pending:
			return &codeError{code: CodeUploadPending}
		case current != j.base || known:
			return &codeError{code: CodeStateChanged}
		}
		for _, v := range vs {
			if _, err := tx.Exec(ctx, `INSERT INTO state_versions (id, workspace_id, serial, lineage, md5, status, state_size, has_json_state,
  managed_resources, created_by, finalized_at, outputs_ciphertext)
VALUES ($1, $2, $3, $4, $5, 'finalized', $6, $7, $8, $9, now(), $10)`,
				v.id, j.ws, v.serial, v.lineage, v.md5[:], v.size, v.hasJSON, v.managed, audit.System, v.sealedOutputs); err != nil {
				return err
			}
			for _, o := range v.outputs {
				if _, err := tx.Exec(ctx, `INSERT INTO state_version_outputs (id, state_version_id, name, sensitive, detailed_type) VALUES ($1, $2, $3, $4, $5)`,
					id.New("wsout"), v.id, o.Name, o.Sensitive, o.Type); err != nil {
					return err
				}
			}
			if err := audit.Record(ctx, tx, audit.Entry{OrganizationID: j.org, PrincipalID: audit.System, Action: "state_version.adopt",
				TargetType: "state_version", TargetID: v.id, Outcome: audit.Success,
				Details: map[string]any{"workspace_id": j.ws, "request_id": j.reqID, "serial": v.serial, "outputs": !v.noOutputs, "reason": j.reason}}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET current_state_version_id = $2, updated_at = now() WHERE id = $1`, j.ws, vs[len(vs)-1].id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE state_adopt_requests SET status = 'succeeded', without_outputs = $2, finished_at = now() WHERE id = $1`,
			j.reqID, append([]string{}, noOutputs...))
		return err
	})
}

// check refuses a workspace that is locked or has an upload
// pending, before any body is read.
func (w *Worker) check(ctx context.Context, ws string) error {
	var locked, pending bool
	err := w.DB.QueryRow(ctx, `SELECT w.locked_by_kind IS NOT NULL,
  EXISTS (SELECT 1 FROM state_versions WHERE workspace_id = w.id AND status = 'pending')
FROM workspaces w WHERE w.id = $1`, ws).Scan(&locked, &pending)
	switch {
	case err != nil:
		return err
	case locked:
		return &codeError{code: CodeWorkspaceLocked}
	case pending:
		return &codeError{code: CodeUploadPending}
	}
	return nil
}

// read opens the bodies of one version and works out its row. The State
// must exist and carry the serial the audit log gave. The JSON State may
// be missing (a CLI that sent none): the version is then registered
// without outputs, as it is when the JSON State's outputs cannot be
// read.
func (w *Worker) read(ctx context.Context, j job, svID string, serial int64) (adopted, error) {
	obj := func(k statestore.Kind) statestore.Object {
		return statestore.Object{Org: j.org, Workspace: j.ws, ID: svID, Kind: k}
	}
	v := adopted{id: svID, serial: serial}
	body, err := w.Store.Get(ctx, obj(statestore.State))
	if errors.Is(err, awsapi.ErrNotFound) {
		return v, &codeError{code: CodeBodyMissing, version: svID}
	} else if err != nil {
		return v, err
	}
	var head struct {
		Serial  *int64 `json:"serial"`
		Lineage string `json:"lineage"`
	}
	if err := json.Unmarshal(body, &head); err != nil || head.Serial == nil || *head.Serial != serial || len(head.Lineage) > maxLineage {
		return v, &codeError{code: CodeBodyMismatch, version: svID}
	}
	v.lineage, v.md5, v.size = head.Lineage, md5.Sum(body), len(body)

	values := []byte("{}")
	doc, err := w.Store.Get(ctx, obj(statestore.JSONState))
	switch {
	case errors.Is(err, awsapi.ErrNotFound):
		v.noOutputs = true
	case err != nil:
		return v, err
	default:
		v.hasJSON = true
		// Counted for safe delete, as on upload; NULL when the document
		// cannot be counted.
		if n, ok := statestore.CountManagedResources(doc); ok {
			v.managed = &n
		}
		raw, err := statestore.JSONStateOutputs(doc)
		if err == nil {
			v.outputs, values, err = statestore.ParseOutputs(raw)
		}
		if err != nil {
			v.outputs, values, v.noOutputs = nil, []byte("{}"), true
		}
	}
	// Sealed even when there are none, as for a version from the CLI.
	if v.sealedOutputs, err = w.Store.SealOutputs(ctx, j.org, j.ws, svID, values); err != nil {
		return v, err
	}
	return v, nil
}

// fail records that j failed with e.
func (w *Worker) fail(ctx context.Context, j job, e *codeError) error {
	var version *string
	if e.version != "" {
		version = &e.version
	}
	return pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE state_adopt_requests SET status = 'failed', error = $2, error_version_id = $3, finished_at = now()
WHERE id = $1 AND status = 'processing'`, j.reqID, e.code, version)
		if err != nil || tag.RowsAffected() == 0 {
			return err // already ended by Expire
		}
		details := map[string]any{"request_id": j.reqID, "version_ids": j.ids, "error": e.code, "reason": j.reason}
		if version != nil {
			details["state_version_id"] = e.version
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: j.org, PrincipalID: audit.System, Action: "state_version.adopt",
			TargetType: "workspace", TargetID: j.ws, Outcome: audit.Error, Details: details})
	})
}

// Expire ends requests that waited longer than RequestTTL, and requests in
// processing longer than ProcessingTTL. Nothing is left to remove: a
// request writes no object to S3.
func (w *Worker) Expire(ctx context.Context) error {
	return pgx.BeginFunc(ctx, w.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE state_adopt_requests r SET
  status = CASE WHEN r.status = 'requested' THEN 'expired' ELSE 'failed' END,
  error = CASE WHEN r.status = 'requested' THEN NULL ELSE $3 END,
  finished_at = now()
FROM workspaces w WHERE w.id = r.workspace_id AND (
  (r.status = 'requested' AND r.requested_at <= now() - make_interval(secs => $1)) OR
  (r.status = 'processing' AND r.started_at <= now() - make_interval(secs => $2)))
RETURNING r.id, w.organization_id, r.workspace_id, r.version_ids, r.reason, r.status`,
			RequestTTL.Seconds(), ProcessingTTL.Seconds(), CodeInterrupted)
		if err != nil {
			return err
		}
		type ended struct {
			reqID, org, ws, reason, status string
			ids                            []string
		}
		done, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ended, error) {
			var e ended
			return e, row.Scan(&e.reqID, &e.org, &e.ws, &e.ids, &e.reason, &e.status)
		})
		if err != nil {
			return err
		}
		for _, e := range done {
			// RETURNING gives the new status: expired, or failed when
			// interrupted.
			code := string(Expired)
			if e.status == string(Failed) {
				code = CodeInterrupted
			}
			if err := audit.Record(ctx, tx, audit.Entry{OrganizationID: e.org, PrincipalID: audit.System, Action: "state_version.adopt",
				TargetType: "workspace", TargetID: e.ws, Outcome: audit.Error,
				Details: map[string]any{"request_id": e.reqID, "version_ids": e.ids, "reason": e.reason, "error": code}}); err != nil {
				return err
			}
		}
		return nil
	})
}

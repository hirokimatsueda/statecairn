// Package rewrap moves every envelope sealed under one KMS key to another.
// KMS ReEncrypt moves each wrapped data key
// inside KMS and only the envelope's header is replaced, so the job never
// sees a data key or plaintext and needs neither kms:Decrypt nor
// kms:GenerateDataKey.
//
// It may run while the API serves: S3 objects are replaced only
// while they are the ones read (If-Match), and database values only while
// they equal the ones read. Anything changed meanwhile is read again;
// anything deleted meanwhile is left deleted. Running it again moves what
// is left, so a stopped run is finished by running it once more.
package rewrap

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/awsapi"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/runvars"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/wsvars"
	"github.com/jackc/pgx/v5"
)

// KMS is the KMS call the job makes; *awsapi.KMS implements it.
type KMS interface {
	ReEncrypt(ctx context.Context, from, to string, wrapped []byte, encCtx map[string]string) ([]byte, string, error)
}

// Blobs is the State bucket; *awsapi.S3 implements it.
type Blobs interface {
	List(ctx context.Context, prefix string) ([]string, error)
	GetWithETag(ctx context.Context, key string, max int64) ([]byte, string, error)
	PutIfMatch(ctx context.Context, key string, body []byte, etag string) error
}

// Key is which of statecairn's KMS keys is changed.
type Key string

// The keys.
const (
	State   Key = "state"
	Secrets Key = "secrets"
)

// Job is one run of the key change.
type Job struct {
	Key      Key
	From, To string // key ARNs, not aliases
	// DryRun counts the envelopes under each key and changes nothing.
	DryRun bool
	DB     db.Querier
	KMS    KMS
	// Blobs is required for the state key only.
	Blobs Blobs
	// Log receives one line for each envelope left alone, naming only
	// where it is (an S3 key or a row ID, made of IDs) and why.
	Log io.Writer
}

// Counts are the envelopes of one place.
type Counts struct {
	// Moved were moved to the new key; with DryRun, are under the old key.
	Moved int `json:"moved"`
	// New were already under the new key.
	New int `json:"new"`
	// Other are under neither key, or are not envelopes; left alone.
	Other int `json:"other"`
	// Gone were deleted while the job ran.
	Gone int `json:"gone"`
	// Failed could not be moved; see Log.
	Failed int `json:"failed"`
}

// Report holds the counts by place, such as "s3:state/" or
// "db:runs.env_ciphertext".
type Report map[string]*Counts

// Left is how many envelopes are still under the old key or could not be
// checked: with DryRun, the number a run would move.
func (r Report) Left() int {
	n := 0
	for _, c := range r {
		n += c.Moved + c.Failed
	}
	return n
}

// Failed is how many envelopes could not be moved.
func (r Report) Failed() int {
	n := 0
	for _, c := range r {
		n += c.Failed
	}
	return n
}

// attempts bounds how often one envelope is read again after it changed
// under the job.
const attempts = 5

// maxObject is the largest S3 object read: a stored object and its
// envelope.
var maxObject int64 = statestore.MaxObject + 16<<10 // a variable for tests

// column is a database column of envelopes. Every table has id and
// workspace_id, and the organization comes from the workspace.
type column struct {
	table, column, kind string
	// also is set with the moved envelope, such as ", version = version +
	// 1" for a table whose updates check a version instead of the value.
	also string
}

func (c column) place() string { return "db:" + c.table + "." + c.column }

// columns are the database columns sealed under each key.
var columns = map[Key][]column{
	State: {{"state_versions", "outputs_ciphertext", statestore.Outputs, ""}},
	Secrets: {
		// The API updates a variable under its version and writes back the
		// envelope it read when the value is not changed: the version is
		// raised, so that such an update fails (409) instead of putting
		// the old key's envelope back.
		{"variables", "value_ciphertext", wsvars.Kind, ", version = version + 1"},
		{"runs", "variables_ciphertext", runvars.Kind, ""},
		{"runs", "env_ciphertext", runvars.EnvKind, ""},
	},
}

// errSkip marks an envelope that is left alone and counted as failed.
type errSkip struct{ why string }

func (e *errSkip) Error() string { return e.why }

func (j *Job) check() error {
	if _, ok := columns[j.Key]; !ok {
		return fmt.Errorf("rewrap: unknown key %q", j.Key)
	}
	if err := envelope.CheckKeyChange(j.From, j.To); err != nil {
		return err
	}
	if j.DB == nil || j.KMS == nil || j.Log == nil || (j.Key == State && j.Blobs == nil) {
		return errors.New("rewrap: the database, KMS, the log and, for the state key, the bucket are required")
	}
	return nil
}

// Run moves every envelope of the key from From to To, or with DryRun
// counts them. A run that changes anything is recorded in the audit log
// when it starts and when it ends. An error stops the run; what was moved
// stays moved.
func (j *Job) Run(ctx context.Context) (Report, error) {
	if err := j.check(); err != nil {
		return nil, err
	}
	if !j.DryRun {
		if err := j.audit(ctx, "kms.rewrap_started", audit.Success, nil); err != nil {
			return nil, err
		}
	}
	r := Report{}
	err := j.run(ctx, r)
	if !j.DryRun {
		outcome := audit.Success
		if err != nil || r.Failed() > 0 {
			outcome = audit.Error
		}
		// The context may be cancelled; the end is still recorded.
		if aerr := j.audit(context.WithoutCancel(ctx), "kms.rewrap_finished", outcome, r); aerr != nil && err == nil {
			err = aerr
		}
	}
	return r, err
}

func (j *Job) run(ctx context.Context, r Report) error {
	if j.Key == State {
		for _, prefix := range statestore.Prefixes() {
			c := &Counts{}
			r["s3:"+prefix] = c
			if err := j.objects(ctx, prefix, c); err != nil {
				return err
			}
		}
	}
	for _, col := range columns[j.Key] {
		c := &Counts{}
		r[col.place()] = c
		if err := j.rows(ctx, col, c); err != nil {
			return err
		}
	}
	return nil
}

// result is what happened to one envelope.
type result int

const (
	moved result = iota
	isNew
	other
	gone
	changed // replaced meanwhile: read again
)

func (c *Counts) add(r result) {
	switch r {
	case moved:
		c.Moved++
	case isNew:
		c.New++
	case other:
		c.Other++
	case gone:
		c.Gone++
	}
}

// each runs try until the envelope is settled, and counts it. errSkip and
// too many changes count as failed and are logged; other errors stop the
// run.
func (j *Job) each(c *Counts, where string, try func() (result, error)) error {
	for range attempts {
		res, err := try()
		var skip *errSkip
		switch {
		case errors.As(err, &skip):
			c.Failed++
			fmt.Fprintf(j.Log, "%s: %s\n", where, skip.why)
			return nil
		case err != nil:
			return fmt.Errorf("rewrap: %s: %w", where, err)
		case res == other:
			fmt.Fprintf(j.Log, "%s: under neither key; left alone\n", where)
		case res == changed:
			continue
		}
		c.add(res)
		return nil
	}
	c.Failed++
	fmt.Fprintf(j.Log, "%s: changed %d times while being moved; run again\n", where, attempts)
	return nil
}

// move returns the envelope env moved to the new key. It says isNew or
// other, with no envelope, when env is not under the old key, and only
// counts it with DryRun.
func (j *Job) move(ctx context.Context, env []byte, encCtx map[string]string) ([]byte, result, error) {
	arn, wrapped, err := envelope.Header(env)
	switch {
	case err != nil:
		return nil, 0, &errSkip{"not an envelope"}
	case arn == j.To:
		return nil, isNew, nil
	case arn != j.From:
		return nil, other, nil
	case j.DryRun:
		return nil, moved, nil
	}
	newWrapped, newARN, err := j.KMS.ReEncrypt(ctx, j.From, j.To, wrapped, encCtx)
	for _, code := range []string{"InvalidCiphertextException", "IncorrectKeyException"} {
		if awsapi.IsKMSError(err, code) {
			// The envelope does not belong where it is kept, or names a
			// key that did not wrap it.
			return nil, 0, &errSkip{"KMS refused its data key (" + code + ")"}
		}
	}
	if err != nil {
		return nil, 0, err
	}
	if newARN != j.To {
		return nil, 0, fmt.Errorf("KMS moved the data key to %q, not to the new key", newARN)
	}
	out, err := envelope.Rewrap(env, newARN, newWrapped)
	if err != nil {
		return nil, 0, err
	}
	return out, moved, nil
}

// objects moves the S3 objects under prefix.
func (j *Job) objects(ctx context.Context, prefix string, c *Counts) error {
	keys, err := j.Blobs.List(ctx, prefix)
	if err != nil {
		return fmt.Errorf("rewrap: list %s: %w", prefix, err)
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		o, err := statestore.ParseKey(key)
		if err != nil {
			c.Other++
			fmt.Fprintf(j.Log, "s3:%s: not a key statecairn makes; left alone\n", key)
			continue
		}
		encCtx, _ := o.EncryptionContext()
		err = j.each(c, "s3:"+key, func() (result, error) {
			body, etag, err := j.Blobs.GetWithETag(ctx, key, maxObject)
			switch {
			case errors.Is(err, awsapi.ErrNotFound):
				return gone, nil
			case errors.Is(err, awsapi.ErrTooLarge):
				// Larger than statecairn stores: not one of its objects,
				// and not a reason to stop the run.
				return 0, &errSkip{"larger than a stored object"}
			case err != nil:
				return 0, err
			}
			out, res, err := j.move(ctx, body, encCtx)
			if err != nil || out == nil {
				return res, err
			}
			switch err := j.Blobs.PutIfMatch(ctx, key, out, etag); {
			case errors.Is(err, awsapi.ErrNotFound):
				return gone, nil // deleted meanwhile; not brought back
			case errors.Is(err, awsapi.ErrChanged):
				return changed, nil
			case err != nil:
				return 0, err
			}
			return moved, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// page is how many row IDs are read at a time.
const page = 500

// rows moves the envelopes of a database column. Row IDs are read a page
// at a time and each value is read and written on its own, so that no
// query stays open while KMS answers.
func (j *Job) rows(ctx context.Context, col column, c *Counts) error {
	// The table and column names come from columns, never from input.
	list := `SELECT t.id, w.organization_id, t.workspace_id FROM ` + col.table + ` t
JOIN workspaces w ON w.id = t.workspace_id
WHERE t.` + col.column + ` IS NOT NULL AND t.id > $1 ORDER BY t.id LIMIT $2`
	read := `SELECT ` + col.column + ` FROM ` + col.table + ` WHERE id = $1`
	write := `UPDATE ` + col.table + ` SET ` + col.column + ` = $1` + col.also + ` WHERE id = $2 AND ` + col.column + ` = $3`
	type row struct{ id, org, ws string }
	after := ""
	for {
		rs, err := j.DB.Query(ctx, list, after, page)
		if err != nil {
			return fmt.Errorf("rewrap: list %s: %w", col.place(), err)
		}
		var batch []row
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.id, &r.org, &r.ws); err != nil {
				rs.Close()
				return err
			}
			batch = append(batch, r)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return fmt.Errorf("rewrap: list %s: %w", col.place(), err)
		}
		for _, r := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			where := col.place() + ":" + r.id
			encCtx, err := envelope.Context{Org: r.org, Workspace: r.ws, Object: r.id, Kind: col.kind}.EncryptionContext()
			if err != nil {
				c.Failed++
				fmt.Fprintf(j.Log, "%s: invalid IDs; left alone\n", where)
				continue
			}
			err = j.each(c, where, func() (result, error) {
				var cur []byte
				if err := j.DB.QueryRow(ctx, read, r.id).Scan(&cur); errors.Is(err, pgx.ErrNoRows) {
					return gone, nil
				} else if err != nil {
					return 0, err
				}
				if cur == nil {
					return gone, nil
				}
				out, res, err := j.move(ctx, cur, encCtx)
				if err != nil || out == nil {
					return res, err
				}
				tag, err := j.DB.Exec(ctx, write, out, r.id, cur)
				if err != nil {
					return 0, err
				}
				if tag.RowsAffected() == 0 {
					return changed, nil
				}
				return moved, nil
			})
			if err != nil {
				return err
			}
		}
		if len(batch) < page {
			return nil
		}
		after = batch[len(batch)-1].id
	}
}

// audit records the start or the end of a run. The details hold the key
// ARNs and counts only.
func (j *Job) audit(ctx context.Context, action string, outcome audit.Outcome, r Report) error {
	details := map[string]any{"source": "job", "from": j.From, "to": j.To}
	if r != nil {
		details["counts"] = r
	}
	return audit.Record(ctx, j.DB, audit.Entry{PrincipalID: audit.System, Action: action,
		TargetType: "kms_key", TargetID: string(j.Key), Outcome: outcome, Details: details})
}

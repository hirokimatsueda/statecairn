package staterollback

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runstate"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	t      *testing.T
	admin  *pgx.Conn
	app    *pgxpool.Pool
	store  *statestore.Store
	s3     *fakeaws.S3
	kms    *fakeaws.KMS
	org    string
	ws     string
	run    string
	v1, v2 string
	worker *Worker
}

func state(serial int, resource string) []byte {
	return fmt.Appendf(nil, `{
  "version": 4,
  "terraform_version": "1.17.1",
  "serial": %d,
  "lineage": "l-1",
  "outputs": {},
  "resources": [{"mode": "managed", "type": "terraform_data", "name": %q, "instances": [{"attributes": {"serial": 99}}]}]
}`, serial, resource)
}

func jsonState(value string) []byte {
	return fmt.Appendf(nil, `{"format_version":"1.0","terraform_version":"1.17.1","values":{
  "outputs":{"name":{"sensitive":false,"value":%q,"type":"string"},"secret":{"sensitive":true,"value":"s-%s","type":"string"}},
  "root_module":{"resources":[{"mode":"managed"}]}}}`, value, value)
}

// newFixture makes a workspace with two versions written by a run (serials
// 1 and 2) and leaves it unlocked.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, admin: admin, app: app, s3: fakeaws.NewS3(), kms: fakeaws.NewKMS(), org: boot.OrganizationID}
	env, err := envelope.New(f.kms, fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	if f.store, err = statestore.New(f.s3, env); err != nil {
		t.Fatal(err)
	}
	f.ws, f.run = id.New("ws"), id.New("run")
	cv := id.New("cv")
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, f.ws, f.org, boot.ProjectID)
	f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, speculative, provisional, object_key, size_bytes, sha256, created_by)
VALUES ($1, $2, 'uploaded', false, false, 'k', 1, decode(repeat('00', 32), 'hex'), 'system')`, cv, f.ws)
	f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, holds_workspace, terraform_version, created_by)
VALUES ($1, $2, $3, 'applying', true, '1.17.1', 'system')`, f.run, f.ws, cv)
	f.lock()
	if f.v1, err = runstate.Write(ctx, app, f.store, f.run, state(1, "first"), jsonState("one")); err != nil {
		t.Fatal(err)
	}
	if f.v2, err = runstate.Write(ctx, app, f.store, f.run, state(2, "second"), jsonState("two")); err != nil {
		t.Fatal(err)
	}
	f.unlock()
	f.worker = &Worker{DB: app, Store: f.store}
	return f
}

func (f *fixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) lock() {
	f.sql(`UPDATE workspaces SET current_run_id = $2, locked_by_kind = 'run', locked_by_id = $2, locked_at = now() WHERE id = $1`, f.ws, f.run)
}

func (f *fixture) unlock() {
	f.sql(`UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL, locked_at = NULL WHERE id = $1`, f.ws)
}

func (f *fixture) request(target string) string {
	f.t.Helper()
	reqID, err := Request(context.Background(), f.app, f.ws, target, "bad apply")
	if err != nil {
		f.t.Fatal(err)
	}
	return reqID
}

func (f *fixture) next() {
	f.t.Helper()
	did, err := f.worker.Next(context.Background())
	if err != nil || !did {
		f.t.Fatalf("Next: %v, %v", did, err)
	}
}

func (f *fixture) result(reqID string) Result {
	f.t.Helper()
	r, err := Lookup(context.Background(), f.app, reqID)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) versions() int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM state_versions WHERE workspace_id = $1`, f.ws).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) object(svID string, k statestore.Kind) []byte {
	f.t.Helper()
	b, err := f.store.Get(context.Background(), statestore.Object{Org: f.org, Workspace: f.ws, ID: svID, Kind: k})
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func TestRollback(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	gen0, dec0 := f.kms.Calls()
	reqID := f.request(f.v1)
	if r := f.result(reqID); r.Status != Requested {
		t.Errorf("before the worker: %+v", r)
	}
	f.next()
	// Three objects opened and three sealed, counted
	// before the test opens anything itself.
	if gen, dec := f.kms.Calls(); gen-gen0 != 3 || dec-dec0 != 3 {
		t.Errorf("KMS: %d data keys, %d decryptions", gen-gen0, dec-dec0)
	}
	r := f.result(reqID)
	if r.Status != Succeeded || r.Serial != 3 || r.NewVersion == "" || r.Error != "" {
		t.Fatalf("result %+v", r)
	}
	sv := r.NewVersion

	// A new version, current, after the others, pointing at its source.
	var serial int64
	var lineage, createdBy, current string
	var rollbackOf *string
	var sum []byte
	var size int64
	var hasJSON bool
	var managed *int
	if err := f.admin.QueryRow(ctx, `SELECT sv.serial, sv.lineage, sv.created_by, sv.rollback_of, sv.md5, sv.state_size, sv.has_json_state, sv.managed_resources,
  w.current_state_version_id
FROM state_versions sv JOIN workspaces w ON w.id = sv.workspace_id WHERE sv.id = $1 AND sv.status = 'finalized'`, sv).
		Scan(&serial, &lineage, &createdBy, &rollbackOf, &sum, &size, &hasJSON, &managed, &current); err != nil {
		t.Fatal(err)
	}
	if serial != 3 || lineage != "l-1" || createdBy != "system" || rollbackOf == nil || *rollbackOf != f.v1 || !hasJSON ||
		managed == nil || *managed != 1 || current != sv {
		t.Errorf("version: serial %d lineage %q by %s rollback-of %v json %v managed %v current %s", serial, lineage, createdBy, rollbackOf, hasJSON, managed, current)
	}

	// The State is the first one with only the serial changed; the nested
	// "serial" stays.
	body := f.object(sv, statestore.State)
	want := bytes.Replace(state(1, "first"), []byte(`"serial": 1,`), []byte(`"serial": 3,`), 1)
	if !bytes.Equal(body, want) {
		t.Errorf("State:\n%s\nwant\n%s", body, want)
	}
	if s := md5.Sum(body); !bytes.Equal(sum, s[:]) || size != int64(len(body)) {
		t.Errorf("md5 or size of the record do not match the State")
	}
	if got := f.object(sv, statestore.JSONState); !bytes.Equal(got, jsonState("one")) {
		t.Errorf("JSON State: %s", got)
	}
	var sealed []byte
	if err := f.admin.QueryRow(ctx, `SELECT outputs_ciphertext FROM state_versions WHERE id = $1`, sv).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	values, err := f.store.OpenOutputs(ctx, f.org, f.ws, sv, sealed)
	if err != nil || !strings.Contains(string(values), `"s-one"`) || strings.Contains(string(values), "two") {
		t.Errorf("outputs %s, %v", values, err)
	}
	var outputs string
	if err := f.admin.QueryRow(ctx, `SELECT string_agg(name || ':' || sensitive || ':' || detailed_type::text, ' ' ORDER BY name)
FROM state_version_outputs WHERE state_version_id = $1`, sv).Scan(&outputs); err != nil || outputs != `name:false:"string" secret:true:"string"` {
		t.Errorf("output rows %q, %v", outputs, err)
	}
	for key, obj := range f.s3.Objects() {
		if bytes.Contains(obj, []byte("lineage")) || bytes.Contains(obj, []byte("s-one")) {
			t.Errorf("%s holds plaintext", key)
		}
	}

	// Audited with the reason, nothing from the State.
	rows, err := f.admin.Query(ctx, `SELECT action, outcome, details::text FROM audit_log WHERE action LIKE 'state_version.rollback%' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var log []string
	for rows.Next() {
		var action, outcome, details string
		if err := rows.Scan(&action, &outcome, &details); err != nil {
			t.Fatal(err)
		}
		log = append(log, action+" "+outcome)
		if !strings.Contains(details, "bad apply") || strings.Contains(details, "first") || strings.Contains(details, "s-one") {
			t.Errorf("%s details %s", action, details)
		}
	}
	if strings.Join(log, ",") != "state_version.rollback_request success,state_version.rollback success" {
		t.Errorf("audit log %q", log)
	}

	// The next write needs a serial above the rollback's, which the State
	// now leads a client to (CLI: read serial + 1).
	f.lock()
	if _, err := runstate.Write(ctx, f.app, f.store, f.run, state(3, "third"), jsonState("three")); !errors.Is(err, runstate.ErrSerial) {
		t.Errorf("serial 3 again: %v", err)
	}
	if _, err := runstate.Write(ctx, f.app, f.store, f.run, state(4, "fourth"), jsonState("four")); err != nil {
		t.Errorf("serial 4: %v", err)
	}
	f.unlock()

	// A rollback can be rolled back: to the version before it.
	reqID = f.request(f.v2)
	f.next()
	if r := f.result(reqID); r.Status != Succeeded || r.Serial != 5 {
		t.Errorf("second rollback %+v", r)
	}
	if did, err := f.worker.Next(ctx); did || err != nil {
		t.Errorf("Next with nothing waiting: %v, %v", did, err)
	}
}

func TestRequestRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	other := id.New("ws")
	var prj string
	if err := f.admin.QueryRow(ctx, `SELECT project_id FROM workspaces WHERE id = $1`, f.ws).Scan(&prj); err != nil {
		t.Fatal(err)
	}
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'other', '1.17.1')`, other, f.org, prj)
	discarded := id.New("sv")
	f.sql(`INSERT INTO state_versions (id, workspace_id, serial, md5, status, created_by) VALUES ($1, $2, 9, '\x00000000000000000000000000000000', 'discarded', 'system')`, discarded, f.ws)
	for _, tc := range []struct {
		ws, target, reason string
		want               error
	}{
		{"ws-unknown", f.v1, "x", ErrNoWorkspace},
		{other, f.v1, "x", ErrTarget},        // another workspace's version
		{f.ws, f.v2, "x", ErrTarget},         // the current version
		{f.ws, discarded, "x", ErrTarget},    // not finalized
		{f.ws, "sv-unknown", "x", ErrTarget}, // no such version
		{f.ws, f.v1, "", ErrReason},
		{f.ws, f.v1, strings.Repeat("あ", MaxReason+1), ErrReason},
	} {
		if _, err := Request(ctx, f.app, tc.ws, tc.target, tc.reason); !errors.Is(err, tc.want) {
			t.Errorf("%s %s %q: %v, want %v", tc.ws, tc.target, tc.reason, err, tc.want)
		}
	}
	if _, err := Request(ctx, f.app, f.ws, f.v1, strings.Repeat("あ", MaxReason)); err != nil {
		t.Errorf("longest reason: %v", err)
	}
	if _, err := Request(ctx, f.app, f.ws, f.v1, "again"); !errors.Is(err, ErrOpen) {
		t.Errorf("second open request: %v", err)
	}
	var n int
	if err := f.admin.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action = 'state_version.rollback_request'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d requests audited, %v", n, err)
	}
}

// failed checks that reqID failed with code and left no version and no new
// object behind.
func (f *fixture) failed(reqID, code string, objects int) {
	f.t.Helper()
	if r := f.result(reqID); r.Status != Failed || r.Error != code || r.NewVersion != "" {
		f.t.Errorf("result %+v, want failed with %s", r, code)
	}
	if n := f.versions(); n != 2 {
		f.t.Errorf("%d versions", n)
	}
	if n := len(f.s3.Objects()); n != objects {
		f.t.Errorf("%d objects, want %d", n, objects)
	}
	var current string
	if err := f.admin.QueryRow(context.Background(), `SELECT current_state_version_id FROM workspaces WHERE id = $1`, f.ws).Scan(&current); err != nil || current != f.v2 {
		f.t.Errorf("current %s, %v", current, err)
	}
	var audited int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'state_version.rollback' AND outcome = 'error' AND details->>'error' = $1`, code).Scan(&audited); err != nil || audited != 1 {
		f.t.Errorf("failure audited %d times, %v", audited, err)
	}
}

func TestRollbackFailures(t *testing.T) {
	t.Run("locked", func(t *testing.T) {
		f := newFixture(t)
		objects := len(f.s3.Objects())
		reqID := f.request(f.v1)
		f.lock()
		f.next()
		f.failed(reqID, CodeWorkspaceLocked, objects)
	})
	t.Run("locked before commit", func(t *testing.T) {
		f := newFixture(t)
		objects := len(f.s3.Objects())
		reqID := f.request(f.v1)
		f.worker.beforeCommit = f.lock
		f.next()
		f.failed(reqID, CodeWorkspaceLocked, objects)
	})
	t.Run("upload pending", func(t *testing.T) {
		f := newFixture(t)
		objects := len(f.s3.Objects())
		reqID := f.request(f.v1)
		f.sql(`INSERT INTO state_versions (id, workspace_id, serial, md5, created_by) VALUES ($1, $2, 3, '\x00000000000000000000000000000000', 'system')`, id.New("sv"), f.ws)
		f.next()
		if r := f.result(reqID); r.Status != Failed || r.Error != CodeUploadPending {
			t.Errorf("result %+v", r)
		}
		if n := len(f.s3.Objects()); n != objects {
			t.Errorf("%d objects", n)
		}
	})
	t.Run("written during the rollback", func(t *testing.T) {
		f := newFixture(t)
		objects := len(f.s3.Objects())
		reqID := f.request(f.v1)
		var written string
		f.worker.beforeCommit = func() {
			f.lock()
			var err error
			if written, err = runstate.Write(context.Background(), f.app, f.store, f.run, state(3, "third"), jsonState("three")); err != nil {
				t.Fatal(err)
			}
			f.unlock()
		}
		f.next()
		if r := f.result(reqID); r.Status != Failed || r.Error != CodeStateChanged {
			t.Errorf("result %+v", r)
		}
		// Only the concurrent write's objects were added.
		if n := len(f.s3.Objects()); n != objects+2 {
			t.Errorf("%d objects, want %d", n, objects+2)
		}
		var current string
		if err := f.admin.QueryRow(context.Background(), `SELECT current_state_version_id FROM workspaces WHERE id = $1`, f.ws).Scan(&current); err != nil || current != written {
			t.Errorf("current %s, %v", current, err)
		}
	})
	t.Run("record does not match", func(t *testing.T) {
		f := newFixture(t)
		objects := len(f.s3.Objects())
		f.sql(`UPDATE state_versions SET md5 = '\x00000000000000000000000000000000' WHERE id = $1`, f.v1)
		reqID := f.request(f.v1)
		f.next()
		f.failed(reqID, CodeTargetCorrupt, objects)
	})
	t.Run("older format", func(t *testing.T) {
		f := newFixture(t)
		old := id.New("sv")
		body := []byte(`{"version":3,"serial":1,"lineage":"l-1"}`)
		if err := f.store.Put(context.Background(), statestore.Object{Org: f.org, Workspace: f.ws, ID: old, Kind: statestore.State}, body); err != nil {
			t.Fatal(err)
		}
		sum := md5.Sum(body)
		f.sql(`INSERT INTO state_versions (id, workspace_id, serial, lineage, md5, status, state_size, created_by, finalized_at)
VALUES ($1, $2, 0, 'l-1', $3, 'finalized', $4, 'system', now())`, old, f.ws, sum[:], len(body))
		objects := len(f.s3.Objects())
		reqID := f.request(old)
		f.next()
		if r := f.result(reqID); r.Status != Failed || r.Error != CodeUnsupported {
			t.Errorf("result %+v", r)
		}
		if n := len(f.s3.Objects()); n != objects {
			t.Errorf("%d objects", n)
		}
	})
	t.Run("storage fails", func(t *testing.T) {
		f := newFixture(t)
		objects := len(f.s3.Objects())
		reqID := f.request(f.v1)
		f.s3.FailPuts(errors.New("unavailable"))
		f.next()
		f.failed(reqID, CodeInternal, objects)
	})
}

func TestExpire(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	waiting := f.request(f.v1)
	f.sql(`UPDATE state_rollback_requests SET requested_at = now() - interval '11 minutes' WHERE id = $1`, waiting)
	// A waiting request past its time is not taken.
	if did, err := f.worker.Next(ctx); did || err != nil {
		t.Errorf("Next took an old request: %v, %v", did, err)
	}
	if err := f.worker.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if r := f.result(waiting); r.Status != Expired {
		t.Errorf("waiting request %+v", r)
	}

	// A request left in processing (an API process stopped) fails after
	// ProcessingTTL, and the objects it may have written go.
	stuck := f.request(f.v1)
	newID := id.New("sv")
	f.sql(`UPDATE state_rollback_requests SET status = 'processing', started_at = now() - interval '6 minutes', new_version_id = $2, base_serial = 2 WHERE id = $1`, stuck, newID)
	if err := f.store.Put(ctx, statestore.Object{Org: f.org, Workspace: f.ws, ID: newID, Kind: statestore.State}, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	objects := len(f.s3.Objects())
	if err := f.worker.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if r := f.result(stuck); r.Status != Failed || r.Error != CodeInterrupted {
		t.Errorf("stuck request %+v", r)
	}
	if n := len(f.s3.Objects()); n != objects-1 {
		t.Errorf("%d objects, want %d", n, objects-1)
	}
	var audited string
	if err := f.admin.QueryRow(ctx, `SELECT string_agg(details->>'error', ',' ORDER BY id) FROM audit_log WHERE action = 'state_version.rollback' AND outcome = 'error'`).Scan(&audited); err != nil || audited != "expired,interrupted" {
		t.Errorf("audited %q, %v", audited, err)
	}
	// A request still in time stays.
	fresh := f.request(f.v1)
	if err := f.worker.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if r := f.result(fresh); r.Status != Requested {
		t.Errorf("fresh request %+v", r)
	}
}

func TestOneWorkerTakesARequest(t *testing.T) {
	f := newFixture(t)
	reqID := f.request(f.v1)
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for range 4 {
		w := &Worker{DB: f.app, Store: f.store}
		wg.Go(func() {
			did, err := w.Next(context.Background())
			if err != nil {
				t.Error(err)
			}
			if did {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if taken != 1 {
		t.Errorf("taken %d times", taken)
	}
	if r := f.result(reqID); r.Status != Succeeded {
		t.Errorf("result %+v", r)
	}
	if n := f.versions(); n != 3 {
		t.Errorf("%d versions", n)
	}
}

package stateadopt

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"slices"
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
	org    string
	ws     string
	run    string
	v1     string
	worker *Worker
}

func state(serial int) []byte {
	return fmt.Appendf(nil, `{"version": 4, "terraform_version": "1.17.1", "serial": %d, "lineage": "l-1", "outputs": {}, "resources": []}`, serial)
}

func jsonState(value string) []byte {
	return fmt.Appendf(nil, `{"format_version":"1.0","terraform_version":"1.17.1","values":{
  "outputs":{"name":{"sensitive":false,"value":%q,"type":"string"},"secret":{"sensitive":true,"value":"s-%s","type":"string"}},
  "root_module":{"resources":[{"mode":"managed"}]}}}`, value, value)
}

// newFixture makes a workspace with one version written by a run (serial
// 1), the one the restored database still has, and leaves it unlocked.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, admin: admin, app: app, org: boot.OrganizationID}
	if f.store, err = statestore.New(fakeaws.NewS3(), env); err != nil {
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
	if f.v1, err = runstate.Write(ctx, app, f.store, f.run, state(1), jsonState("one")); err != nil {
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

// lost stores the bodies of a version the restore lost: in S3 but not in
// the database. jsonDoc may be nil.
func (f *fixture) lost(body, jsonDoc []byte) string {
	f.t.Helper()
	sv := id.New("sv")
	ctx := context.Background()
	if err := f.store.Put(ctx, statestore.Object{Org: f.org, Workspace: f.ws, ID: sv, Kind: statestore.State}, body); err != nil {
		f.t.Fatal(err)
	}
	if jsonDoc != nil {
		if err := f.store.Put(ctx, statestore.Object{Org: f.org, Workspace: f.ws, ID: sv, Kind: statestore.JSONState}, jsonDoc); err != nil {
			f.t.Fatal(err)
		}
	}
	return sv
}

func (f *fixture) request(vs ...Version) string {
	f.t.Helper()
	reqID, err := Request(context.Background(), f.app, f.ws, vs, "restored the database")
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

func (f *fixture) current() string {
	f.t.Helper()
	var cur string
	if err := f.admin.QueryRow(context.Background(), `SELECT current_state_version_id FROM workspaces WHERE id = $1`, f.ws).Scan(&cur); err != nil {
		f.t.Fatal(err)
	}
	return cur
}

func (f *fixture) versions() int {
	f.t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM state_versions WHERE workspace_id = $1`, f.ws).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) audits(action string) []string {
	f.t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT outcome || ' ' || target_id || ' ' || coalesce(details->>'outputs', '-') || ' ' || coalesce(details->>'error', '-')
FROM audit_log WHERE action = $1 ORDER BY id`, action)
	if err != nil {
		f.t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func TestAdopt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	b2, b3 := state(2), state(3)
	v2, v3 := f.lost(b2, jsonState("two")), f.lost(b3, nil)
	reqID := f.request(Version{v2, 2}, Version{v3, 3})
	if r := f.result(reqID); r.Status != Requested {
		t.Fatalf("before the worker: %+v", r)
	}
	f.next()
	r := f.result(reqID)
	if r.Status != Succeeded || !slices.Equal(r.WithoutOutputs, []string{v3}) || r.Error != "" {
		t.Fatalf("result %+v", r)
	}
	if got := f.current(); got != v3 {
		t.Errorf("current %s, want %s", got, v3)
	}

	type row struct {
		serial    int64
		lineage   string
		md5       []byte
		size      int
		hasJSON   bool
		managed   *int
		createdBy string
		outputs   int
		sealed    []byte
	}
	read := func(sv string) row {
		t.Helper()
		var r row
		if err := f.admin.QueryRow(ctx, `SELECT serial, lineage, md5, state_size, has_json_state, managed_resources, created_by,
  (SELECT count(*) FROM state_version_outputs WHERE state_version_id = sv.id), outputs_ciphertext
FROM state_versions sv WHERE id = $1 AND status = 'finalized'`, sv).Scan(&r.serial, &r.lineage, &r.md5, &r.size, &r.hasJSON, &r.managed, &r.createdBy, &r.outputs, &r.sealed); err != nil {
			t.Fatal(err)
		}
		return r
	}
	sum2, sum3 := md5.Sum(b2), md5.Sum(b3)
	r2 := read(v2)
	if r2.serial != 2 || r2.lineage != "l-1" || !bytes.Equal(r2.md5, sum2[:]) || r2.size != len(b2) || !r2.hasJSON ||
		r2.managed == nil || *r2.managed != 1 || r2.createdBy != "system" || r2.outputs != 2 {
		t.Errorf("v2 %+v", r2)
	}
	if values, err := f.store.OpenOutputs(ctx, f.org, f.ws, v2, r2.sealed); err != nil || !bytes.Contains(values, []byte(`"two"`)) {
		t.Errorf("v2 outputs: %v", err)
	}
	r3 := read(v3)
	if r3.serial != 3 || !bytes.Equal(r3.md5, sum3[:]) || r3.hasJSON || r3.managed != nil || r3.outputs != 0 {
		t.Errorf("v3 %+v", r3)
	}
	if values, err := f.store.OpenOutputs(ctx, f.org, f.ws, v3, r3.sealed); err != nil || string(values) != "{}" {
		t.Errorf("v3 outputs: %q, %v", values, err)
	}
	if got, want := f.audits("state_version.adopt"), []string{"success " + v2 + " true -", "success " + v3 + " false -"}; !slices.Equal(got, want) {
		t.Errorf("audit %q, want %q", got, want)
	}
	if got := f.audits("state_version.adopt_request"); len(got) != 1 || got[0] != "success "+f.ws+" - -" {
		t.Errorf("audit of the request %q", got)
	}
	// The next version a run writes follows on.
	f.lock()
	if _, err := runstate.Write(ctx, f.app, f.store, f.run, state(3), jsonState("x")); !errors.Is(err, runstate.ErrSerial) {
		t.Errorf("serial 3 again: %v", err)
	}
	f.unlock()
	if did, err := f.worker.Next(ctx); did || err != nil {
		t.Errorf("Next with nothing left: %v, %v", did, err)
	}
}

func TestAdoptJSONStateWithoutOutputs(t *testing.T) {
	f := newFixture(t)
	v2 := f.lost(state(2), []byte(`{"format_version":"1.0","values":{"root_module":{}}}`))
	reqID := f.request(Version{v2, 2})
	f.next()
	if r := f.result(reqID); r.Status != Succeeded || len(r.WithoutOutputs) != 0 {
		t.Errorf("no outputs in the JSON State: %+v", r)
	}
	v3 := f.lost(state(3), []byte(`{"format_version":"1.0","values":{"outputs":{"bad name":{}}}}`))
	reqID = f.request(Version{v3, 3})
	f.next()
	if r := f.result(reqID); r.Status != Succeeded || !slices.Equal(r.WithoutOutputs, []string{v3}) {
		t.Errorf("outputs that cannot be read: %+v", r)
	}
}

func TestAdoptFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(f *fixture) []Version
		code    string
		version int // index into the versions, or -1
	}{
		{"body missing", func(f *fixture) []Version {
			return []Version{{f.lost(state(2), nil), 2}, {id.New("sv"), 3}}
		}, CodeBodyMissing, 1},
		{"serial mismatch", func(f *fixture) []Version {
			return []Version{{f.lost(state(2), nil), 2}, {f.lost(state(7), nil), 3}}
		}, CodeBodyMismatch, 1},
		{"not a State", func(f *fixture) []Version {
			return []Version{{f.lost([]byte("not json"), nil), 2}}
		}, CodeBodyMismatch, 0},
		{"locked after the request", func(f *fixture) []Version {
			vs := []Version{{f.lost(state(2), nil), 2}}
			f.request(vs...)
			f.lock()
			return nil
		}, CodeWorkspaceLocked, -1},
		{"upload pending", func(f *fixture) []Version {
			f.request(Version{f.lost(state(2), nil), 2})
			f.sql(`INSERT INTO state_versions (id, workspace_id, serial, md5, created_by) VALUES ($1, $2, 9, decode(repeat('00', 16), 'hex'), 'at-x')`, id.New("sv"), f.ws)
			return nil
		}, CodeUploadPending, -1},
		{"newer version meanwhile", func(f *fixture) []Version {
			f.request(Version{f.lost(state(2), nil), 2})
			f.lock()
			if _, err := runstate.Write(context.Background(), f.app, f.store, f.run, state(2), jsonState("x")); err != nil {
				f.t.Fatal(err)
			}
			f.unlock()
			return nil
		}, CodeStateChanged, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			before := f.versions()
			vs := tc.prepare(f)
			var reqID string
			if vs != nil {
				reqID = f.request(vs...)
			} else if err := f.admin.QueryRow(context.Background(), `SELECT id FROM state_adopt_requests`).Scan(&reqID); err != nil {
				t.Fatal(err)
			}
			before = max(before, f.versions())
			f.next()
			r := f.result(reqID)
			wantVersion := ""
			if tc.version >= 0 {
				wantVersion = vs[tc.version].ID
			}
			if r.Status != Failed || r.Error != tc.code || r.ErrorVersion != wantVersion {
				t.Errorf("result %+v, want %s on %q", r, tc.code, wantVersion)
			}
			if n := f.versions(); n != before {
				t.Errorf("%d versions, want %d: nothing is registered", n, before)
			}
			if got := f.audits("state_version.adopt"); len(got) != 1 || got[0] != "error "+f.ws+" - "+tc.code {
				t.Errorf("audit %q", got)
			}
		})
	}
}

func TestAdoptStateChangedBeforeCommit(t *testing.T) {
	f := newFixture(t)
	reqID := f.request(Version{f.lost(state(2), nil), 2})
	f.worker.beforeCommit = func() {
		f.lock()
		if _, err := runstate.Write(context.Background(), f.app, f.store, f.run, state(5), jsonState("x")); err != nil {
			t.Fatal(err)
		}
		f.unlock()
	}
	f.next()
	if r := f.result(reqID); r.Status != Failed || r.Error != CodeStateChanged {
		t.Errorf("result %+v", r)
	}
	if n := f.versions(); n != 2 {
		t.Errorf("%d versions, want 2", n)
	}
}

func TestRequestRefused(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	v2 := f.lost(state(2), nil)
	for _, tc := range []struct {
		name   string
		ws     string
		vs     []Version
		reason string
		want   error
	}{
		{"no reason", f.ws, []Version{{v2, 2}}, "", ErrReason},
		{"no versions", f.ws, nil, "r", ErrVersions},
		{"too many", f.ws, make([]Version, MaxVersions+1), "r", ErrVersions},
		{"serials not growing", f.ws, []Version{{v2, 3}, {id.New("sv"), 3}}, "r", ErrVersions},
		{"not a version ID", f.ws, []Version{{"ws-0123456789abcdef", 2}}, "r", ErrVersions},
		{"known version", f.ws, []Version{{f.v1, 2}}, "r", ErrVersions},
		{"serial not above", f.ws, []Version{{v2, 1}}, "r", ErrVersions},
		{"no workspace", id.New("ws"), []Version{{v2, 2}}, "r", ErrNoWorkspace},
	} {
		if _, err := Request(ctx, f.app, tc.ws, tc.vs, tc.reason); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
	}
	f.lock()
	if _, err := Request(ctx, f.app, f.ws, []Version{{v2, 2}}, "r"); !errors.Is(err, ErrLocked) {
		t.Errorf("locked: %v", err)
	}
	f.unlock()
	f.request(Version{v2, 2})
	if _, err := Request(ctx, f.app, f.ws, []Version{{v2, 2}}, "r"); !errors.Is(err, ErrOpen) {
		t.Errorf("second request: %v", err)
	}
}

func TestExpire(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	waiting := f.request(Version{f.lost(state(2), nil), 2})
	f.sql(`UPDATE state_adopt_requests SET requested_at = now() - interval '11 minutes' WHERE id = $1`, waiting)
	// Too old to be taken.
	if did, err := f.worker.Next(ctx); did || err != nil {
		t.Errorf("Next took an old request: %v, %v", did, err)
	}
	if err := f.worker.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if r := f.result(waiting); r.Status != Expired {
		t.Errorf("waiting: %+v", r)
	}
	stuck := f.request(Version{f.lost(state(2), nil), 2})
	f.sql(`UPDATE state_adopt_requests SET status = 'processing', started_at = now() - interval '16 minutes', base_serial = 1 WHERE id = $1`, stuck)
	if err := f.worker.Expire(ctx); err != nil {
		t.Fatal(err)
	}
	if r := f.result(stuck); r.Status != Failed || r.Error != CodeInterrupted {
		t.Errorf("stuck: %+v", r)
	}
	if got := f.audits("state_version.adopt"); !slices.Equal(got, []string{"error " + f.ws + " - expired", "error " + f.ws + " - interrupted"}) {
		t.Errorf("audit %q", got)
	}
}

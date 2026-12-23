package runstate

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	t     *testing.T
	admin *pgx.Conn
	app   *pgxpool.Pool
	store *statestore.Store
	s3    *fakeaws.S3
	kms   *fakeaws.KMS
	org   string
	ws    string
	run   string
}

// newFixture makes a workspace with a run in applying that holds its lock.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(context.Background(), app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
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
	f.sql(`UPDATE workspaces SET current_run_id = $2, locked_by_kind = 'run', locked_by_id = $2, locked_at = now() WHERE id = $1`, f.ws, f.run)
	return f
}

func (f *fixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func state(serial int) []byte {
	return fmt.Appendf(nil, `{"version":4,"terraform_version":"1.17.1","serial":%d,"lineage":"l-1","outputs":{},"resources":[]}`, serial)
}

const jsonState = `{"format_version":"1.0","terraform_version":"1.17.1","values":{
  "outputs":{"b":{"sensitive":true,"value":"secret","type":"string"},"a":{"sensitive":false,"value":"one","type":"string"}},
  "root_module":{"resources":[{"mode":"managed"},{"mode":"data"}],"child_modules":[{"resources":[{"mode":"managed"}]}]}}}`

func TestWrite(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	body := state(3)
	svID, err := Write(ctx, f.app, f.store, f.run, body, []byte(jsonState))
	if err != nil {
		t.Fatal(err)
	}

	var serial int64
	var lineage, status, runID, createdBy string
	var sum []byte
	var size int64
	var hasJSON bool
	var managed *int
	var current string
	if err := f.admin.QueryRow(ctx, `SELECT sv.serial, sv.lineage, sv.status, sv.run_id, sv.created_by, sv.md5, sv.state_size, sv.has_json_state, sv.managed_resources, w.current_state_version_id
FROM state_versions sv JOIN workspaces w ON w.id = sv.workspace_id WHERE sv.id = $1`, svID).
		Scan(&serial, &lineage, &status, &runID, &createdBy, &sum, &size, &hasJSON, &managed, &current); err != nil {
		t.Fatal(err)
	}
	want := md5.Sum(body)
	if serial != 3 || lineage != "l-1" || status != "finalized" || runID != f.run || createdBy != "system" || !bytes.Equal(sum, want[:]) ||
		size != int64(len(body)) || !hasJSON || managed == nil || *managed != 2 || current != svID {
		t.Errorf("version: serial %d lineage %q status %s run %s by %s size %d json %v managed %v current %s",
			serial, lineage, status, runID, createdBy, size, hasJSON, managed, current)
	}

	// The bodies are stored sealed and open as this version's.
	for _, k := range []statestore.Kind{statestore.State, statestore.JSONState} {
		got, err := f.store.Get(ctx, statestore.Object{Org: f.org, Workspace: f.ws, ID: svID, Kind: k})
		if err != nil {
			t.Fatal(err)
		}
		if k == statestore.State && !bytes.Equal(got, body) {
			t.Errorf("state = %s", got)
		}
	}
	for key, obj := range f.s3.Objects() {
		if bytes.Contains(obj, []byte("lineage")) || bytes.Contains(obj, []byte("secret")) {
			t.Errorf("%s holds plaintext", key)
		}
	}
	// Three data keys, as for a version from the CLI.
	if gen, _ := f.kms.Calls(); gen != 3 {
		t.Errorf("GenerateDataKey called %d times", gen)
	}

	// The outputs are rows, their values one envelope.
	rows, err := f.admin.Query(ctx, `SELECT name, sensitive FROM state_version_outputs WHERE state_version_id = $1 ORDER BY name`, svID)
	if err != nil {
		t.Fatal(err)
	}
	var names string
	for rows.Next() {
		var name string
		var sensitive bool
		if err := rows.Scan(&name, &sensitive); err != nil {
			t.Fatal(err)
		}
		names += fmt.Sprintf("%s:%v ", name, sensitive)
	}
	if names != "a:false b:true " {
		t.Errorf("outputs = %q", names)
	}
	var sealed []byte
	if err := f.admin.QueryRow(ctx, `SELECT outputs_ciphertext FROM state_versions WHERE id = $1`, svID).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if values, err := f.store.OpenOutputs(ctx, f.org, f.ws, svID, sealed); err != nil || string(values) != `{"a":"one","b":"secret"}` {
		t.Errorf("output values = %s, %v", values, err)
	}

	var principal, target string
	if err := f.admin.QueryRow(ctx, `SELECT principal_id, details->>'run_id' FROM audit_log WHERE action = 'state_version.create' AND target_id = $1`, svID).Scan(&principal, &target); err != nil || principal != "system" || target != f.run {
		t.Errorf("audit: %s %s %v", principal, target, err)
	}

	// The next write needs a greater serial.
	if _, err := Write(ctx, f.app, f.store, f.run, state(3), []byte(jsonState)); !errors.Is(err, ErrSerial) {
		t.Errorf("same serial: %v", err)
	}
	if _, err := Write(ctx, f.app, f.store, f.run, state(4), []byte(`{"format_version":"1.0"}`)); err != nil {
		t.Errorf("a State without values: %v", err)
	}
}

func TestWriteRefused(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	cases := map[string]struct {
		setup     string
		state     []byte
		jsonState string
		want      error
	}{
		"not applying":     {setup: `UPDATE runs SET status = 'planning' WHERE id = $1`, state: state(1), jsonState: jsonState, want: ErrNotApplying},
		"lock held by you": {setup: `UPDATE workspaces SET locked_by_kind = 'principal' WHERE locked_by_id = $1`, state: state(1), jsonState: jsonState, want: ErrNotApplying},
		"no serial":        {state: []byte(`{"version":4}`), jsonState: jsonState, want: ErrInvalid},
		"not JSON":         {state: []byte(`x`), jsonState: jsonState, want: ErrInvalid},
		"bad JSON state":   {state: state(1), jsonState: `x`, want: ErrInvalid},
		"bad outputs":      {state: state(1), jsonState: `{"values":{"outputs":{"a":{"value":1}}}}`, want: ErrInvalid},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if c.setup != "" {
				f.sql(c.setup, f.run)
			}
			t.Cleanup(func() {
				f.sql(`UPDATE runs SET status = 'applying' WHERE id = $1`, f.run)
				f.sql(`UPDATE workspaces SET locked_by_kind = 'run' WHERE id = $1`, f.ws)
			})
			if _, err := Write(ctx, f.app, f.store, f.run, c.state, []byte(c.jsonState)); !errors.Is(err, c.want) {
				t.Errorf("err = %v, want %v", err, c.want)
			}
		})
	}
	var n int
	if err := f.admin.QueryRow(ctx, `SELECT count(*) FROM state_versions`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d state versions, %v", n, err)
	}
	if len(f.s3.Objects()) != 0 {
		t.Errorf("objects left: %d", len(f.s3.Objects()))
	}
}

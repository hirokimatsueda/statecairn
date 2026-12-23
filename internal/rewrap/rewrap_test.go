package rewrap

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runvars"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/hirokimatsueda/statecairn/internal/wsvars"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	t       *testing.T
	admin   *pgx.Conn
	app     *pgxpool.Pool
	kms     *fakeaws.KMS
	s3      *fakeaws.S3
	store   *statestore.Store
	secrets *envelope.Envelope
	org, ws string
	run     string
	log     bytes.Buffer
}

// newFixture makes a workspace with a run; data sealed by the fixture
// goes under fakeaws.KeyARN until the test moves the aliases.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(context.Background(), app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, admin: admin, app: app, kms: fakeaws.NewKMS(), s3: fakeaws.NewS3(), org: boot.OrganizationID}
	env, err := envelope.New(f.kms, fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	if f.store, err = statestore.New(f.s3, env); err != nil {
		t.Fatal(err)
	}
	if f.secrets, err = envelope.New(f.kms, fakeaws.SecretsAliasARN); err != nil {
		t.Fatal(err)
	}
	f.ws, f.run = id.New("ws"), id.New("run")
	cv := id.New("cv")
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, f.ws, f.org, boot.ProjectID)
	f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, speculative, provisional, object_key, size_bytes, sha256, created_by)
VALUES ($1, $2, 'uploaded', false, false, 'k', 1, decode(repeat('00', 32), 'hex'), 'system')`, cv, f.ws)
	f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by)
VALUES ($1, $2, $3, 'planned', '1.17.1', 'system')`, f.run, f.ws, cv)
	return f
}

func (f *fixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) job(key Key, dryRun bool) *Job {
	j := &Job{Key: key, From: fakeaws.KeyARN, To: fakeaws.NewKeyARN, DryRun: dryRun, DB: f.app, KMS: f.kms, Log: &f.log}
	if key == State {
		j.Blobs = f.s3
	}
	return j
}

func (f *fixture) runJob(j *Job) Report {
	f.t.Helper()
	r, err := j.Run(context.Background())
	if err != nil {
		f.t.Fatalf("Run: %v (log: %s)", err, f.log.String())
	}
	return r
}

// put stores an object and returns it.
func (f *fixture) put(kind statestore.Kind, body string) statestore.Object {
	f.t.Helper()
	prefix := map[statestore.Kind]string{statestore.State: "sv", statestore.JSONState: "sv", statestore.Config: "cv", statestore.PlanFile: "plan", statestore.PlanJSON: "plan"}[kind]
	o := statestore.Object{Org: f.org, Workspace: f.ws, ID: id.New(prefix), Kind: kind}
	if err := f.store.Put(context.Background(), o, []byte(body)); err != nil {
		f.t.Fatal(err)
	}
	return o
}

// stateVersion adds a state version with sealed outputs and returns its ID.
func (f *fixture) stateVersion(serial int, outputs string) string {
	f.t.Helper()
	sv := id.New("sv")
	sealed, err := f.store.SealOutputs(context.Background(), f.org, f.ws, sv, []byte(outputs))
	if err != nil {
		f.t.Fatal(err)
	}
	f.sql(`INSERT INTO state_versions (id, workspace_id, serial, md5, status, created_by, outputs_ciphertext) VALUES ($1, $2, $3, '\x00000000000000000000000000000000', 'discarded', 'system', $4)`, sv, f.ws, serial, sealed)
	return sv
}

func (f *fixture) headerKey(b []byte) string {
	f.t.Helper()
	arn, _, err := envelope.Header(b)
	if err != nil {
		f.t.Fatal(err)
	}
	return arn
}

func (f *fixture) auditEntries() (actions []string, outcomes []string) {
	f.t.Helper()
	rows, err := f.admin.Query(context.Background(), `SELECT action, outcome FROM audit_log WHERE action LIKE 'kms.rewrap%' ORDER BY id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a, o string
		if err := rows.Scan(&a, &o); err != nil {
			f.t.Fatal(err)
		}
		actions, outcomes = append(actions, a), append(outcomes, o)
	}
	return actions, outcomes
}

func want(t *testing.T, r Report, place string, c Counts) {
	t.Helper()
	got := r[place]
	if got == nil || *got != c {
		t.Errorf("%s = %+v, want %+v", place, got, c)
	}
}

// The state key: every S3 object and the outputs move, nothing is
// decrypted, and once the old key is disabled everything still opens.
func TestState(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	objs := []statestore.Object{
		f.put(statestore.State, "state"), f.put(statestore.JSONState, "json"), f.put(statestore.Config, "config"),
		f.put(statestore.PlanFile, "plan"), f.put(statestore.PlanJSON, "plan-json"),
	}
	sv := f.stateVersion(1, `{"a":1}`)
	// A key statecairn does not make is left alone.
	if err := f.s3.Put(ctx, "state/stray.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	// After the alias moved, new data is under the new key already.
	f.kms.UseKey(fakeaws.NewKeyARN)
	objs = append(objs, f.put(statestore.State, "fresh"))
	f.stateVersion(2, `{"b":2}`)

	before := f.s3.Objects()
	r := f.runJob(f.job(State, true))
	want(t, r, "s3:state/", Counts{Moved: 2, New: 1, Other: 1})
	want(t, r, "s3:config/", Counts{Moved: 1})
	want(t, r, "s3:plan/", Counts{Moved: 2})
	want(t, r, "db:state_versions.outputs_ciphertext", Counts{Moved: 1, New: 1})
	if r.Left() != 6 || f.kms.ReEncryptCalls() != 0 {
		t.Errorf("dry run: left %d, ReEncrypt calls %d", r.Left(), f.kms.ReEncryptCalls())
	}
	for k, v := range f.s3.Objects() {
		if !bytes.Equal(v, before[k]) {
			t.Errorf("dry run changed %s", k)
		}
	}
	if a, _ := f.auditEntries(); len(a) != 0 {
		t.Errorf("dry run recorded %q", a)
	}

	_, decrypts := f.kms.Calls()
	r = f.runJob(f.job(State, false))
	want(t, r, "s3:state/", Counts{Moved: 2, New: 1, Other: 1})
	want(t, r, "db:state_versions.outputs_ciphertext", Counts{Moved: 1, New: 1})
	if _, d := f.kms.Calls(); d != decrypts {
		t.Errorf("the job decrypted %d times", d-decrypts)
	}
	if !strings.Contains(f.log.String(), "s3:state/stray.txt: not a key statecairn makes") {
		t.Errorf("log: %s", f.log.String())
	}
	a, o := f.auditEntries()
	if strings.Join(a, ",") != "kms.rewrap_started,kms.rewrap_finished" || strings.Join(o, ",") != "success,success" {
		t.Errorf("audit = %q %q", a, o)
	}

	f.kms.Disable(fakeaws.KeyARN)
	for _, o := range objs {
		if _, err := f.store.Get(ctx, o); err != nil {
			t.Errorf("%s after disabling the old key: %v", o.Kind, err)
		}
	}
	var sealed []byte
	if err := f.admin.QueryRow(ctx, `SELECT outputs_ciphertext FROM state_versions WHERE id = $1`, sv).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if got, err := f.store.OpenOutputs(ctx, f.org, f.ws, sv, sealed); err != nil || string(got) != `{"a":1}` {
		t.Errorf("outputs = %q, %v", got, err)
	}

	// Nothing is left, and running again changes nothing.
	calls := f.kms.ReEncryptCalls()
	if r = f.runJob(f.job(State, true)); r.Left() != 0 {
		t.Errorf("left after the run: %d", r.Left())
	}
	r = f.runJob(f.job(State, false))
	want(t, r, "s3:state/", Counts{New: 3, Other: 1})
	if f.kms.ReEncryptCalls() != calls {
		t.Error("a second run re-encrypted again")
	}
}

// The secrets key: workspace variables and the variables and environment
// of runs move.
func TestSecrets(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	varID := id.New("var")
	value, err := wsvars.Seal(ctx, f.secrets, f.org, f.ws, varID, "hunter2")
	if err != nil {
		t.Fatal(err)
	}
	f.sql(`INSERT INTO variables (id, workspace_id, key, category, value_ciphertext) VALUES ($1, $2, 'k', 'terraform', $3)`, varID, f.ws, value)
	vars := []runvars.Var{{Key: "a", Value: "1"}}
	sealedVars, err := runvars.Seal(ctx, f.secrets, f.org, f.ws, f.run, vars)
	if err != nil {
		t.Fatal(err)
	}
	sealedEnv, err := runvars.SealEnv(ctx, f.secrets, f.org, f.ws, f.run, vars)
	if err != nil {
		t.Fatal(err)
	}
	f.sql(`UPDATE runs SET variables_ciphertext = $2, env_ciphertext = $3, env_recorded = true WHERE id = $1`, f.run, sealedVars, sealedEnv)
	// A run with no variables has nothing to move.
	f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by)
SELECT $2, workspace_id, configuration_version_id, 'planned', '1.17.1', 'system' FROM runs WHERE id = $1`, f.run, id.New("run"))

	r := f.runJob(f.job(Secrets, false))
	for _, p := range []string{"db:variables.value_ciphertext", "db:runs.variables_ciphertext", "db:runs.env_ciphertext"} {
		want(t, r, p, Counts{Moved: 1})
	}
	if _, ok := r["s3:state/"]; ok {
		t.Error("the secrets key listed the bucket")
	}
	// The variable's version is raised, so that an update that read the
	// old envelope fails instead of writing it back.
	var version int
	if err := f.admin.QueryRow(ctx, `SELECT version FROM variables WHERE id = $1`, varID).Scan(&version); err != nil || version != 2 {
		t.Errorf("variable version = %d, %v", version, err)
	}

	f.kms.Disable(fakeaws.KeyARN)
	if err := f.admin.QueryRow(ctx, `SELECT value_ciphertext FROM variables WHERE id = $1`, varID).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if got, err := wsvars.Open(ctx, f.secrets, f.org, f.ws, varID, value); err != nil || got != "hunter2" {
		t.Errorf("variable = %q, %v", got, err)
	}
	if err := f.admin.QueryRow(ctx, `SELECT variables_ciphertext, env_ciphertext FROM runs WHERE id = $1`, f.run).Scan(&sealedVars, &sealedEnv); err != nil {
		t.Fatal(err)
	}
	if got, err := runvars.Open(ctx, f.secrets, f.org, f.ws, f.run, sealedVars); err != nil || len(got) != 1 {
		t.Errorf("run variables = %v, %v", got, err)
	}
	if got, err := runvars.OpenEnv(ctx, f.secrets, f.org, f.ws, f.run, sealedEnv); err != nil || len(got) != 1 {
		t.Errorf("run environment = %v, %v", got, err)
	}
}

// An S3 object replaced while the job moves it is read again; one deleted
// meanwhile stays deleted.
func TestS3Races(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	replaced := f.put(statestore.State, "old")
	deleted := f.put(statestore.Config, "config")
	replacedKey, _ := replaced.Key()
	deletedKey, _ := deleted.Key()
	f.kms.UseKey(fakeaws.NewKeyARN)
	var once sync.Map
	f.s3.BeforeConditionalPut(func(key string) {
		if _, done := once.LoadOrStore(key, true); done {
			return
		}
		switch key {
		case replacedKey: // the API writes a new State under the new key
			if err := f.store.Put(ctx, replaced, []byte("new")); err != nil {
				t.Error(err)
			}
		case deletedKey: // the API deletes the configuration version
			if err := f.store.Delete(ctx, deleted); err != nil {
				t.Error(err)
			}
		}
	})
	r := f.runJob(f.job(State, false))
	want(t, r, "s3:state/", Counts{New: 1})
	want(t, r, "s3:config/", Counts{Gone: 1})
	if got, err := f.store.Get(ctx, replaced); err != nil || string(got) != "new" {
		t.Errorf("replaced object = %q, %v", got, err)
	}
	if _, ok := f.s3.Objects()[deletedKey]; ok {
		t.Error("a deleted object was brought back")
	}
}

// racingDB changes a value right before the job's first conditional
// UPDATE, as the API might.
type racingDB struct {
	db.Querier
	once   sync.Once
	before func()
}

func (d *racingDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.HasPrefix(sql, "UPDATE") {
		d.once.Do(d.before)
	}
	return d.Querier.Exec(ctx, sql, args...)
}

// A database value changed while the job moves it is read again.
func TestDBRace(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	sv := f.stateVersion(1, `{"a":1}`)
	j := f.job(State, false)
	j.DB = &racingDB{Querier: f.app, before: func() {
		// Rewritten under the old key still, as while the alias change
		// spreads.
		sealed, err := f.store.SealOutputs(ctx, f.org, f.ws, sv, []byte(`{"a":2}`))
		if err != nil {
			t.Error(err)
		}
		f.sql(`UPDATE state_versions SET outputs_ciphertext = $2 WHERE id = $1`, sv, sealed)
	}}
	r := f.runJob(j)
	want(t, r, "db:state_versions.outputs_ciphertext", Counts{Moved: 1})
	var sealed []byte
	if err := f.admin.QueryRow(ctx, `SELECT outputs_ciphertext FROM state_versions WHERE id = $1`, sv).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if f.headerKey(sealed) != fakeaws.NewKeyARN {
		t.Error("the value written meanwhile was not moved")
	}
	if got, err := f.store.OpenOutputs(ctx, f.org, f.ws, sv, sealed); err != nil || string(got) != `{"a":2}` {
		t.Errorf("outputs = %q, %v: the value written meanwhile was lost", got, err)
	}
}

// What cannot be moved is listed and counted; the run goes on, and the
// audit log records an error.
func TestFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	o := statestore.Object{Org: f.org, Workspace: f.ws, ID: id.New("sv"), Kind: statestore.State}
	key, _ := o.Key()
	if err := f.s3.Put(ctx, key, []byte("not an envelope")); err != nil {
		t.Fatal(err)
	}
	// An envelope copied to another object's key: KMS refuses the context.
	good := f.put(statestore.State, "state")
	goodKey, _ := good.Key()
	moved := statestore.Object{Org: f.org, Workspace: f.ws, ID: id.New("sv"), Kind: statestore.State}
	movedKey, _ := moved.Key()
	f.s3.Put(ctx, movedKey, f.s3.Objects()[goodKey])
	// An object larger than any statecairn stores does not stop the run;
	// the limit is lowered so that the test stays small.
	big := statestore.Object{Org: f.org, Workspace: f.ws, ID: id.New("cv"), Kind: statestore.Config}
	bigKey, _ := big.Key()
	f.s3.Put(ctx, bigKey, make([]byte, 1<<20))
	defer func(max int64) { maxObject = max }(maxObject)
	maxObject = 1 << 19

	r, err := f.job(State, false).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want(t, r, "s3:state/", Counts{Moved: 1, Failed: 2})
	want(t, r, "s3:config/", Counts{Failed: 1})
	for _, line := range []string{"s3:" + key + ": not an envelope", "s3:" + movedKey + ": KMS refused its data key (InvalidCiphertextException)", "s3:" + bigKey + ": larger than a stored object"} {
		if !strings.Contains(f.log.String(), line) {
			t.Errorf("log lacks %q: %s", line, f.log.String())
		}
	}
	if _, o := f.auditEntries(); strings.Join(o, ",") != "success,error" {
		t.Errorf("audit outcomes = %q", o)
	}
}

// A KMS error other than a refused data key stops the run; the end is
// still recorded.
func TestStopsOnKMSError(t *testing.T) {
	f := newFixture(t)
	f.put(statestore.State, "state")
	f.kms.Disable(fakeaws.NewKeyARN)
	if _, err := f.job(State, false).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "DisabledException") {
		t.Fatalf("err = %v", err)
	}
	if a, o := f.auditEntries(); len(a) != 2 || o[1] != string(audit.Error) {
		t.Errorf("audit = %q %q", a, o)
	}
}

func TestRefusesBadJobs(t *testing.T) {
	f := newFixture(t)
	for name, j := range map[string]*Job{
		"same key":     {Key: State, From: fakeaws.KeyARN, To: fakeaws.KeyARN},
		"alias":        {Key: State, From: fakeaws.AliasARN, To: fakeaws.NewKeyARN},
		"other Region": {Key: State, From: fakeaws.KeyARN, To: strings.Replace(fakeaws.NewKeyARN, "ap-northeast-1", "us-east-1", 1)},
		"unknown key":  {Key: "token", From: fakeaws.KeyARN, To: fakeaws.NewKeyARN},
		"no bucket":    {Key: State, From: fakeaws.KeyARN, To: fakeaws.NewKeyARN},
	} {
		j.DB, j.KMS, j.Log = f.app, f.kms, &f.log
		if _, err := j.Run(context.Background()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if a, _ := f.auditEntries(); len(a) != 0 {
		t.Errorf("refused jobs recorded %q", a)
	}
}

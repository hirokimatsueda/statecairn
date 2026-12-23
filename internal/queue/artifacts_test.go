package queue

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
)

// A runner that stops reporting fails its run after HeartbeatTimeout; a
// heartbeat keeps it going.
func TestHeartbeatLost(t *testing.T) {
	f := newFixture(t, Config{HeartbeatTimeout: 2 * time.Minute})
	quiet, beating := f.run(f.workspace(), holding), f.run(f.workspace(), holding)
	f.dispatch()
	f.age(quiet, 3*time.Minute)
	f.age(beating, 3*time.Minute)
	f.sql(`UPDATE runs SET last_heartbeat_at = now() WHERE id = $1`, beating)
	f.reconcile()
	f.want(quiet, "errored")
	f.want(beating, "planning")
	if r := f.reason(quiet); r != "heartbeat_lost" {
		t.Errorf("reason %q", r)
	}
	// Without a timeout nothing is failed for silence.
	g := newFixture(t, Config{})
	run := g.run(g.workspace(), holding)
	g.dispatch()
	g.age(run, time.Hour/2)
	g.reconcile()
	g.want(run, "planning")
}

// The plan file and JSON plan of a run that ended are deleted; those of a
// run that may still apply are kept.
func TestDeleteArtifacts(t *testing.T) {
	s3 := fakeaws.NewS3()
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	store, err := statestore.New(s3, env)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, Config{Artifacts: store, LogRetention: time.Hour})
	ctx := context.Background()
	stored := func(runID string) {
		t.Helper()
		var planID, org, ws string
		if err := f.admin.QueryRow(ctx, `SELECT p.id, w.organization_id, r.workspace_id FROM plans p JOIN runs r ON r.id = p.run_id JOIN workspaces w ON w.id = r.workspace_id WHERE r.id = $1`, runID).
			Scan(&planID, &org, &ws); err != nil {
			t.Fatal(err)
		}
		for _, k := range []statestore.Kind{statestore.PlanFile, statestore.PlanJSON} {
			if err := store.Put(ctx, statestore.Object{Org: org, Workspace: ws, ID: planID, Kind: k}, []byte("artifact")); err != nil {
				t.Fatal(err)
			}
		}
		f.sql(`UPDATE plans SET has_plan_file = true, has_plan_json = true WHERE id = $1`, planID)
	}
	ended := f.planned(f.workspace(), holding)
	waiting := f.planned(f.workspace(), holding)
	stored(ended)
	stored(waiting)
	f.sql(`UPDATE runs SET status = 'discarded', holds_workspace = false, finished_at = now() WHERE id = $1`, ended)

	// In maintenance mode nothing is deleted.
	f.sql(`UPDATE maintenance SET enabled = true, reason = 'x', since = now()`)
	f.reconcile()
	if n := len(s3.Objects()); n != 4 {
		t.Errorf("in maintenance: %d objects left, want 4", n)
	}
	f.sql(`UPDATE maintenance SET enabled = false, reason = NULL, since = NULL`)
	f.reconcile()

	flags := func(runID string) (file, doc bool) {
		t.Helper()
		if err := f.admin.QueryRow(ctx, `SELECT has_plan_file, has_plan_json FROM plans WHERE run_id = $1`, runID).Scan(&file, &doc); err != nil {
			t.Fatal(err)
		}
		return file, doc
	}
	if file, doc := flags(ended); file || doc {
		t.Errorf("ended run: plan file %v, JSON plan %v", file, doc)
	}
	if file, doc := flags(waiting); !file || !doc {
		t.Errorf("waiting run: plan file %v, JSON plan %v", file, doc)
	}
	if n := len(s3.Objects()); n != 2 {
		t.Errorf("%d objects left, want 2", n)
	}
}

// Old configuration versions whose runs have all ended are archived and
// their archives deleted; recent ones, ones a run may still use (a saved
// plan included) and the newest of a workspace are kept.
func TestArchiveConfigs(t *testing.T) {
	s3 := fakeaws.NewS3()
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	store, err := statestore.New(s3, env)
	if err != nil {
		t.Fatal(err)
	}
	// Applied versions are not kept here; TestArchiveKeepsApplied covers them.
	f := newFixture(t, Config{Artifacts: store, ConfigRetention: 30 * 24 * time.Hour, KeepApplied: -1})
	ctx := context.Background()
	// cv stores an uploaded version of ws made age ago.
	cv := func(ws string, age time.Duration) string {
		t.Helper()
		cvID := id.New("cv")
		obj := statestore.Object{Org: f.org, Workspace: ws, ID: cvID, Kind: statestore.Config}
		if err := store.Put(ctx, obj, []byte("archive")); err != nil {
			t.Fatal(err)
		}
		f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, object_key, size_bytes, sha256, created_by, created_at)
VALUES ($1, $2, 'uploaded', 'k', 7, decode(repeat('ab', 32), 'hex'), 'system', now() - make_interval(secs => $3))`, cvID, ws, age.Seconds())
		return cvID
	}
	// use adds a run of cvID in status.
	use := func(ws, cvID, status string) {
		t.Helper()
		f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by) VALUES ($1, $2, $3, $4, '1.17.1', 'system')`,
			id.New("run"), ws, cvID, status)
	}
	const day = 24 * time.Hour
	ws, other := f.workspace(), f.workspace()
	ended := cv(ws, 40*day)
	use(ws, ended, "applied")
	use(ws, ended, "errored")
	unused := cv(ws, 39*day)
	saved := cv(ws, 38*day)
	use(ws, saved, "planned_and_saved")
	waiting := cv(ws, 37*day)
	use(ws, waiting, "applied")
	use(ws, waiting, "pending")
	recent := cv(ws, 10*day)
	use(ws, recent, "applied")
	newest := cv(other, 50*day)
	use(other, newest, "applied")

	f.reconcile()
	status := func(cvID string) (s string, stored bool) {
		t.Helper()
		if err := f.admin.QueryRow(ctx, `SELECT status, object_key IS NOT NULL FROM configuration_versions WHERE id = $1`, cvID).Scan(&s, &stored); err != nil {
			t.Fatal(err)
		}
		return s, stored
	}
	inS3 := func(ws, cvID string) bool {
		key, _ := statestore.Object{Org: f.org, Workspace: ws, ID: cvID, Kind: statestore.Config}.Key()
		_, ok := s3.Objects()[key]
		return ok
	}
	for _, c := range []struct {
		name, ws, id string
		archived     bool
	}{
		{"ended", ws, ended, true}, {"unused", ws, unused, true}, {"saved plan", ws, saved, false},
		{"run waiting", ws, waiting, false}, {"recent", ws, recent, false}, {"newest", other, newest, false},
	} {
		s, stored := status(c.id)
		if c.archived && (s != "archived" || stored || inS3(c.ws, c.id)) {
			t.Errorf("%s: %s, object key %v, in S3 %v; want archived and deleted", c.name, s, stored, inS3(c.ws, c.id))
		}
		if !c.archived && (s != "uploaded" || !stored || !inS3(c.ws, c.id)) {
			t.Errorf("%s: %s, object key %v, in S3 %v; want kept", c.name, s, stored, inS3(c.ws, c.id))
		}
	}
	var size int64
	var sum []byte
	if err := f.admin.QueryRow(ctx, `SELECT size_bytes, sha256 FROM configuration_versions WHERE id = $1`, ended).Scan(&size, &sum); err != nil || size != 7 || len(sum) != 32 {
		t.Errorf("an archived version keeps its size and SHA-256: %d %x %v", size, sum, err)
	}

	// A failed deletion leaves the version archived with its key, and the
	// next pass deletes it.
	f.sql(`UPDATE runs SET status = 'applied' WHERE configuration_version_id = $1`, waiting)
	s3.FailDeletes(errors.New("injected"))
	if _, err := f.q.Reconcile(ctx); err == nil {
		t.Fatal("the failed deletion was not reported")
	}
	if s, stored := status(waiting); s != "archived" || !stored || !inS3(ws, waiting) {
		t.Errorf("after a failed deletion: %s, object key %v", s, stored)
	}
	s3.FailDeletes(nil)
	f.reconcile()
	if s, stored := status(waiting); s != "archived" || stored || inS3(ws, waiting) {
		t.Errorf("after the retry: %s, object key %v", s, stored)
	}
}

// FinalStatuses lists exactly the statuses in which a run has ended.
func TestFinalStatuses(t *testing.T) {
	for _, s := range runs.All {
		if got := strings.Contains(FinalStatuses, "'"+string(s)+"'"); got != s.Final() {
			t.Errorf("%s: in FinalStatuses %v, Final %v", s, got, s.Final())
		}
	}
}

// The newest versions used by an applied run are kept whatever their age,
// as a record of the code behind the State; other old versions of the
// workspace, speculative plans' among them, are archived.
func TestArchiveKeepsApplied(t *testing.T) {
	env, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	store, err := statestore.New(fakeaws.NewS3(), env)
	if err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, Config{Artifacts: store, ConfigRetention: 30 * 24 * time.Hour, KeepApplied: 2})
	ws := f.workspace()
	// version adds an uploaded version made days ago, used by a run in
	// status.
	version := func(days int, status string) string {
		t.Helper()
		cvID := id.New("cv")
		f.sql(`INSERT INTO configuration_versions (id, workspace_id, status, object_key, size_bytes, sha256, created_by, created_at)
VALUES ($1, $2, 'uploaded', 'k', 7, decode(repeat('ab', 32), 'hex'), 'system', now() - make_interval(days => $3))`, cvID, ws, days)
		f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by) VALUES ($1, $2, $3, $4, '1.17.1', 'system')`,
			id.New("run"), ws, cvID, status)
		return cvID
	}
	oldest := version(60, "applied")
	older := version(55, "applied")
	plan := version(50, "planned_and_finished")
	newer := version(45, "applied")
	newerPlan := version(40, "planned_and_finished")
	newest := version(35, "applied")
	f.reconcile()
	for _, c := range []struct {
		name, id, want string
	}{
		{"third newest applied", oldest, "archived"}, {"applied before the two newest", older, "archived"},
		{"speculative plan", plan, "archived"}, {"second newest applied", newer, "uploaded"},
		{"speculative plan between applied", newerPlan, "archived"}, {"newest applied", newest, "uploaded"},
	} {
		var s string
		if err := f.admin.QueryRow(context.Background(), `SELECT status FROM configuration_versions WHERE id = $1`, c.id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s != c.want {
			t.Errorf("%s: %s, want %s", c.name, s, c.want)
		}
	}
}

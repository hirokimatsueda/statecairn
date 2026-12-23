package logs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fixture struct {
	t     *testing.T
	admin *pgx.Conn
	app   *pgxpool.Pool
	wsID  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	admin, app := dbtest.Migrated(t)
	boot, err := bootstrap.Run(context.Background(), app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, admin: admin, app: app, wsID: id.New("ws")}
	f.sql(`INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, f.wsID, boot.OrganizationID, boot.ProjectID)
	return f
}

func (f *fixture) sql(query string, args ...any) {
	f.t.Helper()
	if _, err := f.admin.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

// run inserts a planning run and returns its plan's and apply's IDs.
func (f *fixture) run() (runID, planID, applyID string) {
	f.t.Helper()
	cvID := id.New("cv")
	runID, planID, applyID = id.New("run"), id.New("plan"), id.New("apply")
	f.sql(`INSERT INTO configuration_versions (id, workspace_id, created_by) VALUES ($1, $2, 'system')`, cvID, f.wsID)
	f.sql(`INSERT INTO runs (id, workspace_id, configuration_version_id, status, terraform_version, created_by) VALUES ($1, $2, $3, 'planning', '1.17.1', 'system')`, runID, f.wsID, cvID)
	f.sql(`INSERT INTO plans (id, run_id, status) VALUES ($1, $2, 'running')`, planID, runID)
	f.sql(`INSERT INTO applies (id, run_id) VALUES ($1, $2)`, applyID, runID)
	return runID, planID, applyID
}

func (f *fixture) appendOK(logID string, seq int, data string) {
	f.t.Helper()
	if err := Append(context.Background(), f.app, logID, seq, []byte(data)); err != nil {
		f.t.Fatalf("Append(%d): %v", seq, err)
	}
}

func (f *fixture) read(logID string, offset, limit int64) []byte {
	f.t.Helper()
	b, err := Read(context.Background(), f.app, logID, offset, limit)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

// Every window of the stream matches STX + log (+ ETX once ended).
func TestReadWindows(t *testing.T) {
	f := newFixture(t)
	_, plan, _ := f.run()
	if got := f.read(plan, 0, 100); !bytes.Equal(got, []byte{0x02}) {
		t.Fatalf("before any log: %q", got)
	}
	parts := []string{"Initializing...\n", "Plan: 1 to add", ", 0 to change.\n"}
	for i, p := range parts {
		f.appendOK(plan, i, p)
	}
	log := []byte(parts[0] + parts[1] + parts[2])
	check := func(stream []byte) {
		t.Helper()
		for offset := int64(0); offset <= int64(len(stream))+1; offset++ {
			for _, limit := range []int64{1, 2, 7, 16, 1000} {
				want := stream[min(offset, int64(len(stream))):min(offset+limit, int64(len(stream)))]
				if got := f.read(plan, offset, limit); !bytes.Equal(got, want) {
					t.Fatalf("Read(%d, %d) = %q, want %q", offset, limit, got, want)
				}
			}
		}
	}
	check(append([]byte{0x02}, log...)) // running: no ETX
	f.sql(`UPDATE plans SET status = 'finished' WHERE id = $1`, plan)
	check(append(append([]byte{0x02}, log...), 0x03))
}

func TestAppendRules(t *testing.T) {
	f := newFixture(t)
	_, plan, apply := f.run()
	f.appendOK(plan, 0, "a")
	f.appendOK(plan, 0, "a") // a retry is ignored
	f.appendOK(plan, 1, "")  // an empty chunk counts
	if err := Append(context.Background(), f.app, plan, 3, []byte("c")); !errors.Is(err, ErrSequence) {
		t.Errorf("gap: %v", err)
	}
	if err := Append(context.Background(), f.app, plan, 2, make([]byte, MaxChunk+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("large chunk: %v", err)
	}
	f.appendOK(plan, 2, "b")
	if got := f.read(plan, 1, 100); string(got) != "ab" {
		t.Errorf("log = %q", got)
	}
	for _, unknown := range []string{"plan-missing0000000", "run-x", ""} {
		if err := Append(context.Background(), f.app, unknown, 0, []byte("x")); !errors.Is(err, ErrNotFound) {
			t.Errorf("Append(%q): %v", unknown, err)
		}
		if _, err := Read(context.Background(), f.app, unknown, 0, 1); !errors.Is(err, ErrNotFound) {
			t.Errorf("Read(%q): %v", unknown, err)
		}
	}
	// An ended phase takes no more log.
	f.sql(`UPDATE plans SET status = 'errored' WHERE id = $1`, plan)
	if err := Append(context.Background(), f.app, plan, 3, []byte("late")); !errors.Is(err, ErrEnded) {
		t.Errorf("after the end: %v", err)
	}
	// Applies have their own log.
	f.appendOK(apply, 0, "applying")
	if got := f.read(apply, 0, 100); string(got) != "\x02applying" {
		t.Errorf("apply log = %q", got)
	}
}

func TestTruncation(t *testing.T) {
	old := maxLog
	maxLog = 10
	defer func() { maxLog = old }()
	f := newFixture(t)
	_, plan, _ := f.run()
	f.appendOK(plan, 0, "123456")
	f.appendOK(plan, 1, "7890abc")
	f.appendOK(plan, 2, "more")
	got := string(f.read(plan, 1, 1000))
	if got != "1234567890"+truncatedMsg {
		t.Errorf("log = %q", got)
	}
	var truncated bool
	if err := f.admin.QueryRow(context.Background(), `SELECT log_truncated FROM plans WHERE id = $1`, plan).Scan(&truncated); err != nil || !truncated {
		t.Errorf("log_truncated = %v, %v", truncated, err)
	}
}

func TestDeleteExpired(t *testing.T) {
	f := newFixture(t)
	oldRun, oldPlan, _ := f.run()
	_, freshPlan, _ := f.run()
	_, livePlan, _ := f.run()
	goneRun, gonePlan, _ := f.run()
	for i, p := range []string{oldPlan, freshPlan, livePlan, gonePlan} {
		f.appendOK(p, 0, fmt.Sprint("log ", i))
	}
	f.sql(`UPDATE runs SET status = 'errored', finished_at = now() - interval '91 days' WHERE id = $1`, oldRun)
	f.sql(`UPDATE runs SET status = 'errored', finished_at = now() - interval '1 day' WHERE id <> $1 AND id <> $2 AND finished_at IS NULL AND id IN (SELECT run_id FROM plans WHERE id = $3)`, oldRun, goneRun, freshPlan)
	// A deleted workspace leaves its chunks behind (log_id has no foreign key).
	f.sql(`DELETE FROM runs WHERE id = $1`, goneRun)
	n, err := DeleteExpired(context.Background(), f.app, 90*24*time.Hour, 100)
	if err != nil || n != 2 {
		t.Fatalf("DeleteExpired = %d, %v", n, err)
	}
	for p, want := range map[string]string{oldPlan: "", freshPlan: "log 1", livePlan: "log 2"} {
		if got := string(f.read(p, 1, 100)); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
}

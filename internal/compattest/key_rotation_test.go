//go:build compat

package compattest

import (
	"context"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/rewrap"
)

// After the State key is replaced, its data moved to the new key and the
// old key disabled, terraform reads the State and the outputs as before,
// and the next apply writes under the new key.
func TestKeyRotation(t *testing.T) {
	e := newEnv(t)
	e.seedLocalWorkspace("ws-local")
	e.writeConfig(stateConfig)
	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")

	// Steps 2 to 6 of incident-response.md §4.8: the alias points to the
	// new key, the job moves the data, and the old key is disabled.
	e.kms.UseKey(fakeaws.NewKeyARN)
	var log strings.Builder
	job := &rewrap.Job{Key: rewrap.State, From: fakeaws.KeyARN, To: fakeaws.NewKeyARN,
		DB: e.app, KMS: e.kms, Blobs: e.s3, Log: &log}
	r, err := job.Run(context.Background())
	if err != nil || r.Failed() != 0 || r.Left() == 0 {
		t.Fatalf("rewrap: %v, moved or failed %d, failed %d\n%s", err, r.Left(), r.Failed(), log.String())
	}
	// The check before step 6: a dry run finds nothing left.
	job.DryRun = true
	if r, err := job.Run(context.Background()); err != nil || r.Left() != 0 {
		t.Fatalf("dry run after the job: %v, left %d\n%s", err, r.Left(), log.String())
	}
	e.kms.Disable(fakeaws.KeyARN)

	if got := e.run("output", "-raw", "value").stdout; got != "one" {
		t.Errorf("output after the rotation = %q", got)
	}
	plan := e.terraform("plan", "-input=false", "-no-color", "-detailed-exitcode")
	if plan.exitCode != 0 {
		t.Errorf("plan after the rotation: exit %d\n%s\n%s", plan.exitCode, plan.stdout, plan.stderr)
	}
	e.run("apply", "-input=false", "-auto-approve", "-var", "value=two")
	if got := e.run("output", "-raw", "value").stdout; got != "two" {
		t.Errorf("output after the next apply = %q", got)
	}
}

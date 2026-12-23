//go:build compat

package compattest

import (
	"context"
	"strings"
	"testing"
)

// In a workspace linked to a GitHub repository, vcs-repo is not null, so
// the CLI itself refuses a remote apply and a saved plan
// (tf:internal/cloud/backend_apply.go:40, backend_plan.go:54) without
// creating anything; a speculative plan still runs.
func TestRemoteLinkedWorkspace(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	for _, sql := range []string{
		`INSERT INTO github_installations (installation_id, account_login, account_id) VALUES (42, 'example-org', 1001)`,
		`INSERT INTO workspace_vcs (workspace_id, installation_id, repo_id, repo_full_name, branch) VALUES ('` + wsID + `', 42, 555, 'example-org/infra', 'main')`,
	} {
		if _, err := e.admin.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	e.writeConfig(remoteConfig)
	e.run("init", "-input=false")

	res := e.terraform("apply", "-input=false", "-no-color", "-auto-approve")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "Apply not allowed for workspaces with a VCS connection") {
		t.Errorf("apply: exit %d\nstderr:\n%s", res.exitCode, res.stderr)
	}
	res = e.terraform("plan", "-input=false", "-no-color", "-out=tfplan")
	if res.exitCode == 0 || !strings.Contains(res.stderr, "Saved plans not allowed for workspaces with a VCS connection") {
		t.Errorf("plan -out: exit %d\nstderr:\n%s", res.exitCode, res.stderr)
	}
	if e.requested("POST /api/v2/runs") || e.requested("/configuration-versions") {
		t.Errorf("the CLI created something before refusing:\n%s", e.recorder.String())
	}
	if res := e.terraform("plan", "-input=false", "-no-color"); res.exitCode != 0 {
		t.Errorf("plan: exit %d\nstderr:\n%s", res.exitCode, res.stderr)
	}
	if runs := e.runs(wsID); len(runs) != 1 || !runs[0].planOnly {
		t.Errorf("runs = %+v", runs)
	}
}

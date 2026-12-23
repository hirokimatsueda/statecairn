//go:build compat

package compattest

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/auth"
)

const outputConfig = `
terraform {
  cloud {
    hostname     = "HOSTNAME"
    organization = "example-org"
    workspaces {
      name = "ws-local"
    }
  }
}

resource "terraform_data" "a" {
  input = "x"
}

output "plain" {
  value = "hello"
}

output "secret" {
  value     = "s3cr3t-value"
  sensitive = true
}

output "structured" {
  value = {
    list = [1, 2]
    name = terraform_data.a.output
  }
}
`

// terraform output reads the current version's outputs (X-1), where
// sensitive values are null, and each sensitive value on its own (X-2),
// which needs write and is audited (A5; observed). The CLI builds
// each value from detailed-type.
func TestOutputCommand(t *testing.T) {
	e := newEnv(t)
	e.seedLocalWorkspace("ws-local")
	e.writeConfig(outputConfig)

	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")
	e.recorder.mu.Lock()
	e.recorder.lines = nil // record only the output commands
	e.recorder.mu.Unlock()

	all := e.run("output").stdout
	if !strings.Contains(all, `plain = "hello"`) || !strings.Contains(all, "secret = <sensitive>") || !strings.Contains(all, `"name" = "x"`) {
		t.Errorf("output:\n%s", all)
	}
	if got := e.run("output", "-raw", "secret").stdout; got != "s3cr3t-value" {
		t.Errorf("output -raw secret = %q", got)
	}
	var js map[string]struct {
		Sensitive bool            `json:"sensitive"`
		Value     json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal([]byte(e.run("output", "-json").stdout), &js); err != nil {
		t.Fatal(err)
	}
	var structured bytes.Buffer
	if err := json.Compact(&structured, js["structured"].Value); err != nil {
		t.Fatal(err)
	}
	if !js["secret"].Sensitive || string(js["secret"].Value) != `"s3cr3t-value"` || structured.String() != `{"list":[1,2],"name":"x"}` {
		t.Errorf("output -json = %v", js)
	}
	e.checkGolden("output_command")

	// Three commands, each reading X-1 (one decryption, as there are
	// non-sensitive outputs) and the one sensitive output by X-2.
	if n := e.auditCount("state_version_output.read"); n != 3 {
		t.Errorf("sensitive output reads audited: %d, want 3", n)
	}
	e.checkKMSCalls(1, 6)

	// The read role may not read sensitive values (A5), so the CLI, which
	// reads them all, cannot show any output.
	ctx := context.Background()
	if _, err := e.admin.Exec(ctx, "INSERT INTO teams (id, organization_id, name) VALUES ('team-readers', $1, 'readers')", e.boot.OrganizationID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admin.Exec(ctx, "INSERT INTO project_team_roles (project_id, team_id, role) VALUES ($1, 'team-readers', 'read')", e.boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	reader, _, _, err := auth.IssueToken(ctx, e.app, auth.Team, "team-readers", "system", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	e.useToken(reader)
	res := e.terraform("output", "-no-color", "plain")
	if res.exitCode == 0 || strings.Contains(res.stdout+res.stderr, "s3cr3t-value") {
		t.Errorf("read role: exit %d\nstdout:\n%s\nstderr:\n%s", res.exitCode, res.stdout, res.stderr)
	}
}

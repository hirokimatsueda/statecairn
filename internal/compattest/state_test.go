//go:build compat

package compattest

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stateConfig manages one terraform_data resource, which is built into
// Terraform, so no provider is downloaded.
const stateConfig = `
terraform {
  cloud {
    hostname     = "HOSTNAME"
    organization = "example-org"
    workspaces {
      name = "ws-local"
    }
  }
}

variable "value" {
  type    = string
  default = "one"
}

resource "terraform_data" "a" {
  input = var.value
}

output "value" {
  value = terraform_data.a.output
}
`

type stateVersionInfo struct {
	id      string
	serial  int64
	status  string
	hasJSON bool
}

func (e *env) stateVersions(wsID string) []stateVersionInfo {
	e.t.Helper()
	rows, err := e.admin.Query(context.Background(), `SELECT id, serial, status, has_json_state FROM state_versions WHERE workspace_id = $1 ORDER BY created_at`, wsID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []stateVersionInfo
	for rows.Next() {
		var v stateVersionInfo
		if err := rows.Scan(&v.id, &v.serial, &v.status, &v.hasJSON); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func (e *env) currentStateVersion(wsID string) string {
	e.t.Helper()
	var cur *string
	if err := e.admin.QueryRow(context.Background(), `SELECT current_state_version_id FROM workspaces WHERE id = $1`, wsID).Scan(&cur); err != nil {
		e.t.Fatal(err)
	}
	if cur == nil {
		return ""
	}
	return *cur
}

// checkKMSCalls checks the KMS calls against:
// three data keys per State written (State, JSON State and outputs),
// and one decryption per State downloaded plus outputDecrypts for output
// reads (X-1 with a non-sensitive output, and each X-2).
func (e *env) checkKMSCalls(writes, outputDecrypts int) {
	e.t.Helper()
	gen, dec := e.kms.Calls()
	want := e.auditCount("state_version.download") + outputDecrypts
	if gen != 3*writes || dec != want {
		e.t.Errorf("KMS: %d GenerateDataKey, %d Decrypt; want %d and %d", gen, dec, 3*writes, want)
	}
}

// A local apply stores the State: the CLI locks the workspace, creates a
// state version (S-6), uploads the State and the JSON State (S-7), reads
// the version again (S-8) and unlocks. The bodies are stored encrypted,
// and state pull and state list download the State (S-4, S-5).
func TestLocalApplyStoresState(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-local")
	e.writeConfig(stateConfig)

	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")
	pulled := e.run("state", "pull").stdout
	if got := e.run("state", "list").stdout; got != "terraform_data.a\n" {
		t.Errorf("state list = %q", got)
	}
	e.checkGolden("local_apply_stores_state")

	versions := e.stateVersions(wsID)
	if len(versions) != 1 || versions[0].status != "finalized" || !versions[0].hasJSON {
		t.Fatalf("state versions = %+v", versions)
	}
	if cur := e.currentStateVersion(wsID); cur != versions[0].id {
		t.Errorf("current state version = %q, want %q", cur, versions[0].id)
	}
	if h := e.lockHolder(wsID); h != "" {
		t.Errorf("workspace still locked by %s", h)
	}
	var st struct {
		Serial    int64 `json:"serial"`
		Resources []struct {
			Type string `json:"type"`
		} `json:"resources"`
	}
	if err := json.Unmarshal([]byte(pulled), &st); err != nil || len(st.Resources) != 1 || st.Resources[0].Type != "terraform_data" || st.Serial != versions[0].serial {
		t.Fatalf("state pull: %v\n%s", err, pulled)
	}

	// Only ciphertext is stored, at keys made of IDs.
	objects := e.s3.Objects()
	if len(objects) != 2 {
		t.Fatalf("stored objects: %d, want 2", len(objects))
	}
	for key, body := range objects {
		if !strings.HasPrefix(key, "state/"+e.boot.OrganizationID+"/"+wsID+"/"+versions[0].id+".") {
			t.Errorf("object key %q", key)
		}
		if bytes.Contains(body, []byte("terraform_data")) {
			t.Errorf("object %s holds plaintext", key)
		}
	}
	if e.auditCount("state_version.create") != 1 || e.auditCount("state_version.upload") != 2 || e.auditCount("state_version.download") != 2 {
		t.Errorf("audit: %d create, %d upload, %d download", e.auditCount("state_version.create"), e.auditCount("state_version.upload"), e.auditCount("state_version.download"))
	}
	e.checkKMSCalls(1, 0)
}

// Applying a change, refreshing only and destroying each write a new
// version with a greater serial.
func TestApplyRefreshOnlyAndDestroy(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-local")
	e.writeConfig(stateConfig)

	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")
	e.run("apply", "-input=false", "-auto-approve", "-var", "value=two")
	e.run("apply", "-input=false", "-auto-approve", "-refresh-only")
	e.run("apply", "-input=false", "-auto-approve", "-destroy")

	versions := e.stateVersions(wsID)
	if len(versions) < 3 {
		t.Fatalf("state versions = %+v", versions)
	}
	for i, v := range versions {
		if v.status != "finalized" || (i > 0 && v.serial <= versions[i-1].serial) {
			t.Errorf("version %d = %+v", i, v)
		}
	}
	if cur := e.currentStateVersion(wsID); cur != versions[len(versions)-1].id {
		t.Errorf("current state version = %q, want the last one", cur)
	}
	var st struct {
		Resources []json.RawMessage `json:"resources"`
	}
	if err := json.Unmarshal([]byte(e.run("state", "pull").stdout), &st); err != nil || len(st.Resources) != 0 {
		t.Errorf("state after destroy: %d resources, %v", len(st.Resources), err)
	}
	e.checkKMSCalls(len(versions), 0)
}

// state push refuses an older State; with -force the CLI sends it, and the
// server refuses it because its serial is not greater. A newer serial is accepted.
func TestStatePushSerial(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedLocalWorkspace("ws-local")
	e.writeConfig(stateConfig)

	e.run("init", "-input=false")
	e.run("apply", "-input=false", "-auto-approve")
	old := filepath.Join(e.dir, "old.tfstate")
	writeFile(t, old, []byte(e.run("state", "pull").stdout))
	e.run("apply", "-input=false", "-auto-approve", "-var", "value=two")
	current := e.currentStateVersion(wsID)

	res := e.terraform("state", "push", "-no-color", old)
	if res.exitCode == 0 {
		t.Fatalf("state push of an older State succeeded:\n%s", res.stdout)
	}
	res = e.terraform("state", "push", "-force", "-no-color", old)
	if res.exitCode == 0 || !strings.Contains(res.stderr, "serial must be greater") {
		t.Fatalf("state push -force of an older serial: exit %d\n%s", res.exitCode, res.stderr)
	}
	if cur := e.currentStateVersion(wsID); cur != current {
		t.Fatalf("current state version changed to %q", cur)
	}
	// After a failed upload the CLI keeps the lock on purpose
	// (tf:internal/cloud/state.go Unlock); an admin releases it.
	if h := e.lockHolder(wsID); h != "" {
		e.run("force-unlock", "-force", "example-org/ws-local")
	}

	// The same lineage with a greater serial is accepted. The CLI may add
	// one more to the serial when it writes (observed: 7 was sent as 8).
	var st map[string]any
	if err := json.Unmarshal([]byte(e.run("state", "pull").stdout), &st); err != nil {
		t.Fatal(err)
	}
	st["serial"] = st["serial"].(float64) + 5
	newer, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.dir, "newer.tfstate"), newer)
	e.run("state", "push", filepath.Join(e.dir, "newer.tfstate"))
	versions := e.stateVersions(wsID)
	if last := versions[len(versions)-1]; last.serial < int64(st["serial"].(float64)) || e.currentStateVersion(wsID) != last.id {
		t.Errorf("after push: versions %+v, current %q", versions, e.currentStateVersion(wsID))
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal(err)
	}
}

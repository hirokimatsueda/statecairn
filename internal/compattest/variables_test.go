//go:build compat

package compattest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/api"
	"github.com/hirokimatsueda/statecairn/internal/runvars"
)

// varConfig declares variables of several types; the outputs show what
// terraform received.
var varConfig = remoteConfig + `
variable "m" {
  type    = map(string)
  default = {}
}

variable "o" {
  type    = object({ a = number, b = list(string) })
  default = { a = 0, b = [] }
}

variable "s" {
  type    = string
  default = ""
}

variable "pw" {
  type      = string
  default   = ""
  sensitive = true
}

output "m" {
  value = var.m
}

output "o" {
  value = var.o
}

output "s" {
  value = var.s
}

output "pw_length" {
  value = nonsensitive(length(var.pw))
}
`

// -var values reach terraform through the tfvars file the executor
// writes from the sealed run variables. The values
// come as HCL expressions; maps and objects span lines. A sensitive
// value is in no log, no run row and no audit entry.
func TestRemotePlanWithVar(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(varConfig)
	e.run("init", "-input=false")

	const secret = "hunter2-do-not-log"
	const s = "two lines\nwith ${literal} and %{literal} \"quotes\" \\ # // /*"
	e.remoteApply("Apply complete! Resources: 1 added", "apply",
		"-var", "value=from-var",
		"-var", `m={ x = "1", "y z" = "2" }`,
		"-var", `o={ a = 3, b = ["p", "q"] }`,
		"-var", "s="+s,
		"-var", "pw="+secret,
	)

	var got map[string]struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal([]byte(e.run("output", "-json").stdout), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"value":     `"from-var"`,
		"m":         `{"x":"1","y z":"2"}`,
		"o":         `{"a":3,"b":["p","q"]}`,
		"pw_length": `18`,
	}
	for k, v := range want {
		var compact bytes.Buffer
		if err := json.Compact(&compact, got[k].Value); err != nil || compact.String() != v {
			t.Errorf("output %s = %s, want %s", k, got[k].Value, v)
		}
	}
	var gotS string
	if err := json.Unmarshal(got["s"].Value, &gotS); err != nil || gotS != s {
		t.Errorf("output s = %q, %v", gotS, err)
	}

	// What the CLI sent, as stored for the run.
	runs := e.runs(wsID)
	var orgID string
	var sealed []byte
	if err := e.admin.QueryRow(context.Background(), `SELECT w.organization_id, r.variables_ciphertext FROM runs r JOIN workspaces w ON w.id = r.workspace_id WHERE r.id = $1`, runs[0].id).Scan(&orgID, &sealed); err != nil {
		t.Fatal(err)
	}
	vars, err := runvars.Open(context.Background(), e.opts.Secrets, orgID, wsID, runs[0].id, sealed)
	if err != nil || len(vars) != 5 {
		t.Fatalf("run variables: %d, %v", len(vars), err)
	}
	for _, v := range vars {
		if v.Key != "pw" {
			t.Logf("%s = %q", v.Key, v.Value)
		}
		if v.Key == "m" && !strings.Contains(v.Value, "\n") {
			t.Errorf("a map came on one line: %q", v.Value)
		}
	}

	// The secret is nowhere in the database in the clear: logs, runs, audit.
	var n int
	if err := e.admin.QueryRow(context.Background(), `SELECT
  (SELECT count(*) FROM log_chunks WHERE position($1::bytea IN data) > 0) +
  (SELECT count(*) FROM runs WHERE position($1::bytea IN coalesce(variables_ciphertext, '')) > 0) +
  (SELECT count(*) FROM audit_log WHERE details::text LIKE '%' || $2 || '%')`, []byte(secret), secret).Scan(&n); err != nil || n != 0 {
		t.Errorf("the secret is stored in the clear %d times, %v", n, err)
	}
}

// A -var value wins over the configuration's own *.auto.tfvars, whatever
// its name: the executor passes run variables with -var-file from outside
// the configuration.
func TestRemoteVarBeatsAutoTFVars(t *testing.T) {
	e := newEnv(t)
	e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.writeConfig(remoteConfig)
	writeFile(t, filepath.Join(e.dir, "zzzzzzzz.auto.tfvars"), []byte("value = \"from-auto-tfvars\"\n"))
	e.run("init", "-input=false")

	e.remoteApply("Apply complete! Resources: 1 added", "apply", "-var", "value=from-var")
	if got := e.run("output", "-raw", "value").stdout; got != "from-var" {
		t.Errorf("output value = %q", got)
	}
}

// createVariable makes a workspace variable through V-1 as the owner,
// outside the recorder: the CLI never sends it.
func (e *env) createVariable(wsID, attrs string) {
	e.t.Helper()
	body := `{"data":{"type":"vars","attributes":{` + attrs + `}}}`
	r := httptest.NewRequest(http.MethodPost, "/api/v2/workspaces/"+wsID+"/vars", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/vnd.api+json")
	r.Header.Set("Authorization", "Bearer "+e.boot.Token)
	rec := httptest.NewRecorder()
	api.NewHandler(e.app, e.opts).ServeHTTP(rec, r)
	if rec.Code != http.StatusCreated {
		e.t.Fatalf("creating a variable: %d %s", rec.Code, rec.Body)
	}
}

// wsVarConfig has a variable without a default, which only a workspace
// variable gives, and outputs that show what terraform received.
var wsVarConfig = remoteConfig + `
variable "required" {
  type = string
}

variable "greeting" {
  type    = string
  default = ""
}

variable "tricky" {
  type    = string
  default = ""
}

variable "m" {
  type    = map(string)
  default = {}
}

variable "pw" {
  type      = string
  default   = ""
  sensitive = true
}

output "required" {
  value = var.required
}

output "greeting" {
  value = var.greeting
}

output "tricky" {
  value = var.tricky
}

output "m" {
  value = var.m
}

output "pw_length" {
  value = nonsensitive(length(var.pw))
}
`

// Workspace variables reach terraform: Terraform
// variables through the runner's tfvars file, a string with quotes, line
// breaks and template sequences as it was written, an HCL map, and
// environment variables (TF_VAR_greeting). A variable without a default
// given only by the workspace does not stop the CLI. The
// sensitive value is in no log and no audit entry.
func TestRemoteWorkspaceVariables(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	const secret = "ws-secret-7f3a"
	tricky := "say \"hi\"\n$${x} ${y} %{z}\\"
	e.createVariable(wsID, `"key":"required","value":"from-workspace","category":"terraform"`)
	e.createVariable(wsID, `"key":"TF_VAR_greeting","value":"hello env","category":"env"`)
	trickyJSON, _ := json.Marshal(tricky)
	e.createVariable(wsID, `"key":"tricky","value":`+string(trickyJSON)+`,"category":"terraform"`)
	e.createVariable(wsID, `"key":"m","value":"{ k = \"v\" }","category":"terraform","hcl":true`)
	e.createVariable(wsID, `"key":"pw","value":"`+secret+`","category":"terraform","sensitive":true`)
	e.writeConfig(wsVarConfig)
	e.run("init", "-input=false")

	out := e.remoteApply("Apply complete! Resources: 1 added", "apply")
	// The CLI leaves checking the variables to the remote run: it does not
	// ask for all-vars (R-16, which would be 404) even here.
	if e.requested("/all-vars") {
		t.Errorf("the CLI asked for all-vars")
	}
	for name, want := range map[string]string{"required": "from-workspace", "greeting": "hello env", "tricky": tricky} {
		if got := e.run("output", "-raw", name).stdout; got != want {
			t.Errorf("output %s = %q, want %q", name, got, want)
		}
	}
	if got := strings.TrimSpace(e.run("output", "-json", "m").stdout); got != `{"k":"v"}` {
		t.Errorf("output m = %s", got)
	}
	if got := e.run("output", "-raw", "pw_length").stdout; got != "14" {
		t.Errorf("output pw_length = %q", got)
	}
	if strings.Contains(out, secret) {
		t.Errorf("the CLI showed the sensitive value")
	}
	var n int
	if err := e.admin.QueryRow(context.Background(), `SELECT
  (SELECT count(*) FROM log_chunks WHERE position($1::bytea IN data) > 0) +
  (SELECT count(*) FROM variables WHERE position($1::bytea IN value_ciphertext) > 0) +
  (SELECT count(*) FROM audit_log WHERE details::text LIKE '%' || $2 || '%')`, []byte(secret), secret).Scan(&n); err != nil || n != 0 {
		t.Errorf("the secret is stored in the clear %d times, %v", n, err)
	}
}

// Of the same key, a workspace variable wins over the configuration's
// *.auto.tfvars, and a -var over the workspace variable.
func TestRemoteWorkspaceVariablePrecedence(t *testing.T) {
	e := newEnv(t)
	wsID := e.seedWorkspace("ws-remote", nil)
	e.useTerraformExecutor()
	e.createVariable(wsID, `"key":"value","value":"from-workspace","category":"terraform"`)
	e.writeConfig(remoteConfig)
	writeFile(t, filepath.Join(e.dir, "zzzzzzzz.auto.tfvars"), []byte("value = \"from-auto-tfvars\"\n"))
	e.run("init", "-input=false")

	e.remoteApply("Apply complete! Resources: 1 added", "apply")
	if got := e.run("output", "-raw", "value").stdout; got != "from-workspace" {
		t.Errorf("output value = %q, want the workspace's", got)
	}
	e.remoteApply("Apply complete!", "apply", "-var", "value=from-var")
	if got := e.run("output", "-raw", "value").stdout; got != "from-var" {
		t.Errorf("output value = %q, want the -var", got)
	}
}

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/id"
)

// withSecrets gives the fixture's handler the secrets key.
func (f *fixture) withSecrets() {
	f.t.Helper()
	secrets, err := envelope.New(fakeaws.NewKMS(), fakeaws.AliasARN)
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = NewHandler(f.app, Options{PublicURL: testPublicURL, Secrets: secrets})
}

type varDoc struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Attributes struct {
		Key         string  `json:"key"`
		Value       *string `json:"value"`
		Description string  `json:"description"`
		Sensitive   bool    `json:"sensitive"`
		Category    string  `json:"category"`
		HCL         bool    `json:"hcl"`
		VersionID   string  `json:"version-id"`
	} `json:"attributes"`
	Relationships struct {
		Configurable struct {
			Data  struct{ ID, Type string } `json:"data"`
			Links map[string]string         `json:"links"`
		} `json:"configurable"`
	} `json:"relationships"`
	Links map[string]string `json:"links"`
}

func decodeVar(t *testing.T, rec *httptest.ResponseRecorder) varDoc {
	t.Helper()
	var d struct{ Data varDoc }
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return d.Data
}

func varBody(attrs string) string {
	return `{"data":{"type":"vars","attributes":{` + attrs + `}}}`
}

func varPatch(varID, attrs string) string {
	return `{"data":{"type":"vars","id":"` + varID + `","attributes":{` + attrs + `}}}`
}

// The API never shows a sensitive value, and no value reaches the
// database or the audit log in plain text.
func TestVariablesCreateAndRead(t *testing.T) {
	f := newFixture(t)
	wsID, base := f.stateWorkspace("maintain")
	if rec := f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"region","category":"terraform"`)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("without the secrets key: %d %s", rec.Code, rec.Body)
	}
	f.withSecrets()

	// go-tfe leaves out an empty description.
	rec := f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"region","value":"plain-value-1","category":"terraform"`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	plain := decodeVar(t, rec)
	a := plain.Attributes
	if !strings.HasPrefix(plain.ID, "var-") || plain.Type != "vars" || a.Key != "region" || a.Value == nil || *a.Value != "plain-value-1" ||
		a.Category != "terraform" || a.HCL || a.Sensitive || a.Description != "" || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(a.VersionID) {
		t.Errorf("created: %s", rec.Body)
	}
	c := plain.Relationships.Configurable
	if c.Data.ID != wsID || c.Data.Type != "workspaces" || c.Links["related"] != "/api/v2/organizations/example-org/workspaces/ws-dev" ||
		plain.Links["self"] != base+"/vars/"+plain.ID {
		t.Errorf("relationships and links: %s", rec.Body)
	}

	rec = f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"DB_PASSWORD","value":"secret-value-2","category":"env","sensitive":true,"description":"db"`))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"value":null`) || strings.Contains(rec.Body.String(), "secret-value-2") {
		t.Fatalf("create sensitive: %d %s", rec.Code, rec.Body)
	}
	secret := decodeVar(t, rec)
	if rec := f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"tags","value":"{ team = \"a\" }","category":"terraform","hcl":true`)); rec.Code != http.StatusCreated {
		t.Fatalf("create hcl: %d %s", rec.Code, rec.Body)
	}

	// read is enough to list and show; sensitive values stay hidden.
	f.exec("UPDATE project_team_roles SET role = 'read' WHERE team_id = 'team-dev'")
	rec = f.do(http.MethodGet, base+"/vars", f.dev, "")
	var list struct{ Data []varDoc }
	if err := json.Unmarshal(rec.Body.Bytes(), &list); rec.Code != http.StatusOK || err != nil || len(list.Data) != 3 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "secret-value-2") || !strings.Contains(rec.Body.String(), "plain-value-1") {
		t.Errorf("list values: %s", rec.Body)
	}
	rec = f.do(http.MethodGet, base+"/vars/"+secret.ID, f.dev, "")
	if rec.Code != http.StatusOK || decodeVar(t, rec).Attributes.Value != nil {
		t.Errorf("show sensitive: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodGet, base+"/vars/"+plain.ID, f.dev, ""); rec.Code != http.StatusOK || *decodeVar(t, rec).Attributes.Value != "plain-value-1" {
		t.Errorf("show: %d %s", rec.Code, rec.Body)
	}
	// Writing needs maintain.
	if rec := f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"x","category":"terraform"`)); rec.Code != http.StatusForbidden {
		t.Errorf("read creates: %d", rec.Code)
	}
	f.exec("UPDATE project_team_roles SET role = 'write' WHERE team_id = 'team-dev'")
	if rec := f.do(http.MethodPatch, base+"/vars/"+plain.ID, f.dev, varPatch(plain.ID, `"value":"x"`)); rec.Code != http.StatusForbidden {
		t.Errorf("write updates: %d", rec.Code)
	}
	if rec := f.do(http.MethodGet, base+"/vars", f.outsider, ""); rec.Code != http.StatusNotFound {
		t.Errorf("outsider lists: %d", rec.Code)
	}
	// A variable of another workspace is not found through this one.
	otherWS := f.createWS(wsBody("ws-other", ""))
	if rec := f.do(http.MethodGet, "/api/v2/workspaces/"+otherWS+"/vars/"+plain.ID, f.owner, ""); rec.Code != http.StatusNotFound {
		t.Errorf("through another workspace: %d", rec.Code)
	}

	var stored, audited string
	if err := f.admin.QueryRow(context.Background(), `SELECT string_agg(encode(value_ciphertext, 'escape'), ' ') FROM variables`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if err := f.admin.QueryRow(context.Background(), `SELECT string_agg(details::text, ' ') FROM audit_log WHERE action LIKE 'variable.%'`).Scan(&audited); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"plain-value-1", "secret-value-2"} {
		if strings.Contains(stored, v) || strings.Contains(audited, v) {
			t.Errorf("%s is stored or audited in plain text", v)
		}
	}
	if !strings.Contains(audited, `"key": "DB_PASSWORD"`) {
		t.Errorf("audit details: %s", audited)
	}
}

func TestVariablesRefused(t *testing.T) {
	f := newFixture(t)
	f.withSecrets()
	wsID, base := f.stateWorkspace("maintain")
	create := func(attrs string) *httptest.ResponseRecorder {
		return f.do(http.MethodPost, base+"/vars", f.dev, varBody(attrs))
	}
	if rec := create(`"key":"AWS_REGION","value":"a","category":"env"`); rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	for name, c := range map[string]struct {
		attrs string
		code  int
	}{
		"same key":            {`"key":"AWS_REGION","category":"env"`, http.StatusConflict},
		"same key other case": {`"key":"aws_region","category":"env"`, http.StatusConflict},
		"forbidden env":       {`"key":"aws_secret_access_key","value":"AKIA-secret","category":"env"`, http.StatusUnprocessableEntity},
		"forbidden prefix":    {`"key":"TF_CLI_ARGS_plan","category":"env"`, http.StatusUnprocessableEntity},
		"no category":         {`"key":"x"`, http.StatusUnprocessableEntity},
		"no key":              {`"category":"terraform"`, http.StatusUnprocessableEntity},
		"bad category":        {`"key":"x","category":"other"`, http.StatusUnprocessableEntity},
		"bad key":             {`"key":"a.b","category":"terraform"`, http.StatusUnprocessableEntity},
		"two assignments":     {`"key":"x","value":"1\ny = 2","category":"terraform","hcl":true`, http.StatusUnprocessableEntity},
		"value too large":     {`"key":"x","value":"` + strings.Repeat("v", 64<<10+1) + `","category":"terraform"`, http.StatusUnprocessableEntity},
	} {
		rec := create(c.attrs)
		if rec.Code != c.code {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), "AKIA-secret") {
			t.Errorf("%s: the answer quotes the value", name)
		}
	}
	if n := f.deniedCount("variable.create"); n != 2 {
		t.Errorf("%d denied creations audited, want the 2 forbidden names", n)
	}
	other := f.createWS(wsBody("ws-other", ""))
	rec := f.do(http.MethodPost, base+"/vars", f.dev, `{"data":{"type":"vars","attributes":{"key":"x","category":"terraform"},`+
		`"relationships":{"configurable":{"data":{"type":"workspaces","id":"`+other+`"}}}}}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("another workspace in configurable: %d %s", rec.Code, rec.Body)
	}

	// At most 100 variables a workspace.
	for i := range 99 {
		f.exec(`INSERT INTO variables (id, workspace_id, key, category, value_ciphertext) VALUES ($1, $2, $3, 'terraform', '\x00')`,
			id.New("var"), wsID, "k"+strings.Repeat("x", i))
	}
	if rec := create(`"key":"one_too_many","category":"terraform"`); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "most variables") {
		t.Errorf("101st: %d %s", rec.Code, rec.Body)
	}
}

func TestVariablesUpdateAndDelete(t *testing.T) {
	f := newFixture(t)
	f.withSecrets()
	_, base := f.stateWorkspace("maintain")
	plain := decodeVar(t, f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"region","value":"a","category":"terraform"`)))
	secret := decodeVar(t, f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"token","value":"s1","category":"terraform","sensitive":true`)))
	patch := func(v varDoc, attrs string) *httptest.ResponseRecorder {
		return f.do(http.MethodPatch, base+"/vars/"+v.ID, f.dev, varPatch(v.ID, attrs))
	}

	rec := patch(plain, `"description":"where","hcl":true,"value":"\"b\""`)
	got := decodeVar(t, rec)
	if rec.Code != http.StatusOK || got.Attributes.Description != "where" || !got.Attributes.HCL || *got.Attributes.Value != `"b"` ||
		got.Attributes.VersionID == plain.Attributes.VersionID {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	// hcl is checked against the stored value when the value is not sent.
	f.exec(`UPDATE variables SET hcl = false WHERE id = $1`, plain.ID)
	if rec := patch(plain, `"value":"1\ny = 2"`); rec.Code != http.StatusOK {
		t.Fatalf("a string value: %d %s", rec.Code, rec.Body)
	}
	if rec := patch(plain, `"hcl":true`); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("hcl on a stored value of two assignments: %d %s", rec.Code, rec.Body)
	}
	// Renaming to a forbidden environment variable is refused and audited.
	if rec := patch(plain, `"category":"env","key":"TF_LOG","value":"x"`); rec.Code != http.StatusUnprocessableEntity || f.deniedCount("variable.update") != 1 {
		t.Errorf("forbidden rename: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPatch, base+"/vars/"+plain.ID, f.dev, varPatch(secret.ID, `"value":"x"`)); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("data.id of another variable: %d", rec.Code)
	}

	// Of a sensitive variable only the value changes; the same other
	// attributes may be sent again.
	// The answer's value is null. The new value must not appear as a JSON
	// string; a bare substring check would also match random IDs in the
	// answer (var-WpVs2zn… failed CI on 2026-11-28).
	rec = patch(secret, `"key":"token","category":"terraform","sensitive":true,"value":"s2"`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"value":null`) || strings.Contains(rec.Body.String(), `"s2"`) {
		t.Errorf("new sensitive value: %d %s", rec.Code, rec.Body)
	}
	for _, attrs := range []string{`"description":"x"`, `"sensitive":false`, `"key":"other"`} {
		if rec := patch(secret, attrs); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("sensitive %s: %d %s", attrs, rec.Code, rec.Body)
		}
	}
	var changed string
	if err := f.admin.QueryRow(context.Background(), `SELECT details->>'changed' FROM audit_log WHERE action = 'variable.update' AND target_id = $1 AND outcome = 'success'`, secret.ID).Scan(&changed); err != nil || changed != `["value"]` {
		t.Errorf("audited change %q, %v", changed, err)
	}

	if rec := f.do(http.MethodDelete, base+"/vars/"+secret.ID, f.dev, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodGet, base+"/vars/"+secret.ID, f.dev, ""); rec.Code != http.StatusNotFound {
		t.Errorf("after delete: %d", rec.Code)
	}
	if rec := f.do(http.MethodDelete, base+"/vars/"+secret.ID, f.dev, ""); rec.Code != http.StatusNotFound {
		t.Errorf("delete again: %d", rec.Code)
	}
}

// statecairn-value-version is kept with a value, shown only when set, and
// cleared by a value sent without one.
func TestVariablesValueVersion(t *testing.T) {
	f := newFixture(t)
	f.withSecrets()
	_, base := f.stateWorkspace("maintain")
	stored := func(varID string) *int {
		t.Helper()
		var v *int
		if err := f.admin.QueryRow(context.Background(), `SELECT value_version FROM variables WHERE id = $1`, varID).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	shown := func(rec *httptest.ResponseRecorder) string {
		t.Helper()
		var d struct {
			Data struct {
				Attributes map[string]json.RawMessage `json:"attributes"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		return string(d.Data.Attributes["statecairn-value-version"])
	}
	rec := f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"token","value":"s1","category":"env","sensitive":true,"statecairn-value-version":1`))
	if rec.Code != http.StatusCreated || shown(rec) != "1" {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	secret := decodeVar(t, rec)
	if v := stored(secret.ID); v == nil || *v != 1 {
		t.Errorf("stored %v", v)
	}
	patch := func(attrs string) *httptest.ResponseRecorder {
		return f.do(http.MethodPatch, base+"/vars/"+secret.ID, f.dev, varPatch(secret.ID, attrs))
	}
	// A sensitive variable may take a new value with a new version.
	if rec := patch(`"value":"s2","statecairn-value-version":2`); rec.Code != http.StatusOK || shown(rec) != "2" {
		t.Errorf("update: %d %s", rec.Code, rec.Body)
	}
	// Refused: a version without the value, below 1, above the column's
	// integer, not a number.
	for _, attrs := range []string{`"statecairn-value-version":3`, `"value":"s3","statecairn-value-version":0`, `"value":"s3","statecairn-value-version":2147483648`} {
		if rec := patch(attrs); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s", attrs, rec.Code, rec.Body)
		}
	}
	if rec := patch(`"value":"s3","statecairn-value-version":"3"`); rec.Code != http.StatusBadRequest {
		t.Errorf("a string version: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"other","category":"env","statecairn-value-version":1`)); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("create with a version and no value: %d %s", rec.Code, rec.Body)
	}
	if v := stored(secret.ID); v == nil || *v != 2 {
		t.Errorf("stored %v after refusals", v)
	}
	// Other attributes leave it; a value without a version clears it.
	if rec := patch(`"sensitive":true`); rec.Code != http.StatusOK || shown(rec) != "2" {
		t.Errorf("no change: %d %s", rec.Code, rec.Body)
	}
	if rec := patch(`"value":"s4"`); rec.Code != http.StatusOK || shown(rec) != "" {
		t.Errorf("value without a version: %d %s", rec.Code, rec.Body)
	}
	if v := stored(secret.ID); v != nil {
		t.Errorf("stored %d, want none", *v)
	}
	var details string
	if err := f.admin.QueryRow(context.Background(), `SELECT string_agg(details->>'value_version', ',' ORDER BY id) FROM audit_log
WHERE action IN ('variable.create', 'variable.update') AND target_id = $1 AND outcome = 'success'`, secret.ID).Scan(&details); err != nil {
		t.Fatal(err)
	}
	// The JSON null of the last update reads as SQL NULL, which
	// string_agg leaves out.
	if details != "1,2" {
		t.Errorf("audited versions %q", details)
	}
	var nulls int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE target_id = $1 AND details->'value_version' = 'null'::jsonb`, secret.ID).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("%d updates audited as clearing the version, %v", nulls, err)
	}
	// A variable without one does not show it.
	plain := f.do(http.MethodPost, base+"/vars", f.dev, varBody(`"key":"region","value":"a","category":"terraform"`))
	if shown(plain) != "" {
		t.Errorf("shown %s", plain.Body)
	}
}

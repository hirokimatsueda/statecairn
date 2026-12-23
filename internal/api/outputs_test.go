package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/statestore"
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestParseStateOutputs(t *testing.T) {
	outs, values, err := parseStateOutputs(b64(`{
  "b": {"sensitive": true, "type": "string", "value": "secret"},
  "a": {"sensitive": false, "type": ["object", {"x": "number"}], "value": {"x": 1}},
  "n": {"sensitive": false, "type": "string"}
}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 3 || outs[0].name != "a" || outs[1].name != "b" || !outs[1].sensitive || string(outs[0].typ) != `["object", {"x": "number"}]` {
		t.Fatalf("outputs = %+v", outs)
	}
	var v map[string]json.RawMessage
	if err := json.Unmarshal(values, &v); err != nil || string(v["b"]) != `"secret"` || string(v["n"]) != "null" {
		t.Fatalf("values = %s, %v", values, err)
	}
	if simpleType(outs[0].typ) != "object" || simpleType(outs[1].typ) != "string" {
		t.Errorf("simple types: %q %q", simpleType(outs[0].typ), simpleType(outs[1].typ))
	}

	for name, in := range map[string]string{
		"not base64":     "%%%",
		"not an object":  b64(`[]`),
		"bad name":       b64(`{"1x": {"sensitive": false, "type": "string", "value": "v"}}`),
		"no sensitive":   b64(`{"x": {"type": "string", "value": "v"}}`),
		"no type":        b64(`{"x": {"sensitive": false, "value": "v"}}`),
		"type not a cty": b64(`{"x": {"sensitive": false, "type": 5, "value": "v"}}`),
		"too many":       b64(manyOutputs(statestore.MaxOutputs + 1)),
	} {
		if _, _, err := parseStateOutputs(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func manyOutputs(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = `"o` + strconv.Itoa(i) + `":{"sensitive":false,"type":"string","value":"v"}`
	}
	return "{" + strings.Join(items, ",") + "}"
}

type outputsDoc struct {
	Data []struct {
		ID         string `json:"id"`
		Attributes struct {
			Name         string          `json:"name"`
			Sensitive    bool            `json:"sensitive"`
			Type         string          `json:"type"`
			Value        json.RawMessage `json:"value"`
			DetailedType json.RawMessage `json:"detailed-type"`
		} `json:"attributes"`
	} `json:"data"`
}

func TestOutputs(t *testing.T) {
	f := newFixture(t)
	_, kms := f.withStatesKMS()
	wsID, base := f.stateWorkspace("write")
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")

	bad := svBody(1, "st", `,"json-state-outputs":"`+b64(`{"x":{"type":"string"}}`)+`"`)
	if rec := f.do(http.MethodPost, base+"/state-versions", f.dev, bad); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("invalid outputs: %d %s", rec.Code, rec.Body)
	}

	outputs := `{"plain":{"sensitive":false,"type":"string","value":"hello"},"secret":{"sensitive":true,"type":"string","value":"s3cr3t"}}`
	d := decodeSV(t, f.do(http.MethodPost, base+"/state-versions", f.dev, svBody(1, "st", `,"json-state-outputs":"`+b64(outputs)+`"`)))
	if rec := f.put(*d.Data.Attributes.UploadURL, "st"); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d", rec.Code)
	}
	f.do(http.MethodPost, base+"/actions/unlock", f.dev, "")
	var sealed []byte
	if err := f.admin.QueryRow(context.Background(), `SELECT outputs_ciphertext FROM state_versions WHERE id = $1`, d.Data.ID).Scan(&sealed); err != nil || strings.Contains(string(sealed), "s3cr3t") || len(sealed) == 0 {
		t.Fatalf("stored outputs: %q %v", sealed, err)
	}

	// X-1 for read: the sensitive value is null.
	f.exec("UPDATE project_team_roles SET role = 'read' WHERE team_id = 'team-dev'")
	rec := f.do(http.MethodGet, base+"/current-state-version-outputs", f.dev, "")
	var list outputsDoc
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Data) != 2 {
		t.Fatalf("X-1: %d %s", rec.Code, rec.Body)
	}
	plain, secret := list.Data[0], list.Data[1]
	if plain.Attributes.Name != "plain" || string(plain.Attributes.Value) != `"hello"` || string(plain.Attributes.DetailedType) != `"string"` || plain.Attributes.Type != "string" {
		t.Errorf("plain = %+v", plain)
	}
	if !secret.Attributes.Sensitive || string(secret.Attributes.Value) != "null" || strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Errorf("secret in X-1: %s", rec.Body)
	}

	// X-2: read may read the plain output but not the sensitive one.
	if rec := f.do(http.MethodGet, "/api/v2/state-version-outputs/"+plain.ID, f.dev, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"hello"`) {
		t.Errorf("X-2 plain as read: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodGet, "/api/v2/state-version-outputs/"+secret.ID, f.dev, ""); rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Errorf("X-2 secret as read: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodGet, "/api/v2/state-version-outputs/"+secret.ID, f.outsider, ""); rec.Code != http.StatusNotFound {
		t.Errorf("X-2 from another organization: %d", rec.Code)
	}
	f.exec("UPDATE project_team_roles SET role = 'write' WHERE team_id = 'team-dev'")
	if rec := f.do(http.MethodGet, "/api/v2/state-version-outputs/"+secret.ID, f.dev, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"s3cr3t"`) {
		t.Errorf("X-2 secret as write: %d %s", rec.Code, rec.Body)
	}
	var audited int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'state_version_output.read' AND target_id = $1`, secret.ID).Scan(&audited); err != nil || audited != 1 {
		t.Errorf("sensitive reads audited: %d %v", audited, err)
	}

	// The version lists its outputs.
	sv := f.do(http.MethodGet, "/api/v2/state-versions/"+d.Data.ID, f.dev, "").Body.String()
	if !strings.Contains(sv, plain.ID) || !strings.Contains(sv, secret.ID) {
		t.Errorf("state version relationships: %s", sv)
	}

	// Only sensitive outputs: X-1 needs no decryption.
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")
	d = decodeSV(t, f.do(http.MethodPost, base+"/state-versions", f.dev, svBody(2, "st2", `,"json-state-outputs":"`+b64(`{"secret":{"sensitive":true,"type":"string","value":"s"}}`)+`"`)))
	f.put(*d.Data.Attributes.UploadURL, "st2")
	f.do(http.MethodPost, base+"/actions/unlock", f.dev, "")
	_, before := kms.Calls()
	if rec := f.do(http.MethodGet, base+"/current-state-version-outputs", f.dev, ""); rec.Code != http.StatusOK {
		t.Fatalf("X-1: %d", rec.Code)
	}
	if _, after := kms.Calls(); after != before {
		t.Errorf("X-1 with only sensitive outputs decrypted %d times", after-before)
	}

	// A workspace without State has no outputs.
	other := f.createWS(wsBody("ws-empty", ""))
	if rec := f.do(http.MethodGet, "/api/v2/workspaces/"+other+"/current-state-version-outputs", f.owner, ""); rec.Code != http.StatusNotFound {
		t.Errorf("X-1 without State: %d", rec.Code)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM state_version_outputs o JOIN state_versions sv ON sv.id = o.state_version_id WHERE sv.workspace_id = $1`, wsID).Scan(&n); err != nil || n != 3 {
		t.Errorf("output rows: %d %v", n, err)
	}
}

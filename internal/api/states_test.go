package api

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
)

const testPublicURL = "https://statecairn.example.com"

// withStates gives the fixture's handler State storage on fakes.
func (f *fixture) withStates() *fakeaws.S3 {
	s3, _ := f.withStatesKMS()
	return s3
}

func (f *fixture) withStatesKMS() (*fakeaws.S3, *fakeaws.KMS) {
	f.t.Helper()
	s3, kms := fakeaws.NewS3(), fakeaws.NewKMS()
	env, err := envelope.New(kms, fakeaws.AliasARN)
	if err != nil {
		f.t.Fatal(err)
	}
	store, err := statestore.New(s3, env)
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = NewHandler(f.app, Options{PublicURL: testPublicURL, States: store})
	return s3, kms
}

type svDoc struct {
	Data struct {
		ID         string `json:"id"`
		Attributes struct {
			Status      string  `json:"status"`
			Serial      int64   `json:"serial"`
			UploadURL   *string `json:"hosted-state-upload-url"`
			JSONUpload  *string `json:"hosted-json-state-upload-url"`
			DownloadURL *string `json:"hosted-state-download-url"`
		} `json:"attributes"`
	} `json:"data"`
}

func svBody(serial int64, state string, extra string) string {
	sum := md5.Sum([]byte(state))
	return fmt.Sprintf(`{"data":{"type":"state-versions","attributes":{"serial":%d,"md5":%q,"lineage":"l-1"%s}}}`, serial, hex.EncodeToString(sum[:]), extra)
}

// put sends body to a capability URL without a Bearer token, as the CLI
// does (compat S-7).
func (f *fixture) put(url, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	r := httptest.NewRequest(http.MethodPut, strings.TrimPrefix(url, testPublicURL), strings.NewReader(body))
	r.Header.Set("Content-Type", "application/octet-stream")
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	return rec
}

func decodeSV(t *testing.T, rec *httptest.ResponseRecorder) svDoc {
	t.Helper()
	var d svDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return d
}

// stateWorkspace creates ws-dev in dev-project, where team-dev has role,
// and returns its ID and the paths of its actions.
func (f *fixture) stateWorkspace(role string) (wsID, base string) {
	f.t.Helper()
	wsID = f.createWS(wsBody("ws-dev", `,"relationships":{"project":{"data":{"type":"projects","id":"prj-dev"}}}`))
	f.exec("UPDATE project_team_roles SET role = $1 WHERE team_id = 'team-dev'", role)
	return wsID, "/api/v2/workspaces/" + wsID
}

func TestStateWithoutStorage(t *testing.T) {
	f := newFixture(t)
	_, base := f.stateWorkspace("write")
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")
	if rec := f.do(http.MethodPost, base+"/state-versions", f.dev, svBody(1, "s", "")); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "not configured") {
		t.Errorf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := f.put(testPublicURL+"/capability/v1/"+strings.Repeat("A", 43), "s"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("upload: %d", rec.Code)
	}
}

func TestCreateStateVersionRules(t *testing.T) {
	f := newFixture(t)
	f.withStates()
	_, base := f.stateWorkspace("read")
	create := func(token, body string) *httptest.ResponseRecorder {
		return f.do(http.MethodPost, base+"/state-versions", token, body)
	}

	if rec := create(f.dev, svBody(1, "s", "")); rec.Code != http.StatusForbidden {
		t.Errorf("read: %d", rec.Code)
	}
	f.exec("UPDATE project_team_roles SET role = 'write' WHERE team_id = 'team-dev'")
	if rec := create(f.dev, svBody(1, "s", "")); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "locked by you") {
		t.Errorf("unlocked: %d %s", rec.Code, rec.Body)
	}
	f.do(http.MethodPost, base+"/actions/lock", f.owner, "")
	if rec := create(f.dev, svBody(1, "s", "")); rec.Code != http.StatusConflict {
		t.Errorf("locked by another team: %d", rec.Code)
	}
	f.do(http.MethodPost, base+"/actions/force-unlock", f.owner, "")
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")

	for name, body := range map[string]string{
		"bad md5":        `{"data":{"type":"state-versions","attributes":{"serial":1,"md5":"XYZ"}}}`,
		"no serial":      `{"data":{"type":"state-versions","attributes":{"md5":"` + strings.Repeat("a", 32) + `"}}}`,
		"negative":       svBody(-1, "s", ""),
		"inline state":   svBody(1, "s", `,"state":"cw=="`),
		"json state":     svBody(1, "s", `,"json-state":"e30="`),
		"unknown":        svBody(1, "s", `,"other":1`),
		"long lineage":   strings.Replace(svBody(1, "s", ""), `"l-1"`, `"`+strings.Repeat("l", 129)+`"`, 1),
		"run relation":   strings.Replace(svBody(1, "s", ""), `}}}`, `},"relationships":{"run":{"data":{"type":"runs","id":"run-x"}}}}}`, 1),
		"wrong type":     strings.Replace(svBody(1, "s", ""), "state-versions", "workspaces", 1),
		"bad attributes": `{"data":{"type":"state-versions","attributes":{"serial":"one"}}}`,
	} {
		if rec := create(f.dev, body); rec.Code < 400 || rec.Code >= 500 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}

	// A valid request; json-state-outputs is accepted.
	rec := create(f.dev, svBody(5, "state-5", `,"force":true,"json-state-outputs":"e30="`))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	d := decodeSV(t, rec)
	if d.Data.Attributes.Status != "pending" || d.Data.Attributes.UploadURL == nil || d.Data.Attributes.JSONUpload == nil || d.Data.Attributes.DownloadURL != nil ||
		!strings.HasPrefix(*d.Data.Attributes.UploadURL, testPublicURL+"/capability/v1/") {
		t.Fatalf("created: %s", rec.Body)
	}
	// The upload must match the declared md5; a mismatch leaves it pending.
	if rec := f.put(*d.Data.Attributes.UploadURL, "something else"); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("md5 mismatch: %d %s", rec.Code, rec.Body)
	}
	// The URL worked once, even though the upload was refused.
	if rec := f.put(*d.Data.Attributes.UploadURL, "state-5"); rec.Code != http.StatusNotFound {
		t.Errorf("second use: %d", rec.Code)
	}
	// While pending, a normal unlock answers 503 with the phrase go-tfe
	// recognizes; a force unlock discards the version.
	if rec := f.do(http.MethodPost, base+"/actions/unlock", f.dev, ""); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "latest state version is still pending") {
		t.Errorf("unlock while pending: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPost, base+"/actions/force-unlock", f.owner, ""); rec.Code != http.StatusOK {
		t.Fatalf("force unlock: %d %s", rec.Code, rec.Body)
	}
	var status string
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM state_versions WHERE id = $1`, d.Data.ID).Scan(&status); err != nil || status != "discarded" {
		t.Errorf("after force unlock: %q %v", status, err)
	}
	// The discarded version's serial may be used again.
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")
	rec = create(f.dev, svBody(5, "state-5", ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create again: %d %s", rec.Code, rec.Body)
	}
	stale := decodeSV(t, rec)
	// The lock holder may create again while a version is pending (an
	// interrupted upload): the pending one is discarded, and
	// its URL no longer works.
	rec = create(f.dev, svBody(5, "state-5", ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create over a pending version: %d %s", rec.Code, rec.Body)
	}
	d = decodeSV(t, rec)
	if err := f.admin.QueryRow(context.Background(), `SELECT status FROM state_versions WHERE id = $1`, stale.Data.ID).Scan(&status); err != nil || status != "discarded" {
		t.Errorf("replaced pending version: %q %v", status, err)
	}
	if rec := f.put(*stale.Data.Attributes.UploadURL, "state-5"); rec.Code != http.StatusConflict {
		t.Errorf("upload to a replaced version: %d %s", rec.Code, rec.Body)
	}
	if rec := f.put(*d.Data.Attributes.UploadURL, "state-5"); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	// Not greater than the current serial, with or without force.
	for _, s := range []int64{4, 5} {
		if rec := create(f.dev, svBody(s, "s", `,"force":true`)); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "serial must be greater") {
			t.Errorf("serial %d: %d %s", s, rec.Code, rec.Body)
		}
	}
	// No serial at or above 2^53, so a greater one always
	// remains for the next writer.
	for _, s := range []int64{1 << 53, 9223372036854775807} {
		if rec := create(f.dev, svBody(s, "s", "")); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("serial %d: %d %s", s, rec.Code, rec.Body)
		}
	}
	if rec := create(f.dev, svBody(1<<53-1, "s", "")); rec.Code != http.StatusCreated {
		t.Errorf("serial 2^53-1: %d %s", rec.Code, rec.Body)
	}
}

// The JSON State is accepted while the version is pending, or within a
// minute after the State finalized it (the CLI sends both at once); later,
// its URL no longer works.
func TestJSONUploadWindow(t *testing.T) {
	f := newFixture(t)
	f.withStates()
	_, base := f.stateWorkspace("write")
	version := func(serial int64) svDoc {
		t.Helper()
		f.do(http.MethodPost, base+"/actions/lock", f.dev, "")
		d := decodeSV(t, f.do(http.MethodPost, base+"/state-versions", f.dev, svBody(serial, "st", "")))
		if rec := f.put(*d.Data.Attributes.UploadURL, "st"); rec.Code != http.StatusOK {
			t.Fatalf("upload: %d", rec.Code)
		}
		f.do(http.MethodPost, base+"/actions/unlock", f.dev, "")
		return d
	}
	d := version(1)
	if rec := f.put(*d.Data.Attributes.JSONUpload, `{"format_version":"1.0"}`); rec.Code != http.StatusOK {
		t.Errorf("JSON just after the State: %d %s", rec.Code, rec.Body)
	}
	d = version(2)
	f.exec("UPDATE state_versions SET finalized_at = now() - interval '2 minutes', created_at = now() - interval '3 minutes' WHERE id = $1", d.Data.ID)
	if rec := f.put(*d.Data.Attributes.JSONUpload, `{"format_version":"1.0"}`); rec.Code != http.StatusConflict {
		t.Errorf("JSON two minutes after the State: %d %s", rec.Code, rec.Body)
	}
}

// Uploads and downloads that do not fit in the memory budget are refused
// with 503 before the URL is used up.
func TestBodyBudget(t *testing.T) {
	f := newFixture(t)
	s3, kms := fakeaws.NewS3(), fakeaws.NewKMS()
	env, err := envelope.New(kms, fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	store, err := statestore.New(s3, env)
	if err != nil {
		t.Fatal(err)
	}
	// Room for one 10-byte body (twice its size) but not for 11 bytes.
	f.handler = NewHandler(f.app, Options{PublicURL: testPublicURL, States: store, bodyBudget: 20})
	_, base := f.stateWorkspace("write")
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")
	d := decodeSV(t, f.do(http.MethodPost, base+"/state-versions", f.dev, svBody(1, "0123456789", "")))

	if rec := f.put(*d.Data.Attributes.UploadURL, "01234567890"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("upload over the budget: %d %s", rec.Code, rec.Body)
	}
	// The refusal did not use up the URL.
	if rec := f.put(*d.Data.Attributes.UploadURL, "0123456789"); rec.Code != http.StatusOK {
		t.Fatalf("upload within the budget: %d %s", rec.Code, rec.Body)
	}
	f.do(http.MethodPost, base+"/actions/unlock", f.dev, "")
	cur := decodeSV(t, f.do(http.MethodGet, base+"/current-state-version", f.dev, ""))
	r := httptest.NewRequest(http.MethodGet, strings.TrimPrefix(*cur.Data.Attributes.DownloadURL, testPublicURL), nil)
	r.Header.Set("Authorization", "Bearer "+f.dev)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
		t.Errorf("download within the budget: %d %q", rec.Code, rec.Body)
	}

	b := newByteBudget(10)
	if !b.tryAcquire(6) || b.tryAcquire(5) || !b.tryAcquire(4) || b.tryAcquire(1) || b.tryAcquire(-1) {
		t.Error("budget arithmetic")
	}
	b.release(6)
	if !b.tryAcquire(6) {
		t.Error("released bytes not reusable")
	}
}

func TestStateUploadAndDownload(t *testing.T) {
	f := newFixture(t)
	s3 := f.withStates()
	wsID, base := f.stateWorkspace("write")
	f.do(http.MethodPost, base+"/actions/lock", f.dev, "")
	d := decodeSV(t, f.do(http.MethodPost, base+"/state-versions", f.dev, svBody(1, "the-state", "")))

	// No current version until the State is uploaded; the JSON State may
	// come first.
	if rec := f.do(http.MethodGet, base+"/current-state-version", f.dev, ""); rec.Code != http.StatusNotFound {
		t.Errorf("current while pending: %d", rec.Code)
	}
	if rec := f.put(*d.Data.Attributes.JSONUpload, `{"format_version":"1.0"}`); rec.Code != http.StatusOK {
		t.Fatalf("json upload: %d %s", rec.Code, rec.Body)
	}
	if rec := f.put(*d.Data.Attributes.UploadURL, "the-state"); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(http.MethodPost, base+"/actions/unlock", f.dev, ""); rec.Code != http.StatusOK {
		t.Fatalf("unlock: %d %s", rec.Code, rec.Body)
	}
	for key, body := range s3.Objects() {
		if strings.Contains(string(body), "the-state") || strings.Contains(string(body), "format_version") {
			t.Errorf("%s stores plaintext", key)
		}
	}

	cur := decodeSV(t, f.do(http.MethodGet, base+"/current-state-version", f.dev, ""))
	if cur.Data.ID != d.Data.ID || cur.Data.Attributes.Status != "finalized" || cur.Data.Attributes.DownloadURL == nil || cur.Data.Attributes.UploadURL != nil {
		t.Fatalf("current: %+v", cur)
	}
	download := strings.TrimPrefix(*cur.Data.Attributes.DownloadURL, testPublicURL)
	get := func(token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, download, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, r)
		return rec
	}
	if rec := get(f.dev); rec.Code != http.StatusOK || rec.Body.String() != "the-state" || rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("download: %d %q", rec.Code, rec.Body)
	}
	// Both the URL and the Bearer token are needed, and the caller must
	// be allowed to read State (plan and above. A5, revised 2026-12-11).
	if rec := get(""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d", rec.Code)
	}
	if rec := get(f.outsider); rec.Code != http.StatusNotFound {
		t.Errorf("another organization: %d", rec.Code)
	}
	f.exec("UPDATE project_team_roles SET role = 'plan' WHERE team_id = 'team-dev'")
	if rec := get(f.dev); rec.Code != http.StatusOK || rec.Body.String() != "the-state" {
		t.Errorf("plan role: %d %q", rec.Code, rec.Body)
	}
	f.exec("UPDATE project_team_roles SET role = 'read' WHERE team_id = 'team-dev'")
	if rec := get(f.dev); rec.Code != http.StatusForbidden {
		t.Errorf("read role: %d", rec.Code)
	}
	if c := decodeSV(t, f.do(http.MethodGet, base+"/current-state-version", f.dev, "")); c.Data.Attributes.DownloadURL != nil {
		t.Errorf("read role was given a download URL")
	}
	if rec := f.do(http.MethodGet, "/api/v2/state-versions/"+d.Data.ID, f.outsider, ""); rec.Code != http.StatusNotFound {
		t.Errorf("S-8 from another organization: %d", rec.Code)
	}

	var downloads int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'state_version.download'`).Scan(&downloads); err != nil || downloads != 2 {
		t.Errorf("download audit entries: %d %v", downloads, err)
	}

	// Deleting the workspace removes its versions, with the application
	// role's privileges.
	if rec := f.do(http.MethodDelete, "/api/v2/organizations/example-org/workspaces/ws-dev", f.owner, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete workspace: %d %s", rec.Code, rec.Body)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM state_versions WHERE workspace_id = $1`, wsID).Scan(&n); err != nil || n != 0 {
		t.Errorf("state versions after delete: %d %v", n, err)
	}
}

// Safe delete (W-8) refuses a workspace whose current State manages
// resources, or may, as counted from its JSON State; force delete (W-7)
// does not look.
func TestSafeDeleteCountsResources(t *testing.T) {
	f := newFixture(t)
	f.withStates()
	withState := func(name, jsonState string) {
		t.Helper()
		wsID := f.createWS(wsBody(name, ""))
		base := "/api/v2/workspaces/" + wsID
		f.do(http.MethodPost, base+"/actions/lock", f.owner, "")
		d := decodeSV(t, f.do(http.MethodPost, base+"/state-versions", f.owner, svBody(1, "st", "")))
		if jsonState != "" {
			if rec := f.put(*d.Data.Attributes.JSONUpload, jsonState); rec.Code != http.StatusOK {
				t.Fatalf("%s: json upload %d", name, rec.Code)
			}
		}
		if rec := f.put(*d.Data.Attributes.UploadURL, "st"); rec.Code != http.StatusOK {
			t.Fatalf("%s: upload %d", name, rec.Code)
		}
		f.do(http.MethodPost, base+"/actions/unlock", f.owner, "")
	}
	withState("managing", `{"format_version":"1.0","values":{"root_module":{"resources":[{"mode":"managed"},{"mode":"data"}]}}}`)
	withState("data-only", `{"format_version":"1.0","values":{"root_module":{"resources":[{"mode":"data"}]}}}`)
	withState("empty", `{"format_version":"1.0","terraform_version":"1.17.1"}`)
	withState("no-json", "")
	withState("unknown-format", `{"format_version":"2.0","values":{}}`)
	withState("forced", `{"format_version":"1.0","values":{"root_module":{"resources":[{"mode":"managed"}]}}}`)
	f.createWS(wsBody("stateless", ""))

	base := "/api/v2/organizations/example-org/workspaces/"
	for _, c := range []struct {
		name string
		want int
	}{
		{"managing", http.StatusConflict},
		{"no-json", http.StatusConflict},
		{"unknown-format", http.StatusConflict},
		{"data-only", http.StatusNoContent},
		{"empty", http.StatusNoContent},
		{"stateless", http.StatusNoContent},
	} {
		rec := f.do(http.MethodPost, base+c.name+"/actions/safe-delete", f.owner, "")
		if rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
		// go-tfe reads "locked" and "being processed" as other conditions.
		if rec.Code == http.StatusConflict && (strings.Contains(rec.Body.String(), "locked") || strings.Contains(rec.Body.String(), "being processed")) {
			t.Errorf("%s: detail would be misread by go-tfe: %s", c.name, rec.Body)
		}
	}
	if rec := f.do(http.MethodDelete, base+"forced", f.owner, ""); rec.Code != http.StatusNoContent {
		t.Errorf("force delete: %d %s", rec.Code, rec.Body)
	}
}

// Deleting a workspace removes its State objects from S3 after the
// deletion. A failure does not undo the deletion; the objects left
// are audited by key.
func TestDeleteWorkspaceRemovesStateObjects(t *testing.T) {
	f := newFixture(t)
	s3 := f.withStates()
	version := func(wsID string, serial int64, withJSON bool) {
		t.Helper()
		base := "/api/v2/workspaces/" + wsID
		f.do(http.MethodPost, base+"/actions/lock", f.owner, "")
		d := decodeSV(t, f.do(http.MethodPost, base+"/state-versions", f.owner, svBody(serial, "st", "")))
		if withJSON {
			f.put(*d.Data.Attributes.JSONUpload, `{"format_version":"1.0"}`)
		}
		f.put(*d.Data.Attributes.UploadURL, "st")
		f.do(http.MethodPost, base+"/actions/unlock", f.owner, "")
	}
	gone := f.createWS(wsBody("gone", ""))
	kept := f.createWS(wsBody("kept", ""))
	version(gone, 1, true)
	version(gone, 2, false)
	version(kept, 1, true)
	// A body stored for a version that never finalized (the upload failed
	// after S3) is removed too.
	f.do(http.MethodPost, "/api/v2/workspaces/"+gone+"/actions/lock", f.owner, "")
	pending := decodeSV(t, f.do(http.MethodPost, "/api/v2/workspaces/"+gone+"/state-versions", f.owner, svBody(3, "st", "")))
	if err := s3.Put(context.Background(), "state/"+f.boot.OrganizationID+"/"+gone+"/"+pending.Data.ID+".tfstate", []byte("sealed")); err != nil {
		t.Fatal(err)
	}
	f.do(http.MethodPost, "/api/v2/workspaces/"+gone+"/actions/force-unlock", f.owner, "")
	if n := len(s3.Objects()); n != 6 {
		t.Fatalf("objects before: %d", n)
	}

	if rec := f.do(http.MethodDelete, "/api/v2/organizations/example-org/workspaces/gone", f.owner, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	for key := range s3.Objects() {
		if strings.Contains(key, gone) {
			t.Errorf("object left: %s", key)
		}
	}
	if n := len(s3.Objects()); n != 2 {
		t.Errorf("objects after: %d, want the other workspace's 2", n)
	}
	var outcome string
	var removed int
	if err := f.admin.QueryRow(context.Background(), `SELECT outcome, (details->>'removed')::int FROM audit_log WHERE action = 'workspace.delete_state_objects' AND target_id = $1`, gone).Scan(&outcome, &removed); err != nil || outcome != "success" || removed != 6 { // both keys of 3 versions
		t.Errorf("audit: %s %d %v", outcome, removed, err)
	}

	// A failing delete still deletes the workspace and audits what is left.
	s3.FailDeletes(errors.New("access denied"))
	if rec := f.do(http.MethodDelete, "/api/v2/organizations/example-org/workspaces/kept", f.owner, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete with failing S3: %d %s", rec.Code, rec.Body)
	}
	var left []string
	if err := f.admin.QueryRow(context.Background(), `SELECT outcome, ARRAY(SELECT jsonb_array_elements_text(details->'not_removed')) FROM audit_log WHERE action = 'workspace.delete_state_objects' AND target_id = $1`, kept).Scan(&outcome, &left); err != nil || outcome != "error" || len(left) != 2 {
		t.Fatalf("audit of the failure: %s %v %v", outcome, left, err)
	}
	for _, key := range left {
		if !strings.HasPrefix(key, "state/"+f.boot.OrganizationID+"/"+kept+"/") {
			t.Errorf("audited key %q", key)
		}
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM workspaces WHERE id = $1`, kept).Scan(&n); err != nil || n != 0 {
		t.Errorf("workspace kept after a failed object delete: %d %v", n, err)
	}
}

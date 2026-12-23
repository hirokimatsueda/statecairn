package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/configarchive"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
)

// withConfigStorage gives the fixture's handler storage on fakes and the
// given archive limits, and returns the store to read objects back.
func (f *fixture) withConfigStorage(lim configarchive.Limits) (*fakeaws.S3, *fakeaws.KMS, *statestore.Store) {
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
	f.handler = NewHandler(f.app, Options{PublicURL: testPublicURL, States: store, ArchiveLimits: lim})
	return s3, kms, store
}

// tarGz packs name/body pairs as regular files.
func tarGz(t *testing.T, files ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for i := 0; i < len(files); i += 2 {
		if err := tw.WriteHeader(&tar.Header{Name: files[i], Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[i+1]))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type cvDoc struct {
	Data struct {
		ID         string `json:"id"`
		Attributes struct {
			AutoQueueRuns    bool            `json:"auto-queue-runs"`
			Error            *string         `json:"error"`
			ErrorMessage     *string         `json:"error-message"`
			Source           string          `json:"source"`
			Speculative      bool            `json:"speculative"`
			Provisional      bool            `json:"provisional"`
			Status           string          `json:"status"`
			StatusTimestamps json.RawMessage `json:"status-timestamps"`
			UploadURL        *string         `json:"upload-url"`
		} `json:"attributes"`
	} `json:"data"`
}

func decodeCV(t *testing.T, rec *httptest.ResponseRecorder) cvDoc {
	t.Helper()
	var d cvDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return d
}

// cvBody is what the CLI sends for plan (speculative), plan -out
// (provisional) and apply (neither).
func cvBody(attrs string) string {
	return `{"data":{"type":"configuration-versions","attributes":{` + attrs + `}}}`
}

const (
	cvSpeculative = `"auto-queue-runs":false,"speculative":true,"provisional":false`
	cvProvisional = `"auto-queue-runs":false,"speculative":false,"provisional":true`
	cvApply       = `"auto-queue-runs":false,"speculative":false,"provisional":false`
)

func (f *fixture) putBytes(url string, body []byte) *httptest.ResponseRecorder {
	return f.put(url, string(body))
}

func TestConfigVersionUpload(t *testing.T) {
	f := newFixture(t)
	s3, kms, store := f.withConfigStorage(configarchive.Limits{})
	wsID, base := f.stateWorkspace("write")

	rec := f.do(http.MethodPost, base+"/configuration-versions", f.dev, cvBody(cvApply))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	cv := decodeCV(t, rec)
	a := cv.Data.Attributes
	if !strings.HasPrefix(cv.Data.ID, "cv-") || a.Status != "pending" || a.AutoQueueRuns || a.Speculative || a.Provisional || a.Source != "tfe-api" ||
		string(a.StatusTimestamps) != "{}" || a.UploadURL == nil || !strings.HasPrefix(*a.UploadURL, testPublicURL+"/capability/v1/") {
		t.Fatalf("created: %s", rec.Body)
	}

	archive := tarGz(t, "main.tf", "terraform {}\n", "modules/x/main.tf", "variable \"v\" {}\n")
	generated, _ := kms.Calls()
	if rec := f.putBytes(*a.UploadURL, archive); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	if g, _ := kms.Calls(); g-generated != 1 {
		t.Errorf("GenerateDataKey calls for one upload: %d", g-generated)
	}
	// The URL works once.
	if rec := f.putBytes(*a.UploadURL, archive); rec.Code != http.StatusNotFound {
		t.Errorf("second upload: %d", rec.Code)
	}

	got := decodeCV(t, f.do(http.MethodGet, "/api/v2/configuration-versions/"+cv.Data.ID, f.dev, ""))
	if got.Data.Attributes.Status != "uploaded" || got.Data.Attributes.UploadURL != nil || got.Data.Attributes.ErrorMessage != nil {
		t.Errorf("read: %+v", got.Data.Attributes)
	}

	key := "config/" + f.boot.OrganizationID + "/" + wsID + "/" + cv.Data.ID + ".tar.gz"
	if sealed, ok := s3.Objects()[key]; !ok || bytes.Contains(sealed, archive[:16]) {
		t.Fatalf("stored objects: %v", s3.Objects())
	}
	plain, err := store.Get(context.Background(), statestore.Object{Org: f.boot.OrganizationID, Workspace: wsID, ID: cv.Data.ID, Kind: statestore.Config})
	if err != nil || !bytes.Equal(plain, archive) {
		t.Fatalf("stored archive differs: %v", err)
	}
	var digest []byte
	var objectKey string
	var size int64
	if err := f.admin.QueryRow(context.Background(), `SELECT sha256, object_key, size_bytes FROM configuration_versions WHERE id = $1`, cv.Data.ID).Scan(&digest, &objectKey, &size); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(archive)
	if !bytes.Equal(digest, want[:]) || objectKey != key || size != int64(len(archive)) {
		t.Errorf("row: %x %s %d", digest, objectKey, size)
	}
	for _, action := range []string{"configuration_version.create", "configuration_version.upload"} {
		var outcome string
		if err := f.admin.QueryRow(context.Background(), `SELECT outcome FROM audit_log WHERE action = $1 AND target_id = $2`, action, cv.Data.ID).Scan(&outcome); err != nil || outcome != "success" {
			t.Errorf("audit %s: %q %v", action, outcome, err)
		}
	}

	// Deleting the workspace removes the archive too.
	if rec := f.do(http.MethodDelete, "/api/v2/organizations/example-org/workspaces/ws-dev", f.owner, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if len(s3.Objects()) != 0 {
		t.Errorf("objects left: %v", s3.Objects())
	}
}

func TestConfigVersionPermissions(t *testing.T) {
	f := newFixture(t)
	f.withConfigStorage(configarchive.Limits{})
	wsID, base := f.stateWorkspace("read")
	create := func(token, attrs string) int {
		return f.do(http.MethodPost, base+"/configuration-versions", token, cvBody(attrs)).Code
	}
	if c := create(f.dev, cvSpeculative); c != http.StatusForbidden {
		t.Errorf("read, speculative: %d", c)
	}
	f.exec("UPDATE project_team_roles SET role = 'plan' WHERE team_id = 'team-dev'")
	if c := create(f.dev, cvSpeculative); c != http.StatusCreated {
		t.Errorf("plan, speculative: %d", c)
	}
	for _, attrs := range []string{cvProvisional, cvApply} {
		if c := create(f.dev, attrs); c != http.StatusForbidden {
			t.Errorf("plan, %s: %d", attrs, c)
		}
	}
	f.exec("UPDATE project_team_roles SET role = 'write' WHERE team_id = 'team-dev'")
	for _, attrs := range []string{cvSpeculative, cvProvisional, cvApply} {
		if c := create(f.dev, attrs); c != http.StatusCreated {
			t.Errorf("write, %s: %d", attrs, c)
		}
	}
	if c := create(f.outsider, cvSpeculative); c != http.StatusNotFound {
		t.Errorf("outsider: %d", c)
	}
	if c := f.do(http.MethodPost, "/api/v2/workspaces/ws-missing/configuration-versions", f.owner, cvBody(cvSpeculative)).Code; c != http.StatusNotFound {
		t.Errorf("unknown workspace: %d", c)
	}

	var cvID string
	if err := f.admin.QueryRow(context.Background(), `SELECT id FROM configuration_versions WHERE workspace_id = $1 LIMIT 1`, wsID).Scan(&cvID); err != nil {
		t.Fatal(err)
	}
	if c := f.do(http.MethodGet, "/api/v2/configuration-versions/"+cvID, f.outsider, "").Code; c != http.StatusNotFound {
		t.Errorf("outsider read: %d", c)
	}
	f.exec("UPDATE project_team_roles SET role = 'read' WHERE team_id = 'team-dev'")
	if c := f.do(http.MethodGet, "/api/v2/configuration-versions/"+cvID, f.dev, "").Code; c != http.StatusOK {
		t.Errorf("read role read: %d", c)
	}
}

func TestConfigVersionRules(t *testing.T) {
	f := newFixture(t)
	_, base := f.stateWorkspace("write")
	create := func(body string) *httptest.ResponseRecorder {
		return f.do(http.MethodPost, base+"/configuration-versions", f.dev, body)
	}
	if rec := create(cvBody(cvSpeculative)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("without storage: %d", rec.Code)
	}
	f.withConfigStorage(configarchive.Limits{})
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"auto-queue-runs omitted": {cvBody(`"speculative":true`), http.StatusUnprocessableEntity},
		"auto-queue-runs true":    {cvBody(`"auto-queue-runs":true`), http.StatusUnprocessableEntity},
		"both kinds":              {cvBody(`"auto-queue-runs":false,"speculative":true,"provisional":true`), http.StatusUnprocessableEntity},
		"wrong type":              {`{"data":{"type":"runs","attributes":{"auto-queue-runs":false}}}`, http.StatusConflict},
	} {
		if rec := create(c.body); rec.Code != c.want {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	f.exec("UPDATE workspaces SET execution_mode = 'local' WHERE name = 'ws-dev'")
	if rec := create(cvBody(cvSpeculative)); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "local execution") {
		t.Errorf("local execution: %d %s", rec.Code, rec.Body)
	}
}

func TestConfigUploadRefusals(t *testing.T) {
	f := newFixture(t)
	s3, _, _ := f.withConfigStorage(configarchive.Limits{MaxCompressed: 4096})
	_, base := f.stateWorkspace("write")
	newCV := func() (id, url string) {
		cv := decodeCV(t, f.do(http.MethodPost, base+"/configuration-versions", f.dev, cvBody(cvSpeculative)))
		return cv.Data.ID, *cv.Data.Attributes.UploadURL
	}
	errored := func(id, wantMessage, wantOutcome string) {
		t.Helper()
		a := decodeCV(t, f.do(http.MethodGet, "/api/v2/configuration-versions/"+id, f.dev, "")).Data.Attributes
		if a.Status != "errored" || a.ErrorMessage == nil || !strings.Contains(*a.ErrorMessage, wantMessage) || a.Error != nil {
			t.Errorf("%s: %+v", id, a)
		}
		var outcome string
		if err := f.admin.QueryRow(context.Background(), `SELECT outcome FROM audit_log WHERE action = 'configuration_version.upload' AND target_id = $1`, id).Scan(&outcome); err != nil || outcome != wantOutcome {
			t.Errorf("%s audit: %q %v", id, outcome, err)
		}
	}

	id, url := newCV()
	rec := f.putBytes(url, tarGz(t, "../escape.tf", "x"))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "clean relative path") {
		t.Errorf("slip: %d %s", rec.Code, rec.Body)
	}
	errored(id, "clean relative path", "denied")

	id, url = newCV()
	if rec := f.putBytes(url, []byte("not an archive")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("garbage: %d %s", rec.Code, rec.Body)
	}
	errored(id, "not a valid tar.gz", "denied")

	id, url = newCV()
	big := make([]byte, 8192)
	rand.Read(big) // random bytes do not compress below 4096 bytes
	if rec := f.putBytes(url, tarGz(t, "big.bin", string(big))); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: %d %s", rec.Code, rec.Body)
	}
	errored(id, "larger than the limit", "denied")

	// A storage failure is a 500 (the CLI's retry then finds the URL used
	// up), and the version is errored.
	id, url = newCV()
	s3.FailPuts(errors.New("access denied"))
	if rec := f.putBytes(url, tarGz(t, "main.tf", "x")); rec.Code != http.StatusInternalServerError {
		t.Errorf("storage failure: %d %s", rec.Code, rec.Body)
	}
	errored(id, "could not be stored", "error")
	s3.FailPuts(nil)

	if len(s3.Objects()) != 0 {
		t.Errorf("refused archives were stored: %v", s3.Objects())
	}
}

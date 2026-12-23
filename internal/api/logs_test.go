package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/logs"
)

type phaseDoc struct {
	Data struct {
		Type       string `json:"type"`
		ID         string `json:"id"`
		Attributes struct {
			Status     string  `json:"status"`
			HasChanges *bool   `json:"has-changes"`
			LogReadURL *string `json:"log-read-url"`
		} `json:"attributes"`
	} `json:"data"`
}

func relID(t *testing.T, d runDoc, name string) string {
	t.Helper()
	var ref struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(d.Data.Relationships[name].Data, &ref); err != nil || ref.ID == "" {
		t.Fatalf("relationship %s: %s", name, d.Data.Relationships[name].Data)
	}
	return ref.ID
}

// get sends a GET without a Bearer token, as the CLI reads logs (R-11).
func (f *fixture) get(url string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, strings.TrimPrefix(url, testPublicURL), nil)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, r)
	return rec
}

func TestPlanAndLog(t *testing.T) {
	f := newFixture(t)
	f.withExecutor()
	wsID, _ := f.stateWorkspace("plan")
	run := decodeRun(t, f.createRun(f.dev, wsID, f.uploadedCV(wsID, true, false), cliApply))
	planID, applyID := relID(t, run, "plan"), relID(t, run, "apply")
	f.exec("UPDATE project_team_roles SET role = 'read' WHERE team_id = 'team-dev'")

	var plan phaseDoc
	rec := f.do(http.MethodGet, "/api/v2/plans/"+planID, f.dev, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || plan.Data.Type != "plans" || plan.Data.Attributes.Status != "queued" ||
		plan.Data.Attributes.HasChanges == nil || plan.Data.Attributes.LogReadURL == nil {
		t.Fatalf("R-10: %d %s", rec.Code, rec.Body)
	}
	url := *plan.Data.Attributes.LogReadURL
	if !strings.HasPrefix(url, testPublicURL+"/capability/v1/") {
		t.Fatalf("log URL %s", url)
	}
	if err := logs.Append(context.Background(), f.app, planID, 0, []byte("Plan: 0 to add\n")); err != nil {
		t.Fatal(err)
	}
	// Without a Bearer token, as the CLI sends it.
	rec = f.get(url + "?limit=1000&offset=0")
	if rec.Code != http.StatusOK || rec.Body.String() != "\x02Plan: 0 to add\n" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("R-11: %d %q %v", rec.Code, rec.Body, rec.Header())
	}
	f.exec("UPDATE plans SET status = 'finished' WHERE id = $1", planID)
	if rec := f.get(url + "?limit=1000&offset=7"); rec.Body.String() != "0 to add\n\x03" {
		t.Errorf("R-11 after the end: %q", rec.Body)
	}
	for _, q := range []string{"?offset=-1", "?limit=0", "?offset=x"} {
		if c := f.get(url + q).Code; c != http.StatusBadRequest {
			t.Errorf("%s: %d", q, c)
		}
	}
	if c := f.get(testPublicURL + "/capability/v1/" + strings.Repeat("A", 43)).Code; c != http.StatusNotFound {
		t.Errorf("unknown token: %d", c)
	}

	var apply phaseDoc
	if err := json.Unmarshal(f.do(http.MethodGet, "/api/v2/applies/"+applyID, f.dev, "").Body.Bytes(), &apply); err != nil ||
		apply.Data.Type != "applies" || apply.Data.Attributes.Status != "pending" || apply.Data.Attributes.HasChanges != nil || apply.Data.Attributes.LogReadURL == nil {
		t.Errorf("R-13: %+v %v", apply, err)
	}
	for _, p := range []string{"/api/v2/plans/" + planID, "/api/v2/applies/" + applyID, "/api/v2/plans/" + applyID, "/api/v2/applies/" + planID} {
		want := http.StatusNotFound
		if c := f.do(http.MethodGet, p, f.outsider, "").Code; c != want {
			t.Errorf("outsider %s: %d", p, c)
		}
	}
	// R-5 with include=plan carries the log URL too.
	if rec := f.do(http.MethodGet, "/api/v2/runs/"+run.Data.ID+"?include=plan", f.dev, ""); !strings.Contains(rec.Body.String(), `"log-read-url":"`+testPublicURL+"/capability/v1/") {
		t.Errorf("R-5 included plan: %s", rec.Body)
	}
}

package runnerapi

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/idtoken"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runner"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runs/runstest"
)

const (
	gcpProvider = "projects/123456789012/locations/global/workloadIdentityPools/statecairn/providers/prod"
	gcpPlanSA   = "tf-plan@example-project.iam.gserviceaccount.com"
	gcpApplySA  = "tf-apply@example-project.iam.gserviceaccount.com"
)

func (f *fixture) withTokens(tokens Tokens) {
	f.t.Helper()
	q, err := queue.New(f.app, queue.Config{Executor: runstest.NewExecutor()})
	if err != nil {
		f.t.Fatal(err)
	}
	if f.h, err = NewHandler(f.app, Options{Auth: f.auth, Queue: q, States: f.store, Secrets: f.secrets, Tokens: tokens}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) gcpCredential(token string) (int, runner.GCPCredential) {
	f.t.Helper()
	rec := f.do(http.MethodGet, "/gcp-credentials", token, nil)
	var g runner.GCPCredential
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil {
			f.t.Fatalf("%s: %v", rec.Body, err)
		}
	}
	return rec.Code, g
}

func testIssuer(t *testing.T) *idtoken.Issuer {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	iss, err := idtoken.NewIssuer("https://statecairn.example.com", &k.PublicKey, func(_ context.Context, d []byte) ([]byte, error) {
		return rsa.SignPKCS1v15(nil, k, crypto.SHA256, d)
	})
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

func payloadOf(t *testing.T, jwt string) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q", jwt)
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A workspace with Google Cloud settings gets, per phase, a token for
// that phase and its service account; the workspace's settings replace
// the project's; the handing out is audited without the token.
func TestGCPCredentials(t *testing.T) {
	f := newFixture(t)
	f.withTokens(testIssuer(t))
	var project string
	if err := f.admin.QueryRow(context.Background(), `SELECT project_id FROM workspaces WHERE id = $1`, f.ws).Scan(&project); err != nil {
		t.Fatal(err)
	}
	_, planTok := f.run("planning", true, runs.PlanPhase)

	// No settings: 204 and nothing audited.
	if rec := f.do(http.MethodGet, "/gcp-credentials", planTok, nil); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("no settings: %d %s", rec.Code, rec.Body)
	}

	// The project's settings.
	f.sql(`INSERT INTO gcp_credentials (organization_id, project_id, provider_name, plan_service_account, apply_service_account)
VALUES ($1, $2, $3, $4, $5)`, f.org, project, gcpProvider, gcpPlanSA, gcpApplySA)
	code, g := f.gcpCredential(planTok)
	if code != http.StatusOK || g.ServiceAccount != gcpPlanSA || g.ProviderAudience != "//iam.googleapis.com/"+gcpProvider {
		t.Fatalf("plan: %d %+v", code, g)
	}
	p := payloadOf(t, g.Token)
	if p["sub"] != "organization:"+f.org+":project:"+project+":workspace:"+f.ws+":run_phase:plan" ||
		p["aud"] != "//iam.googleapis.com/"+gcpProvider || p["statecairn_run_phase"] != "plan" || p["statecairn_workspace_name"] != "w" {
		t.Errorf("plan token %v", p)
	}
	if lifetime := p["exp"].(float64) - p["iat"].(float64); lifetime != 3600+60 {
		t.Errorf("plan token lasts %vs", lifetime)
	}
	if !g.ExpiresAt.Equal(time.Unix(int64(p["exp"].(float64)), 0)) {
		t.Errorf("expires_at %v", g.ExpiresAt)
	}

	// The workspace's own settings win; its audience goes into aud.
	f.sql(`INSERT INTO gcp_credentials (organization_id, workspace_id, provider_name, audience, plan_service_account, apply_service_account)
VALUES ($1, $2, $3, 'statecairn.example.com', 'ws-plan@example-project.iam.gserviceaccount.com', 'ws-apply@example-project.iam.gserviceaccount.com')`,
		f.org, f.ws, gcpProvider)
	code, g = f.gcpCredential(planTok)
	if code != http.StatusOK || g.ServiceAccount != "ws-plan@example-project.iam.gserviceaccount.com" || g.ProviderAudience != "//iam.googleapis.com/"+gcpProvider ||
		payloadOf(t, g.Token)["aud"] != "statecairn.example.com" {
		t.Fatalf("workspace settings: %d %+v", code, g)
	}

	// The apply gets the apply's service account, for the apply's time.
	f.sql(`UPDATE workspaces SET current_run_id = NULL, locked_by_kind = NULL, locked_by_id = NULL, locked_at = NULL WHERE id = $1`, f.ws)
	_, applyTok := f.run("applying", false, runs.ApplyPhase)
	code, g = f.gcpCredential(applyTok)
	p = payloadOf(t, g.Token)
	if code != http.StatusOK || g.ServiceAccount != "ws-apply@example-project.iam.gserviceaccount.com" || p["statecairn_run_phase"] != "apply" ||
		p["exp"].(float64)-p["iat"].(float64) != 7200+600 {
		t.Fatalf("apply: %d %+v %v", code, g, p)
	}

	var n int
	var details string
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*), max(details::text) FROM audit_log WHERE action = 'gcp.token'`).Scan(&n, &details); err != nil {
		t.Fatal(err)
	}
	if n != 3 || strings.Contains(details, g.Token) || strings.Contains(details, strings.Split(g.Token, ".")[2]) {
		t.Errorf("%d audited: %s", n, details)
	}
	if err := f.admin.QueryRow(context.Background(), `SELECT details::text FROM audit_log WHERE action = 'gcp.token' AND details->>'phase' = 'apply'`).Scan(&details); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(details, `"service_account": "ws-apply@example-project.iam.gserviceaccount.com"`) || !strings.Contains(details, `"jti": "`+p["jti"].(string)+`"`) {
		t.Errorf("audit details %s", details)
	}

	if code, _ := f.gcpCredential(""); code != http.StatusUnauthorized {
		t.Errorf("without a token: %d", code)
	}
}

type failingTokens struct{}

func (failingTokens) Issue(context.Context, idtoken.Claims) (idtoken.Token, error) {
	return idtoken.Token{}, errors.New("kms is down")
}

// With settings but no signing key, or when signing fails, the runner
// gets an error and nothing is audited.
func TestGCPCredentialsUnavailable(t *testing.T) {
	f := newFixture(t)
	_, tok := f.run("planning", true, runs.PlanPhase)
	f.sql(`INSERT INTO gcp_credentials (organization_id, workspace_id, provider_name, plan_service_account, apply_service_account)
VALUES ($1, $2, $3, $4, $5)`, f.org, f.ws, gcpProvider, gcpPlanSA, gcpApplySA)
	if code, _ := f.gcpCredential(tok); code != http.StatusConflict {
		t.Errorf("no key: %d", code)
	}
	f.withTokens(failingTokens{})
	if rec := f.do(http.MethodGet, "/gcp-credentials", tok, nil); rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "down") {
		t.Errorf("signing fails: %d %s", rec.Code, rec.Body)
	}
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action = 'gcp.token'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d audited", n)
	}
}

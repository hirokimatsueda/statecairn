package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/bootstrap"
	"github.com/hirokimatsueda/statecairn/internal/db/dbtest"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/idtoken"
)

const (
	testProvider = "projects/123456789012/locations/global/workloadIdentityPools/statecairn/providers/prod"
	testPlanSA   = "tf-plan@example-project.iam.gserviceaccount.com"
	testApplySA  = "tf-apply@example-project.iam.gserviceaccount.com"
)

func TestGCPCredentialsCommands(t *testing.T) {
	ctx := context.Background()
	admin, app := dbtest.Migrated(t)
	t.Setenv(envDatabaseURL, dbURL(admin.Config()))
	boot, err := bootstrap.Run(ctx, app, bootstrap.Options{Organization: "example-org", Team: "owners", TokenTTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ws := id.New("ws")
	if _, err := admin.Exec(ctx, `INSERT INTO workspaces (id, organization_id, project_id, name, terraform_version) VALUES ($1, $2, $3, 'w', '1.17.1')`, ws, boot.OrganizationID, boot.ProjectID); err != nil {
		t.Fatal(err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := admin.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	set := func(target ...string) []string {
		return append(append([]string{"set-gcp-credentials"}, target...),
			"-provider", testProvider, "-plan-service-account", testPlanSA, "-apply-service-account", testApplySA)
	}

	for _, args := range [][]string{set("-workspace", ws), set("-project", boot.ProjectID)} {
		if err := run(ctx, args, io.Discard, io.Discard); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
	}
	if n := count(`SELECT count(*) FROM gcp_credentials WHERE workspace_id = $1 AND audience IS NULL AND plan_service_account = $2 AND apply_service_account = $3`, ws, testPlanSA, testApplySA); n != 1 {
		t.Errorf("workspace settings: %d", n)
	}
	// Setting it again unchanged records nothing; a change records from and to.
	if err := run(ctx, set("-workspace", ws), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, append(set("-workspace", ws), "-audience", "statecairn.example.com"), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'gcp_credentials.set'`); n != 3 {
		t.Errorf("%d changes audited, want 3", n)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'gcp_credentials.set' AND target_id = $1
AND details->'from'->>'audience' = '' AND details->'to'->>'audience' = 'statecairn.example.com'`, ws); n != 1 {
		t.Error("the change is not audited with from and to")
	}

	var out strings.Builder
	if err := run(ctx, []string{"list-gcp-credentials", "-organization", "example-org"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), ws+" provider="+testProvider+" audience=statecairn.example.com plan="+testPlanSA+" apply="+testApplySA) ||
		!strings.Contains(out.String(), boot.ProjectID+" provider="+testProvider+" audience=//iam.googleapis.com/"+testProvider) {
		t.Errorf("list:\n%s", out.String())
	}

	// Refused: invalid values, both or no targets, an unknown target.
	for _, args := range [][]string{
		{"set-gcp-credentials", "-workspace", ws, "-provider", testProvider, "-plan-service-account", testPlanSA},
		{"set-gcp-credentials", "-workspace", ws, "-provider", "//iam.googleapis.com/" + testProvider, "-plan-service-account", testPlanSA, "-apply-service-account", testApplySA},
		set(),
		set("-workspace", ws, "-project", boot.ProjectID),
		set("-workspace", "ws-unknown"),
		{"delete-gcp-credentials", "-workspace", "ws-unknown"},
	} {
		if err := run(ctx, args, io.Discard, io.Discard); err == nil {
			t.Errorf("%q accepted", args)
		}
	}

	if err := run(ctx, []string{"delete-gcp-credentials", "-workspace", ws}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM gcp_credentials`); n != 1 {
		t.Errorf("%d settings left, want the project's", n)
	}
	if n := count(`SELECT count(*) FROM audit_log WHERE action = 'gcp_credentials.delete' AND target_type = 'workspace' AND target_id = $1`, ws); n != 1 {
		t.Error("the delete is not audited")
	}
	if err := run(ctx, []string{"delete-gcp-credentials", "-workspace", ws}, io.Discard, io.Discard); err == nil {
		t.Error("deleting missing settings succeeded")
	}
}

func TestGCPJWKS(t *testing.T) {
	var lines []string
	var keys []*rsa.PublicKey
	for range 2 {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, base64.StdEncoding.EncodeToString(der))
		keys = append(keys, &k.PublicKey)
	}
	var out strings.Builder
	if err := runGCPJWKS(nil, strings.NewReader(lines[0]+"\n\n"+lines[1]+"\r\n"), &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal([]byte(out.String()), &set); err != nil {
		t.Fatal(err)
	}
	if len(set.Keys) != 2 || set.Keys[0].Kid != idtoken.KeyID(keys[0]) || set.Keys[1].Kid != idtoken.KeyID(keys[1]) {
		t.Errorf("jwks:\n%s", out.String())
	}
	for name, in := range map[string]string{
		"empty":      "",
		"not base64": "%%%",
		"not a key":  base64.StdEncoding.EncodeToString([]byte("x")),
	} {
		if err := runGCPJWKS(nil, strings.NewReader(in), io.Discard, io.Discard); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

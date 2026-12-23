package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testGCPCredential() *GCPCredential {
	return &GCPCredential{
		Token:            "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl",
		ProviderAudience: "//iam.googleapis.com/projects/123456789012/locations/global/workloadIdentityPools/statecairn/providers/prod",
		ServiceAccount:   "tf-apply@example-project.iam.gserviceaccount.com",
		ExpiresAt:        time.Now().Add(2 * time.Hour),
	}
}

// The runner writes the token and an external_account configuration
// under HOME, and points GOOGLE_APPLICATION_CREDENTIALS at it; a
// workspace's own value is dropped.
func TestPlanGCPCredentials(t *testing.T) {
	s := newSetup(t, PlanPhase)
	envOut := filepath.Join(t.TempDir(), "env")
	s.c.gcpCred = testGCPCredential()
	s.c.job.Env = []Variable{{Key: "FAKE_ENV_OUT", Value: envOut},
		{Key: "GOOGLE_APPLICATION_CREDENTIALS", Value: "/workspace/key.json"}, {Key: "google_credentials", Value: "{}"}}
	if res := s.run(t); !res.Succeeded {
		t.Fatalf("result = %+v\n%s", res, s.c.log())
	}
	tokenFile := filepath.Join(s.o.Home, "gcp-token.jwt")
	configFile := filepath.Join(s.o.Home, "gcp-credentials.json")
	b, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	env := "\n" + string(b)
	if !strings.Contains(env, "\nGOOGLE_APPLICATION_CREDENTIALS="+configFile+"\n") || strings.Count(env, "GOOGLE_APPLICATION_CREDENTIALS=") != 1 ||
		strings.Contains(strings.ToUpper(env), "GOOGLE_CREDENTIALS=") {
		t.Errorf("environment:\n%s", b)
	}
	if strings.Contains(env, s.c.gcpCred.Token) || strings.Contains(s.c.log(), s.c.gcpCred.Token) {
		t.Error("the token is in the environment or the log")
	}
	for _, f := range []string{tokenFile, configFile} {
		if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v, %v", f, fi, err)
		}
	}
	if tok, _ := os.ReadFile(tokenFile); string(tok) != s.c.gcpCred.Token {
		t.Errorf("token file %q", tok)
	}
	cb, err := os.ReadFile(configFile)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(cb, &cfg); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"type":                              "external_account",
		"audience":                          s.c.gcpCred.ProviderAudience,
		"subject_token_type":                "urn:ietf:params:oauth:token-type:jwt",
		"token_url":                         "https://sts.googleapis.com/v1/token",
		"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/tf-apply@example-project.iam.gserviceaccount.com:generateAccessToken",
	}
	for k, v := range want {
		if cfg[k] != v {
			t.Errorf("%s = %v", k, cfg[k])
		}
	}
	src, _ := cfg["credential_source"].(map[string]any)
	format, _ := src["format"].(map[string]any)
	if src["file"] != tokenFile || format["type"] != "text" || len(cfg) != 6 {
		t.Errorf("configuration:\n%s", cb)
	}
	if !strings.Contains(s.c.log(), "using Google Cloud service account tf-apply@example-project.iam.gserviceaccount.com") {
		t.Errorf("log:\n%s", s.c.log())
	}
}

// Without Google Cloud settings nothing is written or set.
func TestPlanWithoutGCPCredentials(t *testing.T) {
	s := newSetup(t, PlanPhase)
	envOut := filepath.Join(t.TempDir(), "env")
	s.c.job.Env = []Variable{{Key: "FAKE_ENV_OUT", Value: envOut}}
	if res := s.run(t); !res.Succeeded {
		t.Fatalf("result = %+v\n%s", res, s.c.log())
	}
	b, err := os.ReadFile(envOut)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "GOOGLE_") {
		t.Errorf("environment:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(s.o.Home, "gcp-credentials.json")); !os.IsNotExist(err) {
		t.Errorf("configuration file: %v", err)
	}
}

// With settings, failing to get valid credentials fails the run before
// terraform runs.
func TestPlanGCPCredentialsFail(t *testing.T) {
	for name, set := range map[string]func(*fakeController){
		"api fails": func(c *fakeController) { c.gcpCredE = errors.New("409") },
		"bad token": func(c *fakeController) { c.gcpCred = testGCPCredential(); c.gcpCred.Token = "a.b.c\n" },
		"bad provider": func(c *fakeController) {
			c.gcpCred = testGCPCredential()
			c.gcpCred.ProviderAudience = "https://evil.example.com"
		},
		"bad account": func(c *fakeController) {
			c.gcpCred = testGCPCredential()
			c.gcpCred.ServiceAccount = `a"@b.iam.gserviceaccount.com`
		},
		"no service acct": func(c *fakeController) { c.gcpCred = testGCPCredential(); c.gcpCred.ServiceAccount = "" },
	} {
		t.Run(name, func(t *testing.T) {
			s := newSetup(t, PlanPhase)
			set(s.c)
			res := s.run(t)
			if res.Succeeded || res.Reason != ReasonSetup {
				t.Fatalf("result = %+v", res)
			}
			if !strings.Contains(s.c.log(), "Google Cloud credentials") {
				t.Errorf("log:\n%s", s.c.log())
			}
			if b, _ := os.ReadFile(s.log); strings.Contains(string(b), "init") {
				t.Errorf("terraform ran:\n%s", b)
			}
		})
	}
}

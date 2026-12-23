package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Google Cloud credentials without a static key.
// When the workspace has Google Cloud
// settings, the runner API gives a token statecairn signed for the run's
// phase. The runner writes it and an external_account configuration (AIP
// 4117) under terraform's HOME, outside the configuration, and points
// GOOGLE_APPLICATION_CREDENTIALS at the configuration. The google provider
// exchanges the token at Google's STS and impersonates the phase's
// service account.

// GCPCredential is what GET /gcp-credentials returns.
type GCPCredential struct {
	// Token is the signed JWT.
	Token string `json:"token"`
	// ProviderAudience is the workload identity pool provider's full
	// resource name (//iam.googleapis.com/projects/…/providers/…), STS's
	// audience. The token's own aud may differ.
	ProviderAudience string `json:"provider_audience"`
	// ServiceAccount is the email of the service account the phase
	// impersonates.
	ServiceAccount string    `json:"service_account"`
	ExpiresAt      time.Time `json:"expires_at"`
}

// The runner checks the values before writing them into the JSON
// configuration, as the API does when storing them (internal/gcpcred).
var (
	gcpProviderAudience = regexp.MustCompile(`^//iam\.googleapis\.com/projects/[0-9]{1,20}/locations/global/workloadIdentityPools/[a-z0-9-]{1,63}/providers/[a-z0-9-]{1,63}$`)
	gcpServiceAccount   = regexp.MustCompile(`^[a-z0-9-]{1,63}@[a-z0-9-]{1,63}\.iam\.gserviceaccount\.com$`)
	gcpToken            = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)
)

// maxGCPToken bounds the token the runner accepts.
const maxGCPToken = 16 << 10

func (g GCPCredential) check() error {
	switch {
	case len(g.Token) > maxGCPToken || !gcpToken.MatchString(g.Token):
		return errors.New("the token is not a JWT")
	case !gcpProviderAudience.MatchString(g.ProviderAudience):
		return errors.New("the provider is not a workload identity pool provider")
	case !gcpServiceAccount.MatchString(g.ServiceAccount):
		return errors.New("the service account is not a service account email")
	}
	return nil
}

// Where the runner keeps them.
func (r *run) gcpTokenFile() string  { return filepath.Join(r.o.Home, "gcp-token.jwt") }
func (r *run) gcpConfigFile() string { return filepath.Join(r.o.Home, "gcp-credentials.json") }

// gcpExternalAccount is the configuration the Google auth libraries read
// (AIP 4117, file-sourced credentials).
func (r *run) gcpExternalAccount(g GCPCredential) ([]byte, error) {
	type format struct {
		Type string `json:"type"`
	}
	type source struct {
		File   string `json:"file"`
		Format format `json:"format"`
	}
	return json.MarshalIndent(struct {
		Type                           string `json:"type"`
		Audience                       string `json:"audience"`
		SubjectTokenType               string `json:"subject_token_type"`
		TokenURL                       string `json:"token_url"`
		ServiceAccountImpersonationURL string `json:"service_account_impersonation_url"`
		CredentialSource               source `json:"credential_source"`
	}{
		Type:                           "external_account",
		Audience:                       g.ProviderAudience,
		SubjectTokenType:               "urn:ietf:params:oauth:token-type:jwt",
		TokenURL:                       "https://sts.googleapis.com/v1/token",
		ServiceAccountImpersonationURL: "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/" + g.ServiceAccount + ":generateAccessToken",
		CredentialSource:               source{File: r.gcpTokenFile(), Format: format{Type: "text"}},
	}, "", "  ")
}

// gcpCredentials asks the API for the workspace's Google Cloud credentials
// and writes them. It returns terraform's extra environment: none when the
// workspace has no settings. Unlike git's, failing here fails the run: the
// workspace is set up for Google Cloud, and its plan or apply would only
// fail later or, worse, find other credentials.
func (r *run) gcpCredentials(ctx context.Context) ([]string, error) {
	g, err := r.c.GCPCredential(ctx)
	if err != nil {
		return nil, errors.New("reading the Google Cloud credentials failed")
	}
	if g == nil {
		return nil, nil
	}
	if err := g.check(); err != nil {
		return nil, errors.New("the Google Cloud credentials are not valid: " + err.Error())
	}
	cfg, err := r.gcpExternalAccount(*g)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(r.gcpTokenFile(), []byte(g.Token), 0o600); err != nil {
		return nil, errors.New("writing the Google Cloud token failed")
	}
	if err := os.WriteFile(r.gcpConfigFile(), cfg, 0o600); err != nil {
		return nil, errors.New("writing the Google Cloud configuration failed")
	}
	r.logf("using Google Cloud service account %s until %s", g.ServiceAccount, g.ExpiresAt.UTC().Format(time.RFC3339))
	return []string{envGoogleApplicationCredentials + "=" + r.gcpConfigFile()}, nil
}

// envGoogleApplicationCredentials names the configuration for the Google
// auth libraries. The runner sets it; workspaces may not.
const envGoogleApplicationCredentials = "GOOGLE_APPLICATION_CREDENTIALS"

// googleCredentialEnv are the variables the google provider reads
// credentials from (its provider reference: credentials, access_token,
// impersonate_service_account, and Application Default Credentials). A
// workspace's value would be a static key, or replace or widen the
// service account the owners chose, so the runner drops them;
// the API refuses them (internal/wsvars).
var googleCredentialEnv = map[string]bool{
	envGoogleApplicationCredentials:      true,
	"GOOGLE_CREDENTIALS":                 true,
	"GOOGLE_CLOUD_KEYFILE_JSON":          true,
	"GCLOUD_KEYFILE_JSON":                true,
	"GOOGLE_OAUTH_ACCESS_TOKEN":          true,
	"GOOGLE_IMPERSONATE_SERVICE_ACCOUNT": true,
}

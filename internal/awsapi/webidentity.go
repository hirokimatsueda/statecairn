package awsapi

import (
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// The environment variables that configure web identity, with the names
// the AWS SDKs and the Terraform AWS provider read (AWS SDKs and Tools
// reference guide "Assume role credential provider").
const (
	EnvRoleARN              = "AWS_ROLE_ARN"
	EnvWebIdentityTokenFile = "AWS_WEB_IDENTITY_TOKEN_FILE"
	EnvRoleSessionName      = "AWS_ROLE_SESSION_NAME"
)

// defaultSessionName names the API's role sessions when
// AWS_ROLE_SESSION_NAME is not set. It shows in CloudTrail.
const defaultSessionName = "statecairn-api"

var (
	// roleARNPattern accepts an IAM role ARN (IAM user guide "IAM
	// identifiers"): partition, 12-digit account, role name with an
	// optional path.
	roleARNPattern = regexp.MustCompile(`^arn:aws[a-z-]*:iam::[0-9]{12}:role/[\w+=,.@/-]{1,512}$`)
	// sessionNamePattern is RoleSessionName's pattern and length (STS API
	// reference AssumeRoleWithWebIdentity).
	sessionNamePattern = regexp.MustCompile(`^[\w+=,.@-]{2,64}$`)
)

// NewWebIdentity returns a provider of temporary credentials obtained by
// exchanging the projected service account token for a role's session
// with STS AssumeRoleWithWebIdentity, cached until shortly before they
// expire. It reads the role, the token file and
// the optional session name from getenv (os.Getenv in production). The
// call to STS is unsigned (STS API reference), so no other credentials are
// needed; the token file is read again on every exchange because the
// kubelet rotates it. c may be nil.
func NewWebIdentity(getenv func(string) string, region string, c *http.Client) (CredentialsProvider, error) {
	return newWebIdentity(webIdentityConfig{
		Region:      region,
		RoleARN:     getenv(EnvRoleARN),
		TokenFile:   getenv(EnvWebIdentityTokenFile),
		SessionName: getenv(EnvRoleSessionName),
		HTTPClient:  c,
	})
}

type webIdentityConfig struct {
	Region      string
	RoleARN     string
	TokenFile   string
	SessionName string
	HTTPClient  *http.Client
	// endpoint replaces the STS endpoint in tests.
	endpoint string
}

func newWebIdentity(cfg webIdentityConfig) (CredentialsProvider, error) {
	if !regionPattern.MatchString(cfg.Region) {
		return nil, fmt.Errorf("awsapi: invalid region %q", cfg.Region)
	}
	if !roleARNPattern.MatchString(cfg.RoleARN) {
		return nil, fmt.Errorf("awsapi: %s must be an IAM role ARN", EnvRoleARN)
	}
	if cfg.TokenFile == "" || !filepath.IsAbs(cfg.TokenFile) {
		return nil, fmt.Errorf("awsapi: %s must be an absolute path", EnvWebIdentityTokenFile)
	}
	session := cfg.SessionName
	if session == "" {
		session = defaultSessionName
	}
	if !sessionNamePattern.MatchString(session) {
		return nil, fmt.Errorf("awsapi: invalid %s", EnvRoleSessionName)
	}
	opts := sts.Options{
		Region:     cfg.Region,
		HTTPClient: newHTTPClient(cfg.HTTPClient),
	}
	if cfg.endpoint != "" {
		opts.BaseEndpoint = aws.String(cfg.endpoint)
	}
	tokenFile := cfg.TokenFile
	p := stscreds.NewWebIdentityRoleProvider(sts.New(opts), cfg.RoleARN, tokenRetriever(func() ([]byte, error) {
		t, err := readTokenFile(EnvWebIdentityTokenFile, tokenFile)
		return []byte(t), err
	}), func(o *stscreds.WebIdentityRoleOptions) {
		o.RoleSessionName = session
	})
	return aws.NewCredentialsCache(temporaryOnly{p: p, source: "sts", op: "AssumeRoleWithWebIdentity"}, func(o *aws.CredentialsCacheOptions) {
		o.ExpiryWindow = credsRenewBefore
	}), nil
}

// tokenRetriever adapts a function to stscreds.IdentityTokenRetriever.
type tokenRetriever func() ([]byte, error)

func (f tokenRetriever) GetIdentityToken() ([]byte, error) { return f() }

package awsapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
)

// The environment variables EKS sets in a pod that has a Pod Identity
// association (EKS user guide "How EKS Pod Identity works").
const (
	EnvCredentialsFullURI = "AWS_CONTAINER_CREDENTIALS_FULL_URI"
	EnvAuthTokenFile      = "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"
)

const (
	// credsRenewBefore is how long before expiry credentials are fetched
	// again.
	credsRenewBefore = 5 * time.Minute
	// maxTokenFile bounds the projected service account token file.
	maxTokenFile = 16 << 10
)

// podIdentityHosts are the EKS Pod Identity agent's addresses (EKS user
// guide "Pod Identity"). Loopback addresses are also accepted, so that a
// process on the same host (and tests) can serve credentials.
var podIdentityHosts = []net.IP{
	net.ParseIP("169.254.170.23"),
	net.ParseIP("fd00:ec2::23"),
}

// NewPodIdentity returns a provider of temporary credentials from the EKS
// Pod Identity agent, cached until shortly before they expire. It reads the
// agent's URL and the token file's path from getenv (os.Getenv in
// production). The URL must be plain http on the agent's address or a
// loopback address, given as an IP literal, so that the token is sent
// nowhere else. c may be nil.
//
// The SDK's endpointcreds client does the request and parses the response;
// this package adds the address check, re-reads the rotated token file on
// every fetch, and refuses credentials without a session token or expiry.
func NewPodIdentity(getenv func(string) string, c *http.Client) (CredentialsProvider, error) {
	endpoint := getenv(EnvCredentialsFullURI)
	tokenFile := getenv(EnvAuthTokenFile)
	if endpoint == "" || tokenFile == "" {
		return nil, fmt.Errorf("awsapi: %s and %s must be set (EKS Pod Identity)", EnvCredentialsFullURI, EnvAuthTokenFile)
	}
	if err := checkAgentURL(endpoint); err != nil {
		return nil, err
	}
	p := endpointcreds.New(endpoint, func(o *endpointcreds.Options) {
		o.HTTPClient = newHTTPClient(c)
		o.AuthorizationTokenProvider = endpointcreds.TokenProviderFunc(func() (string, error) {
			return readTokenFile(EnvAuthTokenFile, tokenFile)
		})
	})
	return aws.NewCredentialsCache(temporaryOnly{p: p, source: "pod-identity", op: "GetCredentials"}, func(o *aws.CredentialsCacheOptions) {
		o.ExpiryWindow = credsRenewBefore
	}), nil
}

func checkAgentURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("awsapi: invalid %s", EnvCredentialsFullURI)
	}
	if u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("awsapi: %s must be a plain http URL", EnvCredentialsFullURI)
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return fmt.Errorf("awsapi: %s must name the agent by IP address", EnvCredentialsFullURI)
	}
	if ip.IsLoopback() {
		return nil
	}
	for _, h := range podIdentityHosts {
		if ip.Equal(h) {
			return nil
		}
	}
	return fmt.Errorf("awsapi: %s is not the EKS Pod Identity agent's address", EnvCredentialsFullURI)
}

// temporaryOnly refuses credentials that lack a session token or an
// expiry: Pod Identity and STS give temporary credentials only, and static
// access keys are forbidden. source and op name the call in
// errors.
type temporaryOnly struct {
	p          aws.CredentialsProvider
	source, op string
}

func (t temporaryOnly) Retrieve(ctx context.Context) (aws.Credentials, error) {
	c, err := t.p.Retrieve(ctx)
	if err != nil {
		return aws.Credentials{}, wrapErr(t.source, t.op, err)
	}
	if c.AccessKeyID == "" || c.SecretAccessKey == "" || c.SessionToken == "" || !c.CanExpire || c.Expires.IsZero() {
		return aws.Credentials{}, fmt.Errorf("awsapi: %s returned credentials that are not temporary", t.source)
	}
	if !c.Expires.After(time.Now()) {
		return aws.Credentials{}, fmt.Errorf("awsapi: %s returned expired credentials", t.source)
	}
	return c, nil
}

// readTokenFile reads the projected service account token at path, which
// the variable env names. It is read on every fetch, since the kubelet
// rotates the file.
func readTokenFile(env, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("awsapi: open %s: %w", env, err)
	}
	defer f.Close()
	b, err := readLimited(f, maxTokenFile)
	if err != nil {
		return "", fmt.Errorf("awsapi: read %s: %w", env, err)
	}
	token := string(b)
	if token == "" || strings.ContainsAny(token, "\r\n") {
		return "", fmt.Errorf("awsapi: %s does not hold one token", env)
	}
	return token, nil
}

// errNoCredentials is returned by NewCredentials when neither way of
// getting credentials is configured.
var errNoCredentials = errors.New("awsapi: no AWS credentials configured: set " + EnvCredentialsFullURI + " (EKS Pod Identity) or " +
	EnvRoleARN + " and " + EnvWebIdentityTokenFile + " (web identity, k3s)")

// NewCredentials returns the credentials provider the environment
// configures: EKS Pod Identity (NewPodIdentity) on EKS, or web identity
// (NewWebIdentity) on k3s. Variables of both
// kinds at once are refused, so that it is clear which role is used.
func NewCredentials(getenv func(string) string, region string, c *http.Client) (CredentialsProvider, error) {
	pod := getenv(EnvCredentialsFullURI) != "" || getenv(EnvAuthTokenFile) != ""
	web := getenv(EnvRoleARN) != "" || getenv(EnvWebIdentityTokenFile) != ""
	switch {
	case pod && web:
		return nil, errors.New("awsapi: both EKS Pod Identity and web identity variables are set; set only one kind")
	case pod:
		return NewPodIdentity(getenv, c)
	case web:
		return NewWebIdentity(getenv, region, c)
	}
	return nil, errNoCredentials
}

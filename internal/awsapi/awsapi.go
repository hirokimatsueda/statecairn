// Package awsapi wraps the few AWS calls the API server needs (KMS
// GenerateDataKey, Decrypt, Sign and GetPublicKey, S3 PutObject, GetObject
// and DeleteObject) around aws-sdk-go-v2's service clients
// (docs/about/dependencies.md).
//
// This is the only package that may import aws-sdk-go-v2, and it never
// uses the SDK's config package: its default credential chain would read
// static access keys from the environment and shared files. Production
// credentials come only from the EKS Pod Identity agent (NewPodIdentity) or,
// on k3s, from STS web identity (NewWebIdentity).
// Credentials, data keys, object contents and the services' error messages
// never appear in the errors returned here.
package awsapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
)

// CredentialsProvider supplies AWS credentials. NewCredentials picks the
// only implementations in production code (Pod Identity or web identity).
type CredentialsProvider = aws.CredentialsProvider

// defaultTimeout bounds one AWS call when the caller gives no HTTP client.
const defaultTimeout = 30 * time.Second

// regionPattern accepts AWS Region names such as "ap-northeast-1". It keeps
// the value safe to place in a host name.
var regionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)

// newHTTPClient returns a client that never follows redirects: a signed
// request or the Pod Identity token must not be sent to another host.
func newHTTPClient(c *http.Client) *http.Client {
	var out http.Client
	if c != nil {
		out = *c
	} else {
		out.Timeout = defaultTimeout
	}
	out.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &out
}

// awsConfig is the aws.Config every client is built from. It is assembled
// by hand instead of with the SDK's config package (see the package
// comment).
func awsConfig(region string, creds CredentialsProvider, c *http.Client) (aws.Config, error) {
	if !regionPattern.MatchString(region) {
		return aws.Config{}, fmt.Errorf("awsapi: invalid region %q", region)
	}
	if creds == nil {
		return aws.Config{}, errors.New("awsapi: no credentials provider")
	}
	return aws.Config{
		Region:      region,
		Credentials: creds,
		HTTPClient:  newHTTPClient(c),
	}, nil
}

// Error is a failed AWS call. Code is the service's error code when it
// names one. The service's message is not kept.
type Error struct {
	Service string
	Op      string
	Status  int // 0 when no HTTP response was received
	Code    string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("awsapi: %s %s failed", e.Service, e.Op)
	if e.Status != 0 {
		s += fmt.Sprintf(": HTTP %d", e.Status)
	}
	if e.Code != "" {
		s += " " + e.Code
	}
	return s
}

// wrapErr turns an SDK error into an *Error, dropping the service's message
// and any request details the SDK puts in its error text.
func wrapErr(service, op string, err error) error {
	e := &Error{Service: service, Op: op}
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		e.Status = re.HTTPStatusCode()
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		e.Code = safeCode(ae.ErrorCode())
	}
	if e.Status == 0 && e.Code == "" {
		// No response from the service (network, context, credentials).
		// Those errors carry no secrets, and the cause helps operators.
		return fmt.Errorf("awsapi: %s %s: %w", service, op, err)
	}
	return e
}

// safeCode keeps an error code only if it is a plain identifier.
func safeCode(c string) string {
	if len(c) > 100 {
		return "?"
	}
	for _, r := range c {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.') {
			return "?"
		}
	}
	return c
}

// readLimited reads at most max bytes of r and fails if there is more.
func readLimited(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, max)
	}
	return b, nil
}

// zero overwrites b. It is best effort: the Go runtime and the SDK may
// have made copies.
func zero(b []byte) {
	clear(b)
}

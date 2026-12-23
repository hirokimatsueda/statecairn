package awsapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// No official SigV4 test suite is published with the IAM documentation
// (checked 2026-11-23). The unit tests therefore check each request the SDK
// signs with this independent implementation of the steps in the IAM user
// guide ("Create a signed AWS API request"): canonical request, string to
// sign, signing key derivation. This shows that the clients are configured
// for the right service, Region and credentials; the integration test
// (awsint) checks against AWS itself.

var testCreds = aws.Credentials{
	AccessKeyID:     "AKIDTEST",
	SecretAccessKey: "secret-key-for-tests",
	SessionToken:    "session-token-for-tests",
	CanExpire:       true,
	Expires:         time.Now().Add(time.Hour),
}

var testCredsProvider = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
	return testCreds, nil
})

func hmacSHA(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return h.Sum(nil)
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// checkSigV4 returns an error unless r, as received by a server, carries a
// valid SigV4 header signature by testCreds over body, for region and
// service. For S3, the X-Amz-Content-Sha256 header is the payload hash
// used in the signature: the body's hash, or UNSIGNED-PAYLOAD, which the
// SDK's S3 client uses over HTTPS (TLS and S3's Content-MD5 check then
// protect the body). Anything else is refused.
func checkSigV4(r *http.Request, body []byte, region, service string) error {
	auth := r.Header.Get("Authorization")
	const prefix = "AWS4-HMAC-SHA256 "
	if !strings.HasPrefix(auth, prefix) {
		return fmt.Errorf("authorization %q", auth)
	}
	parts := map[string]string{}
	for _, p := range strings.Split(strings.TrimPrefix(auth, prefix), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			return fmt.Errorf("authorization part %q", p)
		}
		parts[k] = v
	}
	date := r.Header.Get("X-Amz-Date")
	if len(date) != len("20060102T150405Z") {
		return fmt.Errorf("x-amz-date %q", date)
	}
	scope := date[:8] + "/" + region + "/" + service + "/aws4_request"
	if parts["Credential"] != testCreds.AccessKeyID+"/"+scope {
		return fmt.Errorf("credential %q", parts["Credential"])
	}
	if r.Header.Get("X-Amz-Security-Token") != testCreds.SessionToken {
		return fmt.Errorf("security token missing")
	}
	signed := strings.Split(parts["SignedHeaders"], ";")
	if !sort.StringsAreSorted(signed) {
		return fmt.Errorf("signed headers not sorted: %v", signed)
	}
	payloadHash := sha256Hex(body)
	if service == "s3" {
		got := r.Header.Get("X-Amz-Content-Sha256")
		if got != payloadHash && got != "UNSIGNED-PAYLOAD" {
			return fmt.Errorf("x-amz-content-sha256 %q, want %q or UNSIGNED-PAYLOAD", got, payloadHash)
		}
		payloadHash = got
	}
	for _, h := range []string{"host", "x-amz-date", "x-amz-security-token"} {
		if !contains(signed, h) {
			return fmt.Errorf("header %s not signed (%v)", h, signed)
		}
	}
	var ch strings.Builder
	for _, h := range signed {
		var vals []string
		switch h {
		case "host": // net/http moves these out of r.Header
			vals = []string{r.Host}
		case "content-length":
			vals = []string{strconv.FormatInt(r.ContentLength, 10)}
		default:
			vals = r.Header.Values(h)
		}
		for i := range vals {
			vals[i] = strings.Join(strings.Fields(vals[i]), " ")
		}
		ch.WriteString(h + ":" + strings.Join(vals, ",") + "\n")
	}
	canonical := strings.Join([]string{
		r.Method,
		r.URL.EscapedPath(), // our paths need no encoding, so single and double encoding agree
		r.URL.RawQuery,      // the requests here have at most "x-id=<Op>", already canonical
		ch.String(),
		parts["SignedHeaders"],
		payloadHash,
	}, "\n")
	toSign := "AWS4-HMAC-SHA256\n" + date + "\n" + scope + "\n" + sha256Hex([]byte(canonical))
	k := hmacSHA([]byte("AWS4"+testCreds.SecretAccessKey), date[:8])
	k = hmacSHA(k, region)
	k = hmacSHA(k, service)
	k = hmacSHA(k, "aws4_request")
	want := hex.EncodeToString(hmacSHA(k, toSign))
	if !hmac.Equal([]byte(parts["Signature"]), []byte(want)) {
		return fmt.Errorf("signature mismatch\ncanonical request:\n%s", canonical)
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestCheckSigV4RejectsTampering(t *testing.T) {
	// The checker itself must notice a changed body, header, path or
	// Region.
	sign := func() *http.Request {
		req, _ := http.NewRequest(http.MethodPost, "https://kms.ap-northeast-1.amazonaws.com/", nil)
		req.Header.Set("X-Amz-Target", "TrentService.Decrypt")
		err := v4.NewSigner().SignHTTP(context.Background(), testCreds, req, sha256Hex([]byte("body")), "kms", "ap-northeast-1", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		req.Host = req.URL.Host // as the server sees it
		return req
	}
	if err := checkSigV4(sign(), []byte("body"), "ap-northeast-1", "kms"); err != nil {
		t.Fatalf("valid request rejected: %v", err)
	}
	if checkSigV4(sign(), []byte("bodx"), "ap-northeast-1", "kms") == nil {
		t.Error("changed body accepted")
	}
	r := sign()
	r.Header.Set("X-Amz-Target", "TrentService.GenerateDataKey")
	if checkSigV4(r, []byte("body"), "ap-northeast-1", "kms") == nil {
		t.Error("changed signed header accepted")
	}
	r = sign()
	r.URL.Path = "/x"
	if checkSigV4(r, []byte("body"), "ap-northeast-1", "kms") == nil {
		t.Error("changed path accepted")
	}
	if checkSigV4(sign(), []byte("body"), "us-east-1", "kms") == nil {
		t.Error("other region accepted")
	}
}

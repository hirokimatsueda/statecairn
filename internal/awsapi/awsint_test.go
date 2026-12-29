//go:build awsint

package awsapi

// Integration test against real KMS and S3. It is
// run by hand with temporary credentials (for example from IAM Identity
// Center) in the environment; see docs/contributing/aws-integration-test.md.
// Only this test reads credentials from environment variables; production
// code reads them from the Pod Identity agent only.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func intEnv(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set (docs/contributing/aws-integration-test.md)", name)
	}
	return v
}

func intCreds(t *testing.T) CredentialsProvider {
	t.Helper()
	c := aws.Credentials{
		AccessKeyID:     intEnv(t, "AWS_ACCESS_KEY_ID"),
		SecretAccessKey: intEnv(t, "AWS_SECRET_ACCESS_KEY"),
		// A session token is required: long-lived access keys are not to be
		// used, even for this test.
		SessionToken: intEnv(t, "AWS_SESSION_TOKEN"),
	}
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return c, nil })
}

func randomID(t *testing.T) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func TestIntegrationKMS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	k, err := NewKMS(KMSConfig{Region: intEnv(t, "STATECAIRN_TEST_AWS_REGION"), Credentials: intCreds(t)})
	if err != nil {
		t.Fatal(err)
	}
	encCtx := map[string]string{"sc:org": "org-int", "sc:ws": "ws-int", "sc:obj": "sv-" + randomID(t), "sc:kind": "state"}
	dk, err := k.GenerateDataKey(ctx, intEnv(t, "STATECAIRN_TEST_KMS_KEY_ID"), encCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer dk.Zero()

	got, err := k.Decrypt(ctx, dk.KeyARN, dk.Wrapped, encCtx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, dk.Plaintext) {
		t.Fatal("Decrypt returned a different key")
	}
	zero(got)

	// Another object's context must not unwrap the key (threat-model T-3).
	other := map[string]string{}
	for k, v := range encCtx {
		other[k] = v
	}
	other["sc:obj"] = "sv-other"
	if _, err := k.Decrypt(ctx, dk.KeyARN, dk.Wrapped, other); !IsKMSError(err, "InvalidCiphertextException") {
		t.Fatalf("Decrypt with another context: %v", err)
	}
}

func TestIntegrationS3(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := NewS3(S3Config{
		Region:      intEnv(t, "STATECAIRN_TEST_AWS_REGION"),
		Bucket:      intEnv(t, "STATECAIRN_TEST_S3_BUCKET"),
		Credentials: intCreds(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	key := "statecairn-int/" + randomID(t) + ".bin"
	data := make([]byte, 100<<10)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := c.Put(ctx, key, data); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, key, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("Get returned different bytes")
	}
	if err := c.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	// 404 needs s3:ListBucket; without it S3 answers 403
	// (docs/contributing/aws-integration-test.md grants it for this check).
	if _, err := c.Get(ctx, key, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete: %v", err)
	}
}

// The audit bucket has Object Lock in compliance mode with a default
// retention (threat-model T5), which CheckComplianceLock accepts (R-11).
// An upload by Put is accepted (it carries
// Content-MD5, which Object Lock requires), gets the retention, and its
// version cannot be deleted, not even by the account's administrators.
func TestIntegrationAuditBucketObjectLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := NewS3(S3Config{
		Region:      intEnv(t, "STATECAIRN_TEST_AWS_REGION"),
		Bucket:      intEnv(t, "STATECAIRN_TEST_AUDIT_BUCKET"),
		Credentials: intCreds(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CheckComplianceLock(ctx); err != nil {
		t.Fatalf("CheckComplianceLock: %v", err)
	}
	key := "audit/statecairn-int-" + randomID(t) + ".jsonl"
	if err := c.Put(ctx, key, []byte(`{"id":1}`+"\n")); err != nil {
		t.Fatal(err)
	}
	head, err := c.c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &c.bucket, Key: &key})
	if err != nil {
		t.Fatal(err)
	}
	if head.ObjectLockMode != s3types.ObjectLockModeCompliance || head.ObjectLockRetainUntilDate == nil || head.VersionId == nil {
		t.Fatalf("lock mode %q, retain until %v, version %v", head.ObjectLockMode, head.ObjectLockRetainUntilDate, head.VersionId)
	}
	_, err = c.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &c.bucket, Key: &key, VersionId: head.VersionId})
	if e := wrapErr("s3", "DeleteObject", err); err == nil || !strings.Contains(e.Error(), "403") {
		t.Fatalf("deleting the locked version: %v", e)
	}
}

package awsapi

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// ErrNotFound is returned by S3.Get for a key that does not exist. S3 says
// so (404) only when the caller may list the bucket; otherwise it answers
// 403, which is returned as an *Error (S3 API reference "GetObject").
var ErrNotFound = errors.New("awsapi: S3 object not found")

// ErrTooLarge is returned by S3.Get and S3.GetWithETag for an object
// larger than the caller's limit.
var ErrTooLarge = errors.New("awsapi: too large")

// maxKeyLen is S3's limit on key length in bytes.
const maxKeyLen = 1024

var (
	// bucketPattern accepts bucket names without dots, which keeps the
	// virtual-hosted name covered by the *.s3.<region>.amazonaws.com
	// certificate.
	bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	// keySegment is one '/'-separated part of a key. statecairn makes its
	// own keys, so only characters that need no URI encoding are allowed.
	keySegment = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

// S3 reads and writes objects in one bucket. It is safe for concurrent use.
type S3 struct {
	c      *s3.Client
	bucket string
}

// S3Config configures an S3 client.
type S3Config struct {
	Region      string
	Bucket      string
	Credentials CredentialsProvider
	// HTTPClient may be nil.
	HTTPClient *http.Client
	// endpoint overrides the Region's endpoint and selects path-style
	// addressing; tests only.
	endpoint string
}

// NewS3 returns a client for the bucket in the Region.
func NewS3(cfg S3Config) (*S3, error) {
	if !bucketPattern.MatchString(cfg.Bucket) {
		return nil, fmt.Errorf("awsapi: invalid bucket name %q", cfg.Bucket)
	}
	ac, err := awsConfig(cfg.Region, cfg.Credentials, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	c := s3.NewFromConfig(ac, func(o *s3.Options) {
		if cfg.endpoint != "" {
			o.BaseEndpoint = &cfg.endpoint
			o.UsePathStyle = true
		}
	})
	return &S3{c: c, bucket: cfg.Bucket}, nil
}

func checkKey(key string) error {
	if key == "" || len(key) > maxKeyLen {
		return errors.New("awsapi: invalid S3 key")
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "." || seg == ".." || !keySegment.MatchString(seg) {
			return fmt.Errorf("awsapi: invalid S3 key %q", key)
		}
	}
	return nil
}

// Put stores body at key, replacing any object there (in a versioned
// bucket, adding a version). Callers encrypt the body first; the bucket's
// own encryption is in addition to that.
//
// Content-MD5 is always sent: a bucket with Object Lock retention requires
// it (or a checksum algorithm header) on every upload (S3 user guide
// "Locking objects with Object Lock"), which the audit log export uses.
// Naming a checksum algorithm instead makes the SDK send a chunked body
// with a trailing checksum. Over HTTPS the SDK's S3 client signs requests
// with UNSIGNED-PAYLOAD rather than the body's SHA-256:
// the body is protected by TLS and checked by S3 against
// Content-MD5. MD5 is used here only as that integrity check, not for
// security.
func (c *S3) Put(ctx context.Context, key string, body []byte) error {
	if err := checkKey(key); err != nil {
		return err
	}
	n := int64(len(body))
	sum := md5.Sum(body)
	contentMD5 := base64.StdEncoding.EncodeToString(sum[:])
	_, err := c.c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        &c.bucket,
		Key:           &key,
		Body:          bytes.NewReader(body),
		ContentLength: &n,
		ContentMD5:    &contentMD5,
	})
	if err != nil {
		return wrapErr("s3", "PutObject", err)
	}
	return nil
}

// Get returns the object at key. It fails if the object is larger than max
// bytes.
func (c *S3) Get(ctx context.Context, key string, max int64) ([]byte, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	out, err := c.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &c.bucket, Key: &key})
	if err != nil {
		err = wrapErr("s3", "GetObject", err)
		if e := (*Error)(nil); errors.As(err, &e) && e.Status == http.StatusNotFound {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer out.Body.Close()
	if out.ContentLength != nil && *out.ContentLength > max {
		return nil, fmt.Errorf("%w: S3 object larger than %d bytes", ErrTooLarge, max)
	}
	b, err := readLimited(out.Body, max)
	if err != nil {
		return nil, fmt.Errorf("awsapi: S3 GetObject: %w", err)
	}
	return b, nil
}

// CheckComplianceLock fails unless the bucket has Object Lock enabled with
// a default retention in compliance mode of at least one day or year
// (S3 API reference "GetObjectLockConfiguration"; it needs
// s3:GetBucketObjectLockConfiguration). The audit log export calls it
// before its first write.
func (c *S3) CheckComplianceLock(ctx context.Context) error {
	out, err := c.c.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: &c.bucket})
	if err != nil {
		return wrapErr("s3", "GetObjectLockConfiguration", err)
	}
	cfg := out.ObjectLockConfiguration
	if cfg == nil || cfg.ObjectLockEnabled != s3types.ObjectLockEnabledEnabled {
		return errors.New("awsapi: Object Lock is not enabled on the bucket")
	}
	if cfg.Rule == nil || cfg.Rule.DefaultRetention == nil {
		return errors.New("awsapi: the bucket has no default Object Lock retention")
	}
	r := cfg.Rule.DefaultRetention
	if r.Mode != s3types.ObjectLockRetentionModeCompliance {
		return fmt.Errorf("awsapi: the bucket's default Object Lock retention is in mode %q, not COMPLIANCE", r.Mode)
	}
	if (r.Days == nil || *r.Days <= 0) && (r.Years == nil || *r.Years <= 0) {
		return errors.New("awsapi: the bucket's default Object Lock retention has no period")
	}
	return nil
}

// ErrChanged is returned by PutIfMatch when the object is no longer the
// one read: its ETag differs (412) or another write raced with this one
// (409) (S3 user guide "Conditional writes").
var ErrChanged = errors.New("awsapi: S3 object changed")

// maxList bounds the keys List returns, so that a bucket filled by
// mistake cannot exhaust memory.
const maxList = 1_000_000

// List returns the keys under prefix, which must end with '/', in S3's
// order. It needs s3:ListBucket. Keys statecairn could not have made
// (checkKey) are returned too; callers check them.
func (c *S3) List(ctx context.Context, prefix string) ([]string, error) {
	if !strings.HasSuffix(prefix, "/") || checkKey(strings.TrimSuffix(prefix, "/")) != nil {
		return nil, fmt.Errorf("awsapi: invalid S3 prefix %q", prefix)
	}
	var keys []string
	p := s3.NewListObjectsV2Paginator(c.c, &s3.ListObjectsV2Input{Bucket: &c.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return nil, wrapErr("s3", "ListObjectsV2", err)
		}
		for _, o := range out.Contents {
			if o.Key == nil {
				continue
			}
			if len(keys) >= maxList {
				return nil, fmt.Errorf("awsapi: more than %d objects under %q", maxList, prefix)
			}
			keys = append(keys, *o.Key)
		}
	}
	return keys, nil
}

// GetWithETag is Get that also returns the object's ETag, for PutIfMatch.
func (c *S3) GetWithETag(ctx context.Context, key string, max int64) ([]byte, string, error) {
	if err := checkKey(key); err != nil {
		return nil, "", err
	}
	out, err := c.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &c.bucket, Key: &key})
	if err != nil {
		err = wrapErr("s3", "GetObject", err)
		if e := (*Error)(nil); errors.As(err, &e) && e.Status == http.StatusNotFound {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	defer out.Body.Close()
	if out.ETag == nil || *out.ETag == "" {
		return nil, "", errors.New("awsapi: S3 GetObject: no ETag")
	}
	if out.ContentLength != nil && *out.ContentLength > max {
		return nil, "", fmt.Errorf("%w: S3 object larger than %d bytes", ErrTooLarge, max)
	}
	b, err := readLimited(out.Body, max)
	if err != nil {
		return nil, "", fmt.Errorf("awsapi: S3 GetObject: %w", err)
	}
	return b, *out.ETag, nil
}

// PutIfMatch is Put that replaces the object only while its ETag is etag
// (If-Match; it needs s3:GetObject as well as s3:PutObject). It returns
// ErrNotFound when the object is gone, so that a deleted object is not
// brought back, and ErrChanged when it was replaced meanwhile.
func (c *S3) PutIfMatch(ctx context.Context, key string, body []byte, etag string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if etag == "" {
		return errors.New("awsapi: PutIfMatch needs an ETag")
	}
	n := int64(len(body))
	sum := md5.Sum(body)
	contentMD5 := base64.StdEncoding.EncodeToString(sum[:])
	_, err := c.c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        &c.bucket,
		Key:           &key,
		Body:          bytes.NewReader(body),
		ContentLength: &n,
		ContentMD5:    &contentMD5,
		IfMatch:       &etag,
	})
	if err != nil {
		err = wrapErr("s3", "PutObject", err)
		if e := (*Error)(nil); errors.As(err, &e) {
			switch e.Status {
			case http.StatusNotFound:
				return ErrNotFound
			case http.StatusPreconditionFailed, http.StatusConflict:
				return ErrChanged
			}
		}
		return err
	}
	return nil
}

// Delete removes the object at key.
func (c *S3) Delete(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	if _, err := c.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &c.bucket, Key: &key}); err != nil {
		return wrapErr("s3", "DeleteObject", err)
	}
	return nil
}

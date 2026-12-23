package awsapi

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testBucket = "statecairn-test"

// fakeS3 is an in-memory bucket that checks each request's signature. It
// is addressed path-style (/<bucket>/<key>), which the tests select with
// the endpoint override.
type fakeS3 struct {
	t       *testing.T
	mu      sync.Mutex
	objects map[string][]byte
	status  int // when nonzero, every request fails with it
	// conflict makes conditional writes fail with 409.
	conflict bool
	// lock is the body answered to GetObjectLockConfiguration.
	lock string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if err := checkSigV4(r, body, testRegion, "s3"); err != nil {
		f.t.Errorf("signature: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, `<Error><Code>AccessDenied</Code><Message>SECRET-MESSAGE</Message></Error>`)
		return
	}
	if r.URL.Query().Has("object-lock") {
		if r.Method != http.MethodGet || strings.Trim(r.URL.Path, "/") != testBucket {
			f.t.Errorf("%s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, f.lock)
		return
	}
	if q := r.URL.Query(); q.Get("list-type") == "2" {
		f.list(w, r)
		return
	}
	key, ok := strings.CutPrefix(r.URL.Path, "/"+testBucket+"/")
	if !ok {
		f.t.Errorf("path %q", r.URL.Path)
	}
	fail := func(status int, code string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `<Error><Code>`+code+`</Code></Error>`)
	}
	switch r.Method {
	case http.MethodPut:
		// Every upload carries Content-MD5, which Object Lock buckets
		// require.
		sum := md5.Sum(body)
		if got := r.Header.Get("Content-Md5"); got != base64.StdEncoding.EncodeToString(sum[:]) {
			f.t.Errorf("Content-MD5 = %q", got)
		}
		// If-Match as the S3 user guide "Conditional writes" describes it.
		if m := r.Header.Get("If-Match"); m != "" {
			cur, ok := f.objects[key]
			switch {
			case f.conflict:
				fail(http.StatusConflict, "ConditionalRequestConflict")
				return
			case !ok:
				fail(http.StatusNotFound, "NoSuchKey")
				return
			case m != etagOf(cur):
				fail(http.StatusPreconditionFailed, "PreconditionFailed")
				return
			}
		}
		f.objects[key] = body
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		b, ok := f.objects[key]
		if !ok {
			fail(http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("ETag", etagOf(b))
		_, _ = w.Write(b)
	case http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		f.t.Errorf("method %s", r.Method)
	}
}

func newTestS3(t *testing.T) (*S3, *fakeS3) {
	t.Helper()
	f := &fakeS3{t: t, objects: map[string][]byte{}}
	ts := httptest.NewTLSServer(f)
	t.Cleanup(ts.Close)
	c, err := NewS3(S3Config{Region: testRegion, Bucket: testBucket, Credentials: testCredsProvider, HTTPClient: ts.Client(), endpoint: ts.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c, f
}

func TestS3RoundTrip(t *testing.T) {
	c, f := newTestS3(t)
	ctx := context.Background()
	key := "state/org-a/ws-b/sv-c.bin"
	data := []byte("ciphertext\x00\xff")
	if err := c.Put(ctx, key, data); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(f.objects[key], data) {
		t.Fatalf("stored %q", f.objects[key])
	}
	got, err := c.Get(ctx, key, 1<<20)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if _, err := c.Get(ctx, key, int64(len(data))-1); err == nil {
		t.Error("object over the limit accepted")
	}
	if err := c.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, key, 1<<20); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after Delete: %v", err)
	}
	if err := c.Put(ctx, "empty", nil); err != nil {
		t.Fatalf("empty Put: %v", err)
	}
}

func TestS3Errors(t *testing.T) {
	c, f := newTestS3(t)
	f.status = http.StatusForbidden
	err := c.Put(context.Background(), "k", []byte("x"))
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusForbidden || e.Code != "AccessDenied" {
		t.Fatalf("err = %#v", err)
	}
	if strings.Contains(err.Error(), "SECRET-MESSAGE") {
		t.Errorf("error carries the service message: %v", err)
	}
	if _, err := c.Get(context.Background(), "k", 10); errors.Is(err, ErrNotFound) || err == nil {
		t.Errorf("403 on Get = %v, want an error other than ErrNotFound", err)
	}
}

func TestS3Validation(t *testing.T) {
	c, _ := newTestS3(t)
	for _, key := range []string{"", "/abs", "a//b", "a/../b", "./a", "a b", "a%2Fb", "ä", "a?b", "a#b", strings.Repeat("a", maxKeyLen+1)} {
		if err := c.Put(context.Background(), key, nil); err == nil {
			t.Errorf("key %q accepted", key)
		}
	}
	for _, b := range []string{"", "ab", "Upper", "with.dot", "-lead", "trail-", "a_b", strings.Repeat("a", 64)} {
		if _, err := NewS3(S3Config{Region: testRegion, Bucket: b, Credentials: testCredsProvider}); err == nil {
			t.Errorf("bucket %q accepted", b)
		}
	}
}

func TestS3CheckComplianceLock(t *testing.T) {
	c, f := newTestS3(t)
	lock := func(enabled, rule string) string {
		return `<?xml version="1.0" encoding="UTF-8"?><ObjectLockConfiguration><ObjectLockEnabled>` + enabled + `</ObjectLockEnabled>` + rule + `</ObjectLockConfiguration>`
	}
	retention := func(inner string) string { return `<Rule><DefaultRetention>` + inner + `</DefaultRetention></Rule>` }
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{lock("Enabled", retention(`<Mode>COMPLIANCE</Mode><Days>1</Days>`)), true},
		{lock("Enabled", retention(`<Mode>COMPLIANCE</Mode><Years>7</Years>`)), true},
		{lock("Enabled", retention(`<Mode>GOVERNANCE</Mode><Days>30</Days>`)), false},
		{lock("Enabled", retention(`<Mode>COMPLIANCE</Mode>`)), false},
		{lock("Enabled", retention(`<Mode>COMPLIANCE</Mode><Days>0</Days>`)), false},
		{lock("Enabled", ""), false},
		{lock("", retention(`<Mode>COMPLIANCE</Mode><Days>1</Days>`)), false},
		{`<ObjectLockConfiguration></ObjectLockConfiguration>`, false},
	} {
		f.lock = tc.body
		if err := c.CheckComplianceLock(context.Background()); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", tc.body, err)
		}
	}
	f.status = http.StatusForbidden
	var e *Error
	if err := c.CheckComplianceLock(context.Background()); !errors.As(err, &e) || e.Status != http.StatusForbidden {
		t.Errorf("403: err = %v", err)
	}
}

// etagOf is the ETag the fake answers: the quoted hex MD5, as S3 gives for
// a single-part upload without SSE-KMS.
func etagOf(b []byte) string {
	sum := md5.Sum(b)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// listPage is the number of keys per ListObjectsV2 page, small so that
// the tests page.
const listPage = 2

// list answers ListObjectsV2 (S3 API reference "ListObjectsV2"). The
// continuation token is the index of the next key.
func (f *fakeS3) list(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || strings.Trim(r.URL.Path, "/") != testBucket {
		f.t.Errorf("%s %s", r.Method, r.URL)
	}
	q := r.URL.Query()
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, q.Get("prefix")) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	start := 0
	if tok := q.Get("continuation-token"); tok != "" {
		start, _ = strconv.Atoi(tok)
	}
	end := min(start+listPage, len(keys))
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	fmt.Fprintf(&b, `<Name>%s</Name><KeyCount>%d</KeyCount>`, testBucket, end-start)
	if end < len(keys) {
		fmt.Fprintf(&b, `<IsTruncated>true</IsTruncated><NextContinuationToken>%d</NextContinuationToken>`, end)
	} else {
		b.WriteString(`<IsTruncated>false</IsTruncated>`)
	}
	for _, k := range keys[start:end] {
		fmt.Fprintf(&b, `<Contents><Key>%s</Key></Contents>`, k)
	}
	b.WriteString(`</ListBucketResult>`)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, b.String())
}

// Listing pages through every key under the prefix, and nothing else.
func TestS3List(t *testing.T) {
	c, f := newTestS3(t)
	for _, k := range []string{"state/a/1", "state/a/2", "state/b/3", "plan/a/1", "stateX/1"} {
		f.objects[k] = []byte("x")
	}
	got, err := c.List(context.Background(), "state/")
	if err != nil || !slices.Equal(got, []string{"state/a/1", "state/a/2", "state/b/3"}) {
		t.Errorf("List = %q, %v", got, err)
	}
	if got, err := c.List(context.Background(), "config/"); err != nil || len(got) != 0 {
		t.Errorf("empty List = %q, %v", got, err)
	}
	for _, p := range []string{"", "state", "/", "a//", "../"} {
		if _, err := c.List(context.Background(), p); err == nil {
			t.Errorf("prefix %q accepted", p)
		}
	}
}

// A conditional write replaces the object only while it is the one read;
// a deleted object is not brought back.
func TestS3PutIfMatch(t *testing.T) {
	c, f := newTestS3(t)
	ctx := context.Background()
	key := "state/org-a/ws-b/sv-c.tfstate"
	f.objects[key] = []byte("old")
	body, etag, err := c.GetWithETag(ctx, key, 1<<20)
	if err != nil || string(body) != "old" || etag != etagOf([]byte("old")) {
		t.Fatalf("GetWithETag = %q %q, %v", body, etag, err)
	}
	if err := c.PutIfMatch(ctx, key, []byte("new"), etag); err != nil {
		t.Fatal(err)
	}
	if string(f.objects[key]) != "new" {
		t.Fatalf("stored %q", f.objects[key])
	}
	// The object is no longer the one read.
	if err := c.PutIfMatch(ctx, key, []byte("newer"), etag); !errors.Is(err, ErrChanged) {
		t.Errorf("stale ETag: %v", err)
	}
	f.conflict = true
	if err := c.PutIfMatch(ctx, key, []byte("newer"), etagOf([]byte("new"))); !errors.Is(err, ErrChanged) {
		t.Errorf("conflict: %v", err)
	}
	f.conflict = false
	delete(f.objects, key)
	if err := c.PutIfMatch(ctx, key, []byte("newer"), etagOf([]byte("new"))); !errors.Is(err, ErrNotFound) {
		t.Errorf("deleted: %v", err)
	}
	if _, ok := f.objects[key]; ok {
		t.Error("a deleted object was brought back")
	}
	if _, _, err := c.GetWithETag(ctx, key, 10); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetWithETag of a missing key: %v", err)
	}
	if err := c.PutIfMatch(ctx, key, nil, ""); err == nil {
		t.Error("empty ETag accepted")
	}
}

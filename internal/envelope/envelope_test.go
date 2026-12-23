package envelope

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
)

const testARN = "arn:aws:kms:ap-northeast-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"

// fakeKMS imitates KMS: a wrapped key is an opaque handle, and Decrypt
// requires the same key ARN and exactly the same encryption context.
// With ignoreContext it accepts any context, to show that the GCM
// additional data alone also binds the envelope to its object.
type fakeKMS struct {
	mu            sync.Mutex
	keys          map[string]fakeKey
	issued        [][]byte // plaintext keys handed out, to check they are cleared
	ignoreContext bool
	arn           string
}

type fakeKey struct {
	key    []byte
	encCtx map[string]string
	arn    string
}

func newFake() *fakeKMS { return &fakeKMS{keys: map[string]fakeKey{}, arn: testARN} }

func (f *fakeKMS) GenerateDataKey(_ context.Context, keyID string, encCtx map[string]string) (*awsapi.DataKey, error) {
	if keyID == "" || len(encCtx) == 0 {
		return nil, errors.New("fake: bad request")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	handle := fmt.Sprintf("wrapped-%d", len(f.keys))
	f.keys[handle] = fakeKey{key: append([]byte(nil), key...), encCtx: maps.Clone(encCtx), arn: f.arn}
	f.issued = append(f.issued, key)
	return &awsapi.DataKey{Plaintext: key, Wrapped: []byte(handle), KeyARN: f.arn}, nil
}

func (f *fakeKMS) Decrypt(_ context.Context, keyID string, wrapped []byte, encCtx map[string]string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.keys[string(wrapped)]
	if !ok || keyID != k.arn || (!f.ignoreContext && !maps.Equal(encCtx, k.encCtx)) {
		return nil, &awsapi.Error{Service: "kms", Op: "Decrypt", Status: 400, Code: "InvalidCiphertextException"}
	}
	return append([]byte(nil), k.key...), nil
}

var testCtx = Context{Org: "org-abc", Workspace: "ws-def", Object: "sv-123", Kind: "state"}

func newTest(t *testing.T) (*Envelope, *fakeKMS) {
	t.Helper()
	f := newFake()
	e, err := New(f, "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-state")
	if err != nil {
		t.Fatal(err)
	}
	return e, f
}

func TestRoundTrip(t *testing.T) {
	e, f := newTest(t)
	ctx := context.Background()
	for _, pt := range [][]byte{nil, {}, []byte("x"), bytes.Repeat([]byte("state"), 10000)} {
		env, err := e.Seal(ctx, testCtx, pt)
		if err != nil {
			t.Fatal(err)
		}
		if len(pt) > 4 && bytes.Contains(env, pt[:5]) {
			t.Error("envelope contains plaintext")
		}
		got, err := e.Open(ctx, testCtx, env)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, pt) {
			t.Fatalf("Open = %q, want %q", got, pt)
		}
	}
	// The plaintext data keys handed to Seal are cleared afterwards.
	for i, k := range f.issued {
		if !bytes.Equal(k, make([]byte, 32)) {
			t.Errorf("data key %d not cleared", i)
		}
	}
}

func TestDataKeyUsedOnce(t *testing.T) {
	e, f := newTest(t)
	ctx := context.Background()
	a, err := e.Seal(ctx, testCtx, []byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.Seal(ctx, testCtx, []byte("same"))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.keys) != 2 {
		t.Fatalf("GenerateDataKey called %d times, want 2", len(f.keys))
	}
	if bytes.Equal(a, b) {
		t.Error("two seals of the same plaintext are equal")
	}
}

func TestContextBinding(t *testing.T) {
	others := []Context{
		{Org: "org-other", Workspace: testCtx.Workspace, Object: testCtx.Object, Kind: testCtx.Kind},
		{Org: testCtx.Org, Workspace: "ws-other", Object: testCtx.Object, Kind: testCtx.Kind},
		{Org: testCtx.Org, Workspace: testCtx.Workspace, Object: "sv-other", Kind: testCtx.Kind},
		{Org: testCtx.Org, Workspace: testCtx.Workspace, Object: testCtx.Object, Kind: "state-json"},
	}
	for _, ignore := range []bool{false, true} {
		e, f := newTest(t)
		f.ignoreContext = ignore
		env, err := e.Seal(context.Background(), testCtx, []byte("secret"))
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range others {
			if _, err := e.Open(context.Background(), o, env); err == nil {
				t.Errorf("ignoreContext=%v: opened as %+v", ignore, o)
			}
		}
	}
}

func TestTamper(t *testing.T) {
	e, f := newTest(t)
	// Let KMS accept any context so that only the envelope's own checks
	// stand between a changed byte and the plaintext.
	f.ignoreContext = true
	env, err := e.Seal(context.Background(), testCtx, []byte("secret state"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range env {
		for _, bit := range []byte{0x01, 0x80} {
			b := bytes.Clone(env)
			b[i] ^= bit
			if pt, err := e.Open(context.Background(), testCtx, b); err == nil {
				t.Fatalf("byte %d ^ %#x accepted: %q", i, bit, pt)
			}
		}
	}
	for n := 0; n < len(env); n++ {
		if _, err := e.Open(context.Background(), testCtx, env[:n]); err == nil {
			t.Fatalf("truncated to %d bytes accepted", n)
		}
	}
	if _, err := e.Open(context.Background(), testCtx, append(bytes.Clone(env), 0)); err == nil {
		t.Fatal("trailing byte accepted")
	}
}

func TestOtherKeyARN(t *testing.T) {
	ctx := context.Background()
	e, f := newTest(t)
	env, err := e.Seal(ctx, testCtx, []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	// Another key of the same account and Region reaches KMS, which
	// refuses it.
	sameAccount := strings.Replace(string(env), "1234abcd", "9999ffff", 1)
	if _, err := e.Open(ctx, testCtx, []byte(sameAccount)); !awsapi.IsKMSError(err, "InvalidCiphertextException") {
		t.Errorf("other key of the account: err = %v", err)
	}
	// A key of another account or Region is refused before KMS:
	// even a KMS that would decrypt it is not asked.
	f.ignoreContext = true
	for _, other := range []string{
		strings.Replace(string(env), "111122223333", "444455556666", 1),
		strings.Replace(string(env), "ap-northeast-1", "ap-northeast-2", 1), // same length
	} {
		if _, err := e.Open(ctx, testCtx, []byte(other)); err == nil || awsapi.IsKMSError(err, "InvalidCiphertextException") || !strings.Contains(err.Error(), "outside the configured account") {
			t.Errorf("key outside the account or Region: err = %v", err)
		}
	}
	// Nor does Seal take such a key from KMS, or something that is not a
	// key ARN.
	for _, arn := range []string{"alias/not-an-arn", strings.Replace(testARN, "111122223333", "444455556666", 1)} {
		f.arn = arn
		if _, err := e.Seal(ctx, testCtx, []byte("x")); err == nil {
			t.Errorf("Seal accepted %q from KMS", arn)
		}
	}
}

func TestConfiguredKey(t *testing.T) {
	for _, id := range []string{
		"arn:aws:kms:ap-northeast-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab",
		"arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-state",
		"arn:aws-us-gov:kms:us-gov-west-1:111122223333:alias/team/state",
	} {
		if _, err := New(newFake(), id); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
	// The account and Region must be known: no bare IDs or alias names.
	for _, id := range []string{"", "alias/statecairn-state", "1234abcd-12ab-34cd-56ef-1234567890ab", "arn:aws:kms:ap-northeast-1:1111:key/x", "arn:aws:s3:::bucket"} {
		if _, err := New(newFake(), id); err == nil {
			t.Errorf("%q accepted", id)
		}
	}
}

func TestInvalidContext(t *testing.T) {
	e, _ := newTest(t)
	bad := []Context{
		{},
		{Org: "", Workspace: "ws-a", Object: "sv-a", Kind: "state"},
		{Org: "org:a", Workspace: "ws-a", Object: "sv-a", Kind: "state"},
		{Org: "org-a", Workspace: "ws a", Object: "sv-a", Kind: "state"},
		{Org: "org-a", Workspace: "ws-a", Object: strings.Repeat("a", 65), Kind: "state"},
		{Org: "org-a", Workspace: "ws-a", Object: "sv-a", Kind: "State"},
		{Org: "org-a", Workspace: "ws-a", Object: "sv-a", Kind: ""},
	}
	for _, c := range bad {
		if _, err := e.Seal(context.Background(), c, []byte("x")); err == nil {
			t.Errorf("Seal accepted %+v", c)
		}
		if _, err := e.Open(context.Background(), c, []byte{1}); err == nil {
			t.Errorf("Open accepted %+v", c)
		}
	}
	if _, err := New(nil, "k"); err == nil {
		t.Error("New without KMS accepted")
	}
	if _, err := New(newFake(), ""); err == nil {
		t.Error("New without key accepted")
	}
}

func TestAADUnambiguous(t *testing.T) {
	// Length prefixes keep differently split values apart.
	a := aad(Context{Org: "org-ab", Workspace: "ws-c", Object: "sv-1", Kind: "state"})
	b := aad(Context{Org: "org-a", Workspace: "bws-c", Object: "sv-1", Kind: "state"})
	if bytes.Equal(a, b) {
		t.Error("different contexts encode the same")
	}
}

func TestKMSContextKeys(t *testing.T) {
	got := testCtx.kms()
	want := map[string]string{"sc-org": "org-abc", "sc-ws": "ws-def", "sc-obj": "sv-123", "sc-kind": "state"}
	if !maps.Equal(got, want) {
		t.Errorf("encryption context = %v", got)
	}
}

// Header reads the key ARN and the wrapped key without KMS; Rewrap
// replaces them and keeps the sealed data, which the moved data key
// still opens.
func TestHeaderAndRewrap(t *testing.T) {
	e, f := newTest(t)
	ctx := context.Background()
	env, err := e.Seal(ctx, testCtx, []byte("state"))
	if err != nil {
		t.Fatal(err)
	}
	arn, wrapped, err := Header(env)
	if err != nil || arn != testARN {
		t.Fatalf("Header = %q, %v", arn, err)
	}
	wrapped[0] ^= 1 // a copy: the envelope is not changed
	if _, w2, _ := Header(env); bytes.Equal(w2, wrapped) {
		t.Error("Header returned the envelope's own bytes")
	}
	wrapped[0] ^= 1

	old := f.keys[string(wrapped)]
	newARN := strings.Replace(testARN, "1234abcd", "9999ffff", 1)
	f.keys["rewrapped"] = fakeKey{key: old.key, encCtx: old.encCtx, arn: newARN}
	before := bytes.Clone(env)
	got, err := Rewrap(env, newARN, []byte("rewrapped"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(env, before) {
		t.Error("Rewrap changed its input")
	}
	if a, w, _ := Header(got); a != newARN || string(w) != "rewrapped" {
		t.Errorf("rewrapped header = %q %q", a, w)
	}
	_, _, restOld, _ := parse(env)
	_, _, restNew, _ := parse(got)
	if !bytes.Equal(restOld, restNew) {
		t.Error("the sealed data changed")
	}
	if pt, err := e.Open(ctx, testCtx, got); err != nil || string(pt) != "state" {
		t.Fatalf("Open after Rewrap = %q, %v", pt, err)
	}
	// The old key no longer opens it: the header names the new key.
	delete(f.keys, "rewrapped")
	if _, err := e.Open(ctx, testCtx, got); err == nil {
		t.Error("opened without the moved data key")
	}
}

func TestRewrapRefuses(t *testing.T) {
	e, _ := newTest(t)
	env, err := e.Seal(context.Background(), testCtx, []byte("state"))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		env     []byte
		arn     string
		wrapped []byte
	}{
		"malformed envelope": {env[:10], testARN, []byte("w")},
		"alias":              {env, "arn:aws:kms:ap-northeast-1:111122223333:alias/x", []byte("w")},
		"other account":      {env, strings.Replace(testARN, "111122223333", "444455556666", 1), []byte("w")},
		"other Region":       {env, strings.Replace(testARN, "ap-northeast-1", "us-east-1", 1), []byte("w")},
		"other partition":    {env, strings.Replace(testARN, "arn:aws:", "arn:aws-cn:", 1), []byte("w")},
		"no wrapped key":     {env, testARN, nil},
		"wrapped too long":   {env, testARN, make([]byte, maxWrap+1)},
	} {
		if _, err := Rewrap(c.env, c.arn, c.wrapped); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, _, err := Header([]byte{2, 0, 0}); err == nil {
		t.Error("Header of a malformed envelope")
	}
}

func TestEncryptionContext(t *testing.T) {
	got, err := testCtx.EncryptionContext()
	if err != nil || !maps.Equal(got, testCtx.kms()) {
		t.Errorf("EncryptionContext = %v, %v", got, err)
	}
	if _, err := (Context{Org: "org-a", Workspace: "ws-b", Object: "a/b", Kind: "state"}).EncryptionContext(); err == nil {
		t.Error("invalid context accepted")
	}
}

func TestCheckKeyChange(t *testing.T) {
	newARN := strings.Replace(testARN, "1234abcd", "9999ffff", 1)
	if err := CheckKeyChange(testARN, newARN); err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{
		"same":            testARN,
		"alias":           "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-state",
		"other account":   strings.Replace(newARN, "111122223333", "444455556666", 1),
		"other Region":    strings.Replace(newARN, "ap-northeast-1", "us-east-1", 1),
		"other partition": strings.Replace(newARN, "arn:aws:", "arn:aws-cn:", 1),
		"empty":           "",
	} {
		if err := CheckKeyChange(testARN, to); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

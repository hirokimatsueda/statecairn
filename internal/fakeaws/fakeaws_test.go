package fakeaws_test

import (
	"context"
	"errors"
	"testing"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
	"github.com/hirokimatsueda/statecairn/internal/envelope"
	"github.com/hirokimatsueda/statecairn/internal/fakeaws"
)

var obj = envelope.Context{Org: "org-a", Workspace: "ws-b", Object: "sv-c", Kind: "state"}

// A key change as describes it: the alias
// moves, the old envelope's data key is moved with ReEncrypt, and once the
// old key is disabled only moved envelopes open.
func TestKeyChange(t *testing.T) {
	ctx := context.Background()
	kms := fakeaws.NewKMS()
	env, err := envelope.New(kms, fakeaws.AliasARN)
	if err != nil {
		t.Fatal(err)
	}
	old, err := env.Seal(ctx, obj, []byte("old"))
	if err != nil {
		t.Fatal(err)
	}
	kms.UseKey(fakeaws.NewKeyARN)
	fresh, err := env.Seal(ctx, obj, []byte("fresh"))
	if err != nil {
		t.Fatal(err)
	}
	if arn, _, _ := envelope.Header(fresh); arn != fakeaws.NewKeyARN {
		t.Fatalf("sealed under %q after the alias moved", arn)
	}

	arn, wrapped, err := envelope.Header(old)
	if err != nil || arn != fakeaws.KeyARN {
		t.Fatalf("Header = %q, %v", arn, err)
	}
	encCtx, _ := obj.EncryptionContext()
	// The source key must be the one that wrapped it.
	if _, _, err := kms.ReEncrypt(ctx, fakeaws.NewKeyARN, fakeaws.NewKeyARN, wrapped, encCtx); !awsapi.IsKMSError(err, "IncorrectKeyException") {
		t.Errorf("wrong source key: %v", err)
	}
	other := map[string]string{"sc-org": "org-a", "sc-ws": "ws-b", "sc-obj": "sv-x", "sc-kind": "state"}
	if _, _, err := kms.ReEncrypt(ctx, fakeaws.KeyARN, fakeaws.NewKeyARN, wrapped, other); !awsapi.IsKMSError(err, "InvalidCiphertextException") {
		t.Errorf("other context: %v", err)
	}
	moved, newARN, err := kms.ReEncrypt(ctx, fakeaws.KeyARN, fakeaws.NewKeyARN, wrapped, encCtx)
	if err != nil || newARN != fakeaws.NewKeyARN {
		t.Fatalf("ReEncrypt = %q, %v", newARN, err)
	}
	rewrapped, err := envelope.Rewrap(old, newARN, moved)
	if err != nil {
		t.Fatal(err)
	}
	_, dec := kms.Calls()
	if dec != 0 || kms.ReEncryptCalls() != 3 {
		t.Errorf("Decrypt calls %d, ReEncrypt calls %d", dec, kms.ReEncryptCalls())
	}

	kms.Disable(fakeaws.KeyARN)
	if _, err := env.Open(ctx, obj, old); !awsapi.IsKMSError(err, "DisabledException") {
		t.Errorf("old envelope after disabling: %v", err)
	}
	for name, b := range map[string][]byte{"rewrapped": rewrapped, "fresh": fresh} {
		if _, err := env.Open(ctx, obj, b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := kms.ReEncrypt(ctx, fakeaws.KeyARN, fakeaws.NewKeyARN, wrapped, encCtx); !awsapi.IsKMSError(err, "DisabledException") {
		t.Errorf("ReEncrypt from a disabled key: %v", err)
	}
}

// Every write gives a new ETag; a conditional write fails once the object
// changed or is gone, and does not bring it back.
func TestS3Conditional(t *testing.T) {
	ctx := context.Background()
	s := fakeaws.NewS3()
	for _, k := range []string{"state/a/1", "state/b/2", "plan/a/1"} {
		if err := s.Put(ctx, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	if keys, _ := s.List(ctx, "state/"); len(keys) != 2 || keys[0] != "state/a/1" || keys[1] != "state/b/2" {
		t.Errorf("List = %q", keys)
	}
	_, etag, err := s.GetWithETag(ctx, "state/a/1", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.PutIfMatch(ctx, "state/a/1", []byte("v2"), etag); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIfMatch(ctx, "state/a/1", []byte("v3"), etag); !errors.Is(err, awsapi.ErrChanged) {
		t.Errorf("stale ETag: %v", err)
	}
	_, etag, _ = s.GetWithETag(ctx, "state/a/1", 100)
	s.BeforeConditionalPut(func(key string) { _ = s.Delete(ctx, key) })
	if err := s.PutIfMatch(ctx, "state/a/1", []byte("v3"), etag); !errors.Is(err, awsapi.ErrNotFound) {
		t.Errorf("deleted meanwhile: %v", err)
	}
	s.BeforeConditionalPut(nil)
	if _, err := s.Get(ctx, "state/a/1", 100); !errors.Is(err, awsapi.ErrNotFound) {
		t.Errorf("a deleted object was brought back: %v", err)
	}
	if _, _, err := s.GetWithETag(ctx, "state/a/1", 100); !errors.Is(err, awsapi.ErrNotFound) {
		t.Errorf("GetWithETag of a missing key: %v", err)
	}
}

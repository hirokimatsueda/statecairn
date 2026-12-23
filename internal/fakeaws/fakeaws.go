// Package fakeaws holds in-memory stand-ins for S3 and KMS, for tests and
// compatibility tests only. Production
// code must not import it; TestOnlyTestsImport checks that.
package fakeaws

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
)

// KeyARN is the ARN the fake KMS reports for its only key.
const KeyARN = "arn:aws:kms:ap-northeast-1:111122223333:key/00000000-0000-0000-0000-000000000000"

// NewKeyARN is a second key of the same account and Region, standing for
// the key a KMS key change moves to.
const NewKeyARN = "arn:aws:kms:ap-northeast-1:111122223333:key/11111111-1111-1111-1111-111111111111"

// AliasARN is an alias of that key, for configuring an Envelope, which
// needs an ARN (envelope.New).
const AliasARN = "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-state"

// SecretsAliasARN is another alias of the same key, standing for the
// secrets key of run variables.
const SecretsAliasARN = "arn:aws:kms:ap-northeast-1:111122223333:alias/statecairn-secrets"

// KMS imitates the KMS calls envelope encryption and a key change use.
// Decrypt and ReEncrypt need the key ARN that wrapped the data key and
// exactly the same encryption context as GenerateDataKey, like KMS.
type KMS struct {
	mu       sync.Mutex
	keys     map[string]kmsKey
	current  string          // the key the aliases point to
	disabled map[string]bool // keys that refuse every call
	generate int
	decrypt  int
	reencr   int
}

type kmsKey struct {
	key    []byte
	encCtx map[string]string
	arn    string
}

// NewKMS returns an empty fake KMS whose aliases point to KeyARN.
func NewKMS() *KMS {
	return &KMS{keys: map[string]kmsKey{}, current: KeyARN, disabled: map[string]bool{}}
}

// UseKey points the aliases to arn (KeyARN or NewKeyARN): later data keys
// are made under it.
func (k *KMS) UseKey(arn string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.current = arn
}

// Disable makes the key arn refuse every call with DisabledException, as a
// disabled KMS key does (KMS API reference "Decrypt", "ReEncrypt").
func (k *KMS) Disable(arn string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.disabled[arn] = true
}

func kmsError(op, code string) error {
	return &awsapi.Error{Service: "kms", Op: op, Status: 400, Code: code}
}

// GenerateDataKey implements envelope.KeyService.
func (k *KMS) GenerateDataKey(_ context.Context, keyID string, encCtx map[string]string) (*awsapi.DataKey, error) {
	if keyID == "" || len(encCtx) == 0 {
		return nil, errors.New("fakeaws: bad GenerateDataKey request")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.generate++
	if k.disabled[k.current] {
		return nil, kmsError("GenerateDataKey", "DisabledException")
	}
	handle := fmt.Sprintf("wrapped-%d", len(k.keys))
	k.keys[handle] = kmsKey{key: append([]byte(nil), key...), encCtx: maps.Clone(encCtx), arn: k.current}
	return &awsapi.DataKey{Plaintext: key, Wrapped: []byte(handle), KeyARN: k.current}, nil
}

// Decrypt implements envelope.KeyService.
func (k *KMS) Decrypt(_ context.Context, keyID string, wrapped []byte, encCtx map[string]string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.decrypt++
	if k.disabled[keyID] {
		return nil, kmsError("Decrypt", "DisabledException")
	}
	got, ok := k.keys[string(wrapped)]
	if !ok || keyID != got.arn || !maps.Equal(encCtx, got.encCtx) {
		return nil, kmsError("Decrypt", "InvalidCiphertextException")
	}
	return append([]byte(nil), got.key...), nil
}

// ReEncrypt moves a data key from the key from to the key to, like
// awsapi.KMS.ReEncrypt: the plaintext key is not returned.
func (k *KMS) ReEncrypt(_ context.Context, from, to string, wrapped []byte, encCtx map[string]string) ([]byte, string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.reencr++
	if to != KeyARN && to != NewKeyARN {
		return nil, "", kmsError("ReEncrypt", "NotFoundException")
	}
	if k.disabled[from] || k.disabled[to] {
		return nil, "", kmsError("ReEncrypt", "DisabledException")
	}
	got, ok := k.keys[string(wrapped)]
	if !ok || !maps.Equal(encCtx, got.encCtx) {
		return nil, "", kmsError("ReEncrypt", "InvalidCiphertextException")
	}
	if from != got.arn {
		return nil, "", kmsError("ReEncrypt", "IncorrectKeyException")
	}
	handle := fmt.Sprintf("wrapped-%d", len(k.keys))
	k.keys[handle] = kmsKey{key: got.key, encCtx: got.encCtx, arn: to}
	return []byte(handle), to, nil
}

// ReEncryptCalls returns how many times ReEncrypt was called.
func (k *KMS) ReEncryptCalls() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.reencr
}

// Calls returns how many times each call was made.
func (k *KMS) Calls() (generate, decrypt int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.generate, k.decrypt
}

// S3 is an in-memory bucket. Every write gives the object a new ETag.
type S3 struct {
	mu        sync.Mutex
	objects   map[string][]byte
	etags     map[string]string
	writes    int
	deleteErr error
	putErr    error
	// beforeIfMatch runs before a conditional write is checked, with the
	// lock released.
	beforeIfMatch func(key string)
}

// BeforeConditionalPut makes f run before each PutIfMatch is checked (nil
// removes it), so that a test can race another write with it.
func (s *S3) BeforeConditionalPut(f func(key string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeIfMatch = f
}

// FailPuts makes every later Put return err (nil restores them).
func (s *S3) FailPuts(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putErr = err
}

// FailDeletes makes every later Delete return err (nil restores them).
func (s *S3) FailDeletes(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteErr = err
}

// NewS3 returns an empty bucket.
func NewS3() *S3 { return &S3{objects: map[string][]byte{}, etags: map[string]string{}} }

// store writes a copy of body at key with a new ETag; s.mu is held.
func (s *S3) store(key string, body []byte) {
	s.writes++
	s.objects[key] = append([]byte(nil), body...)
	s.etags[key] = fmt.Sprintf(`"etag-%d"`, s.writes)
}

// Put stores a copy of body.
func (s *S3) Put(_ context.Context, key string, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.putErr != nil {
		return s.putErr
	}
	s.store(key, body)
	return nil
}

// PutIfMatch stores body only while the object's ETag is etag, like
// awsapi.S3.PutIfMatch: ErrNotFound when it is gone, ErrChanged when it
// was replaced.
func (s *S3) PutIfMatch(_ context.Context, key string, body []byte, etag string) error {
	s.mu.Lock()
	hook := s.beforeIfMatch
	s.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.putErr != nil {
		return s.putErr
	}
	cur, ok := s.etags[key]
	switch {
	case !ok:
		return awsapi.ErrNotFound
	case cur != etag:
		return awsapi.ErrChanged
	}
	s.store(key, body)
	return nil
}

// GetWithETag returns a copy of the object and its ETag, like
// awsapi.S3.GetWithETag.
func (s *S3) GetWithETag(_ context.Context, key string, max int64) ([]byte, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	if !ok {
		return nil, "", awsapi.ErrNotFound
	}
	if int64(len(b)) > max {
		return nil, "", awsapi.ErrTooLarge
	}
	return append([]byte(nil), b...), s.etags[key], nil
}

// List returns the keys under prefix in order, like awsapi.S3.List.
func (s *S3) List(_ context.Context, prefix string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys, nil
}

// Get returns a copy of the object, like awsapi.S3.Get.
func (s *S3) Get(_ context.Context, key string, max int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	if !ok {
		return nil, awsapi.ErrNotFound
	}
	if int64(len(b)) > max {
		return nil, awsapi.ErrTooLarge
	}
	return append([]byte(nil), b...), nil
}

// Delete removes the object.
func (s *S3) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.objects, key)
	delete(s.etags, key)
	return nil
}

// Objects returns a copy of every object, by key.
func (s *S3) Objects() map[string][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]byte, len(s.objects))
	for k, v := range s.objects {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

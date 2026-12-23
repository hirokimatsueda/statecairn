// Package envelope encrypts State, outputs, plans and variables with KMS
// envelope encryption.
//
// Each Seal asks KMS for a new AES-256 data key, uses it once with
// AES-256-GCM, and keeps only the KMS-wrapped form. The object's identity
// (Context) is both the KMS encryption context and the GCM additional
// data, so an envelope moved to another object fails to open. The envelope is self-contained: it carries the KMS key ARN and the
// wrapped data key, so a row or an S3 object needs no separate key column.
package envelope

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/hirokimatsueda/statecairn/internal/awsapi"
)

// KeyService is the part of KMS an Envelope uses; *awsapi.KMS implements
// it. Tests use a fake.
type KeyService interface {
	GenerateDataKey(ctx context.Context, keyID string, encCtx map[string]string) (*awsapi.DataKey, error)
	Decrypt(ctx context.Context, keyID string, wrapped []byte, encCtx map[string]string) ([]byte, error)
}

// Context identifies the object an envelope belongs to. Its values go to
// KMS as the encryption context, which CloudTrail logs in plaintext (KMS
// developer guide "Encryption context"), so they must be IDs, never data.
type Context struct {
	Org       string // org-…
	Workspace string // ws-…
	Object    string // sv-…, wsout-…, var-…, run-… and so on
	Kind      string // what the object is, such as "state"
}

// The encryption context keys. They avoid ':' so that KMS policy condition
// keys (kms:EncryptionContext:<key>) stay unambiguous.
const (
	keyOrg       = "sc-org"
	keyWorkspace = "sc-ws"
	keyObject    = "sc-obj"
	keyKind      = "sc-kind"
)

var (
	idPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	kindPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	// keyARNPattern is the form KMS returns as KeyId from GenerateDataKey.
	keyARNPattern = regexp.MustCompile(`^arn:aws[a-z-]*:kms:[a-z0-9-]+:[0-9]{12}:key/[A-Za-z0-9-]{1,128}$`)
	// configKeyPattern is a key ARN or an alias ARN, as configured. Its
	// groups are the partition, Region and account.
	configKeyPattern = regexp.MustCompile(`^arn:(aws[a-z-]*):kms:([a-z0-9-]+):([0-9]{12}):(?:key/[A-Za-z0-9-]{1,128}|alias/[A-Za-z0-9/_-]{1,256})$`)
)

func (c Context) check() error {
	for _, v := range []string{c.Org, c.Workspace, c.Object} {
		if !idPattern.MatchString(v) {
			return fmt.Errorf("envelope: invalid context value %q", v)
		}
	}
	if !kindPattern.MatchString(c.Kind) {
		return fmt.Errorf("envelope: invalid context kind %q", c.Kind)
	}
	return nil
}

func (c Context) kms() map[string]string {
	return map[string]string{keyOrg: c.Org, keyWorkspace: c.Workspace, keyObject: c.Object, keyKind: c.Kind}
}

// Envelope seals and opens data under one KMS key. It is safe for
// concurrent use.
type Envelope struct {
	kms   KeyService
	keyID string
	// keyScope is "arn:<partition>:kms:<Region>:<account>:key/": the keys
	// that Seal and Open accept.
	keyScope string
}

// New returns an Envelope that seals under keyID, which must be a key ARN
// or an alias ARN, so that its account and Region are known.
//
// Open accepts envelopes made under any key of that account and Region,
// so that data sealed before a key change stays readable, and
// refuses others before asking KMS. Otherwise an attacker able to write
// envelopes could seal one under a key of their own account that lets the
// API's role decrypt, and it would be served as genuine.
func New(kms KeyService, keyID string) (*Envelope, error) {
	if kms == nil {
		return nil, errors.New("envelope: KMS is required")
	}
	m := configKeyPattern.FindStringSubmatch(keyID)
	if m == nil {
		return nil, errors.New("envelope: the KMS key must be given as a key ARN or an alias ARN")
	}
	return &Envelope{kms: kms, keyID: keyID, keyScope: "arn:" + m[1] + ":kms:" + m[2] + ":" + m[3] + ":key/"}, nil
}

// inScope tells whether keyARN is a key of the configured account and
// Region.
func (e *Envelope) inScope(keyARN string) bool {
	return keyARNPattern.MatchString(keyARN) && strings.HasPrefix(keyARN, e.keyScope)
}

// Format (version 1), all lengths big-endian:
//
//	version   1 byte (1)
//	keyARNLen 2 bytes, keyARN
//	wrapLen   2 bytes, wrapped data key
//	nonce     12 bytes
//	sealed    GCM ciphertext and 16-byte tag
//
// The GCM additional data is the version and the context (aad). The key
// ARN and the wrapped key are left out of it, so that a key change can
// re-wrap the data key with KMS ReEncrypt without touching the sealed
// data. Changing them still fails: KMS refuses the ARN or the
// wrapped key, or returns a key under which the GCM tag does not verify.
const (
	version1  = 1
	nonceLen  = 12
	tagLen    = 16
	maxARN    = 2048
	maxWrap   = 6144 // the largest CiphertextBlob KMS accepts (KMS API reference "ReEncrypt")
	headerMin = 1 + 2 + 2
)

// Seal encrypts plaintext for the object c with a new data key.
func (e *Envelope) Seal(ctx context.Context, c Context, plaintext []byte) ([]byte, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	dk, err := e.kms.GenerateDataKey(ctx, e.keyID, c.kms())
	if err != nil {
		return nil, fmt.Errorf("envelope: generate data key: %w", err)
	}
	defer dk.Zero()
	if !e.inScope(dk.KeyARN) || len(dk.Wrapped) == 0 || len(dk.Wrapped) > maxWrap {
		return nil, errors.New("envelope: KMS returned an unexpected data key")
	}
	gcm, err := newGCM(dk.Plaintext)
	if err != nil {
		return nil, err
	}

	header := make([]byte, 0, headerMin+len(dk.KeyARN)+len(dk.Wrapped))
	header = append(header, version1)
	header = appendField(header, []byte(dk.KeyARN))
	header = appendField(header, dk.Wrapped)

	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("envelope: nonce: %w", err)
	}
	out := make([]byte, 0, len(header)+nonceLen+len(plaintext)+tagLen)
	out = append(out, header...)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, plaintext, aad(c)), nil
}

// Open decrypts an envelope made by Seal for the same object c. It fails
// if the envelope was changed, made for another object, or made under a
// key KMS does not let the caller use.
func (e *Envelope) Open(ctx context.Context, c Context, envelope []byte) ([]byte, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	keyARN, wrapped, rest, err := parse(envelope)
	if err != nil {
		return nil, err
	}
	if !e.inScope(keyARN) {
		return nil, errors.New("envelope: the envelope names a KMS key outside the configured account and Region")
	}
	key, err := e.kms.Decrypt(ctx, keyARN, wrapped, c.kms())
	if err != nil {
		return nil, fmt.Errorf("envelope: decrypt data key: %w", err)
	}
	defer zero(key)
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	pt, err := gcm.Open(nil, rest[:nonceLen], rest[nonceLen:], aad(c))
	if err != nil {
		return nil, errors.New("envelope: authentication failed")
	}
	return pt, nil
}

// EncryptionContext returns the KMS encryption context of the object c,
// for a key change that re-wraps its data key with KMS ReEncrypt.
func (c Context) EncryptionContext() (map[string]string, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	return c.kms(), nil
}

// Header returns the KMS key ARN and the wrapped data key an envelope
// carries, without opening it.
func Header(envelope []byte) (keyARN string, wrapped []byte, err error) {
	keyARN, wrapped, _, err = parse(envelope)
	if err != nil {
		return "", nil, err
	}
	return keyARN, bytes.Clone(wrapped), nil
}

// Rewrap returns a copy of envelope that names keyARN and carries wrapped,
// a data key KMS ReEncrypt moved to keyARN. The nonce and the sealed data
// are copied unchanged (they do not depend on the header; see Format), so
// that the same data key opens them. keyARN must be a key of the same
// partition, Region and account as the envelope's key, the keys Open
// accepts.
func Rewrap(envelope []byte, keyARN string, wrapped []byte) ([]byte, error) {
	oldARN, _, rest, err := parse(envelope)
	if err != nil {
		return nil, err
	}
	if !keyARNPattern.MatchString(keyARN) || len(keyARN) > maxARN {
		return nil, errors.New("envelope: invalid KMS key ARN")
	}
	if keyScope(keyARN) != keyScope(oldARN) {
		return nil, errors.New("envelope: the new KMS key is outside the envelope's account and Region")
	}
	if len(wrapped) == 0 || len(wrapped) > maxWrap {
		return nil, errors.New("envelope: invalid wrapped data key")
	}
	out := make([]byte, 0, headerMin+len(keyARN)+len(wrapped)+len(rest))
	out = append(out, version1)
	out = appendField(out, []byte(keyARN))
	out = appendField(out, wrapped)
	return append(out, rest...), nil
}

// CheckKeyChange fails unless from and to are two different key ARNs (not
// aliases) of the same partition, Region and account, the only key change
// Rewrap makes.
func CheckKeyChange(from, to string) error {
	for _, k := range []string{from, to} {
		if !keyARNPattern.MatchString(k) {
			return fmt.Errorf("envelope: %q is not a KMS key ARN", k)
		}
	}
	if from == to {
		return errors.New("envelope: the old and the new KMS key are the same")
	}
	if keyScope(from) != keyScope(to) {
		return errors.New("envelope: the old and the new KMS key are in different accounts or Regions")
	}
	return nil
}

// keyScope is the key ARN up to and including "key/", or "" for anything
// else.
func keyScope(keyARN string) string {
	i := strings.Index(keyARN, ":key/")
	if i < 0 {
		return ""
	}
	return keyARN[:i+len(":key/")]
}

// parse splits an envelope; rest is the nonce and the sealed data.
func parse(b []byte) (keyARN string, wrapped, rest []byte, err error) {
	bad := errors.New("envelope: malformed envelope")
	if len(b) < headerMin || b[0] != version1 {
		return "", nil, nil, bad
	}
	arn, p, ok := readField(b[1:], maxARN)
	if !ok || !keyARNPattern.Match(arn) {
		return "", nil, nil, bad
	}
	wrapped, p, ok = readField(p, maxWrap)
	if !ok || len(wrapped) == 0 || len(p) < nonceLen+tagLen {
		return "", nil, nil, bad
	}
	return string(arn), wrapped, p, nil
}

func appendField(b, f []byte) []byte {
	b = binary.BigEndian.AppendUint16(b, uint16(len(f)))
	return append(b, f...)
}

func readField(b []byte, max int) (field, rest []byte, ok bool) {
	if len(b) < 2 {
		return nil, nil, false
	}
	n := int(binary.BigEndian.Uint16(b))
	if n > max || len(b)-2 < n {
		return nil, nil, false
	}
	return b[2 : 2+n], b[2+n:], true
}

// aad is the format version followed by the context's key-value pairs in
// key order, each key and value length-prefixed, so that no two different
// contexts encode the same way.
func aad(c Context) []byte {
	m := c.kms()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []byte{version1}
	for _, k := range keys {
		out = appendField(out, []byte(k))
		out = appendField(out, []byte(m[k]))
	}
	return out
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("envelope: data key is not 256 bits")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("envelope: %w", err)
	}
	return cipher.NewGCM(block)
}

// zero overwrites b (best effort; see awsapi.DataKey.Zero).
func zero(b []byte) { clear(b) }

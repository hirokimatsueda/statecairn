package awsapi

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	kmstypes "github.com/aws/aws-sdk-go-v2/service/kms/types"
)

const (
	// dataKeyLen is the length of an AES_256 data key.
	dataKeyLen = 32
	// sha256Len is the length of a SHA-256 digest.
	sha256Len = 32
)

// KMS generates and unwraps data keys. It is safe for concurrent use.
type KMS struct {
	c *kms.Client
}

// KMSConfig configures a KMS client.
type KMSConfig struct {
	Region      string
	Credentials CredentialsProvider
	// HTTPClient may be nil.
	HTTPClient *http.Client
	// endpoint overrides the Region's endpoint; tests only.
	endpoint string
}

// NewKMS returns a client for the Region's KMS endpoint.
func NewKMS(cfg KMSConfig) (*KMS, error) {
	ac, err := awsConfig(cfg.Region, cfg.Credentials, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	c := kms.NewFromConfig(ac, func(o *kms.Options) {
		if cfg.endpoint != "" {
			o.BaseEndpoint = &cfg.endpoint
		}
	})
	return &KMS{c: c}, nil
}

// DataKey is a new data key. Plaintext must be cleared (Zero) after use and
// never stored; Wrapped is the KMS ciphertext to store.
type DataKey struct {
	Plaintext []byte
	Wrapped   []byte
	// KeyARN is the KMS key that wrapped it, as KMS reports it.
	KeyARN string
}

// Zero overwrites the plaintext key (best effort).
func (d *DataKey) Zero() { zero(d.Plaintext) }

// GenerateDataKey asks KMS for a new AES-256 data key under keyID, bound to
// the encryption context encCtx.
func (k *KMS) GenerateDataKey(ctx context.Context, keyID string, encCtx map[string]string) (*DataKey, error) {
	if keyID == "" || len(encCtx) == 0 {
		return nil, errors.New("awsapi: GenerateDataKey needs a key ID and an encryption context")
	}
	out, err := k.c.GenerateDataKey(ctx, &kms.GenerateDataKeyInput{
		KeyId:             &keyID,
		KeySpec:           kmstypes.DataKeySpecAes256,
		EncryptionContext: encCtx,
	})
	if err != nil {
		return nil, wrapErr("kms", "GenerateDataKey", err)
	}
	if len(out.Plaintext) != dataKeyLen || len(out.CiphertextBlob) == 0 || out.KeyId == nil || *out.KeyId == "" {
		zero(out.Plaintext)
		return nil, errors.New("awsapi: KMS GenerateDataKey: unexpected response")
	}
	return &DataKey{Plaintext: out.Plaintext, Wrapped: out.CiphertextBlob, KeyARN: *out.KeyId}, nil
}

// Decrypt unwraps a data key made by GenerateDataKey. keyID is required so
// that KMS refuses ciphertext made under another key; encCtx must equal the
// one given when the key was made. The caller must clear the result.
func (k *KMS) Decrypt(ctx context.Context, keyID string, wrapped []byte, encCtx map[string]string) ([]byte, error) {
	if keyID == "" || len(wrapped) == 0 || len(encCtx) == 0 {
		return nil, errors.New("awsapi: Decrypt needs a key ID, ciphertext and an encryption context")
	}
	out, err := k.c.Decrypt(ctx, &kms.DecryptInput{
		KeyId:             &keyID,
		CiphertextBlob:    wrapped,
		EncryptionContext: encCtx,
	})
	if err != nil {
		return nil, wrapErr("kms", "Decrypt", err)
	}
	if len(out.Plaintext) != dataKeyLen {
		zero(out.Plaintext)
		return nil, errors.New("awsapi: KMS Decrypt: unexpected response")
	}
	return out.Plaintext, nil
}

// ReEncrypt moves a data key wrapped under the key from to the key to,
// inside KMS: the plaintext key never leaves KMS, and the caller needs
// kms:ReEncryptFrom on from and kms:ReEncryptTo on to, not Decrypt (KMS
// API reference "ReEncrypt"). The
// destination keeps the encryption context encCtx, which must equal the
// one the key was wrapped with. It returns the new wrapped key and the ARN
// of the key that wrapped it, as KMS reports it.
func (k *KMS) ReEncrypt(ctx context.Context, from, to string, wrapped []byte, encCtx map[string]string) ([]byte, string, error) {
	if from == "" || to == "" || len(wrapped) == 0 || len(encCtx) == 0 {
		return nil, "", errors.New("awsapi: ReEncrypt needs both key IDs, ciphertext and an encryption context")
	}
	out, err := k.c.ReEncrypt(ctx, &kms.ReEncryptInput{
		SourceKeyId:                  &from,
		DestinationKeyId:             &to,
		CiphertextBlob:               wrapped,
		SourceEncryptionContext:      encCtx,
		DestinationEncryptionContext: encCtx,
	})
	if err != nil {
		return nil, "", wrapErr("kms", "ReEncrypt", err)
	}
	if len(out.CiphertextBlob) == 0 || out.KeyId == nil || *out.KeyId == "" {
		return nil, "", errors.New("awsapi: KMS ReEncrypt: unexpected response")
	}
	return out.CiphertextBlob, *out.KeyId, nil
}

// SignRS256 signs a SHA-256 digest with the asymmetric RSA key keyID
// (RSASSA-PKCS1-v1_5, the JWT algorithm RS256).
// KMS is told the message is a digest, so it does not hash it
// again.
func (k *KMS) SignRS256(ctx context.Context, keyID string, digest []byte) ([]byte, error) {
	if keyID == "" || len(digest) != sha256Len {
		return nil, errors.New("awsapi: SignRS256 needs a key ID and a SHA-256 digest")
	}
	out, err := k.c.Sign(ctx, &kms.SignInput{
		KeyId:            &keyID,
		Message:          digest,
		MessageType:      kmstypes.MessageTypeDigest,
		SigningAlgorithm: kmstypes.SigningAlgorithmSpecRsassaPkcs1V15Sha256,
	})
	if err != nil {
		return nil, wrapErr("kms", "Sign", err)
	}
	if len(out.Signature) == 0 || out.SigningAlgorithm != kmstypes.SigningAlgorithmSpecRsassaPkcs1V15Sha256 {
		return nil, errors.New("awsapi: KMS Sign: unexpected response")
	}
	return out.Signature, nil
}

// RSASigningPublicKey returns the public key of keyID as DER
// (SubjectPublicKeyInfo), after checking that the key is an RSA key for
// signing that supports RS256.
func (k *KMS) RSASigningPublicKey(ctx context.Context, keyID string) ([]byte, error) {
	if keyID == "" {
		return nil, errors.New("awsapi: RSASigningPublicKey needs a key ID")
	}
	out, err := k.c.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: &keyID})
	if err != nil {
		return nil, wrapErr("kms", "GetPublicKey", err)
	}
	if out.KeyUsage != kmstypes.KeyUsageTypeSignVerify || !slices.Contains(out.SigningAlgorithms, kmstypes.SigningAlgorithmSpecRsassaPkcs1V15Sha256) {
		return nil, errors.New("awsapi: the KMS key is not an RSA signing key supporting RSASSA_PKCS1_V1_5_SHA_256")
	}
	if len(out.PublicKey) == 0 {
		return nil, errors.New("awsapi: KMS GetPublicKey: unexpected response")
	}
	return out.PublicKey, nil
}

// IsKMSError reports whether err is a KMS error with the given code, such
// as "InvalidCiphertextException".
func IsKMSError(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Service == "kms" && e.Code == code
}

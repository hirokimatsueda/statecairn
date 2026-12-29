// Package pgpverify checks the OpenPGP signature of a terraform release's
// SHA256SUMS with the HashiCorp Security key embedded here.
// It is the only package that imports
// github.com/ProtonMail/go-crypto (docs/about/dependencies.md), and only the
// sync-tool-versions command uses it: the API server and the runner must
// not depend on it (TestDependencyBoundary).
package pgpverify

import (
	"bytes"
	"crypto"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// Fingerprint is the primary key fingerprint of the embedded key, fixed in
// code too, so that replacing the key file alone is noticed. The key is
// from https://www.hashicorp.com/.well-known/pgp-key.txt and expires on
// 2030-03-01.
const Fingerprint = "C874011F0AB405110D02105534365D9472D7468F"

//go:embed hashicorp-security.asc
var armoredKey []byte

// hashes are the signature hashes accepted.
var hashes = []crypto.Hash{crypto.SHA256, crypto.SHA384, crypto.SHA512}

// keyring reads the embedded key and checks its fingerprint.
func keyring() (openpgp.EntityList, error) {
	keys, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(armoredKey))
	if err != nil {
		return nil, fmt.Errorf("pgpverify: reading the embedded key: %w", err)
	}
	if len(keys) != 1 || keys[0].PrimaryKey == nil {
		return nil, errors.New("pgpverify: the embedded key file must hold exactly one key")
	}
	if got := strings.ToUpper(hex.EncodeToString(keys[0].PrimaryKey.Fingerprint)); got != Fingerprint {
		return nil, fmt.Errorf("pgpverify: the embedded key is %s, not %s", got, Fingerprint)
	}
	return keys, nil
}

// Verify checks that signature is a valid detached signature of sums by
// the embedded key (one of its signing subkeys) at now, with SHA-256 or a
// stronger hash. It returns the ID of the key that made the signature.
// Expired and revoked keys fail, as go-crypto checks them at now.
func Verify(sums, signature []byte, now time.Time) (keyID string, err error) {
	keys, err := keyring()
	if err != nil {
		return "", err
	}
	cfg := &packet.Config{Time: func() time.Time { return now }}
	sig, _, err := openpgp.VerifyDetachedSignatureAndHash(keys, bytes.NewReader(sums), bytes.NewReader(signature), hashes, cfg)
	if err != nil {
		return "", fmt.Errorf("pgpverify: the signature of SHA256SUMS does not verify: %w", err)
	}
	if sig.IssuerKeyId == nil {
		return "", errors.New("pgpverify: the signature names no key")
	}
	return fmt.Sprintf("%016X", *sig.IssuerKeyId), nil
}

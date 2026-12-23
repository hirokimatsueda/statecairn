package pgpverify

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
)

// The test vectors are terraform 1.17.1's SHA256SUMS and its signature, as
// published at releases.hashicorp.com (fetched 2026-11-23).
func vectors(t *testing.T) (sums, sig []byte) {
	t.Helper()
	sums, err := os.ReadFile(filepath.Join("testdata", "terraform_1.17.1_SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	sig, err = os.ReadFile(filepath.Join("testdata", "terraform_1.17.1_SHA256SUMS.sig"))
	if err != nil {
		t.Fatal(err)
	}
	return sums, sig
}

var now = time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)

func TestVerify(t *testing.T) {
	sums, sig := vectors(t)
	keyID, err := Verify(sums, sig, now)
	if err != nil {
		t.Fatal(err)
	}
	// The signing subkey observed on 2026-11-21 (dependencies.md).
	if keyID != "C820C6D5CD27AB87" {
		t.Errorf("signed by %s", keyID)
	}
}

func TestVerifyRefuses(t *testing.T) {
	sums, sig := vectors(t)

	tampered := bytes.Replace(sums, []byte("4638628058e7"), []byte("0000000058e7"), 1)
	if bytes.Equal(tampered, sums) {
		t.Fatal("the vector does not hold the linux_amd64 line")
	}
	if _, err := Verify(tampered, sig, now); err == nil {
		t.Error("tampered SHA256SUMS verified")
	}
	if _, err := Verify(sums, sig[:len(sig)-10], now); err == nil {
		t.Error("truncated signature verified")
	}
	if _, err := Verify(sums, nil, now); err == nil {
		t.Error("empty signature verified")
	}
	// The key expires on 2030-03-01.
	if _, err := Verify(sums, sig, time.Date(2030, 3, 2, 0, 0, 0, 0, time.UTC)); err == nil {
		t.Error("verified with an expired key")
	}

	// A signature by another key does not verify, even a valid one.
	other, err := openpgp.NewEntity("someone", "", "someone@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	var otherSig bytes.Buffer
	if err := openpgp.DetachSign(&otherSig, other, bytes.NewReader(sums), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(sums, otherSig.Bytes(), time.Now()); err == nil {
		t.Error("a signature by another key verified")
	}
}

func TestEmbeddedKey(t *testing.T) {
	keys, err := keyring()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Errorf("%d keys", len(keys))
	}
	// Replacing the key file alone is refused.
	saved := armoredKey
	t.Cleanup(func() { armoredKey = saved })
	other, err := openpgp.NewEntity("someone", "", "someone@example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := armorPublic(&buf, other); err != nil {
		t.Fatal(err)
	}
	armoredKey = buf.Bytes()
	if _, err := keyring(); err == nil {
		t.Error("another key was accepted")
	}
}

// armorPublic writes e's public key armored to buf.
func armorPublic(buf *bytes.Buffer, e *openpgp.Entity) error {
	w, err := armor.Encode(buf, openpgp.PublicKeyType, nil)
	if err != nil {
		return err
	}
	if err := e.Serialize(w); err != nil {
		return err
	}
	return w.Close()
}

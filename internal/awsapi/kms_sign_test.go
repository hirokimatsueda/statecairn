package awsapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"testing"
)

func TestKMSSignRS256(t *testing.T) {
	digest := sha256.Sum256([]byte("header.payload"))
	sig := []byte("signature-bytes")
	var algorithm string
	k := newTestKMS(t, map[string]func(map[string]any) (int, string){
		"Sign": func(in map[string]any) (int, string) {
			if in["KeyId"] != testKeyARN || in["Message"] != b64(digest[:]) || in["MessageType"] != "DIGEST" ||
				in["SigningAlgorithm"] != "RSASSA_PKCS1_V1_5_SHA_256" {
				t.Errorf("input = %v", in)
			}
			return 200, `{"KeyId":"` + testKeyARN + `","Signature":"` + b64(sig) + `","SigningAlgorithm":"` + algorithm + `"}`
		},
	})
	ctx := context.Background()
	algorithm = "RSASSA_PKCS1_V1_5_SHA_256"
	got, err := k.SignRS256(ctx, testKeyARN, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, sig) {
		t.Fatalf("signature = %q", got)
	}
	// A signature made with another algorithm is refused.
	algorithm = "RSASSA_PSS_SHA_256"
	if _, err := k.SignRS256(ctx, testKeyARN, digest[:]); err == nil {
		t.Error("signature of another algorithm accepted")
	}
	// Only a SHA-256 digest is sent.
	if _, err := k.SignRS256(ctx, testKeyARN, []byte("header.payload")); err == nil {
		t.Error("a message that is not a digest accepted")
	}
	if _, err := k.SignRS256(ctx, "", digest[:]); err == nil {
		t.Error("no key ID accepted")
	}
}

func TestKMSRSASigningPublicKey(t *testing.T) {
	der := []byte("spki-der")
	var resp string
	k := newTestKMS(t, map[string]func(map[string]any) (int, string){
		"GetPublicKey": func(in map[string]any) (int, string) {
			if in["KeyId"] != testKeyARN {
				t.Errorf("input = %v", in)
			}
			return 200, resp
		},
	})
	ctx := context.Background()
	ok := `{"KeyId":"` + testKeyARN + `","KeySpec":"RSA_2048","KeyUsage":"SIGN_VERIFY","PublicKey":"` + b64(der) +
		`","SigningAlgorithms":["RSASSA_PSS_SHA_256","RSASSA_PKCS1_V1_5_SHA_256"]}`
	resp = ok
	got, err := k.RSASigningPublicKey(ctx, testKeyARN)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, der) {
		t.Fatalf("public key = %q", got)
	}
	for name, r := range map[string]string{
		"encryption key": strings.Replace(ok, "SIGN_VERIFY", "ENCRYPT_DECRYPT", 1),
		"no RS256":       strings.Replace(ok, `,"RSASSA_PKCS1_V1_5_SHA_256"`, "", 1),
		"no key":         strings.Replace(ok, `"PublicKey":"`+b64(der)+`",`, "", 1),
	} {
		resp = r
		if _, err := k.RSASigningPublicKey(ctx, testKeyARN); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

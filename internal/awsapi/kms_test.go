package awsapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const testRegion = "ap-northeast-1"

// fakeKMS checks each request's signature and shape and answers with the
// handler for its operation. The wire format follows the KMS API reference
// examples (POST /, X-Amz-Target: TrentService.<Op>, JSON 1.1, base64 blobs).
type fakeKMS struct {
	t   *testing.T
	ops map[string]func(in map[string]any) (int, string)
}

func (f *fakeKMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if err := checkSigV4(r, body, testRegion, "kms"); err != nil {
		f.t.Errorf("signature: %v", err)
	}
	if r.Method != http.MethodPost || r.URL.Path != "/" || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
		f.t.Errorf("request %s %s %q", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
	}
	op, ok := strings.CutPrefix(r.Header.Get("X-Amz-Target"), "TrentService.")
	h := f.ops[op]
	if !ok || h == nil {
		f.t.Errorf("unexpected target %q", r.Header.Get("X-Amz-Target"))
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var in map[string]any
	if err := json.Unmarshal(body, &in); err != nil {
		f.t.Errorf("body: %v", err)
	}
	status, out := h(in)
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	if status/100 == 3 {
		w.Header().Set("Location", "https://example.com/")
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, out)
}

func newTestKMS(t *testing.T, ops map[string]func(map[string]any) (int, string)) *KMS {
	t.Helper()
	ts := httptest.NewTLSServer(&fakeKMS{t: t, ops: ops})
	t.Cleanup(ts.Close)
	k, err := NewKMS(KMSConfig{Region: testRegion, Credentials: testCredsProvider, HTTPClient: ts.Client(), endpoint: ts.URL})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

var (
	testKeyARN = "arn:aws:kms:ap-northeast-1:111122223333:key/1234abcd-12ab-34cd-56ef-1234567890ab"
	testEncCtx = map[string]string{"sc:org": "org-a", "sc:ws": "ws-b", "sc:obj": "sv-c", "sc:kind": "state"}
	testKey    = bytes.Repeat([]byte{7}, 32)
	testWrap   = []byte("wrapped-key-bytes")
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func checkEncCtx(t *testing.T, in map[string]any) {
	t.Helper()
	got, _ := in["EncryptionContext"].(map[string]any)
	if len(got) != len(testEncCtx) {
		t.Errorf("EncryptionContext = %v", got)
	}
	for k, v := range testEncCtx {
		if got[k] != v {
			t.Errorf("EncryptionContext[%s] = %v", k, got[k])
		}
	}
}

func TestKMSGenerateDataKey(t *testing.T) {
	k := newTestKMS(t, map[string]func(map[string]any) (int, string){
		"GenerateDataKey": func(in map[string]any) (int, string) {
			if in["KeyId"] != "alias/statecairn-state" || in["KeySpec"] != "AES_256" || in["NumberOfBytes"] != nil {
				t.Errorf("input = %v", in)
			}
			checkEncCtx(t, in)
			return 200, `{"CiphertextBlob":"` + b64(testWrap) + `","KeyId":"` + testKeyARN + `","KeyMaterialId":"x","Plaintext":"` + b64(testKey) + `"}`
		},
	})
	dk, err := k.GenerateDataKey(context.Background(), "alias/statecairn-state", testEncCtx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dk.Plaintext, testKey) || !bytes.Equal(dk.Wrapped, testWrap) || dk.KeyARN != testKeyARN {
		t.Fatalf("data key = %+v", dk)
	}
	dk.Zero()
	if !bytes.Equal(dk.Plaintext, make([]byte, 32)) {
		t.Error("Zero did not clear the key")
	}
}

func TestKMSDecrypt(t *testing.T) {
	k := newTestKMS(t, map[string]func(map[string]any) (int, string){
		"Decrypt": func(in map[string]any) (int, string) {
			if in["KeyId"] != testKeyARN || in["CiphertextBlob"] != b64(testWrap) {
				t.Errorf("input = %v", in)
			}
			checkEncCtx(t, in)
			return 200, `{"KeyId":"` + testKeyARN + `","Plaintext":"` + b64(testKey) + `","EncryptionAlgorithm":"SYMMETRIC_DEFAULT"}`
		},
	})
	got, err := k.Decrypt(context.Background(), testKeyARN, testWrap, testEncCtx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, testKey) {
		t.Fatalf("plaintext = %x", got)
	}
}

func TestKMSErrors(t *testing.T) {
	var status int
	var body string
	k := newTestKMS(t, map[string]func(map[string]any) (int, string){
		"Decrypt":         func(map[string]any) (int, string) { return status, body },
		"GenerateDataKey": func(map[string]any) (int, string) { return status, body },
	})
	ctx := context.Background()

	// A 400 error is not retried; its code is kept and its message is not.
	status, body = 400, `{"__type":"InvalidCiphertextException","message":"SECRET-MESSAGE"}`
	_, err := k.Decrypt(ctx, testKeyARN, testWrap, testEncCtx)
	if !IsKMSError(err, "InvalidCiphertextException") {
		t.Fatalf("err = %v", err)
	}
	var e *Error
	if !errors.As(err, &e) || e.Status != 400 {
		t.Errorf("err = %#v", err)
	}
	if strings.Contains(err.Error(), "SECRET-MESSAGE") {
		t.Errorf("error carries the service message: %v", err)
	}

	// A plaintext of the wrong length is refused.
	status, body = 200, `{"Plaintext":"`+b64([]byte("short"))+`"}`
	if _, err := k.Decrypt(ctx, testKeyARN, testWrap, testEncCtx); err == nil {
		t.Error("short plaintext accepted")
	}
	status, body = 200, `{"Plaintext":"`+b64(testKey)+`","KeyId":"`+testKeyARN+`"}`
	if _, err := k.GenerateDataKey(ctx, testKeyARN, testEncCtx); err == nil {
		t.Error("response without CiphertextBlob accepted")
	}
	status, body = 307, ``
	if _, err := k.Decrypt(ctx, testKeyARN, testWrap, testEncCtx); err == nil {
		t.Error("redirect accepted")
	}

	// Calls without an encryption context are refused before sending.
	if _, err := k.Decrypt(ctx, testKeyARN, testWrap, nil); err == nil {
		t.Error("Decrypt without encryption context accepted")
	}
	if _, err := k.Decrypt(ctx, "", testWrap, testEncCtx); err == nil {
		t.Error("Decrypt without key ID accepted")
	}
	if _, err := k.GenerateDataKey(ctx, testKeyARN, map[string]string{}); err == nil {
		t.Error("GenerateDataKey without encryption context accepted")
	}
}

func TestSafeCode(t *testing.T) {
	for in, want := range map[string]string{
		"NotFoundException":      "NotFoundException",
		"bad value\nnewline":     "?",
		strings.Repeat("A", 101): "?",
	} {
		if got := safeCode(in); got != want {
			t.Errorf("safeCode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, r := range []string{"", "ap-northeast-1.evil.example.com", "AP-NORTHEAST-1", "ap-northeast-1/x"} {
		if _, err := NewKMS(KMSConfig{Region: r, Credentials: testCredsProvider}); err == nil {
			t.Errorf("region %q accepted", r)
		}
	}
	if _, err := NewKMS(KMSConfig{Region: testRegion}); err == nil {
		t.Error("missing credentials accepted")
	}
}

// ReEncrypt names both keys and passes the same encryption context as
// source and destination; no plaintext is involved.
func TestKMSReEncrypt(t *testing.T) {
	newARN := strings.Replace(testKeyARN, "1234abcd", "9999ffff", 1)
	k := newTestKMS(t, map[string]func(map[string]any) (int, string){
		"ReEncrypt": func(in map[string]any) (int, string) {
			if in["SourceKeyId"] != testKeyARN || in["DestinationKeyId"] != newARN || in["CiphertextBlob"] != b64(testWrap) {
				t.Errorf("input = %v", in)
			}
			checkEncCtx(t, map[string]any{"EncryptionContext": in["SourceEncryptionContext"]})
			checkEncCtx(t, map[string]any{"EncryptionContext": in["DestinationEncryptionContext"]})
			return 200, `{"CiphertextBlob":"` + b64([]byte("rewrapped")) + `","KeyId":"` + newARN + `","SourceKeyId":"` + testKeyARN + `"}`
		},
	})
	wrapped, arn, err := k.ReEncrypt(context.Background(), testKeyARN, newARN, testWrap, testEncCtx)
	if err != nil || string(wrapped) != "rewrapped" || arn != newARN {
		t.Fatalf("ReEncrypt = %q %q, %v", wrapped, arn, err)
	}
	for _, c := range []struct {
		from, to string
		wrapped  []byte
		encCtx   map[string]string
	}{
		{"", newARN, testWrap, testEncCtx}, {testKeyARN, "", testWrap, testEncCtx},
		{testKeyARN, newARN, nil, testEncCtx}, {testKeyARN, newARN, testWrap, nil},
	} {
		if _, _, err := k.ReEncrypt(context.Background(), c.from, c.to, c.wrapped, c.encCtx); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

func TestKMSReEncryptErrors(t *testing.T) {
	body := `{"KeyId":"` + testKeyARN + `"}`
	status := 200
	k := newTestKMS(t, map[string]func(map[string]any) (int, string){
		"ReEncrypt": func(map[string]any) (int, string) { return status, body },
	})
	if _, _, err := k.ReEncrypt(context.Background(), testKeyARN, testKeyARN, testWrap, testEncCtx); err == nil {
		t.Error("a response without ciphertext accepted")
	}
	status, body = 400, `{"__type":"InvalidCiphertextException","message":"SECRET"}`
	_, _, err := k.ReEncrypt(context.Background(), testKeyARN, testKeyARN, testWrap, testEncCtx)
	if !IsKMSError(err, "InvalidCiphertextException") || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
}

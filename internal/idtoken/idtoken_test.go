package idtoken

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	testKey      = mustKey(2048)
	otherKey     = mustKey(2048)
	testIssuer   = "https://statecairn.example.com"
	testAudience = "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/pool/providers/statecairn"
)

func mustKey(bits int) *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		panic(err)
	}
	return k
}

func signerOf(k *rsa.PrivateKey) Signer {
	return func(_ context.Context, digest []byte) ([]byte, error) {
		return rsa.SignPKCS1v15(nil, k, crypto.SHA256, digest)
	}
}

func testClaims() Claims {
	return Claims{
		Audience:       testAudience,
		OrganizationID: "org-abc", OrganizationName: "example-org",
		ProjectID: "prj-def", ProjectName: "Default Project",
		WorkspaceID: "ws-ghi", WorkspaceName: "network",
		RunID: "run-jkl", Phase: PhaseApply, Lifetime: 2 * time.Hour,
	}
}

func decode(t *testing.T, part string, v any) {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func TestIssue(t *testing.T) {
	iss, err := NewIssuer(testIssuer, &testKey.PublicKey, signerOf(testKey))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	iss.now = func() time.Time { return now.Add(400 * time.Millisecond) }
	tok, err := iss.Issue(context.Background(), testClaims())
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok.JWT, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	var h map[string]any
	decode(t, parts[0], &h)
	if h["alg"] != "RS256" || h["typ"] != "JWT" || h["kid"] != KeyID(&testKey.PublicKey) || len(h) != 3 {
		t.Errorf("header = %v", h)
	}
	var p map[string]any
	decode(t, parts[1], &p)
	want := map[string]any{
		"iss": testIssuer,
		"sub": "organization:org-abc:project:prj-def:workspace:ws-ghi:run_phase:apply",
		"aud": testAudience,
		"iat": float64(now.Unix()), "nbf": float64(now.Unix()), "exp": float64(now.Add(2 * time.Hour).Unix()),
		"jti":                          tok.ID,
		"statecairn_organization_id":   "org-abc",
		"statecairn_organization_name": "example-org",
		"statecairn_project_id":        "prj-def",
		"statecairn_project_name":      "Default Project",
		"statecairn_workspace_id":      "ws-ghi",
		"statecairn_workspace_name":    "network",
		"statecairn_run_id":            "run-jkl",
		"statecairn_run_phase":         "apply",
	}
	if len(p) != len(want) {
		t.Errorf("payload = %v", p)
	}
	for k, v := range want {
		if p[k] != v {
			t.Errorf("%s = %v, want %v", k, p[k], v)
		}
	}
	if len(tok.ID) != 22 || tok.Subject != want["sub"] || !tok.ExpiresAt.Equal(now.Add(2*time.Hour)) {
		t.Errorf("token = %+v", tok)
	}
	// The signature verifies with the public key over header.payload.
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testKey.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Errorf("signature: %v", err)
	}
	// Each token has its own ID.
	tok2, err := iss.Issue(context.Background(), testClaims())
	if err != nil {
		t.Fatal(err)
	}
	if tok2.ID == tok.ID {
		t.Error("two tokens share a jti")
	}
}

func TestIssueRefuses(t *testing.T) {
	iss, err := NewIssuer(testIssuer, &testKey.PublicKey, signerOf(testKey))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, edit := range map[string]func(*Claims){
		"phase":           func(c *Claims) { c.Phase = "destroy" },
		"no run":          func(c *Claims) { c.RunID = "" },
		"no workspace":    func(c *Claims) { c.WorkspaceID = "" },
		"no audience":     func(c *Claims) { c.Audience = "" },
		"long audience":   func(c *Claims) { c.Audience = strings.Repeat("a", MaxAudience+1) },
		"short lifetime":  func(c *Claims) { c.Lifetime = time.Second },
		"long lifetime":   func(c *Claims) { c.Lifetime = MaxLifetime + time.Second },
		"colon in an ID":  func(c *Claims) { c.WorkspaceID = "ws-a:run_phase:apply" },
		"space in an ID":  func(c *Claims) { c.ProjectID = "prj a" },
		"long subject":    func(c *Claims) { c.WorkspaceID = "ws-" + strings.Repeat("x", 80) },
		"non-ASCII in ID": func(c *Claims) { c.OrganizationID = "org-é" },
	} {
		c := testClaims()
		edit(&c)
		if _, err := iss.Issue(ctx, c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// A signature by another key (a wrong KMS key ID) is caught here.
	wrong, err := NewIssuer(testIssuer, &testKey.PublicKey, signerOf(otherKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.Issue(ctx, testClaims()); err == nil {
		t.Error("signature by another key accepted")
	}
	// A signing failure is returned.
	failing, err := NewIssuer(testIssuer, &testKey.PublicKey, func(context.Context, []byte) ([]byte, error) {
		return nil, errors.New("kms down")
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := failing.Issue(ctx, testClaims()); err == nil || !strings.Contains(err.Error(), "kms down") {
		t.Errorf("err = %v", err)
	}
}

func TestNewIssuer(t *testing.T) {
	for _, u := range []string{
		"http://statecairn.example.com",
		"https://statecairn.example.com/",
		"https://statecairn.example.com?x=1",
		"https://statecairn.example.com#x",
		"https://user@statecairn.example.com",
		"https:///path",
		"statecairn.example.com",
		"",
	} {
		if _, err := NewIssuer(u, &testKey.PublicKey, signerOf(testKey)); err == nil {
			t.Errorf("issuer %q accepted", u)
		}
	}
	if _, err := NewIssuer("https://statecairn.example.com/tfe", &testKey.PublicKey, signerOf(testKey)); err != nil {
		t.Errorf("issuer with a path: %v", err)
	}
	if _, err := NewIssuer(testIssuer, nil, signerOf(testKey)); err == nil {
		t.Error("no key accepted")
	}
}

func TestParsePublicKey(t *testing.T) {
	der, err := x509.MarshalPKIXPublicKey(&testKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ParsePublicKey(der)
	if err != nil {
		t.Fatal(err)
	}
	if !pub.Equal(&testKey.PublicKey) {
		t.Error("parsed key differs")
	}
	small, err := x509.MarshalPKIXPublicKey(&mustKey(1024).PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParsePublicKey(small); err == nil {
		t.Error("1024-bit key accepted")
	}
	if _, err := ParsePublicKey([]byte("not der")); err == nil {
		t.Error("garbage accepted")
	}
}

func TestJWKS(t *testing.T) {
	b, err := JWKS(&testKey.PublicKey, &otherKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	var set struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		t.Fatal(err)
	}
	if len(set.Keys) != 2 {
		t.Fatalf("keys = %v", set.Keys)
	}
	k := set.Keys[0]
	if k["kty"] != "RSA" || k["alg"] != "RS256" || k["use"] != "sig" || k["kid"] != KeyID(&testKey.PublicKey) || k["e"] != "AQAB" || len(k) != 6 {
		t.Errorf("key = %v", k)
	}
	n, err := base64.RawURLEncoding.DecodeString(k["n"])
	if err != nil || len(n) != 256 || n[0] == 0 {
		t.Errorf("n is not the 2048-bit modulus without leading zeros")
	}
	// The kid is the RFC 7638 thumbprint.
	sum := sha256.Sum256([]byte(`{"e":"AQAB","kty":"RSA","n":"` + k["n"] + `"}`))
	if k["kid"] != base64.RawURLEncoding.EncodeToString(sum[:]) {
		t.Error("kid is not the thumbprint")
	}
	if _, err := JWKS(&testKey.PublicKey, &testKey.PublicKey); err == nil {
		t.Error("the same key twice accepted")
	}
	if _, err := JWKS(); err == nil {
		t.Error("no keys accepted")
	}
	many := make([]*rsa.PublicKey, MaxJWKS+1)
	for i := range many {
		many[i] = &testKey.PublicKey
	}
	if _, err := JWKS(many...); err == nil {
		t.Error("too many keys accepted")
	}
}

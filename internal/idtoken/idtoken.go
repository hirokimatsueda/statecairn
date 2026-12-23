// Package idtoken issues the JWTs that a run presents to a cloud's
// workload identity federation instead of a static key.
// The private key never leaves KMS:
// the Issuer hashes the token and has a Signer (KMS Sign) sign the digest
// with RS256, then checks the signature with the public key before handing
// the token out.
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
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"time"
)

// Bounds of a token.
const (
	// MaxLifetime is Google's limit on exp - iat.
	MaxLifetime = 24 * time.Hour
	// MaxSubject is Google's limit on google.subject, which is mapped from
	// sub.
	MaxSubject = 127
	// MaxAudience is Google's limit on an allowed audience.
	MaxAudience = 256
	// MaxJWKS is the number of keys Google accepts in an uploaded JWKS.
	MaxJWKS = 8
	// minRSABits is the smallest key accepted.
	minRSABits = 2048
)

// Phases of a run, as the token's run_phase.
const (
	PhasePlan  = "plan"
	PhaseApply = "apply"
)

// Signer signs a SHA-256 digest with RSASSA-PKCS1-v1_5 (KMS Sign with
// RSASSA_PKCS1_V1_5_SHA_256 and MessageType DIGEST).
type Signer func(ctx context.Context, digest []byte) ([]byte, error)

// ParsePublicKey reads a DER SubjectPublicKeyInfo, as KMS GetPublicKey
// returns it, and accepts only an RSA key of at least 2048 bits.
func ParsePublicKey(der []byte) (*rsa.PublicKey, error) {
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil, errors.New("idtoken: the public key is not a DER SubjectPublicKeyInfo")
	}
	pub, ok := k.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("idtoken: the public key is not an RSA key")
	}
	if pub.N.BitLen() < minRSABits {
		return nil, fmt.Errorf("idtoken: the RSA key has fewer than %d bits", minRSABits)
	}
	return pub, nil
}

// b64 is base64url without padding, as JWS and JWK use it.
func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// jwkParams are an RSA key's JWK members, in the base64url form of RFC 7518
// §6.3.1 (big-endian, no leading zeros).
func jwkParams(pub *rsa.PublicKey) (n, e string) {
	return b64(pub.N.Bytes()), b64(big.NewInt(int64(pub.E)).Bytes())
}

// KeyID is the key's RFC 7638 thumbprint: SHA-256 over the required
// members in lexical order with no whitespace. It names the key in the
// token's kid and in the JWKS.
func KeyID(pub *rsa.PublicKey) string {
	n, e := jwkParams(pub)
	sum := sha256.Sum256([]byte(`{"e":"` + e + `","kty":"RSA","n":"` + n + `"}`))
	return b64(sum[:])
}

type jwk struct {
	Kty string `json:"kty"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// JWKS returns the JSON Web Key Set of keys, for uploading to the
// federation's provider. Upload the old and the new key
// together while switching keys.
func JWKS(keys ...*rsa.PublicKey) ([]byte, error) {
	if len(keys) == 0 || len(keys) > MaxJWKS {
		return nil, fmt.Errorf("idtoken: a JWKS holds 1 to %d keys", MaxJWKS)
	}
	set := struct {
		Keys []jwk `json:"keys"`
	}{}
	seen := map[string]bool{}
	for _, k := range keys {
		kid := KeyID(k)
		if seen[kid] {
			return nil, errors.New("idtoken: a key is given twice")
		}
		seen[kid] = true
		n, e := jwkParams(k)
		set.Keys = append(set.Keys, jwk{Kty: "RSA", Alg: "RS256", Use: "sig", Kid: kid, N: n, E: e})
	}
	return json.MarshalIndent(set, "", "  ")
}

// Issuer signs tokens for one issuer URL with one key.
type Issuer struct {
	iss  string
	pub  *rsa.PublicKey
	kid  string
	sign Signer
	now  func() time.Time
}

// NewIssuer checks the issuer URL (https, a host, no query, fragment or
// trailing slash) and returns an Issuer.
func NewIssuer(issuer string, pub *rsa.PublicKey, sign Signer) (*Issuer, error) {
	u, err := url.Parse(issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		strings.HasSuffix(issuer, "/") || strings.ContainsAny(issuer, "?#") {
		return nil, errors.New("idtoken: the issuer must be an https URL with no query, fragment or trailing slash")
	}
	if pub == nil || sign == nil {
		return nil, errors.New("idtoken: no key or signer")
	}
	return &Issuer{iss: issuer, pub: pub, kid: KeyID(pub), sign: sign, now: time.Now}, nil
}

// Claims describe the run a token is for. The IDs go into sub, so that
// renaming does not break the conditions on the cloud's side; the
// names are for display.
type Claims struct {
	Audience                         string
	OrganizationID, OrganizationName string
	ProjectID, ProjectName           string
	WorkspaceID, WorkspaceName       string
	RunID                            string
	Phase                            string
	// Lifetime is the time from issue to expiry, at most MaxLifetime.
	Lifetime time.Duration
}

// Subject is the token's sub.
func (c Claims) Subject() string {
	return "organization:" + c.OrganizationID + ":project:" + c.ProjectID + ":workspace:" + c.WorkspaceID + ":run_phase:" + c.Phase
}

func (c Claims) check() error {
	switch {
	case c.Phase != PhasePlan && c.Phase != PhaseApply:
		return errors.New("idtoken: the phase must be plan or apply")
	case c.OrganizationID == "" || c.ProjectID == "" || c.WorkspaceID == "" || c.RunID == "":
		return errors.New("idtoken: the organization, project, workspace and run IDs are required")
	case c.Audience == "" || len(c.Audience) > MaxAudience:
		return fmt.Errorf("idtoken: the audience must have 1 to %d bytes", MaxAudience)
	case c.Lifetime < time.Minute || c.Lifetime > MaxLifetime:
		return fmt.Errorf("idtoken: the lifetime must be between 1m and %s", MaxLifetime)
	case len(c.Subject()) > MaxSubject:
		return fmt.Errorf("idtoken: the subject is longer than %d bytes", MaxSubject)
	}
	for _, id := range []string{c.OrganizationID, c.ProjectID, c.WorkspaceID} {
		// IDs are ASCII without ':', so that sub cannot be read another way.
		if strings.ContainsFunc(id, func(r rune) bool { return r == ':' || r <= ' ' || r > '~' }) {
			return errors.New("idtoken: an ID has a character not allowed in the subject")
		}
	}
	return nil
}

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

type payload struct {
	Iss              string `json:"iss"`
	Sub              string `json:"sub"`
	Aud              string `json:"aud"`
	Iat              int64  `json:"iat"`
	Nbf              int64  `json:"nbf"`
	Exp              int64  `json:"exp"`
	Jti              string `json:"jti"`
	OrganizationID   string `json:"statecairn_organization_id"`
	OrganizationName string `json:"statecairn_organization_name"`
	ProjectID        string `json:"statecairn_project_id"`
	ProjectName      string `json:"statecairn_project_name"`
	WorkspaceID      string `json:"statecairn_workspace_id"`
	WorkspaceName    string `json:"statecairn_workspace_name"`
	RunID            string `json:"statecairn_run_id"`
	RunPhase         string `json:"statecairn_run_phase"`
}

// Token is an issued token and what the audit log keeps of it (never the
// token itself).
type Token struct {
	JWT       string
	ID        string // jti
	Subject   string
	ExpiresAt time.Time
}

// Issue signs a token for c.
func (i *Issuer) Issue(ctx context.Context, c Claims) (Token, error) {
	if err := c.check(); err != nil {
		return Token{}, err
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return Token{}, err
	}
	now := i.now().Truncate(time.Second)
	exp := now.Add(c.Lifetime)
	p := payload{
		Iss: i.iss, Sub: c.Subject(), Aud: c.Audience,
		Iat: now.Unix(), Nbf: now.Unix(), Exp: exp.Unix(), Jti: b64(rnd[:]),
		OrganizationID: c.OrganizationID, OrganizationName: c.OrganizationName,
		ProjectID: c.ProjectID, ProjectName: c.ProjectName,
		WorkspaceID: c.WorkspaceID, WorkspaceName: c.WorkspaceName,
		RunID: c.RunID, RunPhase: c.Phase,
	}
	hb, err := json.Marshal(header{Alg: "RS256", Typ: "JWT", Kid: i.kid})
	if err != nil {
		return Token{}, err
	}
	pb, err := json.Marshal(p)
	if err != nil {
		return Token{}, err
	}
	input := b64(hb) + "." + b64(pb)
	digest := sha256.Sum256([]byte(input))
	sig, err := i.sign(ctx, digest[:])
	if err != nil {
		return Token{}, err
	}
	// A signature that does not match the configured public key (another
	// key ID, a replaced key) would only fail at the cloud's side.
	if err := rsa.VerifyPKCS1v15(i.pub, crypto.SHA256, digest[:], sig); err != nil {
		return Token{}, errors.New("idtoken: the signature does not match the public key")
	}
	return Token{JWT: input + "." + b64(sig), ID: p.Jti, Subject: p.Sub, ExpiresAt: exp}, nil
}

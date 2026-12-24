package contract

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// JWK is one Ed25519 public key of a JWKS file (RFC 7517, RFC 8037).
type JWK struct {
	Kty string `json:"kty"` // "OKP"
	Crv string `json:"crv"` // "Ed25519"
	Kid string `json:"kid"`
	X   string `json:"x"`   // base64url of the 32-byte public key
	Use string `json:"use"` // "sig"
	Alg string `json:"alg"` // "EdDSA"
}

// JWKS is the content of the file $HUB_JWKS_FILE.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// KeyID returns the kid of an Ed25519 public key: base64url, without padding, of the first 8 bytes of its sha256.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return base64.RawURLEncoding.EncodeToString(sum[:8])
}

// MarshalJWKS returns the JWKS document of the given public keys.
func MarshalJWKS(pubs ...ed25519.PublicKey) []byte {
	set := JWKS{Keys: make([]JWK, 0, len(pubs))}
	for _, p := range pubs {
		set.Keys = append(set.Keys, JWK{
			Kty: "OKP", Crv: "Ed25519", Kid: KeyID(p),
			X: base64.RawURLEncoding.EncodeToString(p), Use: "sig", Alg: "EdDSA",
		})
	}
	out, err := json.Marshal(set)
	if err != nil {
		panic(err) // unreachable: the document holds only strings
	}
	return out
}

// BodyHash returns the "bh" claim of a request body: base64url, without padding, of its sha256.
func BodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// RequestTarget returns the "htu" claim a received request must carry: its path and raw query exactly as they
// appear on the request line. A client builds the same value with (*url.URL).RequestURI of the URL it calls.
func RequestTarget(r *http.Request) string {
	if strings.HasPrefix(r.RequestURI, "/") {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

// Signer signs identity tokens with one Ed25519 key. The hub signs with its own keys (internal/identity); this
// signer is for tests, for hubctl and for the deployer's sandbox, which hand its JWKS to the module under test.
type Signer struct {
	key ed25519.PrivateKey
	kid string
}

// NewSigner returns a signer for key.
func NewSigner(key ed25519.PrivateKey) *Signer {
	pub, _ := key.Public().(ed25519.PublicKey)
	return &Signer{key: key, kid: KeyID(pub)}
}

// KeyID returns the kid the signer puts in its token headers.
func (s *Signer) KeyID() string { return s.kid }

// JWKS returns the JWKS document holding the signer's public key.
func (s *Signer) JWKS() []byte {
	pub, _ := s.key.Public().(ed25519.PublicKey)
	return MarshalJWKS(pub)
}

// Sign returns the compact JWS of c, with the header {"alg":"EdDSA","typ":"JWT","kid":<kid>}.
func (s *Signer) Sign(c IdentityClaims) (string, error) {
	return SignWith(s.key, s.kid, c)
}

// SignWith signs c with key under the given kid. It exists so tests can sign with a key the JWKS does not hold.
func SignWith(key ed25519.PrivateKey, kid string, c IdentityClaims) (string, error) {
	header, err := json.Marshal(jwsHeader{Alg: "EdDSA", Typ: "JWT", Kid: kid})
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	sig := ed25519.Sign(key, []byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

type jwsHeader struct {
	Alg  string          `json:"alg"`
	Typ  string          `json:"typ,omitempty"`
	Kid  string          `json:"kid"`
	Crit json.RawMessage `json:"crit,omitempty"`
}

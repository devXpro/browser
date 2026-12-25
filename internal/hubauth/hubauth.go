// Package hubauth verifies the hub's signed identity on the module's doors that only the hub itself calls and that
// the vendored pkg/contract does not know yet: the requests channel (scope "requests", amendment 1 of the browser
// work), the release of a worker (scope "workers", P2) and the usage report (scope "usage"). A requests or usage call
// names no account or person (like the outbox), so contract.Verifier, which takes that only for scope "outbox",
// cannot check it.
//
// The checks are contract.Verifier's, rule for rule (family-hub docs/CONTRACT.md, "Identity"): EdDSA with a kid of
// the JWKS, iss, aud, the 60 s lifetime with 5 s of skew, a jti seen once in 120 s, htm, htu and bh; then the
// scope is one the door names, clt is hub, no app is named, an identity of scope requests or usage names nobody (no
// acc, sub, name or role) and one of scope workers names an account and a person (acc and sub), as the hub's own
// verifier has it. Switch to the pkg/contract helper once it exists.
package hubauth

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
)

// Scopes of the hub-only doors this package checks. They are not in the vendored pkg/contract yet.
const (
	// ScopeRequests is GET /hub/v1/requests and POST /hub/v1/requests/{id}/result (amendment 1).
	ScopeRequests = "requests"
	// ScopeWorkers is POST /hub/v1/workers/{id}/release (P2): clt hub, acc and sub the worker's account and person
	// (contract.ScopeWorkers on the hub's browser work).
	ScopeWorkers = "workers"
	// ScopeUsage is GET /hub/v1/usage (manifest usage: true): the module's bytes per account, about the module as a
	// whole, so the hub's token names nobody (like the outbox and the requests channel).
	ScopeUsage = "usage"
)

// ErrUnauthorized wraps every refusal. A door answers it with an empty 401.
var ErrUnauthorized = errors.New("hubauth: identity refused")

const (
	maxTokenBytes = 8 << 10
	jwksRetry     = time.Second
)

// Verifier checks hub-only identities. It is safe for concurrent use.
type Verifier struct {
	cfg contract.VerifierConfig
	now func() time.Time

	mu       sync.Mutex
	keys     map[string]ed25519.PublicKey
	modTime  time.Time
	size     int64
	loadedAt time.Time
	seen     map[string]time.Time
	pruned   time.Time
}

// New is a verifier for cfg (the same configuration as contract.Verifier's). It reads the JWKS file once.
func New(cfg contract.VerifierConfig) (*Verifier, error) {
	if cfg.JWKSFile == "" || cfg.Issuer == "" || cfg.ModuleID == "" {
		return nil, errors.New("hubauth: JWKSFile, Issuer and ModuleID are required")
	}
	v := &Verifier{cfg: cfg, now: cfg.Now, seen: map[string]time.Time{}}
	if v.now == nil {
		v.now = time.Now
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.reload(true); err != nil {
		return nil, err
	}
	return v, nil
}

// Middleware lets a request through only with a valid hub identity of one of scopes; it answers anything else with
// an empty 401 (413 for a body over contract.MaxBodyBytes) and puts the claims in the request context
// (contract.ClaimsFromContext).
func (v *Verifier) Middleware(scopes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := readBody(r)
			if err != nil {
				w.WriteHeader(contract.RefusalStatus(err))
				return
			}
			c, err := v.Verify(r, body, scopes...)
			if err != nil {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			r = r.WithContext(contract.WithClaims(r.Context(), c))
			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		})
	}
}

func readBody(r *http.Request) ([]byte, error) {
	if r.ContentLength > contract.MaxBodyBytes {
		return nil, contract.ErrBodyTooLarge
	}
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, contract.MaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading the body", ErrUnauthorized)
	}
	if len(b) > contract.MaxBodyBytes {
		return nil, contract.ErrBodyTooLarge
	}
	return b, nil
}

type header struct {
	Alg  string          `json:"alg"`
	Typ  string          `json:"typ,omitempty"`
	Kid  string          `json:"kid"`
	Crit json.RawMessage `json:"crit,omitempty"`
}

// Verify checks the X-Hub-Identity of r against body for one of scopes. Every error wraps ErrUnauthorized.
func (v *Verifier) Verify(r *http.Request, body []byte, scopes ...string) (contract.IdentityClaims, error) {
	c, err := v.verify(r, body, scopes)
	if err != nil {
		return contract.IdentityClaims{}, fmt.Errorf("%w: %w", ErrUnauthorized, err)
	}
	return c, nil
}

// PreAuth checks what of r's X-Hub-Identity can be checked before its body is read: the hub's signature, issuer,
// audience, lifetime, method and target (SR1 M4: nobody makes main read a body without the hub's identity). The door's
// own middleware checks it in full afterwards, body hash, scope and replay included.
func (v *Verifier) PreAuth(r *http.Request) error {
	if _, err := v.head(r); err != nil {
		return fmt.Errorf("%w: %w", ErrUnauthorized, err)
	}
	return nil
}

func (v *Verifier) verify(r *http.Request, body []byte, scopes []string) (contract.IdentityClaims, error) {
	if len(scopes) == 0 {
		return contract.IdentityClaims{}, errors.New("no scope configured for this door")
	}
	c, err := v.head(r)
	if err != nil {
		return c, err
	}
	switch {
	case c.BodyHash != contract.BodyHash(body):
		return c, errors.New("bh does not match")
	case !slices.Contains(scopes, c.Scope):
		return c, errors.New("scope does not fit this door")
	case c.Client != contract.ClientHub:
		return c, errors.New("clt is not hub")
	case c.App != "":
		return c, errors.New("an app is named")
	case (c.Scope == ScopeRequests || c.Scope == ScopeUsage) &&
		(c.Account != "" || c.Subject != "" || c.Name != "" || c.Role != ""):
		// The requests channel and the usage report are about the module as a whole: the hub's token names nobody
		// (pkg/contract's rule for these scopes, checked by its conformance suite).
		return c, errors.New("a requests or usage identity names an account or a person")
	case c.Scope == ScopeWorkers && (c.Account == "" || c.Subject == ""):
		// A release names the worker's account and person (contract.ScopeWorkers on the hub's browser work); the
		// door checks they are the worker's.
		return c, errors.New("a workers identity names no account or person")
	}
	if !v.remember(c.ID, v.now()) {
		return c, errors.New("replayed jti")
	}
	return c, nil
}

// head checks the identity's signature and every claim but the body hash, the scope and the replay.
func (v *Verifier) head(r *http.Request) (contract.IdentityClaims, error) {
	var c contract.IdentityClaims
	token := r.Header.Get(contract.IdentityHeader)
	switch {
	case token == "":
		return c, errors.New("no identity")
	case len(token) > maxTokenBytes:
		return c, errors.New("identity too long")
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("not a compact JWS")
	}
	var h header
	if err := decode(parts[0], &h); err != nil {
		return c, err
	}
	switch {
	case h.Alg != "EdDSA":
		return c, errors.New("alg is not EdDSA")
	case h.Typ != "" && h.Typ != "JWT":
		return c, errors.New("typ is not JWT")
	case len(h.Crit) > 0:
		return c, errors.New("crit is not supported")
	case h.Kid == "":
		return c, errors.New("no kid")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return c, errors.New("malformed signature")
	}
	pub, err := v.key(h.Kid)
	if err != nil {
		return c, err
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		return c, errors.New("bad signature")
	}
	if err := decode(parts[1], &c); err != nil {
		return c, err
	}
	now := v.now()
	unix := now.Unix()
	switch {
	case c.Issuer != v.cfg.Issuer:
		return c, errors.New("wrong iss")
	case c.Audience != v.cfg.ModuleID:
		return c, errors.New("wrong aud")
	case c.ExpiresAt < c.IssuedAt || c.ExpiresAt-c.IssuedAt > contract.IdentityTTLSeconds:
		return c, errors.New("exp - iat is not 0-60 s")
	case unix < c.IssuedAt-contract.IdentitySkewSeconds:
		return c, errors.New("issued in the future")
	case unix > c.ExpiresAt+contract.IdentitySkewSeconds:
		return c, errors.New("expired")
	case c.ID == "" || len(c.ID) > 128:
		return c, errors.New("bad jti")
	case c.Method != r.Method:
		return c, errors.New("htm does not match")
	case c.Target != contract.RequestTarget(r):
		return c, errors.New("htu does not match")
	}
	return c, nil
}

func decode(seg string, into any) error {
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return errors.New("not base64url")
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return errors.New("not a JSON object of the expected shape")
	}
	return nil
}

func (v *Verifier) remember(jti string, now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	window := contract.ReplayWindowSeconds * time.Second
	if now.Sub(v.pruned) > window/8 {
		for k, t := range v.seen {
			if now.Sub(t) > window {
				delete(v.seen, k)
			}
		}
		v.pruned = now
	}
	if t, ok := v.seen[jti]; ok && now.Sub(t) <= window {
		return false
	}
	v.seen[jti] = now
	return true
}

func (v *Verifier) key(kid string) (ed25519.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.reload(false); err != nil && len(v.keys) == 0 {
		return nil, err
	}
	if k, ok := v.keys[kid]; ok {
		return k, nil
	}
	if v.now().Sub(v.loadedAt) >= jwksRetry {
		if err := v.reload(true); err != nil && len(v.keys) == 0 {
			return nil, err
		}
		if k, ok := v.keys[kid]; ok {
			return k, nil
		}
	}
	return nil, errors.New("kid not in the JWKS")
}

// reload reads the JWKS file when it changed, or always with force. A failed read keeps the last good keys. v.mu is
// held.
func (v *Verifier) reload(force bool) error {
	st, err := os.Stat(v.cfg.JWKSFile)
	if err != nil {
		return fmt.Errorf("jwks: %w", err)
	}
	if !force && v.keys != nil && st.ModTime().Equal(v.modTime) && st.Size() == v.size {
		return nil
	}
	data, err := os.ReadFile(v.cfg.JWKSFile)
	if err != nil {
		return fmt.Errorf("jwks: %w", err)
	}
	keys, err := contract.ParseJWKS(data)
	if err != nil {
		return err
	}
	v.keys, v.modTime, v.size, v.loadedAt = keys, st.ModTime(), st.Size(), v.now()
	return nil
}

package contract

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ErrUnauthorized is wrapped by every refusal of an identity token. A module answers it with 401 and no detail.
var ErrUnauthorized = errors.New("identity refused")

// ErrBodyTooLarge is returned when a request body is larger than MaxBodyBytes. A module answers it with 413.
var ErrBodyTooLarge = errors.New("request body larger than MaxBodyBytes")

// maxTokenBytes caps the X-Hub-Identity and X-Hub-Public headers before they are decoded.
const maxTokenBytes = 8 << 10

// jwksRetry is how often a token with an unknown kid may trigger a re-read of an unchanged JWKS file.
const jwksRetry = time.Second

// VerifierConfig configures a Verifier.
type VerifierConfig struct {
	JWKSFile string // $HUB_JWKS_FILE
	Issuer   string // $HUB_ISSUER: the hub's public URL, the expected "iss"
	ModuleID string // $HUB_MODULE_ID: the expected "aud"

	// Now returns the current time; nil means time.Now. Tests set it.
	Now func() time.Time
}

// Verifier checks the hub-signed identity of requests. It re-reads the JWKS file when the
// file changes and remembers token ids to refuse replays. A Verifier is safe for concurrent use. Its replay cache
// lives in memory, so a module that runs several replicas behind one address needs a shared cache instead.
type Verifier struct {
	cfg VerifierConfig
	now func() time.Time

	mu       sync.Mutex
	keys     map[string]ed25519.PublicKey
	modTime  time.Time
	size     int64
	loadedAt time.Time
	seen     map[string]time.Time
	pruned   time.Time
}

// NewVerifier returns a verifier for cfg. It reads the JWKS file once, so a missing or broken file fails here.
func NewVerifier(cfg VerifierConfig) (*Verifier, error) {
	if cfg.JWKSFile == "" || cfg.Issuer == "" || cfg.ModuleID == "" {
		return nil, errors.New("verifier: JWKSFile, Issuer and ModuleID are required")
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

// NewVerifierFromEnv returns a verifier configured from $HUB_JWKS_FILE, $HUB_ISSUER and $HUB_MODULE_ID, the
// environment the deployer gives every module.
func NewVerifierFromEnv() (*Verifier, error) {
	return NewVerifier(VerifierConfig{
		JWKSFile: os.Getenv(EnvJWKSFile),
		Issuer:   os.Getenv(EnvIssuer),
		ModuleID: os.Getenv(EnvModuleID),
	})
}

// Middleware returns net/http middleware that lets a request through only with a valid identity for scope. It
// answers refusals with an empty 401 (413 for an oversized body), restores the body for the next handler and
// puts the claims in the request context (ClaimsFromContext).
func (v *Verifier) Middleware(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r, _, err := v.Authenticate(r, scope)
			if err != nil {
				w.WriteHeader(RefusalStatus(err))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// PublicMiddleware is Middleware for the public sub-path of the app API (<http.api>/public/...): it lets a request
// through only with a valid X-Hub-Public token, so only what came through the hub, and its rate limits, gets in.
// The token names nobody: the handler authorizes the request itself (e.g. by a capability in it). The claims go in
// the request context under PublicClaimsFromContext, never under ClaimsFromContext.
func (v *Verifier) PublicMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r, _, err := v.AuthenticatePublic(r)
			if err != nil {
				w.WriteHeader(RefusalStatus(err))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RefusalStatus maps an error of Authenticate, AuthenticatePublic, Verify or VerifyPublic to the HTTP status a
// module answers with.
func RefusalStatus(err error) int {
	if errors.Is(err, ErrBodyTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusUnauthorized
}

// Authenticate reads the body of r (at most MaxBodyBytes), verifies the identity of r for scope and returns a
// shallow copy of r with the body restored and the claims in its context.
func (v *Verifier) Authenticate(r *http.Request, scope string) (*http.Request, IdentityClaims, error) {
	body, err := readBody(r, MaxBodyBytes)
	if err != nil {
		return r, IdentityClaims{}, err
	}
	claims, err := v.Verify(r, body, scope)
	if err != nil {
		return r, IdentityClaims{}, err
	}
	r = r.WithContext(WithClaims(r.Context(), claims))
	r.Body = io.NopCloser(bytes.NewReader(body))
	return r, claims, nil
}

// AuthenticatePublic is Authenticate for the public sub-path: the body is at most MaxPublicBodyBytes, the token is
// X-Hub-Public (VerifyPublic), and the claims go in the context under PublicClaimsFromContext.
func (v *Verifier) AuthenticatePublic(r *http.Request) (*http.Request, IdentityClaims, error) {
	body, err := readBody(r, MaxPublicBodyBytes)
	if err != nil {
		return r, IdentityClaims{}, err
	}
	claims, err := v.VerifyPublic(r, body)
	if err != nil {
		return r, IdentityClaims{}, err
	}
	r = r.WithContext(context.WithValue(r.Context(), publicKey{}, claims))
	r.Body = io.NopCloser(bytes.NewReader(body))
	return r, claims, nil
}

// readBody reads the body of r, at most limit bytes: more is ErrBodyTooLarge.
func readBody(r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		return nil, ErrBodyTooLarge
	}
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading the body: %w", ErrUnauthorized, err)
	}
	if int64(len(body)) > limit {
		return nil, ErrBodyTooLarge
	}
	return body, nil
}

// Verify checks the X-Hub-Identity header of r against body and scope and returns the claims. It is for
// frameworks that read the body themselves; it does not touch r.Body. Every error wraps ErrUnauthorized.
//
// ScopePublic is never accepted here: the public sub-path's token comes in X-Hub-Public (VerifyPublic). For
// ScopeApp the client must be ClientApp with the app named in "app"; no other scope may carry either.
func (v *Verifier) Verify(r *http.Request, body []byte, scope string) (IdentityClaims, error) {
	c, err := v.verifyIdentity(r, body, scope)
	if err != nil {
		return IdentityClaims{}, fmt.Errorf("%w: %w", ErrUnauthorized, err)
	}
	return c, nil
}

// VerifyPublic checks the X-Hub-Public header of r against body and returns its claims: a token of the hub
// (clt hub, scp public) for this module and this very request, with no sub, acc or app. Like Verify it does not
// touch r.Body, and every error wraps ErrUnauthorized.
func (v *Verifier) VerifyPublic(r *http.Request, body []byte) (IdentityClaims, error) {
	c, err := v.verifyPublic(r, body)
	if err != nil {
		return IdentityClaims{}, fmt.Errorf("%w: %w", ErrUnauthorized, err)
	}
	return c, nil
}

func (v *Verifier) verifyIdentity(r *http.Request, body []byte, scope string) (IdentityClaims, error) {
	switch scope {
	case "":
		return IdentityClaims{}, errors.New("no scope configured for this endpoint")
	case ScopePublic:
		return IdentityClaims{}, errors.New("the public scope is only accepted in " + PublicHeader)
	}
	return v.verify(r, body, IdentityHeader, func(c IdentityClaims) error {
		switch {
		case c.Scope != scope:
			return fmt.Errorf("scope %q does not fit this endpoint (%q)", c.Scope, scope)
		case scope == ScopeOutbox || scope == ScopeRequests || scope == ScopeUsage:
			// The outbox, the request channel and the usage report are about the module as a whole: the hub's token
			// names nobody.
			if c.Client != ClientHub {
				return fmt.Errorf("clt %q does not fit scope %q", c.Client, c.Scope)
			}
			if c.Account != "" || c.Subject != "" || c.Name != "" || c.Role != "" || c.App != "" {
				return fmt.Errorf("a token of scope %q names no account, person or app", c.Scope)
			}
			return nil
		case c.Account == "" || c.Subject == "":
			return errors.New("no acc or sub")
		case (c.Scope == ScopeApp) != (c.Client == ClientApp):
			return fmt.Errorf("clt %q does not fit scope %q", c.Client, c.Scope)
		case (c.Client == ClientApp) != (c.App != ""):
			return errors.New("app is set without clt app, or missing with it")
		}
		return nil
	})
}

func (v *Verifier) verifyPublic(r *http.Request, body []byte) (IdentityClaims, error) {
	return v.verify(r, body, PublicHeader, func(c IdentityClaims) error {
		switch {
		case c.Scope != ScopePublic:
			return fmt.Errorf("scope %q is not %q", c.Scope, ScopePublic)
		case c.Client != ClientHub:
			return fmt.Errorf("clt %q is not %q", c.Client, ClientHub)
		case c.Subject != "" || c.Account != "" || c.App != "":
			return errors.New("a public token names no person, account or app")
		}
		return nil
	})
}

// verify checks the token of header against the request and the body, then the header's own rules (check), and
// last records the jti, so that a token refused for its scope is not spent.
func (v *Verifier) verify(r *http.Request, body []byte, header string, check func(IdentityClaims) error) (
	IdentityClaims, error) {
	var c IdentityClaims
	token := r.Header.Get(header)
	switch {
	case token == "":
		return c, errors.New("no " + header + " header")
	case len(token) > maxTokenBytes:
		return c, errors.New(header + " header too long")
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("not a compact JWS")
	}
	var h jwsHeader
	if err := decodeSegment(parts[0], &h); err != nil {
		return c, fmt.Errorf("header: %w", err)
	}
	switch {
	case h.Alg != "EdDSA":
		return c, fmt.Errorf("alg %q is not EdDSA", h.Alg)
	case h.Typ != "" && h.Typ != "JWT":
		return c, fmt.Errorf("typ %q is not JWT", h.Typ)
	case len(h.Crit) > 0:
		return c, errors.New("crit header is not supported")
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
	if err := decodeSegment(parts[1], &c); err != nil {
		return c, fmt.Errorf("claims: %w", err)
	}

	now := v.now()
	unix := now.Unix()
	switch {
	case c.Issuer != v.cfg.Issuer:
		return c, fmt.Errorf("iss %q is not %q", c.Issuer, v.cfg.Issuer)
	case c.Audience != v.cfg.ModuleID:
		return c, fmt.Errorf("aud %q is not %q", c.Audience, v.cfg.ModuleID)
	case c.ExpiresAt < c.IssuedAt || c.ExpiresAt-c.IssuedAt > IdentityTTLSeconds:
		return c, errors.New("exp - iat is not 0-60 s")
	case unix < c.IssuedAt-IdentitySkewSeconds:
		return c, errors.New("issued in the future")
	case unix > c.ExpiresAt+IdentitySkewSeconds:
		return c, errors.New("expired")
	case c.ID == "" || len(c.ID) > 128:
		return c, errors.New("bad jti")
	case c.Method != r.Method:
		return c, fmt.Errorf("htm %q does not match %s", c.Method, r.Method)
	case c.Target != RequestTarget(r):
		return c, errors.New("htu does not match the request target")
	case c.BodyHash != BodyHash(body):
		return c, errors.New("bh does not match the body")
	}
	if err := check(c); err != nil {
		return c, err
	}
	if !v.remember(c.ID, now) {
		return c, errors.New("replayed jti")
	}
	return c, nil
}

// remember records jti and reports false when it was seen within the replay window.
func (v *Verifier) remember(jti string, now time.Time) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	window := ReplayWindowSeconds * time.Second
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

// key returns the public key for kid, re-reading the JWKS file when it changed, or when kid is unknown and the
// last read is older than a second.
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
	return nil, fmt.Errorf("kid %q is not in the JWKS", kid)
}

// reload reads the JWKS file when it changed since the last read, or always when force is set. A failed read
// keeps the keys of the last good one. The caller holds v.mu.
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
	keys, err := ParseJWKS(data)
	if err != nil {
		return err
	}
	v.keys, v.modTime, v.size, v.loadedAt = keys, st.ModTime(), st.Size(), v.now()
	return nil
}

// ParseJWKS returns the Ed25519 signing keys of a JWKS document by kid. Keys of another type or use are
// skipped; a document without any usable key is an error.
func ParseJWKS(data []byte) (map[string]ed25519.PublicKey, error) {
	var set JWKS
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("jwks: %w", err)
	}
	keys := map[string]ed25519.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" || k.Kid == "" ||
			(k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "EdDSA") {
			continue
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			continue
		}
		keys[k.Kid] = ed25519.PublicKey(x)
	}
	if len(keys) == 0 {
		return nil, errors.New("jwks: no Ed25519 signing key")
	}
	return keys, nil
}

func decodeSegment(seg string, into any) error {
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return errors.New("not base64url")
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return errors.New("not a JSON object of the expected shape")
	}
	return nil
}

type claimsKey struct{}

// WithClaims returns ctx carrying c.
func WithClaims(ctx context.Context, c IdentityClaims) context.Context {
	return context.WithValue(ctx, claimsKey{}, c)
}

// ClaimsFromContext returns the verified identity a Verifier put in a request context.
func ClaimsFromContext(ctx context.Context) (IdentityClaims, bool) {
	c, ok := ctx.Value(claimsKey{}).(IdentityClaims)
	return c, ok
}

type publicKey struct{}

// PublicClaimsFromContext returns the X-Hub-Public token AuthenticatePublic verified for a request.
func PublicClaimsFromContext(ctx context.Context) (IdentityClaims, bool) {
	c, ok := ctx.Value(publicKey{}).(IdentityClaims)
	return c, ok
}

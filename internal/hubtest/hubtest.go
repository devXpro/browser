// Package hubtest is a fake Family Hub for the module's tests: it signs the hub's identity (and X-Hub-Public) as the
// hub does, keeps a JWKS file for the module's verifiers, drives the requests channel (amendment 1) like the hub's
// poll loop with fake workers and live services that follow P2-workers-interface.md and P3-live-interface.md, and
// reads the module's outbox. Only tests import it.
package hubtest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
)

// Issuer is the fake hub's public URL.
const Issuer = "https://hub.example.net"

// Hub is the fake hub.
type Hub struct {
	Module   string
	Signer   *contract.Signer
	JWKSFile string
	Now      func() time.Time
}

// New is a fake hub for module, its JWKS written under t's temporary directory.
func New(t testing.TB, module string) *Hub {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := contract.NewSigner(key)
	path := filepath.Join(t.TempDir(), "identity.jwks")
	if err := os.WriteFile(path, s.JWKS(), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Hub{Module: module, Signer: s, JWKSFile: path, Now: time.Now}
}

// VerifierConfig is the configuration of the module's verifiers for this hub.
func (h *Hub) VerifierConfig() contract.VerifierConfig {
	return contract.VerifierConfig{JWKSFile: h.JWKSFile, Issuer: Issuer, ModuleID: h.Module}
}

// Who is who a signed call is from.
type Who struct {
	Scope   string
	Client  string // default "hub" (or "claude" for scope mcp)
	Account string
	Person  string
	Name    string
	Role    string
}

func jti() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Token signs the identity of a call of method to target (path and raw query) with body.
func (h *Hub) Token(method, target string, body []byte, who Who) string {
	if who.Client == "" {
		who.Client = contract.ClientHub
		if who.Scope == contract.ScopeMCP {
			who.Client = contract.ClientClaude
		}
	}
	now := h.Now().Unix()
	c := contract.IdentityClaims{
		Issuer: Issuer, Audience: h.Module, Subject: who.Person, Account: who.Account, Name: who.Name,
		Role: who.Role, Client: who.Client, Scope: who.Scope, IssuedAt: now, ExpiresAt: now + 60, ID: jti(),
		Method: method, Target: target, BodyHash: contract.BodyHash(body),
	}
	tok, err := h.Signer.Sign(c)
	if err != nil {
		panic(err)
	}
	return tok
}

// Request is a signed request to the module at base.
func (h *Hub) Request(method, base, target string, body []byte, who Who) *http.Request {
	req, err := http.NewRequest(method, base+target, bytes.NewReader(body))
	if err != nil {
		panic(err)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(contract.IdentityHeader, h.Token(method, target, body, who))
	return req
}

// PublicRequest is a request to the module's public sub-path as the hub forwards it, with X-Hub-Public.
func (h *Hub) PublicRequest(method, base, target string, body []byte) *http.Request {
	req, err := http.NewRequest(method, base+target, bytes.NewReader(body))
	if err != nil {
		panic(err)
	}
	now := h.Now().Unix()
	tok, err := h.Signer.Sign(contract.IdentityClaims{Issuer: Issuer, Audience: h.Module, Client: contract.ClientHub,
		Scope: contract.ScopePublic, IssuedAt: now, ExpiresAt: now + 60, ID: jti(), Method: method, Target: target,
		BodyHash: contract.BodyHash(body)})
	if err != nil {
		panic(err)
	}
	req.Header.Set(contract.PublicHeader, tok)
	return req
}

// SignTransport signs every request it sends as the hub's MCP door does for one person: an assistant's call through
// the gateway. For an MCP client in tests.
type SignTransport struct {
	Hub     *Hub
	Account string
	Person  string
	Client  string // default claude
	Base    http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (t *SignTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		body = b
	}
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(body))
	r2.ContentLength = int64(len(body))
	r2.Header.Set(contract.IdentityHeader, t.Hub.Token(r.Method, r.URL.RequestURI(), body,
		Who{Scope: contract.ScopeMCP, Client: t.Client, Account: t.Account, Person: t.Person, Name: "Test", Role: "member"}))
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r2)
}

// Do sends a request and returns the status and body.
func Do(c *http.Client, req *http.Request) (int, []byte, error) {
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Do(req) //nolint:gosec // G704: a test talks to its own server
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// ---- the requests channel ----

// Result is what the fake's services answer to one request, as the channel carries it.
type Result struct {
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
}

// Services answer the ops of the requests channel. A nil service answers 400 unknown_op.
type Services struct {
	Workers *Workers
	Live    *LiveService
	// Hold, when set, is called before a request is answered: a test can make the hub slow or lose requests.
	Hold func(op string) (drop bool)
}

// Poller is the hub's poll loop for one module.
type Poller struct {
	Hub      *Hub
	Base     string // the module's HTTP address
	Services *Services
	Client   *http.Client

	mu     sync.Mutex
	seen   map[string]Result // the dedupe of request ids
	counts map[string]int
	cancel context.CancelFunc
	done   chan struct{}
}

// Start runs the poll loop until Stop.
func (p *Poller) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan struct{})
	p.seen = map[string]Result{}
	p.counts = map[string]int{}
	if p.Client == nil {
		p.Client = &http.Client{}
	}
	go p.loop(ctx)
}

// Stop ends the poll loop and waits for it.
func (p *Poller) Stop() {
	if p.cancel != nil {
		p.cancel()
		<-p.done
	}
}

// Count is how many times op was handed out (repeats included).
func (p *Poller) Count(op string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.counts[op]
}

type request struct {
	ID   string          `json:"id"`
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args"`
}

func (p *Poller) loop(ctx context.Context) {
	defer close(p.done)
	for ctx.Err() == nil {
		target := "/hub/v1/requests?wait_s=1"
		req := p.Hub.Request(http.MethodGet, p.Base, target, nil, Who{Scope: "requests"}).WithContext(ctx)
		status, body, err := Do(p.Client, req)
		if err != nil || status != http.StatusOK {
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		var ans struct {
			Requests []request `json:"requests"`
		}
		if json.Unmarshal(body, &ans) != nil {
			continue
		}
		for _, r := range ans.Requests {
			go p.answer(ctx, r)
		}
	}
}

func (p *Poller) answer(ctx context.Context, r request) {
	p.mu.Lock()
	p.counts[r.Op]++
	res, dup := p.seen[r.ID]
	p.mu.Unlock()
	if !dup {
		if p.Services.Hold != nil && p.Services.Hold(r.Op) {
			return
		}
		res = p.dispatch(r)
		p.mu.Lock()
		p.seen[r.ID] = res
		p.mu.Unlock()
	}
	body, _ := json.Marshal(res)
	req := p.Hub.Request(http.MethodPost, p.Base, "/hub/v1/requests/"+r.ID+"/result", body, Who{Scope: "requests"})
	_, _, _ = Do(p.Client, req.WithContext(ctx))
}

func (p *Poller) dispatch(r request) Result {
	switch {
	case p.Services.Workers != nil && (r.Op == "workers.create" || r.Op == "workers.list" || r.Op == "workers.delete" ||
		r.Op == "workers.hold"):
		return p.Services.Workers.handle(r.Op, r.Args)
	case p.Services.Live != nil && (r.Op == "live.create" || r.Op == "live.delete"):
		return p.Services.Live.handle(r.Op, r.Args)
	}
	return Result{Status: http.StatusBadRequest, Error: "unknown_op"}
}

// ---- workers (P2) ----

// Started is a worker the fake started: what its container would get in its environment.
type Started struct {
	ID      string
	Token   string
	Account string
	Person  string
}

// Workers is the fake hub's workers service.
type Workers struct {
	Limit int
	// OnStart is called with every started worker (a test starts its fake worker there).
	OnStart func(Started)
	// Refuse, when set, answers workers.create instead (403, 400, 503).
	Refuse *Result

	mu      sync.Mutex
	running map[string]Started
	deleted []string
	holds   map[string]string // workers.hold: id → until ("" cleared)
}

func newHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (w *Workers) handle(op string, raw json.RawMessage) Result {
	w.mu.Lock()
	if w.running == nil {
		w.running = map[string]Started{}
	}
	switch op {
	case "workers.create":
		var a struct{ Worker, Account, Person string }
		if json.Unmarshal(raw, &a) != nil {
			w.mu.Unlock()
			return Result{Status: http.StatusBadRequest, Error: "invalid"}
		}
		if w.Refuse != nil {
			w.mu.Unlock()
			return *w.Refuse
		}
		if a.Worker != "browser" {
			w.mu.Unlock()
			return Result{Status: http.StatusBadRequest, Error: "unknown_worker"}
		}
		if len(w.running) >= w.Limit {
			n := len(w.running)
			w.mu.Unlock()
			return Result{Status: http.StatusTooManyRequests, Error: "busy",
				Result: map[string]int{"running": n, "limit": w.Limit}}
		}
		tok := make([]byte, 32)
		_, _ = rand.Read(tok)
		s := Started{ID: "w-" + newHex(8), Token: base64.RawURLEncoding.EncodeToString(tok), Account: a.Account,
			Person: a.Person}
		w.running[s.ID] = s
		on := w.OnStart
		w.mu.Unlock()
		if on != nil {
			go on(s)
		}
		return Result{Status: http.StatusCreated, Result: map[string]string{"id": s.ID, "token": s.Token,
			"started_at": time.Now().UTC().Format(time.RFC3339)}}
	case "workers.hold":
		var a struct {
			ID    string  `json:"id"`
			Until *string `json:"until"`
		}
		if json.Unmarshal(raw, &a) != nil || !strings.HasPrefix(a.ID, "w-") {
			w.mu.Unlock()
			return Result{Status: http.StatusBadRequest, Error: "invalid"}
		}
		if w.holds == nil {
			w.holds = map[string]string{}
		}
		w.holds[a.ID] = ""
		if a.Until != nil {
			w.holds[a.ID] = *a.Until
		}
		w.mu.Unlock()
		return Result{Status: http.StatusNoContent}
	case "workers.delete":
		var a struct{ ID string }
		_ = json.Unmarshal(raw, &a)
		delete(w.running, a.ID)
		w.deleted = append(w.deleted, a.ID)
		w.mu.Unlock()
		return Result{Status: http.StatusNoContent}
	default: // workers.list
		list := []map[string]string{}
		for _, s := range w.running {
			list = append(list, map[string]string{"id": s.ID, "worker": "browser", "account": s.Account,
				"person": s.Person, "state": "running"})
		}
		w.mu.Unlock()
		return Result{Status: http.StatusOK, Result: map[string]any{"limit": w.Limit, "workers": list}}
	}
}

// SetRefuse makes workers.create answer r from now on (nil: start workers again).
func (w *Workers) SetRefuse(r *Result) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.Refuse = r
}

// Running is how many workers run.
func (w *Workers) Running() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.running)
}

// Hold is the hold the module last reported for worker id ("" for none or cleared).
func (w *Workers) Hold(id string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.holds[id]
}

// Deleted are the ids of the workers deleted, in order.
func (w *Workers) Deleted() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.deleted...)
}

// ---- live (P3) ----

// LiveSession is a live session the fake opened.
type LiveSession struct {
	Session string
	Account string
	Person  string
	Title   string
	TTL     int
	Deleted bool
}

// LiveService is the fake hub's live service.
type LiveService struct {
	mu       sync.Mutex
	sessions map[string]*LiveSession
}

func (l *LiveService) handle(op string, raw json.RawMessage) Result {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sessions == nil {
		l.sessions = map[string]*LiveSession{}
	}
	if op == "live.delete" {
		var a struct{ Session string }
		_ = json.Unmarshal(raw, &a)
		if s := l.sessions[a.Session]; s != nil {
			s.Deleted = true
		}
		return Result{Status: http.StatusNoContent}
	}
	var a struct {
		Account string `json:"account"`
		Person  string `json:"person"`
		TTL     int    `json:"ttl_s"`
		Title   string `json:"title"`
	}
	if json.Unmarshal(raw, &a) != nil || a.TTL <= 0 || a.TTL > 3600 {
		return Result{Status: http.StatusBadRequest, Error: "invalid"}
	}
	s := &LiveSession{Session: "l-" + newHex(8), Account: a.Account, Person: a.Person, Title: a.Title, TTL: a.TTL}
	l.sessions[s.Session] = s
	return Result{Status: http.StatusCreated, Result: map[string]string{"session": s.Session,
		"expires_at": time.Now().Add(time.Duration(a.TTL) * time.Second).UTC().Format(time.RFC3339),
		"path":       fmt.Sprintf("/live/browser/%s", s.Session)}}
}

// Sessions are the live sessions opened so far.
func (l *LiveService) Sessions() []LiveSession {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []LiveSession
	for _, s := range l.sessions {
		out = append(out, *s)
	}
	return out
}

// WSURL turns an http base into its ws form.
func WSURL(base, path string) string {
	u, _ := url.Parse(base)
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	return u.String() + path
}

// IDs are the ids of the running workers.
func (w *Workers) IDs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for id := range w.running {
		out = append(out, id)
	}
	return out
}

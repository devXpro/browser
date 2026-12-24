// Package fakehub is a stand-in for the Family Hub, for the module's end-to-end tests only (cmd/fakehub and
// test/e2e); the module's binary never imports it. It runs the real module image on the local Docker as the hub's
// deployer would, and plays the hub towards it exactly as the interface files of the browser work define the hub:
//
//   - it signs the hub's identities with a test key and hands main the JWKS of that key (/run/hub), together with a
//     fresh key-encryption key (/run/secrets/HUB_KEK);
//   - it keeps the long poll of the requests channel open (GET /hub/v1/requests, amendment 1) and executes
//     workers.create, workers.list and workers.delete by starting and removing worker containers with the docker
//     CLI, in the hub's worker box (P2), and live.create and live.delete (P3);
//   - it reads the module's outbox (the hand-off alerts) and reports them delivered;
//   - it gives a test person the doors an assistant and a viewer reach through the hub: the MCP door, the live view
//     relay and the public file links (gateway.go).
//
// Every container and network it makes is named brm-e2e-<run>-… and carries the label brm-e2e.run=<run>; Close
// removes them all.
package fakehub

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
)

// Module is the id of the module the fake hub serves.
const Module = "browser"

// FixtureHost is the fixture site's host name on the test network, and FixturePort its port.
const (
	FixtureHost = "shop.example.net"
	// FixtureOtherHost is the same site under a second name (another registrable domain, example.org), for a site
	// the browser opens that keeps no data.
	FixtureOtherHost = "news.example.org"
	FixturePort      = 8000
)

// Config is what a fake hub needs.
type Config struct {
	// Image is the module image: main runs it, and so does every worker.
	Image string
	// Repo is the module's checkout: its hub-module.yaml gives main's limits and the workers' box.
	Repo string
	// Dir is a scratch directory for the hub's JWKS and the module's KEK, which main gets bind-mounted read-only.
	Dir string
	// Internet puts the workers on a network with internet egress (the real-site smoke). Without it they are on an
	// internal network that holds only main and the fixture site.
	Internet bool
	// FixtureBin is a linux build of cmd/fakehub; with it the fixture site runs in a container of its own on the
	// workers' network, as FixtureHost.
	FixtureBin string
	// Limit is the server's worker limit for the module; 0 is the hub's default, min(max, 2).
	Limit int
	// Volume puts main's /data on a volume of the run, as the deployer gives a module storage.volume, instead of a
	// tmpfs: it outlives a restart of main (RestartMain).
	Volume bool
	// Log gets the hub's own lines; nil discards them.
	Log *slog.Logger
}

// Hub is a running fake hub with its module stack.
type Hub struct {
	cfg Config
	// repoll cuts the requests poll's back-off short (RestartMain: main is up again).
	repoll chan struct{}
	man    manifest
	run    string
	signer *contract.Signer
	issuer string // the hub's public URL as main knows it: the gateway
	module string // main's HTTP port, published on the loopback
	http   *http.Client
	log    *slog.Logger

	gw     *http.Server
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	modNet, pubNet, workerNet string
	workerSubnet              [3]byte // the /24 of the workers' network

	mu      sync.Mutex
	workers map[string]*worker
	seen    map[string]*outcome
	lives   map[string]*live
	alerts  []Alert
	stats   Stats
}

// Stats count what the hub did, for the test's report.
type Stats struct {
	Polls          int // answered polls of the requests channel
	Requests       map[string]int
	ResultRetries  int
	WorkersStarted int
	WorkersRemoved int
	ForcedRemovals int // released workers the module did not delete within the grace
	LiveCreated    int
	FramesRelayed  int
	FramesDropped  int
	InputsRelayed  int
	AlertsRead     int
}

// Start brings the stack up (networks, main, the fixture site) and starts playing the hub. The caller must Close it,
// also after an error.
func Start(ctx context.Context, cfg Config) (*Hub, error) {
	if cfg.Image == "" || cfg.Repo == "" || cfg.Dir == "" {
		return nil, errors.New("fakehub: Image, Repo and Dir are required")
	}
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	man, err := readManifest(filepath.Join(cfg.Repo, contract.ManifestFile))
	if err != nil {
		return nil, err
	}
	if cfg.Limit <= 0 {
		cfg.Limit = min(man.worker().Max, 2)
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	hctx, cancel := context.WithCancel(context.Background())
	h := &Hub{cfg: cfg, man: man, run: randomHex(3), signer: contract.NewSigner(key), log: log,
		http: &http.Client{}, ctx: hctx, cancel: cancel, workers: map[string]*worker{},
		seen: map[string]*outcome{}, lives: map[string]*live{}, stats: Stats{Requests: map[string]int{}},
		repoll: make(chan struct{}, 1)}
	if err := h.writeKeys(); err != nil {
		return h, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return h, err
	}
	h.issuer = "http://" + ln.Addr().String()
	h.gw = &http.Server{Handler: h.gateway(), ReadHeaderTimeout: 10 * time.Second}
	h.wg.Go(func() { _ = h.gw.Serve(ln) })
	if err := h.up(ctx); err != nil {
		return h, err
	}
	h.wg.Go(func() { h.pollRequests(hctx) })
	h.wg.Go(func() { h.readOutbox(hctx) })
	h.wg.Go(func() { h.prune(hctx) })
	log.Info("fake hub up", "run", h.run, "module", h.module, "gateway", h.issuer)
	return h, nil
}

// writeKeys writes the JWKS of the hub's test key and a fresh KEK, as the deployer gives them to a module.
func (h *Hub) writeKeys() error {
	hub, secrets := filepath.Join(h.cfg.Dir, "hub"), filepath.Join(h.cfg.Dir, "secrets")
	for _, d := range []string{hub, secrets} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	err := os.WriteFile(filepath.Join(secrets, contract.SecretKEK), []byte(base64.StdEncoding.EncodeToString(kek)), 0o600)
	clear(kek)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(hub, "identity.jwks"), h.signer.JWKS(), 0o600)
}

// Close stops playing the hub and removes every container and network of the run.
func (h *Hub) Close() error {
	h.cancel()
	if h.gw != nil {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = h.gw.Shutdown(sctx)
		cancel()
	}
	h.wg.Wait()
	return h.down()
}

// Run is the run's id: every name of the stack holds it.
func (h *Hub) Run() string { return h.run }

// Issuer is the hub's public URL as main knows it (the gateway): share links start with it.
func (h *Hub) Issuer() string { return h.issuer }

// ModuleURL is main's HTTP port on the loopback.
func (h *Hub) ModuleURL() string { return h.module }

// Stats are the hub's counters so far.
func (h *Hub) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.stats
	s.Requests = map[string]int{}
	for k, v := range h.stats.Requests {
		s.Requests[k] = v
	}
	return s
}

func (h *Hub) count(f func(*Stats)) {
	h.mu.Lock()
	f(&h.stats)
	h.mu.Unlock()
}

// who is whom a signed call names.
type who struct {
	scope, client, acc, sub, name, role string
}

// token is the hub's identity for a call of method to target (path and raw query) with body.
func (h *Hub) token(method, target string, body []byte, w who) string {
	if w.client == "" {
		w.client = contract.ClientHub
	}
	now := time.Now().Unix()
	tok, err := h.signer.Sign(contract.IdentityClaims{Issuer: h.issuer, Audience: Module, Subject: w.sub,
		Account: w.acc, Name: w.name, Role: w.role, Client: w.client, Scope: w.scope, IssuedAt: now,
		ExpiresAt: now + contract.IdentityTTLSeconds, ID: randomHex(16), Method: method, Target: target,
		BodyHash: contract.BodyHash(body)})
	if err != nil {
		panic(err) // unreachable: the claims are plain strings and numbers
	}
	return tok
}

// call makes a signed call to main and gives its status and body.
func (h *Hub) call(ctx context.Context, method, target string, body []byte, w who) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, h.module+target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(contract.IdentityHeader, h.token(method, target, body, w))
	resp, err := h.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, b, err
}

// person is a test person: the account and the person id the hub's identities name.
type person struct{ acc, id string }

func (p person) who(scope string) who {
	return who{scope: scope, acc: p.acc, sub: p.id, name: "Test person", role: "member"}
}

// Tab is the hub's GET /hub/v1/tab for a person, in lang (Accept-Language): the status and the document.
func (h *Hub) Tab(ctx context.Context, acc, id, lang string) (int, []byte, error) {
	return h.tabCall(ctx, http.MethodGet, contract.PathTab, nil, acc, id, lang)
}

// TabAction is the hub's POST /hub/v1/tab/action for a person: the status and the answer.
func (h *Hub) TabAction(ctx context.Context, acc, id, lang, section, row, action string) (int, []byte, error) {
	body, _ := json.Marshal(contract.TabActionRequest{Section: section, Row: row, Action: action})
	return h.tabCall(ctx, http.MethodPost, contract.PathTabAction, body, acc, id, lang)
}

func (h *Hub) tabCall(ctx context.Context, method, target string, body []byte, acc, id, lang string) (int, []byte,
	error) {
	req, err := http.NewRequestWithContext(ctx, method, h.module+target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept-Language", lang)
	req.Header.Set(contract.IdentityHeader, h.token(method, target, body, person{acc: acc, id: id}.who(contract.ScopeTab)))
	resp, err := h.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, b, err
}

// DeletePerson is the hub's DELETE /hub/v1/person/{person}: the person left the family.
func (h *Hub) DeletePerson(ctx context.Context, acc, id string) (int, error) {
	p := person{acc: acc, id: id}
	status, _, err := h.call(ctx, http.MethodDelete, "/hub/v1/person/"+id, nil, p.who(contract.ScopeDelete))
	return status, err
}

// Healthy reports whether main answers its health check.
func (h *Hub) Healthy(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.module+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := h.http.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (h *Hub) waitHealthy(ctx context.Context, d time.Duration) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if h.Healthy(ctx) {
			return nil
		}
		if err := sleep(ctx, 200*time.Millisecond); err != nil {
			return err
		}
	}
	return fmt.Errorf("fakehub: main did not answer /healthz within %s", d)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

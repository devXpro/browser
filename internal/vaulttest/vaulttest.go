// Package vaulttest is a fake of Vault's receiver API (vault docs/PROTOCOL.md §8) behind a fake hub's public URL, for
// the module's receiver tests: it checks signatures, capabilities, timestamps and nonces as vault does, plays the
// person who enters a pairing code and the phone that approves, queues key_needed and envelope events, checks the
// key statements the receiver signs, seals envelopes as the phone does (confirm.SealEnvelope) and records the
// reports. Only tests import it.
package vaulttest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract/confirm"

	wire "github.com/devXpro/browser/internal/vaultwire"
)

// Key is a short-lived key the receiver published, with a sign-up's mode and form rules.
type Key struct {
	Rcv      string
	Req      string
	Round    int
	Pub      []byte
	NotAfter int64
	Label    string
	Mode     string
	Rules    *wire.Rules
}

// Report is an outcome the receiver reported.
type Report struct {
	Rcv     string
	Req     string
	Outcome string
	Detail  string
}

type receiver struct {
	id       string
	name     string
	identity []byte
	capHash  [32]byte
	revoked  bool
	inst     string            // the instance id its pair_start sent
	keys     map[string]string // "<req>/<round>" → the kid of the round's key (rule 1)
}

type pend struct {
	pub      []byte
	name     string
	backends []string
	mode     string
	inst     string
	entered  bool // a person entered the code
	approved bool
	denied   bool
	rcv      *receiver
	cap      string
}

// Vault is the fake. Its URL plays the hub's public URL; Issuer is the hub's $HUB_ISSUER.
type Vault struct {
	Server *httptest.Server
	URL    string
	Issuer string
	// Device is the phone's signing key: it approves pairings and signs envelopes.
	Device *ecdsa.PrivateKey
	// HoldMax bounds how long a poll or a pair_wait is held.
	HoldMax time.Duration

	mu        sync.Mutex
	pending   map[string]*pend // by code
	receivers map[string]*receiver
	events    map[string][]wire.Event
	sticky    map[string]map[string]string // rcv → req → envelope, repeated until reported
	nonces    map[string]bool
	insts     map[string]*instSeen // rcv → instances, as vault keeps them (rule 5)
	tripped   []string             // receivers a tripwire revoked (rule 1 or 5)
	wake      chan struct{}
	beforeKey func()          // runs before a key is taken in (SetBeforeKey)
	unknown   map[string]bool // report outcomes refused as invalid, as an older vault does (SetUnknownOutcomes)
	// Presence, as vault keeps it (PROTOCOL §8.5): the polls each receiver holds now, when its last one ended, and how
	// long it counts as online after that.
	holding   map[string]int
	polled    map[string]time.Time
	onlineFor time.Duration

	Keys    chan Key
	Reports chan Report
	// Bodies are every raw request body (leak checks).
	Bodies [][]byte
	// Calls counts calls by op.
	Calls map[string]int
}

// New starts a fake vault for issuer.
func New(issuer string) *Vault {
	dev, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	v := &Vault{Issuer: issuer, Device: dev, HoldMax: 300 * time.Millisecond, pending: map[string]*pend{},
		receivers: map[string]*receiver{}, events: map[string][]wire.Event{}, sticky: map[string]map[string]string{},
		nonces: map[string]bool{}, insts: map[string]*instSeen{}, wake: make(chan struct{}), Keys: make(chan Key, 64),
		Reports: make(chan Report, 64), Calls: map[string]int{}, holding: map[string]int{},
		polled: map[string]time.Time{}, onlineFor: 40 * time.Second}
	v.Server = httptest.NewServer(http.HandlerFunc(v.serve))
	v.URL = v.Server.URL
	return v
}

// Close stops the server.
func (v *Vault) Close() { v.Server.Close() }

func (v *Vault) notify() {
	close(v.wake)
	v.wake = make(chan struct{})
}

func rid(prefix string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// Enter plays the person who enters code in Vault's form and approves with Face ID (approve) or denies.
func (v *Vault) Enter(code string, approve bool) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	p := v.pending[wire.NormCode(code)]
	if p == nil || p.entered {
		return false
	}
	p.entered = true
	if !approve {
		p.denied = true
		v.notify()
		return true
	}
	capb := make([]byte, 32)
	_, _ = rand.Read(capb)
	p.cap = base64.RawURLEncoding.EncodeToString(capb)
	p.rcv = &receiver{id: rid("rcv_"), name: p.name, identity: p.pub, capHash: sha256.Sum256([]byte(p.cap)),
		inst: p.inst, keys: map[string]string{}}
	v.receivers[p.rcv.id] = p.rcv
	p.approved = true
	v.notify()
	return true
}

// Receivers are the ids of the receivers paired so far, and whether each is revoked.
func (v *Vault) Receivers() map[string]bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := map[string]bool{}
	for id, r := range v.receivers {
		out[id] = r.revoked
	}
	return out
}

// Pending reports whether a pairing with code waits.
func (v *Vault) Pending(code string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.pending[wire.NormCode(code)] != nil
}

// KeyNeeded queues a key_needed event for receiver rcv: a login request req on target, round 2 (the real key).
func (v *Vault) KeyNeeded(rcv, req, target string, round int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.events[rcv] = append(v.events[rcv], wire.Event{Type: wire.EventKeyNeeded, Req: req, Round: round,
		NotAfter: time.Now().Add(5 * time.Minute).Unix(), Target: target})
	v.notify()
}

// Queue queues any event for receiver rcv, as vault would send it.
func (v *Vault) Queue(rcv string, ev wire.Event) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.events[rcv] = append(v.events[rcv], ev)
	v.notify()
}

// KeyNeededSignup queues a sign-up's key_needed (v1.4) for receiver rcv: request req on target, round 2, with the
// site's origin and the new account's login.
func (v *Vault) KeyNeededSignup(rcv, req, target, site, login string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.events[rcv] = append(v.events[rcv], wire.Event{Type: wire.EventKeyNeeded, Req: req, Round: 2,
		NotAfter: time.Now().Add(5 * time.Minute).Unix(), Target: target, Mode: wire.ModeSignup, Site: site, Login: login})
	v.notify()
}

// Login is what the phone seals: the record's site, login and password, and the context vault wrote (Mode: a
// sign-up's, wire.ModeSignup). The phone marks a sign-up's envelope as a mint's (Mint overrides that).
type Login struct {
	Site     string
	Login    string
	Password string
	Target   string
	Alias    string
	Mode     string
	// Signer overrides the phone's key (an envelope from another phone).
	Signer *ecdsa.PrivateKey
	// Context overrides the context.
	Context string
	// Mint overrides the phone's mint mark (set for a sign-up).
	Mint *bool
}

// Envelope plays the phone: it seals l to key and queues the envelope for the receiver until its report.
func (v *Vault) Envelope(key Key, l Login) error {
	ctxJSON := l.Context
	if ctxJSON == "" {
		ctx := map[string]any{"v": 1, "req": key.Req, "rcv": key.Rcv, "alias": l.Alias, "target": l.Target,
			"exp": time.Now().Add(3 * time.Minute).Unix()}
		if l.Mode != "" {
			ctx["mode"] = l.Mode
		}
		c, _ := json.Marshal(ctx)
		ctxJSON = string(c)
	}
	values := map[string]string{"password": l.Password}
	if l.Login != "" {
		values["login"] = l.Login
	}
	mint := l.Mode == wire.ModeSignup
	if l.Mint != nil {
		mint = *l.Mint
	}
	signer := v.Device
	if l.Signer != nil {
		signer = l.Signer
	}
	env, err := confirm.SealEnvelope(signer, key.Pub, confirm.Envelope{V: 1, Confirm: "vault:" + key.Req,
		Request: "req-hash", Context: ctxJSON, Values: values, Bound: map[string]string{"site": l.Site},
		ApprovedAt: time.Now().UnixMilli(), Mint: mint}, v.Issuer, wire.Module, key.Rcv)
	if err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.sticky[key.Rcv] == nil {
		v.sticky[key.Rcv] = map[string]string{}
	}
	v.sticky[key.Rcv][key.Req] = env
	v.notify()
	return nil
}

// Revoke revokes a receiver: its next call is answered revoked.
func (v *Vault) Revoke(rcv string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if r := v.receivers[rcv]; r != nil {
		r.revoked = true
	}
	v.notify()
}

func (v *Vault) serve(w http.ResponseWriter, r *http.Request) {
	op, ok := strings.CutPrefix(r.URL.Path, "/api/vault/public/v1/")
	if !ok || r.Method != http.MethodPost {
		writeJSON(w, http.StatusNotFound, wire.ErrorAnswer{Error: "not_found"})
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 8<<10))
	v.mu.Lock()
	v.Bodies = append(v.Bodies, raw)
	v.Calls[op]++
	v.mu.Unlock()
	var body wire.Body
	if json.Unmarshal(raw, &body) != nil {
		writeJSON(w, http.StatusBadRequest, wire.ErrorAnswer{Error: "invalid"})
		return
	}
	p, _, err := wire.Open(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, wire.ErrorAnswer{Error: "invalid"})
		return
	}
	switch op {
	case wire.OpPairStart:
		v.pairStart(w, body, p)
	case wire.OpPairWait:
		v.pairWait(w, r, body, p)
	case wire.OpPoll, wire.OpKey, wire.OpReport, wire.OpUnpair:
		v.authed(w, r, op, body, p)
	case wire.OpRepair:
		// Every receiver here is sealed: vault refuses its re-pair, whatever it carries (PROTOCOL §8.10).
		writeJSON(w, http.StatusForbidden, wire.ErrorAnswer{Error: "denied"})
	default:
		writeJSON(w, http.StatusNotFound, wire.ErrorAnswer{Error: "not_found"})
	}
}

func (v *Vault) fresh(ts int64, n string) bool {
	if d := time.Now().Unix() - ts; d > wire.MaxSkew || d < -wire.MaxSkew {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.nonces[n] {
		return false
	}
	v.nonces[n] = true
	return true
}

func (v *Vault) pairStart(w http.ResponseWriter, body wire.Body, raw []byte) {
	var ps wire.PairStart
	if json.Unmarshal(raw, &ps) != nil {
		writeJSON(w, http.StatusBadRequest, wire.ErrorAnswer{Error: "invalid"})
		return
	}
	pub, err := confirm.DecodeKey(ps.Pub)
	if err != nil || wire.VerifyBody(pub, wire.OpPairStart, body) != nil || !v.fresh(ps.TS, ps.N) {
		writeJSON(w, http.StatusForbidden, wire.ErrorAnswer{Error: "denied"})
		return
	}
	// The module is a sealed receiver with the one backend "browser" and an instance id of its own from the start.
	if len(ps.Backends) != 1 || ps.Backends[0] != wire.BackendBrowser || ps.Mode != wire.ModeSealed ||
		!wire.InstanceID.MatchString(ps.Inst) {
		writeJSON(w, http.StatusBadRequest, wire.ErrorAnswer{Error: "invalid"})
		return
	}
	c := wire.PairCode(confirm.Fingerprint(pub))
	v.mu.Lock()
	if v.pending[c] == nil {
		v.pending[c] = &pend{pub: pub, name: ps.Name, backends: ps.Backends, mode: ps.Mode, inst: ps.Inst}
	}
	v.mu.Unlock()
	writeJSON(w, http.StatusOK, wire.PairStartAnswer{Code: c, ExpiresAt: time.Now().Add(10 * time.Minute).Unix(),
		Hub: v.Issuer})
}

func (v *Vault) pairWait(w http.ResponseWriter, r *http.Request, body wire.Body, raw []byte) {
	var pw wire.PairWait
	if json.Unmarshal(raw, &pw) != nil {
		writeJSON(w, http.StatusBadRequest, wire.ErrorAnswer{Error: "invalid"})
		return
	}
	pub, err := confirm.DecodeKey(pw.Pub)
	if err != nil || wire.VerifyBody(pub, wire.OpPairWait, body) != nil || !v.fresh(pw.TS, pw.N) {
		writeJSON(w, http.StatusForbidden, wire.ErrorAnswer{Error: "denied"})
		return
	}
	c := wire.PairCode(confirm.Fingerprint(pub))
	deadline := time.After(v.HoldMax)
	for {
		v.mu.Lock()
		p := v.pending[c]
		wake := v.wake
		var ans *wire.PairWaitAnswer
		switch {
		case p == nil:
			v.mu.Unlock()
			writeJSON(w, http.StatusForbidden, wire.ErrorAnswer{Error: "denied"})
			return
		case p.denied:
			ans = &wire.PairWaitAnswer{Status: wire.PairDenied}
			delete(v.pending, c)
		case p.approved:
			// A sealed receiver's paired answer carries no re-pair ticket (PROTOCOL §8.10).
			ans = &wire.PairWaitAnswer{Status: wire.PairPaired, Name: p.name, Rcv: p.rcv.id, Cap: p.cap,
				Fingerprint: confirm.Fingerprint(pub), Hub: v.Issuer, Device: confirm.Encode(confirm.PublicKey(v.Device))}
			delete(v.pending, c)
		}
		v.mu.Unlock()
		if ans != nil {
			writeJSON(w, http.StatusOK, ans)
			return
		}
		select {
		case <-wake:
		case <-deadline:
			status := wire.PairWaiting
			v.mu.Lock()
			if p := v.pending[c]; p != nil && p.entered {
				status = wire.PairConfirming
			}
			v.mu.Unlock()
			writeJSON(w, http.StatusOK, wire.PairWaitAnswer{Status: status, Name: "browser"})
			return
		case <-r.Context().Done():
			return
		}
	}
}

// authed serves a call of a paired receiver, checked as vault checks it: the receiver, its capability, the
// signature, ts and n.
func (v *Vault) authed(w http.ResponseWriter, r *http.Request, op string, body wire.Body, raw []byte) {
	var c wire.Common
	if json.Unmarshal(raw, &c) != nil {
		writeJSON(w, http.StatusBadRequest, wire.ErrorAnswer{Error: "invalid"})
		return
	}
	v.mu.Lock()
	rc := v.receivers[c.Rcv]
	v.mu.Unlock()
	if rc == nil || sha256.Sum256([]byte(c.Cap)) != rc.capHash || wire.VerifyBody(rc.identity, op, body) != nil ||
		!v.fresh(c.TS, c.N) {
		writeJSON(w, http.StatusForbidden, wire.ErrorAnswer{Error: "denied"})
		return
	}
	v.mu.Lock()
	revoked := rc.revoked
	v.mu.Unlock()
	if !revoked && !v.seeInst(rc.id, c.Inst) {
		// Two instances of one receiver calling in turns: a second copy runs (PROTOCOL §8.9 rule 5).
		v.trip(rc)
		revoked = true
	}
	if revoked {
		writeJSON(w, http.StatusForbidden, wire.ErrorAnswer{Error: "revoked"})
		return
	}
	switch op {
	case wire.OpPoll:
		var p wire.Poll
		_ = json.Unmarshal(raw, &p)
		v.hold(rc.id, 1)
		v.poll(w, r, rc, p.Wait)
		v.hold(rc.id, -1)
	case wire.OpKey:
		var k wire.Key
		_ = json.Unmarshal(raw, &k)
		pub, err := confirm.DecodeKey(k.Pub)
		stmt := confirm.ReceiverKeyStatement(v.Issuer, wire.Module, rc.id, pub, k.NotAfter, k.Req)
		sig, serr := confirm.Decode(k.Sig)
		if err != nil || serr != nil || confirm.Verify(rc.identity, stmt, sig) != nil || k.Kid != confirm.KID(pub) {
			writeJSON(w, http.StatusBadRequest, wire.ErrorAnswer{Error: "invalid"})
			return
		}
		v.mu.Lock()
		gate := v.beforeKey
		v.mu.Unlock()
		if gate != nil {
			gate() // the key is on its way: vault has not taken it in yet
		}
		v.mu.Lock()
		round := k.Req + "/" + strconv.Itoa(k.Round)
		if kid, ok := rc.keys[round]; ok && kid != k.Kid {
			v.mu.Unlock()
			// A second key for one round: two copies answered one key_needed (PROTOCOL §8.9 rule 1).
			v.trip(rc)
			writeJSON(w, http.StatusForbidden, wire.ErrorAnswer{Error: "revoked"})
			return
		}
		rc.keys[round] = k.Kid
		evs := v.events[rc.id][:0]
		for _, e := range v.events[rc.id] {
			if e.Type != wire.EventKeyNeeded || e.Req != k.Req || e.Round != k.Round {
				evs = append(evs, e)
			}
		}
		v.events[rc.id] = evs
		v.mu.Unlock()
		v.Keys <- Key{Rcv: rc.id, Req: k.Req, Round: k.Round, Pub: pub, NotAfter: k.NotAfter, Label: k.Label,
			Mode: k.Mode, Rules: k.Rules}
		writeJSON(w, http.StatusOK, map[string]any{})
	case wire.OpReport:
		var rep wire.Report
		_ = json.Unmarshal(raw, &rep)
		v.mu.Lock()
		if v.unknown[rep.Outcome] {
			v.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, wire.ErrorAnswer{Error: "invalid"})
			return
		}
		delete(v.sticky[rc.id], rep.Req)
		// A report ends the request, a sign-up's in keying too (v1.4): its key_needed goes.
		evs := v.events[rc.id][:0]
		for _, e := range v.events[rc.id] {
			if e.Req != rep.Req {
				evs = append(evs, e)
			}
		}
		v.events[rc.id] = evs
		v.mu.Unlock()
		v.Reports <- Report{Rcv: rc.id, Req: rep.Req, Outcome: rep.Outcome, Detail: rep.Detail}
		writeJSON(w, http.StatusOK, map[string]any{})
	case wire.OpUnpair:
		v.mu.Lock()
		rc.revoked = true
		v.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{})
	}
}

func (v *Vault) poll(w http.ResponseWriter, r *http.Request, rc *receiver, wait int) {
	hold := min(time.Duration(wait)*time.Second, v.HoldMax)
	deadline := time.After(hold)
	for {
		v.mu.Lock()
		evs := append([]wire.Event(nil), v.events[rc.id]...)
		for req, env := range v.sticky[rc.id] {
			evs = append(evs, wire.Event{Type: wire.EventEnvelope, Req: req, Envelope: env})
		}
		revoked := rc.revoked
		wake := v.wake
		v.mu.Unlock()
		if revoked {
			writeJSON(w, http.StatusOK, wire.PollAnswer{Events: []wire.Event{{Type: wire.EventRevoked}}})
			return
		}
		if len(evs) > 0 || wait == 0 {
			if evs == nil {
				evs = []wire.Event{}
			}
			writeJSON(w, http.StatusOK, wire.PollAnswer{Events: evs})
			return
		}
		select {
		case <-wake:
		case <-deadline:
			writeJSON(w, http.StatusOK, wire.PollAnswer{Events: []wire.Event{}})
			return
		case <-r.Context().Done():
			return
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// AllBodies joins every body the receiver sent, for leak checks.
func (v *Vault) AllBodies() []byte {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []byte
	for _, b := range v.Bodies {
		out = append(out, b...)
		out = append(out, '\n')
	}
	return out
}

// instSeen is vault's record of a receiver's instances (internal/core/core.go, PROTOCOL §8.9 rule 5): the current one
// and the last call of each within 10 minutes. An id that calls again after another id called is a second copy.
type instSeen struct {
	cur  string
	seen map[string]time.Time
	all  []string
}

// seeInst records a call of instance inst of receiver rcv; false when it interleaves with another instance.
func (v *Vault) seeInst(rcv, inst string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	s := v.insts[rcv]
	if s == nil {
		s = &instSeen{seen: map[string]time.Time{}}
		v.insts[rcv] = s
	}
	now := time.Now()
	for k, t := range s.seen {
		if now.Sub(t) >= 10*time.Minute {
			delete(s.seen, k)
		}
	}
	if !slices.Contains(s.all, inst) {
		s.all = append(s.all, inst)
	}
	if inst == s.cur {
		s.seen[inst] = now
		return true
	}
	if _, ok := s.seen[inst]; ok {
		return false
	}
	s.cur, s.seen[inst] = inst, now
	return true
}

// Instances are the instance ids receiver rcv called with, in their first order.
func (v *Vault) Instances(rcv string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if s := v.insts[rcv]; s != nil {
		return append([]string(nil), s.all...)
	}
	return nil
}

// Tripped are the receivers the instance tripwire revoked.
func (v *Vault) Tripped() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.tripped...)
}

// CallCount is how many calls of op the fake took.
func (v *Vault) CallCount(op string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.Calls[op]
}

// trip revokes rc as a tripwire does.
func (v *Vault) trip(rc *receiver) {
	v.mu.Lock()
	defer v.mu.Unlock()
	rc.revoked, v.tripped = true, append(v.tripped, rc.id)
	v.notify()
}

// SetUnknownOutcomes makes the fake refuse reports of these outcomes as invalid, as a vault that predates them does.
func (v *Vault) SetUnknownOutcomes(outcomes ...string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.unknown = map[string]bool{}
	for _, o := range outcomes {
		v.unknown[o] = true
	}
}

// SetBeforeKey makes every key call run f before vault takes the key in (nil: none): a key on its way.
func (v *Vault) SetBeforeKey(f func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.beforeKey = f
}

// PairInst is the instance id the pair_start of receiver rcv sent.
func (v *Vault) PairInst(rcv string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if r := v.receivers[rcv]; r != nil {
		return r.inst
	}
	return ""
}

// hold counts a poll of receiver rcv in (+1) or out (-1).
func (v *Vault) hold(rcv string, d int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.holding[rcv] += d
	if d < 0 {
		v.polled[rcv] = time.Now()
	}
}

// SetOnlineFor sets how long a receiver counts as online after its last poll ended (vault: 40 s).
func (v *Vault) SetOnlineFor(d time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.onlineFor = d
}

// Online is receiver rcv's presence as Vault's own tab shows it (PROTOCOL §8.5): online while it holds a poll and
// for onlineFor after one ended.
func (v *Vault) Online(rcv string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	at, ok := v.polled[rcv]
	return v.holding[rcv] > 0 || ok && time.Since(at) < v.onlineFor
}

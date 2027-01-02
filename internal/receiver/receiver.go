// Package receiver makes the browser module a Vault receiver for each person (design §5), as vaultd is for Paseo
// (vault docs/PROTOCOL.md §8, §9). It speaks vault's receiver API on the hub's public sub-path with the hub's C2
// formats (pkg/contract/confirm): pairing v2 (the person enters the receiver's code in Vault, one Face ID), a long
// poll for as long as the module runs (so Vault and the tab both show the connection online, browser or not), a
// short-lived key per login or sign-up a running browser prepared (a sign-up's after a look at its tab), the envelope
// the phone sealed to it, the fill in the person's own browser, and the report.
//
// A pairing is kept sealed in the person's state (store.State.Vault): the identity key, the capability, the pinned
// phone and the receiver's instance id survive restarts and swaps, so a deploy asks nobody to pair again. The
// receiver declares mode "sealed" (vault PROTOCOL §8.10: no re-pair ticket, never a re-pair) and the one backend
// "browser"; a target is "browser:<session>/<tab>". Only one process polls vault for a person at a time: it holds
// that person's polling lease on the shared volume (store.TryLease), since two processes that both answered one
// key_needed would publish two keys for one round, which revokes the receiver (§8.9 rule 1).
//
// What never leaves this package: a login or a password (they go to the session's fill and are overwritten after),
// the capability, the identity key, a short-lived key, an envelope. Logs carry request and receiver ids, outcome
// codes and fingerprints only.
package receiver

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devXpro/family-hub/pkg/contract/confirm"
	"github.com/devXpro/vault/fill"

	"github.com/devXpro/browser/internal/store"
	wire "github.com/devXpro/browser/internal/vaultwire"
)

// Mode is the receiver mode the module declares at pairing: sealed (vault PROTOCOL §8.10), a server receiver that
// keeps its identity key, capability, pinned phone and instance id sealed at rest. It gets no re-pair ticket and
// never re-pairs (vault refuses repair for it); a restart or a swap goes on with the same receiver.
const Mode = wire.ModeSealed

// Name is the receiver name the module suggests at pairing; vault adds "-2", "-3" when the person has one already.
const Name = "browser"

// MaxPairsPerHour is how many pairings one person may start in an hour: each holds a pair_wait for up to 16
// minutes, against the calls every family shares (SR1 M5).
const MaxPairsPerHour = 5

// MaxPairsPerHourFamily is how many pairings the people of one account (a family) may start in an hour together,
// so that one family never spends every family's pairings (SR2 L9), and MaxPairsPerHourAll all people together.
const MaxPairsPerHourFamily = 10

// MaxPairsPerHourAll is how many pairings all people together may start in an hour.
const MaxPairsPerHourAll = 20

// States of a person's receiver.
const (
	StateUnpaired = "unpaired"
	StatePairing  = "pairing"
	StatePaired   = "paired"
)

// Phases of a pairing in progress.
const (
	PhaseScan    = "scan"    // nobody entered the code yet
	PhaseConfirm = "confirm" // the person entered it; the phone asks them
)

// Last errors (Status.LastError), short codes the tab turns into sentences.
const (
	ErrPairExpired   = "pair_expired"
	ErrPairDenied    = "pair_denied"
	ErrPairInvalid   = "pair_invalid"
	ErrRevoked       = "revoked"
	ErrUnreachable   = "unreachable"
	ErrRateLimited   = "rate_limited"
	ErrDeviceChanged = "device_changed"
	ErrStore         = "store"
)

// Errors of the manager's operations.
var (
	ErrAlreadyPaired = errors.New("receiver: already paired")
	ErrNotPaired     = errors.New("receiver: not paired")
	ErrVault         = errors.New("receiver: vault refused or could not be reached")
	ErrBusy          = errors.New("receiver: vault is rate limiting; try again in a minute")
	// ErrTooManyPairings: the person started MaxPairsPerHour pairings in the last hour, or everybody together
	// MaxPairsPerHourAll (SR1 M5).
	ErrTooManyPairings = errors.New("receiver: too many pairings in the last hour")
)

// Timings of the protocol (vault docs/PROTOCOL.md §8, §9).
const (
	pollWait  = wire.MaxWait
	onlineFor = 40 * time.Second
	// seenEvery is how often a poll's time is kept (store.State.VaultSeen), and seenBefore how long before this process
	// started it may be for the connection to have been online until then: the time between two keeps, a held poll
	// and the restart itself.
	seenEvery    = time.Minute
	seenBefore   = 3 * time.Minute
	maxBackoff   = 60 * time.Second
	reportFor    = 60 * time.Second
	doneKeep     = 10 * time.Minute
	maxKeyAhead  = 5 * time.Minute
	clockSkew    = 2 * time.Minute
	republish    = 3 * time.Second
	targetLife   = 30 * time.Minute
	pairGrace    = 6 * time.Minute
	maxFill      = 45 * time.Second
	precheckFor  = 8 * time.Second // a sign-up's pre-check (vault PROTOCOL §9.4); vault waits 20 s for its key
	maxPrechecks = 2               // pre-checks at once per person: vault keeps at most two requests open per receiver
	maxSignupLen = 256             // bytes of a sign-up's login
	busyWait     = 3 * time.Second
	minLimited   = 2 * time.Second
	maxLimited   = 30 * time.Second
	recentFills  = 10
	maxTargets   = 16
	shutdownWait = 10 * time.Second // BeginShutdown's wait for the leases it releases
	forgetFor    = 10 * time.Minute // how long a deleted person stays forgotten (their delete's races are over)
	keyFor       = 5 * time.Second  // bound of a key call, at most LeaseBeat: it ends within the lease's life
)

// FillGateWait bounds a fill's wait for its session behind the page ops in flight (SR2 N-I7): with the fill's own
// maxFill and the report it stays within the 75 s vault waits for the report.
const FillGateWait = 20 * time.Second

// Pairing is a person's receiver as the module keeps it, sealed in the person's state.
type Pairing struct {
	V int `json:"v"`
	// Issuer is the hub's public URL that the pairing answer named ($HUB_ISSUER): statements and envelopes are bound
	// to it.
	Issuer string `json:"issuer"`
	Name   string `json:"name"`
	Rcv    string `json:"rcv"`
	Cap    string `json:"cap"`
	// Key is the identity key, PKCS#8.
	Key []byte `json:"key"`
	// Devices is the pinned phone: the signing key of the phone that approved the pairing. Envelopes signed by any
	// other key are refused (vault docs/PROTOCOL.md §9.5).
	Devices []string `json:"devices"`
	// Inst is the receiver's instance id (wire.Common.Inst), kept with the pairing so that it is the same in every
	// process: vault revokes a receiver whose instance ids call in turns (PROTOCOL §8.9 rule 5), which two main
	// processes would do during a restart or a swap if each made its own.
	Inst     string    `json:"inst,omitempty"`
	PairedAt time.Time `json:"paired_at"`
}

func (p *Pairing) key() (*ecdsa.PrivateKey, error) {
	k, err := x509.ParsePKCS8PrivateKey(p.Key)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("receiver: the identity key is not ECDSA")
	}
	return ek, nil
}

// Fingerprint is the identity key's fingerprint, as vault and the phone show it.
func (p *Pairing) Fingerprint() string {
	k, err := p.key()
	if err != nil {
		return ""
	}
	return confirm.Fingerprint(confirm.PublicKey(k))
}

// States is where pairings are kept: the store's person state.
type States interface {
	State(p store.Person) (store.State, error)
	UpdateState(p store.Person, fn func(*store.State) error) error
}

// Leases are the per-person polling leases on the volume the module's processes share (store.TryLease): only the
// holder polls vault for that person.
type Leases interface {
	TryLease(p store.Person, owner string, now time.Time, ttl time.Duration) (bool, error)
	ReleaseLease(p store.Person, owner string) error
	// LeaseOf is the lease as it is on the volume now: the fence (fenced) reads it.
	LeaseOf(p store.Person) (store.Lease, bool)
}

// Lease timings (vault PROTOCOL §8.10, one process polls at a time): renewed every LeaseBeat, taken over by another
// process when not renewed for LeaseTTL.
const (
	LeaseBeat  = 5 * time.Second
	LeaseTTL   = 15 * time.Second
	LeaseRetry = time.Second
)

// FillRequest is one login or sign-up for a person's browser: the target's session and tab, the origins the values
// may be filled on (from the opened bundle, never from vault's text), the mode (from the phone-signed context) and
// the values. Login and Password belong to the receiver, which overwrites them when Fill returns.
type FillRequest struct {
	Session  string
	Tab      string
	Origins  []string
	URL      string // the record's login page, "" when it names none (a sign-up fills the target's own tab)
	Mode     string // "" a login, wire.ModeSignup a sign-up
	Login    []byte
	Password []byte
	Deadline time.Time // the fill's outer bound: its wait for the session (FillGateWait) and Within
	// Within is how long the fill itself may take once it has the session (SR2 N-I7: its wait does not count).
	Within time.Duration
}

// PrecheckRequest is a sign-up's look at the target's tab before the receiver publishes its key (vault
// docs/PROTOCOL.md §8.6, §9.6 "Sign-up mode"): no value exists yet. Origins and Login are vault's texts (key_needed):
// the fill checks the envelope's own again.
type PrecheckRequest struct {
	Session string
	Tab     string
	Origins []string
	Login   string
}

// PrecheckResult is the pre-check's answer: Outcome "" when the tab may go on to the phone, with the sign-up form's
// password rules; else the refusal to report. Never a value, a URL or page text but the rules.
type PrecheckResult struct {
	Outcome string
	Detail  string
	Rules   fill.Rules
}

// FillResult is a fill's outcome as vault takes it (vault docs/PROTOCOL.md §9.7): never a value, a URL or page text.
type FillResult struct {
	Outcome string
	Detail  string
}

// Filler fills a login or a sign-up in a person's browser, and looks at a sign-up's tab first: the session manager.
type Filler interface {
	Fill(ctx context.Context, p store.Person, req FillRequest) FillResult
	Precheck(ctx context.Context, p store.Person, req PrecheckRequest) PrecheckResult
}

// Config is what the manager needs.
type Config struct {
	// Hub is where the receivers reach vault: the hub's public URL.
	Hub string
	// Issuer is this hub's $HUB_ISSUER: a pairing answer must name exactly it.
	Issuer string
	States States
	Filler Filler
	Log    *slog.Logger
	HTTP   *http.Client
	Now    func() time.Time
	// Limits spaces all receivers' calls (defaultLimits when zero).
	Limits *limits
	// ShareEvery paces a person's own calls that are not urgent (6 s when zero), CallEvery all calls together (2.2 s
	// when zero); tests shorten them.
	ShareEvery time.Duration
	CallEvery  time.Duration
	// Leases hold the right to poll per person; Owner is this process's id in them (random when empty).
	Leases Leases
	Owner  string
	// LeaseBeat, LeaseTTL and LeaseRetry: the lease's timings (the constants when zero; tests shorten them).
	LeaseBeat  time.Duration
	LeaseTTL   time.Duration
	LeaseRetry time.Duration
	// EventGap is the least time between a poll that brought events and the next (1 s when zero).
	EventGap time.Duration
}

// Fill is one fill as Status shows it.
type Fill struct {
	Req     string    `json:"req"`
	Outcome string    `json:"outcome"`
	At      time.Time `json:"at"`
}

// Status is a person's receiver as the tab and the tools show it: nothing secret.
type Status struct {
	State             string
	Name              string
	Fingerprint       string
	DeviceFingerprint string
	Online            bool
	// WasOnline: this process has just started and no poll was answered yet, but the process before it was online when
	// it ended. The tab shows the connection as it was; nothing else may count on it.
	WasOnline bool
	// Code is the pairing code while pairing: the identity key's fingerprint, in groups of four.
	Code      string
	Phase     string
	ExpiresAt time.Time
	LastError string
	Recent    []Fill
	// CheckedAt is when Vault last answered a poll for the person (this process's, else the one kept by the process
	// before it), or the pairing's approval before any; zero when not paired.
	CheckedAt time.Time
}

// Manager runs the receivers of every person.
type Manager struct {
	cfg   Config
	log   *slog.Logger
	cli   *client
	ctx   context.Context
	stop  context.CancelFunc
	group sync.WaitGroup
	// shutting is set when the module begins to shut down: no new poll, no report retry.
	shutting atomic.Bool
	started  time.Time // when this process started

	mu     sync.Mutex
	people map[store.Person]*person
	pairs  []time.Time // when the last pairings of anyone started (MaxPairsPerHourAll)
	// familyPairs are when the last pairings of each account started (MaxPairsPerHourFamily).
	familyPairs map[string][]time.Time
	// forgotten are the people deleted lately (Forget): nothing of theirs is started or written again (SR1 L15).
	forgotten map[store.Person]time.Time
}

// person is one person's receiver at runtime.
type person struct {
	p store.Person
	// inst is the instance id of the calls of a pairing in progress (pair_start, pair_wait), which become the
	// pairing's own (Pairing.Inst) once it is approved.
	inst string
	// pairs are when the person's last pairings started (MaxPairsPerHour).
	pairs []time.Time

	pend      *pending
	starting  bool
	lastError string
	lastPoll  time.Time
	// checked is when Vault last answered a poll, kept after the poll loop ends (the tab's «Проверено»).
	checked time.Time
	// seenKept is when this process last kept the time of a poll (keepSeen).
	seenKept time.Time

	polling bool               // a poll loop runs
	cancel  context.CancelFunc // ends the poll loop
	wake    chan struct{}

	keys    map[string]map[int]*shortKey
	done    map[string]*doneReq
	filling map[string]bool
	checks  map[string]bool // sign-ups whose pre-check runs
	bound   map[string]boundTarget
	recent  []Fill

	// The person's polling lease (poll.go): only while this process holds it does it poll for them.
	leased   bool               // this process holds it
	leaseAt  time.Time          // when it last took or renewed it
	keeping  bool               // a keeper runs
	kept     chan struct{}      // closed when that keeper ends
	kick     chan struct{}      // wakes the keeper
	held     chan struct{}      // the keeper took the lease
	busy     int                // fills, reports and first polls in flight: they keep the lease
	pollStop context.CancelFunc // ends the poll in flight when the lease goes
}

type shortKey struct {
	priv      *ecdh.PrivateKey
	pub       []byte
	notAfter  int64
	published time.Time
	// A sign-up's key goes out with its mode and the rules its pre-check read (vault PROTOCOL §8.6); a login's has
	// neither. Its envelope must say the same mode and the target the key was published for (SR-A M1).
	mode   string
	rules  *wire.Rules
	target string
}

type doneReq struct {
	outcome   string
	detail    string
	reported  bool
	reporting bool
	older     bool // vault refused the outcome as unknown: it goes as olderOutcome, the real one as the detail
	at        time.Time
}

type boundTarget struct {
	label string
	until time.Time
}

type pending struct {
	priv    *ecdsa.PrivateKey
	pub     []byte
	issuer  string
	name    string
	expires time.Time
	phase   string
	cancel  context.CancelFunc
}

// New is a manager; Close stops it.
func New(cfg Config) *Manager {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.HTTP == nil {
		cfg.HTTP = newHTTP()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Limits == nil {
		cfg.Limits = &defaultLimits
	}
	if cfg.Owner == "" {
		cfg.Owner = "p-" + wire.Nonce()
	}
	if cfg.LeaseBeat <= 0 {
		cfg.LeaseBeat = LeaseBeat
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = LeaseTTL
	}
	if cfg.LeaseRetry <= 0 {
		cfg.LeaseRetry = LeaseRetry
	}
	cfg.LeaseTTL = max(cfg.LeaseTTL, 2*cfg.LeaseBeat) // a lease is fresh for LeaseTTL-LeaseBeat
	if cfg.EventGap == 0 {
		cfg.EventGap = time.Second
	}
	lim := *cfg.Limits
	if cfg.CallEvery > 0 {
		lim.Every = cfg.CallEvery
	}
	if cfg.ShareEvery > 0 {
		lim.ShareEvery = cfg.ShareEvery
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Manager{cfg: cfg, log: cfg.Log, started: cfg.Now(), ctx: ctx, stop: stop, people: map[store.Person]*person{},
		forgotten: map[store.Person]time.Time{}, familyPairs: map[string][]time.Time{},
		cli: &client{hub: cfg.Hub, http: cfg.HTTP, limit: newLimiter(lim)}}
}

// Close stops every poll and pairing and waits for fills in flight.
func (m *Manager) Close() {
	m.stop()
	m.group.Wait()
}

func (m *Manager) now() time.Time { return m.cfg.Now() }

// get is the runtime of a person, made on first use. m.mu is held.
func (m *Manager) get(p store.Person) *person {
	r := m.people[p]
	if r == nil {
		r = &person{p: p, inst: wire.Nonce(), keys: map[string]map[int]*shortKey{}, done: map[string]*doneReq{},
			filling: map[string]bool{}, checks: map[string]bool{}, bound: map[string]boundTarget{},
			wake: make(chan struct{}, 1),
			kick: make(chan struct{}, 1), held: make(chan struct{}, 1)}
		m.people[p] = r
	}
	return r
}

// load gives the person's pairing, nil when not paired.
func (m *Manager) load(p store.Person) (*Pairing, error) {
	pr, _, err := m.loadSeen(p)
	return pr, err
}

// loadSeen is load, with when vault last answered a poll as kept (keepSeen), zero for never.
func (m *Manager) loadSeen(p store.Person) (*Pairing, time.Time, error) {
	st, err := m.cfg.States.State(p)
	if err != nil {
		return nil, time.Time{}, err
	}
	if len(st.Vault) == 0 {
		return nil, time.Time{}, nil
	}
	var pr Pairing
	if err := json.Unmarshal(st.Vault, &pr); err != nil {
		return nil, time.Time{}, err
	}
	if pr.Inst == "" {
		// A pairing kept before the instance id was: it gets one, once, kept from now on.
		pr.Inst = wire.Nonce()
		if err := m.save(p, &pr); err != nil {
			return nil, time.Time{}, err
		}
	}
	return &pr, st.VaultSeen, nil
}

func (m *Manager) save(p store.Person, pr *Pairing) error {
	m.mu.Lock()
	gone := m.forgottenLocked(p)
	m.mu.Unlock()
	if gone {
		return errForgotten // never a deleted person's state again (SR1 L15)
	}
	var raw []byte
	if pr != nil {
		b, err := json.Marshal(pr)
		if err != nil {
			return err
		}
		raw = b
	}
	return m.cfg.States.UpdateState(p, func(st *store.State) error {
		st.Vault = raw
		if raw == nil {
			st.VaultSeen = time.Time{}
		}
		return nil
	})
}

// keepSeen keeps when vault last answered the person's poll, for the next process (Status.WasOnline).
func (m *Manager) keepSeen(p store.Person, at time.Time) {
	m.mu.Lock()
	gone := m.forgottenLocked(p)
	m.mu.Unlock()
	if gone {
		return // never a deleted person's state again (SR1 L15)
	}
	if err := m.cfg.States.UpdateState(p, func(st *store.State) error {
		if len(st.Vault) > 0 {
			st.VaultSeen = at
		}
		return nil
	}); err != nil {
		m.log.Warn("the time of a vault poll could not be kept", "error", err.Error())
	}
}

// Status is the person's receiver for the tab and the tools.
func (m *Manager) Status(p store.Person) Status {
	pr, seen, err := m.loadSeen(p)
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.get(p)
	s := Status{State: StateUnpaired, LastError: r.lastError, Recent: append([]Fill(nil), r.recent...)}
	if err != nil {
		s.LastError = ErrStore
	}
	if pr != nil {
		s.State, s.Name, s.Fingerprint = StatePaired, pr.Name, pr.Fingerprint()
		if len(pr.Devices) == 1 {
			if dev, err := confirm.DecodeKey(pr.Devices[0]); err == nil {
				s.DeviceFingerprint = confirm.Fingerprint(dev)
			}
		}
		// As Vault counts it (PROTOCOL §8.5): a poll answered within onlineFor; Vault's own tab says the same.
		s.Online = !r.lastPoll.IsZero() && m.now().Sub(r.lastPoll) < onlineFor
		s.CheckedAt = r.checked
		if s.CheckedAt.IsZero() && !seen.IsZero() {
			s.CheckedAt = seen
			s.WasOnline = m.now().Sub(m.started) < onlineFor && m.started.Sub(seen) < seenBefore
		}
		if s.CheckedAt.IsZero() {
			// Vault answered last when the pairing was approved: in this process no poll ran yet (no browser since
			// a restart or an update), so the tab still says when the connection was last checked.
			s.CheckedAt = pr.PairedAt
		}
	}
	if pd := r.pend; pd != nil && pr == nil {
		s.State, s.Name, s.Code, s.Phase, s.ExpiresAt = StatePairing, pd.name, confirm.Fingerprint(pd.pub), pd.phase,
			pd.expires
	}
	return s
}

// Paired gives the person's receiver name when paired.
func (m *Manager) Paired(p store.Person) (string, bool) {
	pr, err := m.load(p)
	if err != nil || pr == nil {
		return "", false
	}
	return pr.Name, true
}

// targetRe is "browser:<session>/<tab>" (vault's browser backend, internal/vaultd/backend/browsermodule).
var targetRe = regexp.MustCompile(`^browser:([A-Za-z0-9._:-]{1,96})/([A-Za-z0-9._:-]{1,96})$`)

// Target is the Vault target of a tab of a session.
func Target(session, tab string) string { return "browser:" + session + "/" + tab }

// ParseTarget splits a target.
func ParseTarget(t string) (session, tab string, ok bool) {
	m := targetRe.FindStringSubmatch(t)
	if m == nil || len(t) > 217 {
		return "", "", false
	}
	return m[1], m[2], true
}

// Bind records that the person's own assistant, through browser_login, asked for a login into target, for 30
// minutes: the receiver fills only a target bound so (as vaultd fills only a Paseo target its agent made with
// vault_target, SR2 L6). label names the asker on the phone's confirmation (wire.LabelSyntax), "" for none.
func (m *Manager) Bind(p store.Person, target, label string) error {
	if _, _, ok := ParseTarget(target); !ok {
		return errors.New("receiver: not a target")
	}
	if label != "" && !wire.LabelSyntax.MatchString(label) {
		label = ""
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.get(p)
	for t, b := range r.bound {
		if now.After(b.until) {
			delete(r.bound, t)
		}
	}
	if _, ok := r.bound[target]; !ok && len(r.bound) >= maxTargets {
		return errors.New("receiver: too many targets")
	}
	r.bound[target] = boundTarget{label: label, until: now.Add(targetLife)}
	return nil
}

func (m *Manager) boundLabel(r *person, target string) (string, bool) {
	b, ok := r.bound[target]
	if !ok || m.now().After(b.until) {
		return "", false
	}
	return b.label, true
}

// Start keeps the receivers of people online from the module's start (R7 M1): each paired one polls, with no
// browser running, so that Vault's tab and the browser's tab say the same of the connection. people are everyone the
// module keeps data of (store.Everyone); the unpaired are skipped.
func (m *Manager) Start(people []store.Person) {
	for _, p := range people {
		m.Activate(p)
	}
}

// Activate keeps a poll held for the paired person, so that Vault counts the receiver online, until the module
// shuts down or the pairing ends. A paired receiver polls whether or not the person's browser runs; a browser's start
// and browser_login call it to make sure.
func (m *Manager) Activate(p store.Person) {
	pr, err := m.load(p)
	if err != nil || pr == nil || m.shutting.Load() {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shutting.Load() || m.forgottenLocked(p) { // again under m.mu, where BeginShutdown sets it
		return
	}
	r := m.get(p)
	if r.polling {
		return
	}
	r.polling = true
	ctx, cancel := context.WithCancel(m.ctx)
	r.cancel = cancel
	m.keepLease(r)
	m.group.Go(func() { m.pollLoop(ctx, r) })
}

// Deactivate drops the targets of the person's browser, which stopped: Vault gets no key for them any more (keyNeeded),
// so a login asked for one ends at Vault before the person is asked on the phone. The receiver stays online; a fill
// in flight finishes.
func (m *Manager) Deactivate(p store.Person) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r := m.people[p]; r != nil {
		clear(r.bound)
	}
}

// Forget wipes the person's receiver here: the pairing in the state goes with the person's delete; this drops the
// runtime and tells vault, best effort, so that the receiver is revoked there too.
func (m *Manager) Forget(ctx context.Context, p store.Person) {
	pr, _ := m.load(p)
	m.mu.Lock()
	r := m.people[p]
	var kept chan struct{}
	if r != nil {
		if r.cancel != nil {
			r.cancel()
		}
		if r.pend != nil {
			r.pend.cancel()
		}
		if r.keeping {
			kept = r.kept
		}
		delete(m.people, p)
	}
	m.forgotten[p] = m.now()
	for q, at := range m.forgotten {
		if m.now().Sub(at) >= forgetFor {
			delete(m.forgotten, q)
		}
	}
	m.mu.Unlock()
	if pr != nil {
		m.unpairCall(ctx, pr)
	}
	if kept != nil {
		// The person's files go next: the lease's keeper is done with them first.
		select {
		case <-kept:
		case <-ctx.Done():
		case <-time.After(shutdownWait):
		}
	}
}

// Unpair tells vault and forgets the person's pairing.
func (m *Manager) Unpair(_ context.Context, p store.Person) error {
	m.CancelPair(p)
	pr, err := m.load(p)
	if err != nil {
		return err
	}
	if pr == nil {
		return ErrNotPaired
	}
	m.mu.Lock()
	r := m.get(p)
	if r.cancel != nil {
		r.cancel()
	}
	r.lastError = ""
	m.mu.Unlock()
	if err := m.save(p, nil); err != nil {
		return err
	}
	m.log.Info("vault pairing removed", "rcv", pr.Rcv)
	// vault is told in the background: the person's screen answers at once, and a receiver whose unpair vault never
	// got stays revoked-in-waiting there until the person disconnects it on the Vault screen.
	m.group.Go(func() { m.unpairCall(m.ctx, pr) })
	return nil
}

func (m *Manager) unpairCall(ctx context.Context, pr *Pairing) {
	key, err := pr.key()
	if err != nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := m.cli.call(cctx, key, wire.OpUnpair, wire.Unpair{Common: m.common(pr)}, nil); err != nil {
		m.log.Warn("vault did not confirm the unpair", "rcv", pr.Rcv, "error", code(err))
	}
}

func (m *Manager) common(pr *Pairing) wire.Common {
	return wire.Common{Rcv: pr.Rcv, Cap: pr.Cap, TS: m.now().Unix(), N: wire.Nonce(), Inst: pr.Inst}
}

// revoked handles vault's revoke: the pairing goes, the person pairs again.
func (m *Manager) revoked(r *person) {
	if err := m.save(r.p, nil); err != nil {
		m.log.Error("a revoked pairing could not be removed", "error", err.Error())
	}
	m.mu.Lock()
	r.lastError = ErrRevoked
	r.keys = map[string]map[int]*shortKey{}
	if r.cancel != nil {
		r.cancel()
	}
	m.mu.Unlock()
	m.log.Warn("vault revoked a receiver; the person pairs again")
}

func (m *Manager) signal(r *person) {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// BeginShutdown is the first step of the module's shutdown, so that the next process (a restart, a swap) takes over at
// once: from here no poll, no key, no new fill and no report retry. Each poll loop ends (a key on its way lands or
// fails first) and the person's lease is released right after; a fill or a report in flight keeps it until it ends
// (it finishes, or fails when the browsers stop), so that the next process never sees an envelope this one still
// fills (vault PROTOCOL §8.10). It returns once the leases nothing keeps are released.
func (m *Manager) BeginShutdown() {
	m.mu.Lock()
	m.shutting.Store(true)
	var waits []chan struct{}
	for _, r := range m.people {
		if r.cancel != nil {
			r.cancel()
		}
		if r.keeping && r.busy == 0 {
			waits = append(waits, r.kept)
		}
	}
	m.mu.Unlock()
	t := time.NewTimer(shutdownWait)
	defer t.Stop()
	for _, w := range waits {
		select {
		case <-w:
		case <-t.C:
			m.log.Warn("a polling lease was not released in time; it expires")
			return
		}
	}
}

// errForgotten is a write for a person deleted lately.
var errForgotten = errors.New("receiver: the person was deleted")

// forgottenLocked reports whether p was deleted lately (Forget). m.mu is held.
func (m *Manager) forgottenLocked(p store.Person) bool {
	at, ok := m.forgotten[p]
	return ok && m.now().Sub(at) < forgetFor
}

// ForgetAccount drops the pairings in progress of an account's people (SR1 L15): a person whose pairing is still
// pending has no state yet, so an account's delete does not find them; their pairing, approved later, would make
// their state again. The people with a pairing go through Forget with the rest of their data.
func (m *Manager) ForgetAccount(acc string) {
	m.mu.Lock()
	var pend []*pending
	for p, r := range m.people {
		if p.Acc != acc {
			continue
		}
		if r.pend != nil {
			pend = append(pend, r.pend)
			r.pend = nil
		}
		m.forgotten[p] = m.now()
	}
	m.mu.Unlock()
	for _, pd := range pend {
		pd.cancel()
	}
}

// Ready reports whether the person's receiver polls vault from this process now: it holds the person's lease and
// vault answered one of its polls within onlineFor, so vault counts the receiver online (PROTOCOL §8.5). A login
// asked for before that would find the receiver offline.
func (m *Manager) Ready(p store.Person) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.people[p]
	return r != nil && r.polling && m.fresh(r) && !r.lastPoll.IsZero() && m.now().Sub(r.lastPoll) < onlineFor
}

// WaitReady waits up to d for the person's receiver to be Ready.
func (m *Manager) WaitReady(ctx context.Context, p store.Person, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !m.Ready(p) {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return m.Ready(p)
		case <-tick.C:
		}
	}
	return true
}

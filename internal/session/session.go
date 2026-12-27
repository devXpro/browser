// Package session runs the people's browsers (design §3): one session per person, started on a worker the hub
// gives the module, or a place in the module's own queue when every slot is taken; the person's sealed profile
// streamed in before launch and saved after; an idle stop after 5 minutes without a tool call or a live view, a hold
// that keeps the slot, the superadmin's release; downloads pulled into the person's files; a crashed worker ends
// the session and keeps the last saved profile.
package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
	"github.com/devXpro/vault/fill"

	"github.com/devXpro/browser/internal/hubapi"
	"github.com/devXpro/browser/internal/i18n"
	"github.com/devXpro/browser/internal/outbox"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/worker"
)

// Settings of the sessions (design §3).
const (
	IdleAfter    = 5 * time.Minute  // no tool call and no live view: the session stops
	MaxHold      = 60 * time.Minute // browser_hold's limit
	MaxHeldTotal = 2 * time.Hour    // the most a session is held in all (SR1 L11)
	deletedFor   = 10 * time.Minute // how long a deleted person's late start is given back
	ConnectWait  = 2 * time.Minute  // a started worker must dial in and say ready
	QueueKeep    = 10 * time.Minute // a queue place lasts this long after the last start or status call
	LiveTTL      = 15 * time.Minute // a hand-off's live session
	EndedKeep    = time.Hour        // how long the end of a session shows in the status
	ReleaseWait  = 25 * time.Second // the hub removes a released worker 30 s after it asked
	StopWait     = 90 * time.Second // a normal stop: the profile, the downloads, the worker's removal
	startWait    = 30 * time.Second // browser_start waits this long for the browser to run
	queueRetry   = 15 * time.Second
	loopEvery    = time.Second
	maxSites     = 200
	maxDownloads = 100
)

// WatchTTL is a watch screen's live session (W0): the hub's most, so the person can watch a long run of the
// assistant's. A hand-off keeps LiveTTL.
const WatchTTL = hubapi.MaxLiveTTL

// States of a session.
const (
	StateStopped  = "stopped"
	StateQueued   = "queued"
	StateStarting = "starting"
	StateRunning  = "running"
	StateStopping = "stopping"
)

// Reasons a session ended.
const (
	EndStopped  = "stopped"  // browser_stop or the tab's Stop
	EndIdle     = "idle"     // 5 minutes without a call
	EndReleased = "released" // the superadmin, an update or the hub's shutdown
	EndCrashed  = "crashed"  // the worker went away
	EndMemory   = "memory"   // the browser used too much memory: the worker closed it, saved like a release
	EndFailed   = "failed"   // it never started
	EndReset    = "reset"    // the profile was reset while it ran
	EndDeleted  = "deleted"  // the person was removed
	// EndRoute: the hub released the worker because its way to the internet would change (the family's tunnel was
	// removed or replaced, the module left it, or its kill switch or LAN changed): sites would have seen another
	// address. The next start goes out the new way.
	EndRoute = "route"
)

// ReleaseRoute is the hub's reason of a release whose worker's route would change (contract.ReleaseRoute on the
// hub's browser work); the other reasons (admin, module, access) end a session as released.
const ReleaseRoute = "route"

// Details of an end: why the profile was not saved.
const (
	DetailNotSaved = "profile_not_saved"
	DetailDiskFull = "disk_full" // the module's disk budget (SR1 L14)
)

// Errors of the operations.
var (
	ErrNotRunning = errors.New("session: no browser runs")
	ErrStarting   = errors.New("session: the browser is starting")
	ErrNoAccess   = errors.New("session: the person may not use the module")
	ErrStopping   = errors.New("session: the browser is stopping")
	// ErrShuttingDown: the module is stopping (an update or a restart): no browser starts until the next process.
	ErrShuttingDown = errors.New("session: the module is restarting")
	// ErrReconnecting: the worker's link dropped and it has not dialed in again yet.
	ErrReconnecting = errors.New("session: the browser is reconnecting")
	// ErrHandedOver: the person acts in the live view; the page is not read meanwhile (SR1 M1).
	ErrHandedOver = errors.New("session: the person is acting in the live view")
	// ErrTunnelChanging: the hub cannot start the worker while the tunnel it would leave through is being changed. It
	// passes within moments: the person waits in the queue meanwhile, and the start is tried again.
	ErrTunnelChanging = errors.New("session: the family's tunnel is being changed")
	// ErrUnknownWorker and ErrNotTheirs refuse a release: no session has the worker, or it is another person's.
	ErrUnknownWorker = errors.New("session: no such worker")
	ErrNotTheirs     = errors.New("session: the worker is another person's")
	// ErrEngineOp refuses an engine.* op through Call: only the Vault fill sends them, on its own path.
	ErrEngineOp = errors.New("session: the fill engine's operations are not a tool's")
)

// UnavailableError is the hub saying it cannot start a browser now.
type UnavailableError struct{ Reason string }

func (e *UnavailableError) Error() string { return "session: unavailable: " + e.Reason }

// Hub is what the manager asks of the hub (package hubapi over the requests channel).
type Hub interface {
	CreateWorker(ctx context.Context, account, person string) (hubapi.Worker, error)
	DeleteWorker(ctx context.Context, id string) error
	CreateLive(ctx context.Context, account, person string, ttl time.Duration, title string) (hubapi.Live, error)
	DeleteLive(ctx context.Context, session string) error
	ListWorkers(ctx context.Context) (int, []hubapi.WorkerInfo, error)
	HoldWorker(ctx context.Context, id string, until time.Time) error
}

// Vault is the person's Vault receiver (package receiver).
type Vault interface {
	Activate(p store.Person)
	Deactivate(p store.Person)
	Bind(p store.Person, target, label string) error
	Paired(p store.Person) (string, bool)
	WaitReady(ctx context.Context, p store.Person, d time.Duration) bool
}

// Config is what the manager needs.
type Config struct {
	Hub    Hub
	Store  *store.Store
	Vault  Vault
	Outbox *outbox.Store
	Log    *slog.Logger
	Now    func() time.Time
	// Settings tests shorten; zero takes the constant.
	IdleAfter   time.Duration
	ConnectWait time.Duration
	QueueRetry  time.Duration
	LoopEvery   time.Duration
	WorkerWait  time.Duration
	// ExpireEvery: how often downloads due for deletion are warned about and deleted (an hour when zero).
	ExpireEvery time.Duration
	// LiveKeepalive: how often an attached viewer's stream is kept alive (liveKeepalive when zero).
	LiveKeepalive time.Duration
	// ReconnectGrace: how long a dropped worker link may take to come back.
	ReconnectGrace time.Duration
	// ReapAfter: when, after the start, the hub's workers are first compared with the sessions; a previous
	// instance's workers are deleted then (after its 30 s of SIGTERM grace, so never while it still saves).
	ReapAfter time.Duration
	// ReconcileEvery: how often after that (SR1 H2); StrayAge: how old a worker no session owns must be before it
	// counts as a stray (a start whose answer was lost); DeleteRetry: how soon a failed delete is tried again.
	ReconcileEvery time.Duration
	StrayAge       time.Duration
	DeleteRetry    time.Duration
	// Address checks an address the person typed in the live view's address bar by the rules of the assistant's
	// browser_navigate (tools.LiveAddress): the address the browser opens, or false. Nil refuses every one.
	Address func(raw string) (string, bool)
	// FillEngine is vault's fill engine the Vault fills run (fill.New's, with the protocol's timings, when nil; tests
	// shorten them).
	FillEngine *fill.Engine
}

// Session is one person's browser.
type Session struct {
	ID        string
	P         store.Person
	State     string
	Incognito bool
	Client    string // the assistant that started it

	workerID  string
	tokenHash [32]byte
	conn      *worker.Conn
	connected chan struct{} // closed once the worker dialed in and is ready
	dropped   bool          // the worker's link dropped while it ran: it may dial in again (ReconnectGrace)
	ready     bool

	StartedAt time.Time
	LastCall  time.Time
	HoldUntil time.Time
	URL       string
	Title     string
	Dialog    *Dialog
	LastLogin *Login
	Notes     []string // what the person or the assistant should know (a download too large to keep)
	Live      *Live
	// NotReopened are the addresses of the tabs the last restart of the browser could not reopen (page text).
	NotReopened []string
	// Restart is the browser's last restart (noteRestart).
	Restart *Restart
	// restartShown: a screen's viewer was told of Restart (restartNotice); until then the next one is, within
	// RestartNotice.
	restartShown bool
	// releasedBy is the hub's reason of its release, for Ended.By; stoppedBy who stopped it (StoppedBy*).
	releasedBy string
	stoppedBy  string
	// holdSend orders the hold's reports to the hub (syncHold); holdSent is the last one the hub took.
	holdSend sync.Mutex
	holdSent time.Time

	sites   map[string]time.Time
	pulled  map[string]string // the worker's download ids → file ids
	pulling map[string]bool
	pullOne sync.Mutex    // one download at a time (SR1 H3)
	opening chan struct{} // a hand-off asks the hub for a live view (closed when it answered)
	// liveEpoch counts the live sessions opened: a page op that began before one opened gives the assistant nothing
	// of the page the person was on meanwhile (SR3 L3).
	liveEpoch int
	held      time.Duration // how long it was held in all (holdFor)
	gate      opGate        // page ops and Vault fills in turn (SR2 H1)
	// vaultFill: a Vault fill holds the session (Fill): the worker's page events are not used meanwhile, since their
	// URLs and titles may hold a value until the fill hands its values to the worker's guards.
	vaultFill bool
	stopOnce  sync.Once
	stopped   chan struct{}
	err       string

	// end is done once the session begins to stop: ops still waiting at the gate give up then, so nothing of
	// theirs reaches the worker during the stop's save (SR2 N-L1).
	end    context.Context
	endNow context.CancelFunc
	// profileCap is the person's ProfileCap at the session's start, for its saves (R3-I4).
	profileCap int64
	// familyLimit is what the family's profiles may take, fixed at the session's start: its share then (R4-I3).
	familyLimit int64
}

// Dialog is a dialog the page opened, until it is answered.
type Dialog struct {
	Type    string
	Message string
	Default string
}

// Login is the last Vault login into the session.
type Login struct {
	Origin  string
	Outcome string
	At      time.Time
}

// Ended is how a person's last session ended, for the status.
type Ended struct {
	Reason string
	At     time.Time
	Detail string
	// By is the hub's reason of a release (admin, module, access, route), or who stopped it (StoppedBy*) for
	// EndStopped; empty otherwise.
	By string
}

// Restart is a restart of the browser by its worker: why (memory, crash, other) and when.
type Restart struct {
	Reason string
	At     time.Time
}

type queued struct {
	p         store.Person
	incognito bool
	hold      time.Duration
	client    string
	since     time.Time
	lastSeen  time.Time
	tunnel    bool // the last try met the family's tunnel being changed (else: no free slot)
}

// Manager runs every person's session.
type Manager struct {
	cfg Config
	log *slog.Logger
	ctx context.Context
	end context.CancelFunc
	wg  sync.WaitGroup

	mu       sync.Mutex
	sessions map[store.Person]*Session
	byWorker map[string]*Session
	queue    []*queued
	ended    map[store.Person]Ended
	errs     map[store.Person]string // the last start failure, for the status
	kick     chan struct{}
	trying   bool
	closing  bool
	// shutdown: Shutdown began; no browser starts any more (SR3 I2: one started in the save window went unsaved).
	shutdown bool
	born     time.Time // when this manager started: older workers of the module are a previous instance's
	// doomed are the workers whose delete the hub has not confirmed yet: deleted again until it does (SR1 H2);
	// redo asks for that soon.
	doomed map[string]bool
	redo   chan struct{}
	// creating are the people whose worker a Start is asking the hub for (closed when it answered).
	creating map[store.Person]chan struct{}
	early    int // worker dials waiting for their worker to be known
	// deleted are the people deleted lately: a start that was on its way gives its worker back (SR1 L15).
	deleted map[store.Person]time.Time
}

// New is a manager; Run runs its loop, Close stops it.
func New(cfg Config) *Manager {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.IdleAfter <= 0 {
		cfg.IdleAfter = IdleAfter
	}
	if cfg.ConnectWait <= 0 {
		cfg.ConnectWait = ConnectWait
	}
	if cfg.QueueRetry <= 0 {
		cfg.QueueRetry = queueRetry
	}
	if cfg.ReapAfter <= 0 {
		cfg.ReapAfter = 45 * time.Second
	}
	if cfg.ReconcileEvery <= 0 {
		cfg.ReconcileEvery = time.Minute
	}
	if cfg.StrayAge <= 0 {
		cfg.StrayAge = 2 * time.Minute
	}
	if cfg.DeleteRetry <= 0 {
		cfg.DeleteRetry = 5 * time.Second
	}
	if cfg.ExpireEvery <= 0 {
		cfg.ExpireEvery = time.Hour
	}
	if cfg.LiveKeepalive <= 0 {
		cfg.LiveKeepalive = liveKeepalive
	}
	if cfg.ReconnectGrace <= 0 {
		cfg.ReconnectGrace = ReconnectGrace
	}
	if cfg.WorkerWait <= 0 {
		cfg.WorkerWait = WorkerWait
	}
	if cfg.LoopEvery <= 0 {
		cfg.LoopEvery = loopEvery
	}
	if cfg.FillEngine == nil {
		cfg.FillEngine = fill.New(cfg.Log)
	}
	ctx, end := context.WithCancel(context.Background())
	return &Manager{cfg: cfg, log: cfg.Log, ctx: ctx, end: end, sessions: map[store.Person]*Session{},
		byWorker: map[string]*Session{}, ended: map[store.Person]Ended{}, errs: map[store.Person]string{},
		kick: make(chan struct{}, 1), born: cfg.Now(), doomed: map[string]bool{}, redo: make(chan struct{}, 1),
		creating: map[store.Person]chan struct{}{}, deleted: map[store.Person]time.Time{}}
}

func (m *Manager) now() time.Time { return m.cfg.Now() }

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "s-" + hex.EncodeToString(b)
}

// Run is the manager's loop: idle stops, holds, the queue, expired hand-offs and links, and the reconcile of the
// hub's workers with the sessions. It ends with ctx.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(m.cfg.LoopEvery)
	defer t.Stop()
	retry := time.NewTicker(m.cfg.QueueRetry)
	defer retry.Stop()
	sweep := time.NewTicker(time.Minute)
	expire := time.NewTicker(m.cfg.ExpireEvery)
	defer expire.Stop()
	reconcile := time.NewTimer(m.cfg.ReapAfter)
	defer reconcile.Stop()
	defer sweep.Stop()
	first := true
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.ctx.Done():
			return
		case <-t.C:
			m.tick()
		case <-retry.C:
			m.tryQueue()
		case <-m.kick:
			m.tryQueue()
		case <-m.redo:
			if !first {
				reconcile.Reset(m.cfg.DeleteRetry)
			}
		case <-reconcile.C:
			if m.reconcile() {
				first = false
			}
			reconcile.Reset(m.cfg.ReconcileEvery)
		case <-expire.C:
			m.warnExpiring()
			if n, err := m.cfg.Store.ExpireFiles(); err != nil || n > 0 {
				m.log.Info("downloads nobody shares expired", "count", n, "failed", err != nil)
			}
		case <-sweep.C:
			if err := m.cfg.Store.SweepLinks(); err != nil {
				m.log.Warn("expired links could not be swept", "error", err.Error())
			}
		}
	}
}

// Close stops every session without saving (the module is shutting down: the hub releases workers first, which
// saves them) and waits for the manager's goroutines.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	var all []*Session
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	m.end()
	for _, s := range all {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		m.stop(ctx, s, EndReleased, false)
		cancel()
	}
	m.wg.Wait()
}

// Shutdown saves and stops every running session within ctx: the module got SIGTERM. From now on no browser starts
// (create refuses): one started during the save would be stopped unsaved by Close.
func (m *Manager) Shutdown(ctx context.Context) {
	m.mu.Lock()
	m.shutdown = true
	var all []*Session
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range all {
		wg.Go(func() { m.stop(ctx, s, EndReleased, true) })
	}
	wg.Wait()
}

func (m *Manager) tick() {
	now := m.now()
	m.mu.Lock()
	var idle, unwatched, quiet []*Session
	type due struct {
		s  *Session
		id string
	}
	var expired []due
	for _, s := range m.sessions {
		if s.State != StateRunning {
			continue
		}
		if s.Live != nil && !s.Live.done() && now.After(s.Live.ExpiresAt) {
			expired = append(expired, due{s, s.Live.Session})
			continue
		}
		if l := s.Live; l != nil && !l.done() && l.Kind == KindPerson && now.Sub(l.lastInput) >= ScreenIdle {
			quiet = append(quiet, s)
			continue
		}
		if l := s.Live; l != nil && !l.done() && l.screen() && l.viewer == nil && !l.unwatched.IsZero() &&
			now.After(l.unwatched) {
			unwatched = append(unwatched, s)
			continue
		}
		live := s.Live != nil && !s.Live.done()
		// A Vault fill sets LastCall when it ends, and its approval may have taken minutes (SR-B L2): never cut it.
		if now.Before(s.HoldUntil) || live || s.vaultFill {
			continue
		}
		if now.Sub(s.LastCall) >= m.cfg.IdleAfter {
			idle = append(idle, s)
		}
	}
	m.queue = slices.DeleteFunc(m.queue, func(q *queued) bool { return now.Sub(q.lastSeen) > QueueKeep })
	for p, e := range m.ended {
		if now.Sub(e.At) > EndedKeep {
			delete(m.ended, p)
		}
	}
	m.mu.Unlock()
	for _, d := range expired {
		m.spawn(func() { m.expireLive(d.s, d.id) })
	}
	for _, s := range quiet {
		m.spawn(func() { m.closeQuiet(s, now) })
	}
	for _, s := range unwatched {
		m.spawn(func() { m.closeUnwatched(s, now) })
	}
	for _, s := range idle {
		m.log.Info("session idle: stopping", "session", s.ID)
		m.goStop(s, EndIdle, true, StopWait)
	}
}

// spawn runs fn in a goroutine Close waits for; once Close began, it runs nothing (Close stops every session itself).
func (m *Manager) spawn(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spawnLocked(fn)
}

// spawnLocked is spawn with m.mu held.
func (m *Manager) spawnLocked(fn func()) {
	if m.closing {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		fn()
	}()
}

// holdWait bounds one report of a hold to the hub.
const holdWait = 30 * time.Second

// syncHold tells the hub the session's hold as it is now (workers.hold, UI0 §2.2), unless the hub has it already.
// Reports of one session go one at a time, each with the hold of its moment, so the last one the hub gets is current.
// A failed report is only logged: the hold is display only for the hub, and the next change sends it again.
func (m *Manager) syncHold(s *Session) {
	s.holdSend.Lock()
	defer s.holdSend.Unlock()
	m.mu.Lock()
	until, id, state := s.HoldUntil, s.workerID, s.State
	m.mu.Unlock()
	if !until.After(m.now()) {
		until = time.Time{}
	}
	if id == "" || state == StateStopping || until.Equal(s.holdSent) {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, holdWait)
	defer cancel()
	if err := m.cfg.Hub.HoldWorker(ctx, id, until); err != nil {
		m.log.Warn("the hub did not take the hold", "session", s.ID, "error", err.Error())
		return
	}
	s.holdSent = until
}

func (m *Manager) goStop(s *Session, reason string, save bool, within time.Duration) {
	m.spawn(func() {
		ctx, cancel := context.WithTimeout(context.Background(), within)
		defer cancel()
		m.stop(ctx, s, reason, save)
	})
}

// Caller is who calls: the person of a verified identity and their assistant.
type Caller struct {
	P      store.Person
	Client string
}

// StartResult is what browser_start answers.
type StartResult struct {
	Status
	// Queued is true when the person waits for a slot.
	Queued bool
}

// Start starts the person's browser (incognito: a fresh profile never saved), or gives their place in the queue.
// A running or starting session is kept; hold, when positive, holds it for that long.
func (m *Manager) Start(ctx context.Context, c Caller, incognito bool, hold time.Duration) (StartResult, error) {
	hold = min(hold, MaxHold)
	now := m.now()
	m.mu.Lock()
	if s := m.sessions[c.P]; s != nil {
		if hold > 0 && s.State != StateStopping {
			s.holdFor(now, hold) // past MaxHeldTotal the start goes on without a hold
			m.spawnLocked(func() { m.syncHold(s) })
		}
		if s.State == StateRunning {
			s.LastCall = now
		}
		starting := s.State == StateStarting // read under the lock (SR1 L15)
		m.mu.Unlock()
		if starting {
			m.waitStarted(ctx, s, startWait)
		}
		return StartResult{Status: m.Status(c.P)}, nil
	}
	if i := m.queueIndex(c.P); i >= 0 {
		q := m.queue[i]
		q.lastSeen, q.incognito = now, incognito
		if hold > 0 {
			q.hold = hold
		}
		m.mu.Unlock()
		m.signal()
		return StartResult{Status: m.Status(c.P), Queued: true}, nil
	}
	if wait := m.creating[c.P]; wait != nil {
		// Another call of the person's is asking the hub for their worker right now: one create per person (SR1 M3).
		m.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		m.mu.Lock()
		s, queued := m.sessions[c.P], m.queueIndex(c.P) >= 0
		m.mu.Unlock()
		if s != nil {
			m.waitStarted(ctx, s, startWait)
		}
		return StartResult{Status: m.Status(c.P), Queued: queued}, nil
	}
	delete(m.errs, c.P)
	if len(m.queue) > 0 {
		// Others wait already: the slot that frees goes to them first.
		m.queue = append(m.queue, &queued{p: c.P, incognito: incognito, hold: hold, client: c.Client, since: now,
			lastSeen: now})
		m.mu.Unlock()
		m.signal()
		return StartResult{Status: m.Status(c.P), Queued: true}, nil
	}
	creating := make(chan struct{})
	m.creating[c.P] = creating
	m.mu.Unlock()
	s, err := m.create(ctx, &queued{p: c.P, incognito: incognito, hold: hold, client: c.Client, since: now,
		lastSeen: now})
	// No slot, or the family's tunnel is being changed: the person waits in the queue, whose head is tried again.
	wait := waitable(err)
	m.mu.Lock()
	if wait && m.queueIndex(c.P) < 0 && m.sessions[c.P] == nil {
		m.queue = append(m.queue, &queued{p: c.P, incognito: incognito, hold: hold, client: c.Client, since: now,
			lastSeen: now, tunnel: errors.Is(err, ErrTunnelChanging)})
	}
	delete(m.creating, c.P)
	close(creating)
	m.mu.Unlock()
	switch {
	case wait:
		return StartResult{Status: m.Status(c.P), Queued: true}, nil
	case err != nil:
		return StartResult{}, err
	}
	m.waitStarted(ctx, s, startWait)
	return StartResult{Status: m.Status(c.P)}, nil
}

func (m *Manager) queueIndex(p store.Person) int {
	return slices.IndexFunc(m.queue, func(q *queued) bool { return q.p == p })
}

// waitable reports whether a failed create keeps the person waiting in the queue: no slot was free, or the family's
// tunnel is being changed.
func waitable(err error) bool {
	var busy *hubapi.BusyError
	return errors.As(err, &busy) || errors.Is(err, ErrTunnelChanging)
}

func (m *Manager) signal() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// create asks the hub for a worker for q and starts its boot. A *hubapi.BusyError means: no slot; ErrTunnelChanging:
// the family's tunnel is being changed. Both pass: the person waits (waitable).
func (m *Manager) create(ctx context.Context, q *queued) (*Session, error) {
	asked := m.now()
	m.mu.Lock()
	down := m.shutdown
	m.mu.Unlock()
	if down {
		return nil, ErrShuttingDown
	}
	w, err := m.cfg.Hub.CreateWorker(ctx, q.p.Acc, q.p.ID)
	if err != nil {
		var busy *hubapi.BusyError
		var un *hubapi.UnavailableError
		switch {
		case errors.As(err, &busy):
			return nil, err
		case errors.Is(err, hubapi.ErrNoAccess):
			return nil, ErrNoAccess
		case errors.As(err, &un) && un.Temporary():
			return nil, ErrTunnelChanging
		case errors.As(err, &un):
			return nil, &UnavailableError{Reason: un.Reason}
		default:
			m.log.Warn("the hub did not start a worker", "error", err.Error())
			return nil, &UnavailableError{Reason: "the hub did not start a browser"}
		}
	}
	now := m.now()
	s := &Session{ID: newID(), P: q.p, State: StateStarting, Incognito: q.incognito, Client: q.client,
		workerID: w.ID, tokenHash: sha256.Sum256([]byte(w.Token)), connected: make(chan struct{}),
		StartedAt: now, LastCall: now, sites: map[string]time.Time{}, pulled: map[string]string{},
		pulling: map[string]bool{}, stopped: make(chan struct{})}
	s.end, s.endNow = context.WithCancel(m.ctx)
	s.profileCap = m.cfg.Store.ProfileCap(q.p)
	s.familyLimit = max(m.cfg.Store.FamilyShare(q.p), s.profileCap)
	if q.hold > 0 {
		s.holdFor(now, q.hold)
	}
	m.mu.Lock()
	if old := m.sessions[q.p]; old != nil {
		// A start raced another: keep the first, give this worker back.
		m.mu.Unlock()
		dctx, cancel := context.WithTimeout(m.ctx, StopWait)
		defer cancel()
		m.deleteWorker(dctx, w.ID)
		return old, nil
	}
	if at, gone := m.deleted[q.p]; gone && !at.Before(asked) {
		// The person was deleted while the hub started this worker: it goes back, and nothing of theirs runs.
		m.mu.Unlock()
		dctx, cancel := context.WithTimeout(m.ctx, StopWait)
		defer cancel()
		m.deleteWorker(dctx, w.ID)
		return nil, ErrNoAccess
	}
	if m.shutdown {
		// Shutdown began while the hub started this worker: it goes back unused, nothing to save.
		m.mu.Unlock()
		dctx, cancel := context.WithTimeout(m.ctx, StopWait)
		defer cancel()
		m.deleteWorker(dctx, w.ID)
		return nil, ErrShuttingDown
	}
	m.sessions[q.p] = s
	m.byWorker[w.ID] = s
	delete(m.ended, q.p)
	m.mu.Unlock()
	m.log.Info("worker started", "session", s.ID, "worker", w.ID)
	m.spawn(func() { m.boot(s) })
	if q.hold > 0 {
		m.spawn(func() { m.syncHold(s) })
	}
	return s, nil
}

// waitStarted waits until s runs or ended, at most d.
func (m *Manager) waitStarted(ctx context.Context, s *Session, d time.Duration) {
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		m.mu.Lock()
		state := s.State
		m.mu.Unlock()
		if state != StateStarting {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-s.stopped:
			return
		case <-t.C:
		}
	}
}

// tryQueue starts the head of the queue when the hub has a slot.
func (m *Manager) tryQueue() {
	m.mu.Lock()
	if m.trying || len(m.queue) == 0 {
		m.mu.Unlock()
		return
	}
	m.trying = true
	head := m.queue[0]
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.trying = false
		m.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(m.ctx, 70*time.Second)
	defer cancel()
	_, err := m.create(ctx, head)
	if waitable(err) {
		// Still no slot, or the tunnel is still being changed: the head stays and is tried again.
		m.mu.Lock()
		head.tunnel = errors.Is(err, ErrTunnelChanging)
		m.mu.Unlock()
		return
	}
	m.mu.Lock()
	if i := slices.Index(m.queue, head); i >= 0 {
		m.queue = slices.Delete(m.queue, i, i+1)
	}
	if err != nil {
		m.errs[head.p] = startError(err)
	}
	more := len(m.queue) > 0
	m.mu.Unlock()
	if more && err == nil {
		m.signal()
	}
}

func startError(err error) string {
	var un *UnavailableError
	switch {
	case errors.Is(err, ErrNoAccess):
		return "no_access"
	case errors.As(err, &un):
		return "unavailable"
	}
	return "failed"
}

// LeaveQueue drops the person's place in the queue.
func (m *Manager) LeaveQueue(p store.Person) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.queueIndex(p)
	if i < 0 {
		return false
	}
	m.queue = slices.Delete(m.queue, i, i+1)
	return true
}

// boot waits for the worker, streams the person's profile in, applies the pending site clears and launches.
func (m *Manager) boot(s *Session) {
	t := time.NewTimer(m.cfg.ConnectWait)
	defer t.Stop()
	select {
	case <-s.connected:
	case <-t.C:
		m.fail(s, "the browser did not start in time")
		return
	case <-s.stopped:
		return
	case <-m.ctx.Done():
		return
	}
	m.mu.Lock()
	conn := s.conn
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(m.ctx, 3*time.Minute)
	defer cancel()
	if !s.Incognito {
		if err := m.putProfile(ctx, s, conn); err != nil {
			m.fail(s, "the profile could not be loaded into the browser")
			return
		}
	}
	res, err := conn.Call(ctx, worker.OpBrowserLaunch, map[string]bool{"incognito": s.Incognito}, 0)
	if err != nil {
		m.fail(s, "the browser did not launch")
		return
	}
	now := m.now()
	m.mu.Lock()
	if s.State != StateStarting {
		m.mu.Unlock()
		return
	}
	s.State, s.LastCall = StateRunning, now
	m.mu.Unlock()
	m.notePage(s, res)
	m.log.Info("session running", "session", s.ID)
	m.cfg.Vault.Activate(s.P)
}

// putProfile streams the person's sealed profile in (when there is one) and applies the pending site clears.
// Notes of a start whose saved profile could not be loaded (SR2 N-M1): never silently.
const (
	NoteOlderProfile = "The last saved profile could not be loaded, so an older copy was used: logins since then " +
		"may be missing."
	NoteNoProfile = "The saved profile could not be loaded, so the browser started without it: you are logged " +
		"out of the sites you used."
)

// putProfile puts the person's saved profile into the worker: the last save, or the copy before it when the worker
// refuses the last one (an archive past its limits) or it does not open; and when no copy is taken, none, after the
// session's notes say so (browser_status and the tab show them).
func (m *Manager) putProfile(ctx context.Context, s *Session, conn *worker.Conn) error {
	copies, missed := m.cfg.Store.ProfileCopies(s.P)
	put := false
	for _, pr := range copies {
		r, err := pr.Open()
		if err != nil {
			missed = true
			continue
		}
		_, err = conn.Put(ctx, worker.OpProfilePut, nil, worker.KindProfile, r, pr.Size, pr.SHA256)
		_ = r.Close()
		if we := (*worker.Error)(nil); errors.As(err, &we) && (we.Code == "too_large" || we.Code == "bad_request") {
			missed = true
			m.log.Warn("the worker refused a saved profile; trying the copy before it", "session", s.ID,
				"previous", pr.Previous, "code", we.Code)
			continue
		}
		if err != nil {
			return err
		}
		put = true
		break
	}
	switch {
	case put && missed:
		m.note(s, NoteOlderProfile)
	case missed:
		m.note(s, NoteNoProfile)
	}
	st, err := m.cfg.Store.State(s.P)
	if err != nil || len(st.PendingClears) == 0 {
		return nil //nolint:nilerr // a state that does not open only skips the clears; the profile is in
	}
	var done []string
	for _, site := range st.PendingClears {
		if _, err := conn.Call(ctx, worker.OpSiteClear, map[string]string{"site": site}, 0); err != nil {
			m.log.Warn("a site clear failed; it stays pending", "session", s.ID)
			continue
		}
		done = append(done, site)
	}
	return m.cfg.Store.UpdateState(s.P, func(st *store.State) error {
		st.PendingClears = slices.DeleteFunc(st.PendingClears, func(x string) bool { return slices.Contains(done, x) })
		return nil
	})
}

// fail ends a session that did not start.
func (m *Manager) fail(s *Session, why string) {
	m.mu.Lock()
	s.err = why
	m.mu.Unlock()
	m.log.Warn("session failed to start", "session", s.ID)
	ctx, cancel := context.WithTimeout(context.Background(), StopWait)
	defer cancel()
	m.stop(ctx, s, EndFailed, false)
}

// stop ends a session: when save, the profile is saved (not for incognito) and the finished downloads pulled; then
// the worker is deleted. It runs once per session.
func (m *Manager) stop(ctx context.Context, s *Session, reason string, save bool) {
	s.stopOnce.Do(func() {
		s.endNow() // first: page ops waiting at the gate give up (lifecycle first)
		ctx, cancel := stopContext(ctx)
		defer cancel()
		m.mu.Lock()
		was := s.State
		s.State = StateStopping
		conn := s.conn
		liveOpen := s.Live != nil && !s.Live.done() // read under the lock, as ServeLive writes it
		m.mu.Unlock()
		m.cfg.Vault.Deactivate(s.P)
		detail := ""
		if save && conn != nil && was == StateRunning {
			if !s.Incognito {
				if err := m.saveProfile(ctx, s, conn); err != nil {
					detail = DetailNotSaved
					if errors.Is(err, store.ErrDiskFull) || errors.Is(err, store.ErrBadProfile) ||
						errors.Is(err, worker.ErrTooLarge) {
						m.storageAlert(s.P, true)
						detail = DetailDiskFull
					}
					m.log.Warn("the profile was not saved; the last saved copy stays", "session", s.ID,
						"error", err.Error())
				}
			}
			m.pullFinished(ctx, s, conn)
		}
		m.flushSites(s)
		if liveOpen {
			m.endLive(s, LiveEnded)
		}
		m.deleteWorker(ctx, s.workerID)
		if conn != nil {
			conn.Close("session over")
		}
		m.mu.Lock()
		if m.sessions[s.P] == s {
			delete(m.sessions, s.P)
		}
		delete(m.byWorker, s.workerID)
		if s.err != "" && detail == "" {
			detail = s.err
		}
		by := s.releasedBy
		if reason == EndStopped {
			by = s.stoppedBy
		}
		m.ended[s.P] = Ended{Reason: reason, At: m.now(), Detail: detail, By: by}
		m.mu.Unlock()
		close(s.stopped)
		m.log.Info("session ended", "session", s.ID, "reason", reason)
		m.signal()
	})
}

func (m *Manager) saveProfile(ctx context.Context, s *Session, conn *worker.Conn) error {
	// The worker trims the archive to the person's cap (half the family's share at most) rather than lose the save.
	limit := s.profileCap // as it was at the session's start: a share that shrank since never fails the save (R3-I4)
	if limit <= 0 {
		limit = m.cfg.Store.ProfileCap(s.P)
	}
	args := map[string]any{"max_bytes": limit, "downloads_wait_s": downloadsWait(ctx)}
	st, err := conn.Fetch(ctx, worker.OpProfileGet, args, worker.KindProfile, 0, limit+1)
	if err != nil {
		return err
	}
	_, serr := m.cfg.Store.SaveProfileCapped(s.P, st, limit, s.familyLimit)
	_ = st.Close()
	res, err := st.Result()
	if err != nil {
		return err
	}
	if serr != nil {
		return serr
	}
	m.profileSites(s, res)
	m.profileTrimmed(s, res)
	return m.cfg.Store.Remember(s.P)
}

// profileSites takes the sites a saved profile keeps data for, when the worker's answer names them (the worker
// branch answers "sites": the registrable domains with cookies or storage): they replace the sites kept before,
// dated by the session's last visit where it made one.
func (m *Manager) profileSites(s *Session, res json.RawMessage) {
	var b struct {
		Sites *[]string `json:"sites"`
	}
	if json.Unmarshal(res, &b) != nil || b.Sites == nil {
		return
	}
	now := m.now().UTC()
	m.mu.Lock()
	seen := s.sites
	s.sites = map[string]time.Time{}
	m.mu.Unlock()
	if err := m.cfg.Store.UpdateState(s.P, func(st *store.State) error {
		old := map[string]time.Time{}
		for _, x := range st.Sites {
			old[x.Domain] = x.LastSeen
		}
		st.Sites = st.Sites[:0]
		for _, d := range *b.Sites {
			if len(d) == 0 || len(d) > 253 || len(st.Sites) >= maxSites {
				continue
			}
			at, ok := seen[d]
			if !ok {
				at, ok = old[d]
			}
			if !ok {
				at = now
			}
			st.Sites = append(st.Sites, store.Site{Domain: d, LastSeen: at.UTC()})
		}
		slices.SortFunc(st.Sites, func(a, b store.Site) int { return b.LastSeen.Compare(a.LastSeen) })
		return nil
	}); err != nil {
		m.log.Warn("the profile's sites could not be kept", "error", err.Error())
	}
}

// Who stops a browser (Stop): the tab says so once it stopped (R7 m2).
const (
	StoppedByAssistant = "assistant" // browser_stop
	StoppedByPerson    = "person"    // the tab's «Завершить»
)

// Stop stops the person's browser, saving the profile first; by is who asked (StoppedBy*). It waits for the stop
// while ctx lasts; past that the stop goes on by itself and done is false.
func (m *Manager) Stop(ctx context.Context, p store.Person, by string) (stopped, done bool) {
	m.mu.Lock()
	s := m.sessions[p]
	queued := m.queueIndex(p) >= 0
	if s != nil && s.stoppedBy == "" {
		s.stoppedBy = by // the first to ask: the stop runs once
	}
	m.mu.Unlock()
	if s == nil {
		if queued {
			m.LeaveQueue(p)
			return true, true
		}
		return false, true
	}
	// Its own StopWait, whatever the caller's context (SR1 H2): only the wait for it ends with ctx.
	m.goStop(s, EndStopped, true, StopWait)
	select {
	case <-s.stopped:
		return true, true
	case <-ctx.Done():
		return true, false
	case <-m.ctx.Done():
		return true, false
	}
}

// Release is the hub's release of a worker: the session saves and ends, asynchronously. p is the account and person
// the hub's identity names: they must be the worker's (ErrNotTheirs), and a worker no session has is
// ErrUnknownWorker. The reason is the hub's: ReleaseRoute ends the session as EndRoute, every other as EndReleased.
func (m *Manager) Release(workerID string, p store.Person, reason string) error {
	m.mu.Lock()
	s := m.byWorker[workerID]
	m.mu.Unlock()
	switch {
	case s == nil:
		return ErrUnknownWorker
	case s.P != p:
		return ErrNotTheirs
	}
	end := EndReleased
	if reason == ReleaseRoute {
		end = EndRoute
	}
	m.mu.Lock()
	switch reason {
	case "admin", "module", "access", ReleaseRoute:
		s.releasedBy = reason
	}
	m.mu.Unlock()
	m.log.Info("the hub released a worker", "session", s.ID, "worker", workerID, "end", end)
	m.goStop(s, end, true, ReleaseWait)
	return nil
}

// Hold holds the person's running browser for d (0: ends the hold).
func (m *Manager) Hold(p store.Person, d time.Duration) (time.Time, error) {
	d = min(d, MaxHold)
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[p]
	if s == nil || s.State == StateStopping {
		return time.Time{}, ErrNotRunning
	}
	if d <= 0 {
		s.HoldUntil = time.Time{}
	} else if !s.holdFor(m.now(), d) {
		return time.Time{}, ErrHoldLimit
	}
	s.LastCall = m.now()
	m.spawnLocked(func() { m.syncHold(s) })
	return s.HoldUntil, nil
}

// DeletePerson ends the person's session without saving, drops their queue place and wipes their data.
func (m *Manager) DeletePerson(ctx context.Context, p store.Person) error {
	m.mu.Lock()
	s := m.sessions[p]
	if i := m.queueIndex(p); i >= 0 {
		m.queue = slices.Delete(m.queue, i, i+1)
	}
	delete(m.errs, p)
	m.deleted[p] = m.now()
	for q, at := range m.deleted {
		if m.now().Sub(at) >= deletedFor {
			delete(m.deleted, q)
		}
	}
	m.mu.Unlock()
	if s != nil {
		m.stop(ctx, s, EndDeleted, false)
	}
	m.mu.Lock()
	delete(m.ended, p)
	m.mu.Unlock()
	return m.cfg.Store.DeletePerson(p)
}

// checkToken reports whether token is the one the hub gave worker id. Constant time.
func (s *Session) checkToken(token string) bool {
	sum := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(sum[:], s.tokenHash[:]) == 1
}

// running gives the person's running session and marks the call; an error says why there is none.
func (m *Manager) running(p store.Person) (*Session, *worker.Conn, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[p]
	switch {
	case s == nil:
		return nil, nil, ErrNotRunning
	case s.State == StateStarting:
		return nil, nil, ErrStarting
	case s.State == StateStopping:
		return nil, nil, ErrStopping
	case s.conn == nil:
		return nil, nil, ErrReconnecting
	}
	s.LastCall = m.now()
	return s, s.conn, nil
}

// reconcile compares the hub's workers with the sessions (SR1 H2). It deletes again every worker whose delete the hub
// has not confirmed, and deletes the strays no session owns: a previous instance's (the first reconcile comes after
// its SIGTERM grace) and ones older than StrayAge (a start whose answer was lost). A worker the hub no longer lists is
// gone. False when the hub could not be asked.
func (m *Manager) reconcile() bool {
	ctx, cancel := context.WithTimeout(m.ctx, 70*time.Second)
	defer cancel()
	_, list, err := m.cfg.Hub.ListWorkers(ctx)
	if err != nil {
		m.log.Warn("the hub's workers could not be listed", "error", err.Error())
		return false
	}
	now := m.now()
	listed := map[string]bool{}
	var del []string
	m.mu.Lock()
	for _, w := range list {
		listed[w.ID] = true
		_, ours := m.byWorker[w.ID]
		switch {
		case m.doomed[w.ID]:
			del = append(del, w.ID)
		case ours:
		case w.StartedAt.Before(m.born) || now.Sub(w.StartedAt) >= m.cfg.StrayAge:
			del = append(del, w.ID)
		}
	}
	for id := range m.doomed {
		if !listed[id] {
			delete(m.doomed, id)
		}
	}
	m.mu.Unlock()
	n := 0
	for _, id := range del {
		if m.deleteWorker(ctx, id) {
			n++
		}
	}
	if n > 0 {
		m.log.Info("workers no session owns deleted", "count", n)
	}
	return true
}

// deleteWorker asks the hub to delete a worker. Until the hub confirms it (or no longer lists it), the worker stays
// in doomed and reconcile asks again: a worker that may still run, with a person's profile, is never forgotten.
func (m *Manager) deleteWorker(ctx context.Context, id string) bool {
	if err := m.cfg.Hub.DeleteWorker(ctx, id); err != nil {
		m.log.Warn("a worker could not be deleted yet; it is deleted again soon", "worker", id, "error", err.Error())
		m.mu.Lock()
		m.doomed[id] = true
		m.mu.Unlock()
		select {
		case m.redo <- struct{}{}:
		default:
		}
		return false
	}
	m.mu.Lock()
	delete(m.doomed, id)
	m.mu.Unlock()
	return true
}

// stopContext is ctx without its cancellation, with its deadline, or StopWait when it has none: a stop never ends
// half way because its caller went away (a tool call, a door the hub hung up) (SR1 H2).
func stopContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if d, ok := ctx.Deadline(); ok {
		return context.WithDeadline(context.WithoutCancel(ctx), d)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), StopWait)
}

// ErrHoldLimit is a hold of a session held for MaxHeldTotal in all: no more until it stops.
var ErrHoldLimit = errors.New("session: held for the most a session may be")

// holdFor holds s for d from now, counting what that adds to the current hold against MaxHeldTotal (SR1 L11): one
// person can keep a slot for that long at most. False once s has had all of it. m.mu is held.
func (s *Session) holdFor(now time.Time, d time.Duration) bool {
	from := now
	if s.HoldUntil.After(now) {
		from = s.HoldUntil
	}
	until := now.Add(d)
	if !until.After(from) {
		return true // within the hold it has
	}
	left := MaxHeldTotal - s.held
	if left <= 0 {
		return false
	}
	add := min(until.Sub(from), left)
	s.HoldUntil, s.held = from.Add(add), s.held+add
	return true
}

// storageAlert tells the person that their family's storage blocked a profile save or a download (SR2 M2): an alert
// in the hub's app, at most one of each a day.
func (m *Manager) storageAlert(p store.Person, profile bool) {
	now := m.now().UTC()
	lang := m.lang(p)
	what, body := "download", i18n.T(lang, "alert.storage.download")
	if profile {
		what, body = "profile", i18n.T(lang, "alert.storage.profile")
	}
	m.cfg.Outbox.Add(outbox.Item{OutboxItem: contract.OutboxItem{
		ID:      "browser:storage:" + what + ":" + now.Format("20060102") + ":" + store.Slug(p.ID),
		Account: p.Acc, Person: p.ID, Kind: contract.NotifyAlert,
		Title: clip(i18n.T(lang, "alert.storage.title"), contract.ItemMaxTitle),
		Body:  clip(body, contract.ItemMaxBody), ExpiresAt: now.Add(24 * time.Hour).Format(time.RFC3339),
		CreatedAt: now.Format(time.RFC3339),
	}})
}

// maxTrimmed is how many trimmed sites a save keeps the names of.
const maxTrimmed = 20

// profileTrimmed keeps the sites whose stored data the save left out (the worker trims a profile past its limits,
// the largest site first, and names them in profile.get's "trimmed"), for browser_status and the tab (SR2 N-M1). An
// answer without the field (an older worker) leaves the last ones as they are.
func (m *Manager) profileTrimmed(s *Session, res json.RawMessage) {
	var b struct {
		Trimmed *[]string `json:"trimmed"`
	}
	if json.Unmarshal(res, &b) != nil || b.Trimmed == nil {
		return
	}
	var kept []string
	for _, site := range *b.Trimmed {
		if site != "" && len(site) <= 253 && len(kept) < maxTrimmed && !slices.Contains(kept, site) {
			kept = append(kept, site)
		}
	}
	if err := m.cfg.Store.UpdateState(s.P, func(st *store.State) error {
		st.Trimmed = kept
		return nil
	}); err != nil {
		m.log.Warn("the trimmed sites could not be kept", "error", err.Error())
	}
	if len(kept) > 0 {
		m.log.Info("the saved profile left out the data of some sites", "session", s.ID, "count", len(kept))
	}
}

// warnExpiring tells each person whose downloads nobody shares that they are deleted in 3 days (SR2 N-L5).
func (m *Manager) warnExpiring() {
	due, err := m.cfg.Store.WarnExpiring()
	if err != nil {
		m.log.Warn("the downloads due for deletion could not all be checked", "error", err.Error())
	}
	now := m.now().UTC()
	for p, n := range due {
		lang := m.lang(p)
		m.cfg.Outbox.Add(outbox.Item{OutboxItem: contract.OutboxItem{
			ID:      "browser:expiry:" + now.Format("2006010215") + ":" + store.Slug(p.ID),
			Account: p.Acc, Person: p.ID, Kind: contract.NotifyAlert,
			Title:     clip(i18n.T(lang, "alert.expiry.title"), contract.ItemMaxTitle),
			Body:      clip(i18n.N(lang, "alert.expiry.body", n), contract.ItemMaxBody),
			ExpiresAt: now.Add(72 * time.Hour).Format(time.RFC3339), CreatedAt: now.Format(time.RFC3339),
		}})
	}
}

// saveMargin is what a save needs after the downloads still running are given up: packing, sending, sealing.
const saveMargin = 10 * time.Second

// downloadsWait is how long the worker may wait for downloads still running before it packs the profile: what is
// left of the save's deadline less saveMargin, at most 30 s, so that the save always fits a release's 25 s and a
// shutdown's 20 s.
func downloadsWait(ctx context.Context) int {
	d, ok := ctx.Deadline()
	if !ok {
		return 30
	}
	return int(min(30*time.Second, max(0, time.Until(d)-saveMargin)) / time.Second)
}

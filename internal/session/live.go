package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/devXpro/family-hub/pkg/contract"

	"github.com/devXpro/browser/internal/hubapi"
	"github.com/devXpro/browser/internal/i18n"
	"github.com/devXpro/browser/internal/outbox"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/untrusted"
	"github.com/devXpro/browser/internal/worker"
)

// The hand-off (design §6, P3-live-interface.md): browser_handoff opens a live session for the person, pushes an
// alert that opens it, and answers at once; the hub opens a WebSocket to the module when the person's viewer
// connects, and the module relays the worker's screen to it and the person's pointer, keys and text to the worker.
// The person's "done" resumes the session for the assistant.

// States of a hand-off.
const (
	LiveWaiting = "waiting" // the alert went out; nobody looks yet
	LiveViewing = "viewing" // the person's viewer is connected
	LiveResumed = "resumed" // the person said done
	LiveEnded   = "ended"   // expired, or the session stopped
	LiveClosed  = "closed"  // a person-opened screen the person left (or never looked at)
)

// Kinds of a live session: the assistant's hand-off, or the screen the person opened from the tab (design §7.1). Both
// keep the assistant's page tools off the page while open; only a hand-off alerts the person and waits for Done.
// KindWatch is the tab's screen while the person only watches (W0): the assistant's page tools go on, and the
// person's `take` makes it KindPerson, a hand-off KindHandoff; their Done makes it KindWatch again.
const (
	KindHandoff = "handoff"
	KindPerson  = "person"
	KindWatch   = "watch"
)

// handoffLeast is the least time a watch screen must have left for a hand-off to take it over: with less, the hand-off
// opens a live session of its own, with its whole time.
const handoffLeast = 5 * time.Minute

// ScreenGrace is how long a person-opened screen stays open without a viewer: to connect after the tab opened it, and
// to come back after the viewer dropped (an app sent to the background). Then it closes and the assistant goes on.
const ScreenGrace = 30 * time.Second

// PathLive is the hub's WebSocket to the module for one live session (scope live, the viewer's acc and sub).
const PathLive = "/hub/v1/live/{session}"

// ScopeLive is the scope of PathLive (amendment 1: clt hub, the viewer's acc, sub, name, role). Not in the vendored
// pkg/contract yet.
const ScopeLive = "live"

// Limits of the relay, under the hub's (P3: 512 KiB a binary message, 20 frames/s and 2 MiB/s averaged over 5 s,
// 8 KiB a text message, 60 viewer messages/s).
const (
	frameMax     = 512<<10 - 1
	minFrameGap  = time.Second / 15
	byteWindow   = 5 * time.Second
	byteBudget   = 7 << 20 // in byteWindow: 1.4 MiB/s
	viewerText   = 8 << 10
	textMax      = 4 << 10
	liveFPS      = 10
	liveQuality  = 60
	inputTimeout = 5 * time.Second
	writeTimeout = 5 * time.Second
	liveTitleMax = 100
)

// Live is a session's hand-off.
type Live struct {
	Session   string
	Kind      string
	State     string
	Reason    string
	Since     time.Time
	ExpiresAt time.Time
	Path      string
	// unwatched is when a person-opened screen without a viewer closes (zero while one looks).
	unwatched time.Time
	// lastInput is the person's last input on their own screen (its opening before any): ScreenIdle after it, the
	// screen closes (SR3 I4).
	lastInput time.Time
	// watch: the screen began as KindWatch; Done gives it back to watch instead of ending it.
	watch bool
	// Returned is the kind (KindPerson, KindHandoff) whose Done last gave this screen back to watch.
	Returned string

	viewer *viewer
}

func (l *Live) done() bool {
	return l.State == LiveResumed || l.State == LiveEnded || l.State == LiveClosed
}

// holds reports whether the page is the person's now (SR1 M1): an open screen they control, not one they watch.
func (l *Live) holds() bool { return l != nil && !l.done() && l.Kind != KindWatch }

// screen reports whether l is the person's own screen from the tab, watched or taken.
func (l *Live) screen() bool { return l.Kind == KindPerson || l.Kind == KindWatch }

// viewer is the hub's connection for the person's viewer.
type viewer struct {
	ws     *websocket.Conn
	frames chan []byte    // a one-frame slot, latest wins (offerLatest)
	meta   chan struct{}  // a page change to tell the viewer (metaLoop)
	focus  chan []byte    // the latest focus report to tell the viewer, one slot (writeSlot)
	taps   chan []byte    // the latest tap of the agent to tell the viewer, one slot (writeSlot)
	nav    chan viewerMsg // the person's navigate or reload waiting for runNavigations, one slot
	w, h   int            // the frame's size the worker answered
	closed chan struct{}
	once   sync.Once

	mu    sync.Mutex
	last  time.Time
	sizes []sized
	// latest is the last frame relayed, and wrote when a frame last went out: a watched still page gets it again
	// (frameKeep).
	latest []byte
	wrote  time.Time
}

type sized struct {
	at time.Time
	n  int
}

func (v *viewer) close(code websocket.StatusCode, reason string) {
	v.once.Do(func() {
		close(v.closed)
		// The closing handshake waits for the hub's answer; nothing waits for it here.
		go func() { _ = v.ws.Close(code, reason) }()
	})
}

// admit applies the relay's frame limits; false drops the frame.
func (v *viewer) admit(now time.Time, n int) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if n > frameMax || now.Sub(v.last) < minFrameGap {
		return false
	}
	i := 0
	total := 0
	for i < len(v.sizes) && now.Sub(v.sizes[i].at) > byteWindow {
		i++
	}
	v.sizes = v.sizes[i:]
	for _, s := range v.sizes {
		total += s.n
	}
	if total+n > byteBudget {
		return false
	}
	v.sizes = append(v.sizes, sized{at: now, n: n})
	v.last = now
	return true
}

// HandoffResult is what browser_handoff answers.
type HandoffResult struct {
	Session   string
	ExpiresAt time.Time
	Already   bool
}

// Errors of the hand-off.
var (
	ErrTooManyLive = errors.New("session: the person has too many live sessions open")
	ErrLiveUnknown = errors.New("session: no such hand-off")
)

// Handoff opens a live session of the person's running browser and asks them, with an alert, to take over: a
// captcha, a code, a payment. It answers at once; Status shows "resumed" after the person's done. A screen the person
// opened themselves ends, and the hand-off opens a live session of its own with its alert and words (SR3 I3).
func (m *Manager) Handoff(ctx context.Context, p store.Person, reason string) (HandoffResult, error) {
	s, _, err := m.running(p)
	if err != nil {
		return HandoffResult{}, err
	}
	lang := m.lang(p)
	// The reason is the assistant's own words, not the module's: the person reads them as such (SR2 I1), on one
	// line (SR3 L4).
	reason = plain(reason)
	for range 3 {
		if res, ok := m.handoffWatched(s, p, lang, reason); ok {
			return res, nil
		}
		m.endLiveIf(s, LiveClosed, "", func(l *Live) bool { return l.screen() })
		l, created, err := m.openLive(ctx, s, KindHandoff, reason, quoted(lang, reason, liveTitleMax))
		if err != nil {
			return HandoffResult{}, err
		}
		now := m.now()
		m.mu.Lock()
		kind, closed, id, exp := l.Kind, l.done(), l.Session, l.ExpiresAt
		s.LastCall = now
		m.mu.Unlock()
		switch {
		case created:
			m.alert(p, lang, id, reason, exp)
			m.log.Info("hand-off opened", "session", s.ID, "live", id)
			return HandoffResult{Session: id, ExpiresAt: exp}, nil
		case kind == KindHandoff && !closed:
			return HandoffResult{Session: id, ExpiresAt: exp, Already: true}, nil
		}
		// The live session closed in between, or the person's screen opened in between: again.
	}
	return HandoffResult{}, &UnavailableError{Reason: "the hub did not open a live view"}
}

// handoffWatched switches the watch screen a viewer looks at into the hand-off's control, in the same live session
// (W0): the viewer reads `live` with reason handoff, the person gets the alert as for any hand-off, and the page ops
// in flight answer waiting_for_human (L3). False when there is no such screen, or it has less than handoffLeast left.
func (m *Manager) handoffWatched(s *Session, p store.Person, lang, reason string) (HandoffResult, bool) {
	m.mu.Lock()
	l := s.Live
	if l == nil || !l.watch || l.done() || l.viewer == nil || l.Kind == KindHandoff ||
		l.ExpiresAt.Sub(m.now()) < handoffLeast {
		m.mu.Unlock()
		return HandoffResult{}, false
	}
	l.Kind, l.Reason, l.Returned = KindHandoff, reason, ""
	s.liveEpoch++
	s.LastCall = m.now()
	v, conn, id, exp := l.viewer, s.conn, l.Session, l.ExpiresAt
	m.mu.Unlock()
	m.startStream(conn, false) // the worker stops the page ops still running
	sendState(v, "live", "handoff")
	m.alert(p, lang, id, reason, exp)
	m.log.Info("hand-off opened on the watched screen", "session", s.ID, "live", id)
	return HandoffResult{Session: id, ExpiresAt: exp}, true
}

// OpenScreen opens the browser's screen for the person, from the tab (design §7.1): their own look at the page, with
// no alert, in watch (W0): the assistant's page tools go on until the person takes control. An open hand-off's screen
// is the one it gives. It closes when the person leaves it (after ScreenGrace without a viewer) or it expires.
func (m *Manager) OpenScreen(ctx context.Context, p store.Person) (string, error) {
	s, _, err := m.running(p)
	if err != nil {
		return "", err
	}
	// No title: the hub's watch strip says what happens.
	l, created, err := m.openLive(ctx, s, KindWatch, "", "")
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !created && l.screen() && l.viewer == nil && !l.done() {
		l.unwatched = m.now().Add(ScreenGrace) // opened again: it waits for this viewer anew
	}
	if l.Kind == KindPerson && !l.done() {
		l.lastInput = m.now() // the person opened it just now: that counts as their input
	}
	return l.Session, nil
}

// take is the viewer v's «Взять управление» on a watch screen: from now on it is the person's own control, exactly as
// a screen they opened (L3, M1, I4); their Done gives it back to watch.
func (m *Manager) take(s *Session, v *viewer) {
	m.mu.Lock()
	l := s.Live
	if l == nil || l.viewer != v || l.done() || l.Kind != KindWatch {
		m.mu.Unlock()
		return
	}
	now := m.now()
	l.Kind, l.lastInput, l.Returned = KindPerson, now, ""
	s.liveEpoch++
	s.LastCall = now
	conn := s.conn
	m.mu.Unlock()
	m.startStream(conn, false) // the worker stops the page ops still running
	sendState(v, "live", "")
	m.log.Info("the person took the screen", "session", s.ID, "live", l.Session)
}

// rewatch is the person's Done on a screen that began in watch: the page goes back to the assistant and the screen
// to watch. The stream stops once, so the worker holds what the person typed into a password field (as at any
// screen's end), and starts again in watch.
func (m *Manager) rewatch(s *Session) {
	m.mu.Lock()
	l := s.Live
	if l == nil || !l.watch || l.done() || l.Kind == KindWatch {
		m.mu.Unlock()
		return
	}
	now := m.now()
	l.Returned, l.Kind, l.Reason = l.Kind, KindWatch, ""
	if l.viewer == nil {
		l.unwatched = now.Add(ScreenGrace)
	}
	s.LastCall = now
	v, conn, id := l.viewer, s.conn, l.Session
	m.mu.Unlock()
	m.cfg.Outbox.Remove(func(it outbox.Item) bool { return it.ID == "browser:handoff:"+id })
	if conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), inputTimeout)
		_, _ = conn.Call(ctx, worker.OpLiveStop, map[string]any{}, inputTimeout)
		cancel()
	}
	if v != nil {
		m.startStream(conn, true)
		sendState(v, "watching", "")
	}
	m.log.Info("the screen is back in watch", "session", s.ID, "live", id)
}

// startStream asks the worker for the live stream; watch keeps the assistant's page ops running, any other start
// stops them (SR3 L3). It gives the frame's size the worker answered, or false.
func (m *Manager) startStream(conn *worker.Conn, watch bool) (int, int, bool) {
	if conn == nil {
		return 0, 0, false
	}
	args := map[string]any{"fps": liveFPS, "quality": liveQuality}
	if watch {
		args["watch"] = true
	}
	ctx, cancel := context.WithTimeout(m.ctx, inputTimeout)
	defer cancel()
	res, err := conn.Call(ctx, worker.OpLiveStart, args, inputTimeout)
	var size struct {
		W int `json:"w"`
		H int `json:"h"`
	}
	if err != nil || json.Unmarshal(res, &size) != nil || size.W <= 0 || size.W > 3840 || size.H <= 0 || size.H > 2160 {
		return 0, 0, false
	}
	return size.W, size.H, true
}

// openLive gives the session's open live session, or opens one of kind at the hub (created).
func (m *Manager) openLive(ctx context.Context, s *Session, kind, reason, title string) (*Live, bool, error) {
	m.mu.Lock()
	if l := s.Live; l != nil && !l.done() {
		m.mu.Unlock()
		return l, false, nil
	}
	if wait := s.opening; wait != nil {
		// Another call is opening the person's live view right now: one at a time (SR1 M3).
		m.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		m.mu.Lock()
		l := s.Live
		open := l != nil && !l.done()
		m.mu.Unlock()
		if open {
			return l, false, nil
		}
		return nil, false, &UnavailableError{Reason: "the hub did not open a live view"}
	}
	opening := make(chan struct{})
	s.opening = opening
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		s.opening = nil
		close(opening)
		m.mu.Unlock()
	}()
	ttl := LiveTTL
	if kind == KindWatch {
		ttl = WatchTTL // the person may watch a long run of the assistant's
	}
	hl, err := m.cfg.Hub.CreateLive(ctx, s.P.Acc, s.P.ID, ttl, title)
	var tm *hubapi.TooManyError
	var un *hubapi.UnavailableError
	switch {
	case errors.As(err, &tm):
		return nil, false, ErrTooManyLive
	case errors.Is(err, hubapi.ErrNoAccess):
		return nil, false, ErrNoAccess
	case errors.As(err, &un):
		return nil, false, &UnavailableError{Reason: un.Reason}
	case err != nil:
		return nil, false, &UnavailableError{Reason: "the hub did not open a live view"}
	}
	now := m.now()
	exp := hl.ExpiresAt
	if exp.IsZero() || exp.After(now.Add(ttl)) {
		exp = now.Add(ttl)
	}
	l := &Live{Session: hl.Session, Kind: kind, State: LiveWaiting, Reason: reason, Since: now, ExpiresAt: exp,
		Path: hl.Path, watch: kind == KindWatch}
	if l.screen() {
		l.unwatched, l.lastInput = now.Add(ScreenGrace), now
	}
	m.mu.Lock()
	s.Live = l
	if l.holds() {
		s.liveEpoch++ // a watch screen leaves the page ops in flight to the assistant
	}
	m.mu.Unlock()
	return l, true, nil
}

// alert asks the hub to push the hand-off's alert to the person, in the language they read the tab in. Its body
// quotes the assistant, marked as theirs (SR2 I1).
func (m *Manager) alert(p store.Person, lang, live, reason string, exp time.Time) {
	now := m.now()
	m.cfg.Outbox.Add(outbox.Item{
		OutboxItem: contract.OutboxItem{ID: "browser:handoff:" + live, Account: p.Acc, Person: p.ID,
			Kind: contract.NotifyAlert, Title: clip(i18n.T(lang, "alert.title"), contract.ItemMaxTitle),
			Body: quoted(lang, reason, contract.ItemMaxBody), Urgent: true,
			ExpiresAt: exp.UTC().Format(time.RFC3339), CreatedAt: now.UTC().Format(time.RFC3339)},
		Live: &outbox.LiveRef{Session: live},
	})
}

// quoted is the assistant's words as the person reads them, «Ваш ассистент говорит: «…»», in at most n characters:
// words too long are cut with an ellipsis inside the quotes, so the attribution and the closing quote always stay.
func quoted(lang, words string, n int) string {
	words = clip(words, max(1, n)) // control characters out, as everywhere
	frame := utf8.RuneCountInString(i18n.T(lang, "alert.body", ""))
	if frame+utf8.RuneCountInString(words) > n {
		words = clip(words, max(1, n-frame))
	}
	return i18n.Said(lang, words)
}

// lang is the language the person last read the tab in (English before that): the alert's and the screen's.
func (m *Manager) lang(p store.Person) string {
	if st, err := m.cfg.Store.State(p); err == nil && i18n.Known(st.Lang) {
		return st.Lang
	}
	return "en"
}

// plain is text for one line the person reads: line and paragraph separators and control characters (C0, DEL, C1,
// so \n too) become spaces, and format characters (bidi controls, zero-width ones) go (SR3 L4: the assistant's words
// could open a paragraph of their own in the alert, far from their attribution).
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case unicode.In(r, unicode.Cc, unicode.Zl, unicode.Zp):
			return ' '
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}

func clip(s string, n int) string {
	s = plain(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// Resolve is the person's "done" (from the viewer or the tab): the session resumes for the assistant and the live
// session ends.
func (m *Manager) Resolve(p store.Person, session string) error {
	m.mu.Lock()
	s := m.sessions[p]
	if s == nil || s.Live == nil || s.Live.done() || session != "" && s.Live.Session != session {
		m.mu.Unlock()
		return ErrLiveUnknown
	}
	watch := s.Live.watch
	m.mu.Unlock()
	if watch {
		m.rewatch(s) // a Done while it watches already does nothing
		return nil
	}
	m.endLive(s, LiveResumed)
	return nil
}

// endLive ends a session's hand-off with state: the viewer is told and closed, the live session deleted at the hub.
func (m *Manager) endLive(s *Session, state string) { m.endLiveIf(s, state, "", nil) }

// endLiveIf is endLive when cond, checked under the same lock, holds (nil: always). A viewer's `ended` carries reason,
// a token the viewers know (docs/CONTRACT.md "Messages"), or none.
func (m *Manager) endLiveIf(s *Session, state, reason string, cond func(*Live) bool) {
	m.mu.Lock()
	l := s.Live
	if l == nil || l.done() || cond != nil && !cond(l) {
		m.mu.Unlock()
		return
	}
	l.State = state
	v := l.viewer
	l.viewer = nil
	conn := s.conn
	s.LastCall = m.now()
	m.mu.Unlock()
	if v != nil {
		sendState(v, map[bool]string{true: "done", false: "ended"}[state == LiveResumed], reason)
		v.close(websocket.StatusNormalClosure, "over")
	}
	if conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), inputTimeout)
		_, _ = conn.Call(ctx, worker.OpLiveStop, map[string]any{}, inputTimeout)
		cancel()
	}
	m.cfg.Outbox.Remove(func(it outbox.Item) bool { return it.ID == "browser:handoff:"+l.Session })
	m.spawn(func() {
		ctx, cancel := context.WithTimeout(m.ctx, time.Minute) // Close ends it: an undeleted live view expires by itself
		defer cancel()
		if err := m.cfg.Hub.DeleteLive(ctx, l.Session); err != nil {
			m.log.Warn("the live session could not be deleted; it expires", "live", l.Session)
		}
	})
	m.log.Info("hand-off over", "session", s.ID, "state", state)
}

// expireLive ends the session's live session id, which ran out of time: only that one. A newer one, opened since the
// expiry was seen, keeps its own time (SR3 I3).
func (m *Manager) expireLive(s *Session, id string) {
	m.endLiveIf(s, LiveEnded, "", func(l *Live) bool { return l.Session == id })
}

// closeUnwatched closes the session's person-opened screen when, at now, nobody has looked at it for ScreenGrace: the
// assistant's page tools go on.
func (m *Manager) closeUnwatched(s *Session, now time.Time) {
	m.endLiveIf(s, LiveClosed, "", func(l *Live) bool {
		return l.screen() && l.viewer == nil && !l.unwatched.IsZero() && now.After(l.unwatched)
	})
}

// ScreenIdle is how long a person-opened screen stays open without the person's input (SR3 I4): a screen forgotten
// on an animated page would hold the assistant's page tools for its whole 15 minutes.
const ScreenIdle = 5 * time.Minute

// closeQuiet closes the session's person-opened screen when, at now, the person has not touched it for ScreenIdle. The
// viewer reads `ended` with reason `idle` (FIXES-j1 decision 2), not the assistant's own end.
func (m *Manager) closeQuiet(s *Session, now time.Time) {
	m.endLiveIf(s, LiveClosed, "idle", func(l *Live) bool {
		return l.Kind == KindPerson && now.Sub(l.lastInput) >= ScreenIdle
	})
}

func sendState(v *viewer, state, reason string) {
	b, _ := json.Marshal(map[string]string{"t": "state", "state": state, "reason": reason})
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	_ = v.ws.Write(ctx, websocket.MessageText, b)
}

// ServeLive is the hub's WebSocket for a viewer of one of the person's live sessions (GET /hub/v1/live/{session},
// scope live, verified before): it sends meta and state, relays frames to the viewer and the viewer's input to the
// worker. A newer viewer replaces the older one.
func (m *Manager) ServeLive(w http.ResponseWriter, r *http.Request) {
	c, ok := contract.ClaimsFromContext(r.Context())
	id := r.PathValue("session")
	if !ok || !hubapi.ValidLiveID(id) {
		writeError(w, http.StatusNotFound, "gone", "no such live session")
		return
	}
	p := store.Person{Acc: c.Account, ID: c.Subject}
	m.mu.Lock()
	s := m.sessions[p]
	if s == nil || s.State != StateRunning || s.Live == nil || s.Live.Session != id || s.Live.done() {
		m.mu.Unlock()
		writeError(w, http.StatusNotFound, "gone", "no such live session")
		return
	}
	m.mu.Unlock()
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	ws.SetReadLimit(viewerText)
	v := &viewer{ws: ws, frames: make(chan []byte, 1), meta: make(chan struct{}, 1), focus: make(chan []byte, 1),
		taps: make(chan []byte, 1), nav: make(chan viewerMsg, 1), closed: make(chan struct{})}
	m.mu.Lock()
	l := s.Live
	if l == nil || l.Session != id || l.done() {
		m.mu.Unlock()
		v.close(websocket.StatusNormalClosure, "over")
		return
	}
	old := l.viewer
	l.viewer, l.State, l.unwatched = v, LiveViewing, time.Time{}
	conn := s.conn
	kind, watch := l.Kind, l.watch
	m.mu.Unlock()
	if old != nil {
		old.close(websocket.StatusNormalClosure, "replaced")
	}
	m.log.Info("live viewer connected", "session", s.ID, "live", id)
	m.spawn(func() { m.keepLive(s, v) })
	// The frame's size comes from the worker's live.start (the page's area of its display, never the browser's own
	// window), and goes to the viewer before the first frame; without a worker it is the display's.
	fw, fh := 1280, 800
	if w, h, ok := m.startStream(conn, kind == KindWatch); ok {
		fw, fh = w, h
	}
	v.w, v.h = fw, fh
	m.sendMeta(s, v)
	switch {
	case kind == KindWatch:
		sendState(v, "watching", "")
	case kind == KindHandoff && watch:
		sendState(v, "live", "handoff")
	default:
		sendState(v, "live", "")
	}
	m.restartNotice(s, v)
	m.spawn(func() { m.writeFrames(v) }) // after the meta: the viewer sizes its frame before the first one
	m.spawn(func() { m.metaLoop(s, v) })
	m.spawn(func() { m.writeSlot(v, v.focus) })
	m.spawn(func() { m.writeSlot(v, v.taps) })
	m.spawn(func() { m.runNavigations(r.Context(), s, v, conn) })
	m.readViewer(r.Context(), s, v, conn)
	m.mu.Lock()
	still := s.Live != nil && s.Live.viewer == v
	if still {
		s.Live.viewer = nil
		if !s.Live.done() {
			s.Live.State = LiveWaiting
			if s.Live.screen() {
				// The person left their own screen: it closes unless they come back within the grace.
				s.Live.unwatched = m.now().Add(ScreenGrace)
			}
		}
	}
	m.mu.Unlock()
	v.close(websocket.StatusNormalClosure, "bye")
	if still && conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), inputTimeout)
		_, _ = conn.Call(ctx, worker.OpLiveStop, map[string]any{}, inputTimeout)
		cancel()
	}
}

// metaGap is the least time between two metas to a viewer: at most 2 a second (SR3 M2).
const metaGap = 500 * time.Millisecond

// sendMeta sends the viewer the frame's size and the page's address and title as they are now. Title and address
// are capped at intake; without HTML escaping their JSON stays within the hub's 8 KiB text limit (SR1 M2).
func (m *Manager) sendMeta(s *Session, v *viewer) {
	m.mu.Lock()
	url, title := s.URL, s.Title
	m.mu.Unlock()
	var meta bytes.Buffer
	enc := json.NewEncoder(&meta)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"t": "meta", "w": v.w, "h": v.h, "title": untrusted.Title(title),
		"url": untrusted.URL(url)})
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	_ = v.ws.Write(ctx, websocket.MessageText, bytes.TrimSpace(meta.Bytes()))
}

// metaLoop sends the viewer a fresh meta whenever the page's address or title changes (notePage), at most every
// metaGap: the browser's own address bar is hidden, so the viewer's bar is the one the person trusts (SR3 M2).
func (m *Manager) metaLoop(s *Session, v *viewer) {
	last := time.Now()
	for {
		select {
		case <-v.closed:
			return
		case <-v.meta:
		}
		if wait := metaGap - time.Since(last); wait > 0 {
			select {
			case <-v.closed:
				return
			case <-time.After(wait):
			}
		}
		m.sendMeta(s, v)
		last = time.Now()
	}
}

// The values a focus report may name (JK): the field's kind, its inputmode and its enterkeyhint.
var (
	focusKinds  = []string{"text", "email", "password", "number", "tel", "url", "search", "textarea", "other"}
	focusModes  = []string{"none", "text", "decimal", "numeric", "tel", "search", "email", "url"}
	focusEnters = []string{"enter", "done", "go", "next", "previous", "search", "send"}
)

// focusMsg is the viewer's `focus` message for the worker's focus event: its own fields only, each checked; false for
// a malformed one. `{"t":"focus","editable":false}` when no field has the focus.
func focusMsg(f worker.Focus) ([]byte, bool) {
	msg := map[string]any{"t": "focus", "editable": f.Editable}
	if f.Editable {
		if !slices.Contains(focusKinds, f.Kind) || f.Mode != "" && !slices.Contains(focusModes, f.Mode) ||
			f.Enter != "" && !slices.Contains(focusEnters, f.Enter) || !unit(f.X) || !unit(f.Y) || !unit(f.W) ||
			!unit(f.H) {
			return nil, false
		}
		msg["kind"], msg["otp"], msg["x"], msg["y"], msg["w"], msg["h"] = f.Kind, f.OTP, *f.X, *f.Y, *f.W, *f.H
		if f.Mode != "" {
			msg["mode"] = f.Mode
		}
		if f.Enter != "" {
			msg["enter"] = f.Enter
		}
	}
	b, err := json.Marshal(msg)
	return b, err == nil
}

// relayFocus tells the person's viewer which kind of field has the focus and where (JK), so their phone raises the
// matching keyboard: while they control the screen, never while they watch. A newer report replaces one not sent yet.
func (m *Manager) relayFocus(s *Session, f worker.Focus) {
	msg, ok := focusMsg(f)
	if !ok {
		return
	}
	m.mu.Lock()
	var v *viewer
	if l := s.Live; l != nil && !l.done() && l.Kind != KindWatch {
		v = l.viewer
	}
	m.mu.Unlock()
	if v != nil {
		offerLatest(v.focus, msg)
	}
}

// writeSlot writes the text messages of one of v's one-slot channels (focus, taps) as they come, until v closes.
func (m *Manager) writeSlot(v *viewer, ch chan []byte) {
	for {
		select {
		case <-v.closed:
			return
		case b := <-ch:
			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			_ = v.ws.Write(ctx, websocket.MessageText, b)
			cancel()
		}
	}
}

func (m *Manager) writeFrames(v *viewer) {
	for {
		select {
		case <-v.closed:
			return
		case f := <-v.frames:
			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			err := v.ws.Write(ctx, websocket.MessageBinary, f)
			cancel()
			if err != nil {
				v.close(websocket.StatusGoingAway, "write failed")
				return
			}
			v.mu.Lock()
			v.wrote = time.Now()
			v.mu.Unlock()
		}
	}
}

// onFrame relays a live frame of the worker to the viewer, when one looks and the limits allow; else it is dropped.
func (m *Manager) onFrame(s *Session, jpeg []byte) {
	m.mu.Lock()
	var v *viewer
	if s.Live != nil {
		v = s.Live.viewer
	}
	m.mu.Unlock()
	if v == nil || !v.admit(m.now(), len(jpeg)+1) {
		return
	}
	f := make([]byte, 1+len(jpeg))
	f[0] = 0x01
	copy(f[1:], jpeg)
	v.mu.Lock()
	v.latest = f
	v.mu.Unlock()
	offerLatest(v.frames, f)
}

// offerLatest puts f in the one-frame slot ch, replacing a frame the writer has not taken yet: a slow viewer gets
// the latest screen, never an older one in its place (SR3 I1; the worker sends a still screen only once).
func offerLatest[T any](ch chan T, f T) {
	for {
		select {
		case ch <- f:
			return
		default:
		}
		select {
		case <-ch: // the older frame goes
		default:
		}
	}
}

// The live messages of the person's address bar, «Вставить» and the agent's ripple (LIVE-SPEC; the hub's
// contract names them LiveMsgPaste, LiveMsgNavigate, LiveMsgReload, LiveMsgTap, LiveMsgNotice), with the notice codes
// viewers know (LiveNotice…) and the paste's limit (LivePasteMax). A viewer sends a paste in parts of at most
// LivePastePartBytes (6000) bytes; any part within the read limit (viewerText) is taken.
const (
	liveMsgPaste    = "paste"
	liveMsgNavigate = "navigate"
	liveMsgReload   = "reload"
	liveMsgTap      = "tap"
	liveMsgNotice   = "notice"

	liveTapByAgent = "agent"

	noticeAddressRefused = "address_refused"
	noticeNothingFocused = "nothing_focused"
	noticePastePartial   = "paste_partial"
	noticePasteDone      = "paste_done"
	// noticeNavigateFailed: a navigate the page did not load (no refusal); viewers that do not know it ignore it.
	noticeNavigateFailed = "navigate_failed"

	// livePasteMax is the most characters of one paste that go in, over all its parts.
	livePasteMax = 20000
	// livePasteMaxParts bounds a paste's parts: livePasteMax characters of 4 bytes each, in parts made smaller by
	// JSON's escapes, fit well within it.
	livePasteMaxParts = 64
)

// viewerMsg is one message of the viewer (P3: pointer, wheel, key, text, done, hello; paste, navigate, reload).
type viewerMsg struct {
	T      string   `json:"t"`
	Phase  string   `json:"phase"`
	X      *float64 `json:"x"`
	Y      *float64 `json:"y"`
	Button string   `json:"button"`
	DX     float64  `json:"dx"`
	DY     float64  `json:"dy"`
	Key    string   `json:"key"`
	Code   string   `json:"code"`
	Mods   []string `json:"mods"`
	Text   string   `json:"text"`
	URL    string   `json:"url"`
	Part   int      `json:"part"`
	Parts  int      `json:"parts"`
}

// pasting is the person's paste under way in one viewer, part by part as it comes.
type pasting struct {
	next     int  // the part expected next; 0 with no paste under way
	parts    int  // the paste's parts
	skip     bool // nothing editable had the focus at its first part: the other parts are ignored
	runes    int  // characters passed to the worker, within livePasteMax
	sent     int  // characters the person pasted, as a field keeps them
	inserted int  // characters the fields gained
	dead     bool // a broken paste was told: its later parts (of parts, after last) are ignored
	last     int
}

// readViewer turns the viewer's messages into the worker's input ops, in order. Text the person types (a code, a
// password on a site) goes to the worker and nowhere else: it is never logged.
func (m *Manager) readViewer(ctx context.Context, s *Session, v *viewer, conn *worker.Conn) {
	var paste pasting
	for {
		typ, data, err := v.ws.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg viewerMsg
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		op, args, ok := inputOp(msg)
		action := msg.T == liveMsgPaste || msg.T == liveMsgNavigate || msg.T == liveMsgReload
		switch {
		case msg.T == "done":
			_ = m.Resolve(s.P, "")
			if !m.attached(s, v) {
				return
			}
			continue
		case msg.T == "take":
			m.take(s, v)
			continue
		case !ok && !action || conn == nil:
			continue
		}
		m.mu.Lock()
		if s.Live != nil && s.Live.Kind == KindWatch {
			m.mu.Unlock()
			continue // the person only watches: nothing of theirs reaches the page
		}
		s.LastCall = m.now()
		if s.Live != nil && s.Live.viewer == v {
			s.Live.lastInput = s.LastCall
		}
		m.mu.Unlock()
		if action {
			m.liveAction(ctx, s, v, conn, msg, &paste)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, inputTimeout)
		// The person's input is a page op too: it waits behind a Vault fill (SR2 H1), and is dropped after inputTimeout.
		if s.gate.acquire(cctx, false) == nil {
			_, _ = conn.Call(cctx, op, args, inputTimeout)
			s.gate.release(false)
		}
		cancel()
		clear(args)
	}
}

// liveAction runs the person's paste (in order with their other input, behind a Vault fill as it is; its text, like
// typed text, is never logged), and hands a navigate or reload to runNavigations, off the read loop.
func (m *Manager) liveAction(ctx context.Context, s *Session, v *viewer, conn *worker.Conn, msg viewerMsg, p *pasting) {
	if msg.T != liveMsgPaste {
		offerLatest(v.nav, msg) // a newer one replaces one not started yet
		return
	}
	m.livePaste(v, msg, p, func(op string, args map[string]any, timeout time.Duration) (json.RawMessage, error) {
		return gatedCall(ctx, s, conn, op, args, timeout)
	})
}

// gatedCall is one of the person's page actions at the worker: behind a Vault fill (the session's gate), within
// timeout.
func gatedCall(ctx context.Context, s *Session, conn *worker.Conn, op string, args map[string]any,
	timeout time.Duration) (json.RawMessage, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s.gate.acquire(cctx, false); err != nil {
		return nil, err
	}
	defer s.gate.release(false)
	return conn.Call(cctx, op, args, timeout)
}

// runNavigations runs the person's navigate and reload of viewer v one at a time, while v is attached: a page that
// hangs holds neither their other input nor the agent's taps, and the newest one waiting replaces the others. A
// refusal answers address_refused, any other failure of a navigate navigate_failed.
func (m *Manager) runNavigations(ctx context.Context, s *Session, v *viewer, conn *worker.Conn) {
	for {
		var msg viewerMsg
		select {
		case <-v.closed:
			return
		case <-ctx.Done():
			return
		case msg = <-v.nav:
		}
		if msg.T == liveMsgReload {
			if res, err := gatedCall(ctx, s, conn, worker.OpReload, map[string]any{}, worker.Timeout(worker.OpReload)); err == nil {
				m.notePage(s, res)
			}
			continue
		}
		u, ok := "", false
		if m.cfg.Address != nil {
			u, ok = m.cfg.Address(msg.URL)
		}
		if !ok {
			sendNotice(v, noticeAddressRefused, 0, 0)
			continue
		}
		res, err := gatedCall(ctx, s, conn, worker.OpNavigate, map[string]any{"url": u}, worker.Timeout(worker.OpNavigate))
		var we *worker.Error
		switch {
		case err == nil:
			m.notePage(s, res)
		case errors.As(err, &we) && (we.Code == "address_refused" || we.Code == "bad_url"):
			sendNotice(v, noticeAddressRefused, 0, 0)
		case ctx.Err() == nil:
			sendNotice(v, noticeNavigateFailed, 0, 0)
		}
	}
}

// livePaste passes one part of the person's paste to the worker, which inserts it at once at the caret, and after
// the last part tells the viewer how much went in. Parts come in order (WebSocket order); characters past
// livePasteMax are dropped (and counted as not inserted). A part may still go missing (the hub drops input past its
// rate): a break in the sequence ends the paste with paste_partial, the counts so far, never in silence; the rest of
// that paste is then ignored.
func (m *Manager) livePaste(v *viewer, msg viewerMsg, p *pasting,
	call func(string, map[string]any, time.Duration) (json.RawMessage, error)) {
	part, parts := msg.Part, msg.Parts
	if part == 0 && parts == 0 {
		part, parts = 1, 1
	}
	valid := parts >= 1 && parts <= livePasteMaxParts && part >= 1 && part <= parts && utf8.ValidString(msg.Text)
	if valid && part == 1 {
		if p.next > 0 && !p.skip && p.sent > 0 {
			sendNotice(v, noticePastePartial, p.inserted, p.sent) // the paste before lost its last parts
		}
		*p = pasting{next: 1, parts: parts}
	}
	if !valid || p.next != part || p.parts != parts {
		if !valid && p.next == 0 {
			return // a bad message with no paste under way
		}
		if valid && p.dead && parts == p.parts && part > p.last {
			p.last = part // a later part of the paste already told as broken
			return
		}
		lost := 0
		if valid {
			lost = utf8.RuneCountInString(msg.Text)
		}
		switch {
		case p.next > 0 && !p.skip:
			sendNotice(v, noticePastePartial, p.inserted, p.sent+lost)
		case p.next == 0 && valid:
			sendNotice(v, noticePastePartial, 0, lost) // its first part never came
		}
		*p = pasting{dead: true, parts: parts, last: part}
		return
	}
	p.next++
	if !p.skip {
		text := msg.Text
		n := utf8.RuneCountInString(text)
		if room := livePasteMax - p.runes; n > room {
			text = string([]rune(text)[:room])
		}
		kept := utf8.RuneCountInString(text)
		p.runes += kept
		p.sent += n - kept // past the cap: sent, never inserted
		if text != "" {
			var r worker.Pasted
			raw, err := call(worker.OpInputPaste, map[string]any{"text": text}, worker.Timeout(worker.OpInputPaste))
			if err != nil || json.Unmarshal(raw, &r) != nil {
				r = worker.Pasted{Focused: true, Sent: kept}
			}
			if part == 1 && !r.Focused {
				p.skip = true
				sendNotice(v, noticeNothingFocused, 0, 0)
			}
			p.sent += r.Sent
			p.inserted += min(max(r.Inserted, 0), r.Sent)
		}
	}
	if part < parts {
		return
	}
	switch {
	case p.skip || p.sent == 0:
	case p.inserted < p.sent:
		sendNotice(v, noticePastePartial, p.inserted, p.sent)
	default:
		sendNotice(v, noticePasteDone, p.inserted, p.sent)
	}
	*p = pasting{}
}

// liveNotice is a calm result line for the viewer (the contract's LiveNotice).
type liveNotice struct {
	T    string `json:"t"`
	Code string `json:"code"`
	N    int    `json:"n,omitempty"`
	Of   int    `json:"of,omitempty"`
}

func sendNotice(v *viewer, code string, n, of int) {
	b, _ := json.Marshal(liveNotice{T: liveMsgNotice, Code: code, N: n, Of: of})
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	_ = v.ws.Write(ctx, websocket.MessageText, b)
}

// relayTap tells the viewer of the session's live screen, watching or in control, where the agent clicked (x and y
// of the frame, 0..1), for its ripple.
// It never blocks the worker's read loop: the tap waits in a one-slot channel for writeSlot, a newer one replacing it.
func (m *Manager) relayTap(s *Session, x, y float64) {
	m.mu.Lock()
	var v *viewer
	if l := s.Live; l != nil && !l.done() {
		v = l.viewer
	}
	m.mu.Unlock()
	if v == nil {
		return
	}
	b, _ := json.Marshal(map[string]any{"t": liveMsgTap, "x": x, "y": y, "by": liveTapByAgent})
	offerLatest(v.taps, b)
}

// attached reports whether v is still the viewer of s's open live session (a Done that gave it back to watch).
func (m *Manager) attached(s *Session, v *viewer) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return s.Live != nil && s.Live.viewer == v && !s.Live.done()
}

func unit(p *float64) bool { return p != nil && *p >= 0 && *p <= 1 }

var mods = []string{"shift", "ctrl", "alt", "meta"}

// inputOp maps a viewer message to a worker input op (design §2: input.pointer, input.wheel, input.key,
// input.text, with the viewer's fields; open in the design, main passes them as the viewer sent them).
func inputOp(msg viewerMsg) (string, map[string]any, bool) {
	switch msg.T {
	case "pointer":
		if !unit(msg.X) || !unit(msg.Y) || !slices.Contains([]string{"down", "move", "up"}, msg.Phase) {
			return "", nil, false
		}
		button := msg.Button
		if button == "" {
			button = "left"
		}
		if button != "left" && button != "right" {
			return "", nil, false
		}
		return worker.OpInputPointer, map[string]any{"phase": msg.Phase, "x": *msg.X, "y": *msg.Y, "button": button}, true
	case "wheel":
		if !unit(msg.X) || !unit(msg.Y) || msg.DX < -10000 || msg.DX > 10000 || msg.DY < -10000 || msg.DY > 10000 {
			return "", nil, false
		}
		return worker.OpInputWheel, map[string]any{"x": *msg.X, "y": *msg.Y, "dx": msg.DX, "dy": msg.DY}, true
	case "key":
		if msg.Phase != "down" && msg.Phase != "up" || msg.Key == "" || len(msg.Key) > 32 || len(msg.Code) > 32 {
			return "", nil, false
		}
		ms := []string{}
		for _, x := range msg.Mods {
			if !slices.Contains(mods, x) {
				return "", nil, false
			}
			if !slices.Contains(ms, x) {
				ms = append(ms, x)
			}
		}
		return worker.OpInputKey, map[string]any{"phase": msg.Phase, "key": msg.Key, "code": msg.Code, "mods": ms}, true
	case "text":
		if msg.Text == "" || len(msg.Text) > textMax || !utf8.ValidString(msg.Text) {
			return "", nil, false
		}
		return worker.OpInputText, map[string]any{"text": msg.Text}, true
	}
	return "", nil, false
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "message": msg})
}

// liveKeepalive is how often main tells the worker that a viewer still watches its stream: the worker ends a
// stream nobody keeps alive (SR2 N-L2), so one left running never blocks the session's Vault fills.
const liveKeepalive = 10 * time.Second

// frameKeeps is how many keep-alives a watched still page goes without a frame: then its latest frame goes again, so
// the hub's idle rule (120 s without a frame or input) never closes a screen someone watches (W0; 40 s by default).
const frameKeeps = 4

// keepLive sends live.keepalive while the viewer v is attached, and while it watches, the latest frame again when
// none went out for frameKeeps keep-alives.
func (m *Manager) keepLive(s *Session, v *viewer) {
	t := time.NewTicker(m.cfg.LiveKeepalive)
	defer t.Stop()
	for {
		select {
		case <-v.closed:
			return
		case <-m.ctx.Done():
			return
		case <-t.C:
		}
		m.mu.Lock()
		conn := s.conn
		watching := s.Live != nil && s.Live.viewer == v && s.Live.Kind == KindWatch
		m.mu.Unlock()
		if watching {
			v.mu.Lock()
			f := v.latest
			stale := f != nil && time.Since(v.wrote) >= frameKeeps*m.cfg.LiveKeepalive
			v.mu.Unlock()
			if stale {
				offerLatest(v.frames, f)
			}
		}
		if conn != nil {
			ctx, cancel := context.WithTimeout(m.ctx, inputTimeout)
			res, err := conn.Call(ctx, worker.OpLiveKeepalive, map[string]any{}, inputTimeout)
			cancel()
			var a struct {
				Running *bool `json:"running"`
			}
			if err == nil && json.Unmarshal(res, &a) == nil && a.Running != nil && !*a.Running {
				// The stream ended (a browser restart, a lost start) while the viewer still watches: start it again.
				m.startStream(conn, watching)
			}
		}
	}
}

// stopUnwatchedLive ends the worker's stream after it dialed in again with no viewer attached: a live.stop sent
// while the link was down never arrived (SR2 N-L2).
func (m *Manager) stopUnwatchedLive(s *Session, conn *worker.Conn) {
	m.mu.Lock()
	watched := s.Live != nil && s.Live.viewer != nil
	m.mu.Unlock()
	if watched {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, inputTimeout)
	defer cancel()
	_, _ = conn.Call(ctx, worker.OpLiveStop, map[string]any{}, inputTimeout)
}

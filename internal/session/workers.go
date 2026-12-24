package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/devXpro/browser/internal/hubapi"
	"github.com/devXpro/browser/internal/origin"
	"github.com/devXpro/browser/internal/receiver"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/untrusted"
	"github.com/devXpro/browser/internal/worker"
)

// PathWorkerConnect is where a worker dials main (design §2).
const PathWorkerConnect = "/worker/connect"

// ReconnectGrace is how long a running session waits for its worker to dial in again after the link dropped (the
// worker reconnects by itself) before it counts as crashed.
const ReconnectGrace = 10 * time.Second

// maxEarlyDials is how many worker dials may wait at once for a create in flight to name their worker.
const maxEarlyDials = 8

// ServeWorker is GET /worker/connect: a worker the module asked the hub for dials in with
// "Authorization: Bearer <token>" and "X-Worker-Id: <id>". Anything that does not name a worker this module created,
// with its token, is refused with 401 before the upgrade; so is a worker that is connected already. A running
// session's worker whose link dropped may dial in again within ReconnectGrace.
func (m *Manager) ServeWorker(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get("X-Worker-Id")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !hubapi.ValidWorkerID(id) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s := m.awaitWorker(r.Context(), id)
	m.mu.Lock()
	valid := s != nil && s.conn == nil && (s.State == StateStarting || s.State == StateRunning && s.dropped) &&
		s.checkToken(token)
	m.mu.Unlock()
	if !valid {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	conn := worker.New(ws, m.log)
	conn.SpoolDir = m.cfg.Store.SpoolDir()
	conn.OnEvent = func(e worker.Event) { m.onEvent(s, e) }
	conn.OnFrame = func(b []byte) { m.onFrame(s, b) }
	m.mu.Lock()
	if s.conn != nil || s.State != StateStarting && (s.State != StateRunning || !s.dropped) {
		m.mu.Unlock()
		_ = ws.Close(websocket.StatusPolicyViolation, "not expected")
		return
	}
	again := s.dropped
	s.conn, s.dropped = conn, false
	m.mu.Unlock()
	if again {
		m.log.Info("worker connected again", "session", s.ID, "worker", id)
		m.spawn(func() { m.stopUnwatchedLive(s, conn) })
	} else {
		m.log.Info("worker connected", "session", s.ID, "worker", id)
	}
	err = conn.Run(m.ctx)
	m.onDisconnect(s, conn, err)
}

// WorkerWait is how long a worker's dial may wait for the hub's answer that names it: the hub answers once the
// container started, so a fast worker can dial before that answer reached main.
const WorkerWait = 15 * time.Second

// awaitWorker gives the session of worker id, waiting up to WorkerWait for the hub's answer to arrive.
func (m *Manager) awaitWorker(ctx context.Context, id string) *Session {
	// A dial nobody can be waiting for is answered at once, and only maxEarlyDials wait at a time (SR1 M4): the door
	// is open to the module network before any token is checked.
	m.mu.Lock()
	s := m.byWorker[id]
	inFlight := len(m.creating) > 0 || m.trying
	if s != nil || !inFlight || m.early >= maxEarlyDials {
		m.mu.Unlock()
		return s
	}
	m.early++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.early--
		m.mu.Unlock()
	}()
	deadline := time.NewTimer(m.cfg.WorkerWait)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		m.mu.Lock()
		s := m.byWorker[id]
		m.mu.Unlock()
		if s != nil {
			return s
		}
		select {
		case <-ctx.Done():
			return nil
		case <-deadline.C:
			return nil
		case <-m.ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func (m *Manager) onDisconnect(s *Session, conn *worker.Conn, _ error) {
	m.mu.Lock()
	expected := s.State == StateStopping || s.conn != conn
	running := s.State == StateRunning
	if !expected && running {
		// The worker reconnects by itself after a dropped link: give it a moment before calling it a crash.
		s.conn, s.dropped = nil, true
	}
	m.mu.Unlock()
	if expected {
		return
	}
	if running {
		m.log.Warn("the worker's link dropped; waiting for it to come back", "session", s.ID)
		m.spawn(func() {
			t := time.NewTimer(m.cfg.ReconnectGrace)
			defer t.Stop()
			select {
			case <-t.C:
			case <-s.stopped:
				return
			case <-m.ctx.Done():
				return
			}
			m.mu.Lock()
			lost := s.dropped && s.conn == nil
			if lost {
				s.err = "the browser crashed"
			}
			m.mu.Unlock()
			if lost {
				m.log.Warn("the worker did not come back: the session ends; the last saved profile stays", "session", s.ID)
				m.goStop(s, EndCrashed, false, StopWait)
			}
		})
		return
	}
	m.log.Warn("the worker went away: the session ends; the last saved profile stays", "session", s.ID)
	m.mu.Lock()
	s.err = "the browser crashed"
	m.mu.Unlock()
	m.goStop(s, EndCrashed, false, StopWait)
}

func (m *Manager) onEvent(s *Session, e worker.Event) {
	switch e.Name {
	case worker.EventReady:
		m.mu.Lock()
		if !s.ready {
			s.ready = true
			close(s.connected)
		}
		m.mu.Unlock()
	case worker.EventPageChanged:
		var pc worker.PageChanged
		if e.Decode(&pc) == nil {
			m.notePage(s, mustJSON(pc))
		}
	case worker.EventFocus:
		var f worker.Focus
		if e.Decode(&f) == nil {
			m.relayFocus(s, f)
		}
	case worker.EventDialog:
		var d struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Default string `json:"default"`
		}
		if e.Decode(&d) == nil {
			m.mu.Lock()
			s.Dialog = &Dialog{Type: untrusted.Title(d.Type), Message: untrusted.Dialog(d.Message),
				Default: untrusted.Dialog(d.Default)}
			m.mu.Unlock()
		}
	case worker.EventDownDone:
		var d worker.Download
		if e.Decode(&d) == nil && d.Key() != "" && d.State != "failed" {
			m.spawn(func() {
				ctx, cancel := context.WithTimeout(m.ctx, worker.StreamTimeout)
				defer cancel()
				m.pull(ctx, s, d)
			})
		}
	case worker.EventCrashed:
		m.mu.Lock()
		s.err = "the browser crashed"
		m.mu.Unlock()
		m.log.Warn("the worker says its browser crashed", "session", s.ID)
		m.goStop(s, EndCrashed, false, StopWait)
	case worker.EventStopped:
		// The worker closed the browser cleanly (its memory restarts ran out): saved like a release (R4-I2), unlike a
		// crash, which keeps the last saved profile.
		var r struct {
			Reason string `json:"reason"`
		}
		_ = e.Decode(&r)
		end := EndMemory
		if r.Reason != "memory" {
			end = EndReleased
		}
		m.log.Warn("the worker stopped its browser", "session", s.ID, "reason", safeReason(r.Reason))
		m.goStop(s, end, true, ReleaseWait)
	case worker.EventRestarted:
		var r struct {
			Reason string   `json:"reason"`
			Lost   []string `json:"not_reopened"` // tabs it could not reopen: page addresses
			Tabs   int      `json:"tabs"`
		}
		if e.Decode(&r) == nil {
			m.noteRestart(s, r.Reason, r.Tabs, r.Lost)
		}
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// notePage keeps the page's URL and title from a result or an event that names them, and the site it is on.
func (m *Manager) notePage(s *Session, raw json.RawMessage) {
	var pc worker.PageChanged
	if len(raw) == 0 || json.Unmarshal(raw, &pc) != nil || pc.URL == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	url, title := untrusted.URL(pc.URL), untrusted.Title(pc.Title) // capped at intake (SR1 M2)
	if (url != s.URL || title != s.Title) && s.Live != nil && s.Live.viewer != nil {
		select { // the viewer's address bar follows the page (SR3 M2)
		case s.Live.viewer.meta <- struct{}{}:
		default: // one is due already
		}
	}
	s.URL, s.Title = url, title
	if s.Incognito {
		return
	}
	if o := origin.Of(pc.URL); o != "" {
		if d := origin.Registrable(o); d != "" {
			s.sites[d] = m.now()
		}
	}
}

// flushSites forgets the sites the session visited. They only date the sites a save found data of (profileSites);
// one with no save, or none of its data saved, never becomes a site of the profile («Сайты» is no history).
func (m *Manager) flushSites(s *Session) {
	m.mu.Lock()
	s.sites = map[string]time.Time{}
	m.mu.Unlock()
}

// pull moves one finished download into the person's files, once.
func (m *Manager) pull(ctx context.Context, s *Session, d worker.Download) {
	key := d.Key()
	m.mu.Lock()
	conn := s.conn
	// Pulls in flight count against the cap too (SR1 L15).
	if _, done := s.pulled[key]; done || s.pulling[key] || conn == nil || len(s.pulled)+len(s.pulling) >= maxDownloads {
		m.mu.Unlock()
		return
	}
	s.pulling[key] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(s.pulling, key)
		m.mu.Unlock()
	}()
	// One download at a time per session, the stop's pulls included (SR1 H3).
	s.pullOne.Lock()
	defer s.pullOne.Unlock()
	st, err := conn.Fetch(ctx, worker.OpDownloadsGet, map[string]json.RawMessage{"id": d.ID}, worker.KindFile, 0,
		m.cfg.Store.FileMax()+1)
	if err != nil {
		return
	}
	f, perr := m.cfg.Store.PutFile(s.P, d.Name, d.Mime, st)
	_ = st.Close()
	_, rerr := st.Result()
	switch {
	case errors.Is(perr, store.ErrTooLarge):
		m.note(s, NoteTooLarge)
	case errors.Is(perr, store.ErrQuota):
		m.note(s, NoteQuota)
		m.storageAlert(s.P, false)
	case errors.Is(perr, store.ErrDiskFull):
		m.note(s, NoteDiskFull)
		m.storageAlert(s.P, false)
	case errors.Is(perr, store.ErrTooMany):
		m.note(s, NoteTooMany)
	case perr != nil || rerr != nil:
		if perr == nil {
			_ = m.cfg.Store.DeleteFile(s.P, f.ID) // the stream did not match its hash: the file is not the download
		}
		m.log.Warn("a download could not be kept", "session", s.ID)
	default:
		m.mu.Lock()
		s.pulled[key] = f.ID
		m.mu.Unlock()
		m.log.Info("download kept", "session", s.ID, "file", f.ID, "size", f.Size)
	}
}

// Notes of downloads that were not kept.
const (
	NoteTooLarge = "A download was larger than 100 MB and was not kept."
	NoteQuota    = "A download did not fit in your files (1 GB). Delete files to make room."
	NoteDiskFull = "A download was not kept: your family's storage in the browser is full."
	NoteTooMany  = "You keep too many files: delete some to keep new downloads."
)

func (m *Manager) note(s *Session, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Contains(s.Notes, text) {
		s.Notes = append(s.Notes, text)
	}
}

// pullFinished pulls every finished download not pulled yet (at the stop).
func (m *Manager) pullFinished(ctx context.Context, s *Session, conn *worker.Conn) {
	raw, err := conn.Call(ctx, worker.OpDownloadsList, map[string]any{}, 0)
	if err != nil {
		return
	}
	for _, d := range parseDownloads(raw) {
		if d.State == "" || d.State == "done" || d.State == "finished" || d.State == "completed" {
			m.pull(ctx, s, d)
		}
	}
}

// parseDownloads reads downloads.list's answer: {"downloads": [...]}, {"items": [...]} or a bare array.
func parseDownloads(raw json.RawMessage) []worker.Download {
	var list []worker.Download
	if json.Unmarshal(raw, &list) == nil {
		return list
	}
	var b struct {
		Downloads []worker.Download `json:"downloads"`
		Items     []worker.Download `json:"items"`
	}
	if json.Unmarshal(raw, &b) != nil {
		return nil
	}
	return append(b.Downloads, b.Items...)
}

// Tab is one tab as tabs.list gives it (open in the design: index, url, title, active).
type Tab struct {
	Index  int    `json:"index"`
	URL    string `json:"url"`
	Title  string `json:"title"`
	Active bool   `json:"active"`
}

// parseTabs reads tabs.list's answer: {"tabs": [...], "active"?: n} or a bare array.
func parseTabs(raw json.RawMessage) []Tab {
	var tabs []Tab
	if json.Unmarshal(raw, &tabs) == nil {
		return tabs
	}
	var b struct {
		Tabs   []Tab `json:"tabs"`
		Active *int  `json:"active"`
	}
	if json.Unmarshal(raw, &b) != nil {
		return nil
	}
	if b.Active != nil {
		for i := range b.Tabs {
			b.Tabs[i].Active = b.Tabs[i].Index == *b.Active
		}
	}
	return b.Tabs
}

func activeTab(tabs []Tab) (Tab, bool) {
	for _, t := range tabs {
		if t.Active {
			return t, true
		}
	}
	if len(tabs) == 1 {
		return tabs[0], true
	}
	return Tab{}, false
}

// Fill is the receiver's fill (receiver.Filler): a login the person approved, into their own running session the
// target names, on the active tab when it still is the one browser_login bound and is on one of the login's origins.
// The worker checks the top-level origin again at the moment of filling (vault.fill), clears the fields after, and
// never echoes a value.
func (m *Manager) Fill(ctx context.Context, p store.Person, req receiver.FillRequest) receiver.FillResult {
	m.mu.Lock()
	s := m.sessions[p]
	var conn *worker.Conn
	if s != nil && s.State == StateRunning && s.ID == req.Session {
		conn = s.conn
	}
	m.mu.Unlock()
	if conn == nil {
		return receiver.FillResult{Outcome: "target_gone", Detail: "no_session"}
	}
	// The session is the fill's alone, from the check of the tab to the worker's answer (SR2 H1): every other page op
	// waits behind it, so nothing moves the page or the focus while the login is typed.
	// Its wait is bounded on its own (the deadline minus Within), and ends when the session begins to stop; its own
	// time starts once it has the session (SR2 N-I7).
	gctx, cancel := context.WithTimeout(ctx, max(0, time.Until(req.Deadline)-req.Within))
	defer cancel()
	defer context.AfterFunc(s.end, cancel)()
	if err := s.gate.acquire(gctx, true); err != nil {
		return receiver.FillResult{Outcome: "timeout", Detail: "session_busy"}
	}
	defer s.gate.release(true)
	if m.handedOver(s) {
		// The person acts in the live view: their clicks could move the focus while the login is typed.
		return receiver.FillResult{Outcome: "backend_unavailable", Detail: "handoff_open"}
	}
	raw, err := conn.Call(ctx, worker.OpTabsList, map[string]any{}, 0)
	if err != nil {
		return receiver.FillResult{Outcome: "backend_unavailable", Detail: "tabs"}
	}
	tab, ok := activeTab(parseTabs(raw))
	if !ok || strconv.Itoa(tab.Index) != req.Tab {
		return receiver.FillResult{Outcome: "target_gone", Detail: "tab_changed"}
	}
	o := origin.Of(tab.URL)
	if o == "" || !slices.Contains(req.Origins, o) {
		return receiver.FillResult{Outcome: "wrong_site", Detail: "tab_origin"}
	}
	timeout := min(time.Until(req.Deadline), req.Within)
	if req.Within <= 0 {
		timeout = time.Until(req.Deadline)
	}
	if timeout <= 0 {
		return receiver.FillResult{Outcome: "timeout", Detail: "deadline"}
	}
	// The values go into the frame as bytes, never a Go string, and the frame is zeroed once sent (SR1 L16).
	res, err := conn.CallSecret(ctx, worker.OpVaultFill, []worker.Field{{Name: "origin", Value: []byte(o)},
		{Name: "username", Value: req.Login}, {Name: "password", Value: req.Password}}, timeout)
	out := fillOutcome(res, err)
	m.mu.Lock()
	s.LastLogin = &Login{Origin: o, Outcome: out.Outcome, At: m.now()}
	s.LastCall = m.now()
	m.mu.Unlock()
	return out
}

// fillOutcome maps vault.fill's answer to vault's outcomes (vault docs/PROTOCOL.md §9.7). The design leaves the
// answer open; the worker branch answers {"filled": ["username", "password"], "submitted": true, "second_step"?}
// and refuses with origin_mismatch, frame_origin_mismatch, no_fields or stale_ref. A worker that answers a vault
// outcome itself ({"outcome", "detail"}) is taken at its word.
func fillOutcome(res json.RawMessage, err error) receiver.FillResult {
	var we *worker.Error
	switch {
	case errors.As(err, &we):
		switch we.Code {
		case "origin_mismatch", "wrong_origin", "wrong_site":
			return receiver.FillResult{Outcome: "wrong_site", Detail: "page_origin"}
		case "frame_origin_mismatch":
			return receiver.FillResult{Outcome: "wrong_site", Detail: "frame_origin"}
		case "no_fields", "no_login_form", "not_found", "stale_ref":
			return receiver.FillResult{Outcome: "no_login_form", Detail: "no_fields"}
		case "timeout":
			return receiver.FillResult{Outcome: "timeout", Detail: "worker"}
		}
		return receiver.FillResult{Outcome: "backend_unavailable", Detail: "worker"}
	case errors.Is(err, worker.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return receiver.FillResult{Outcome: "timeout", Detail: "deadline"}
	case err != nil:
		return receiver.FillResult{Outcome: "backend_unavailable", Detail: "worker"}
	}
	var b struct {
		Outcome    string   `json:"outcome"`
		Detail     string   `json:"detail"`
		Filled     []string `json:"filled"`
		Submitted  *bool    `json:"submitted"`
		SecondStep string   `json:"second_step"`
	}
	_ = json.Unmarshal(res, &b)
	switch {
	case b.Outcome != "":
		// Vault's fixed words only: this outcome is reported and shown in browser_status (SR1 L2).
		if !receiver.ValidOutcome(b.Outcome) {
			return receiver.FillResult{Outcome: "backend_unavailable", Detail: "outcome"}
		}
		if !receiver.ValidDetail(b.Detail) {
			b.Detail = ""
		}
		return receiver.FillResult{Outcome: b.Outcome, Detail: b.Detail}
	case b.Submitted == nil || !*b.Submitted:
		return receiver.FillResult{Outcome: "not_accepted", Detail: "worker"}
	case slices.Contains(b.Filled, "password") || b.Filled == nil:
		// The password went out; the worker does not watch whether the site took it.
		return receiver.FillResult{Outcome: "done", Detail: "unchecked"}
	case b.SecondStep == "origin_changed":
		return receiver.FillResult{Outcome: "wrong_site", Detail: "next_step_origin"}
	}
	// Only the login went out, and no password step came on the same origin.
	return receiver.FillResult{Outcome: "login_sent", Detail: "no_password_step"}
}

// noteRestart tells browser_status and the tab that the worker restarted the browser, why, and how many tabs it
// reopened; the session goes on. Only the latest restart is noted.
func (m *Manager) noteRestart(s *Session, reason string, tabs int, lost []string) {
	why := "it stopped working"
	switch reason {
	case "memory":
		why = "it used too much memory"
	case "crash":
		why = "it crashed"
	}
	text := fmt.Sprintf("The browser restarted at %s because %s; %d tabs were reopened.",
		m.now().In(warsaw).Format("15:04"), why, max(0, min(tabs, 99)))
	if tabs == 1 {
		text = fmt.Sprintf("The browser restarted at %s because %s; 1 tab was reopened.", m.now().In(warsaw).Format("15:04"),
			why)
	}
	m.mu.Lock()
	s.Notes = slices.DeleteFunc(s.Notes, func(n string) bool { return strings.HasPrefix(n, "The browser restarted at ") })
	s.Notes = append(s.Notes, text)
	s.NotReopened = nil
	s.Restart = &Restart{Reason: safeReason(reason), At: m.now()}
	s.restartShown = false
	for _, u := range lost[:min(len(lost), maxNotReopened)] {
		if u != "" {
			s.NotReopened = append(s.NotReopened, untrusted.URL(u))
		}
	}
	var v *viewer
	if s.Live != nil && !s.Live.done() {
		v = s.Live.viewer
	}
	m.mu.Unlock()
	m.log.Warn("the worker restarted its browser", "session", s.ID, "reason", safeReason(reason), "tabs", tabs)
	if v != nil {
		m.restartNotice(s, v) // the person watches now; else the next viewer within RestartNotice is told
	}
}

// RestartNotice is how long after a restart of the browser the next screen's viewer is told of it.
const RestartNotice = 10 * time.Minute

// restartNotice tells viewer v once, with the screen's state, that the browser restarted for memory or after a crash
// (the reasons the viewers know: `memory`, `crash`), when no viewer was told of the last restart yet and it is
// recent. The page the person sees may be another one now: the tabs came back as the assistant put them.
func (m *Manager) restartNotice(s *Session, v *viewer) {
	m.mu.Lock()
	r, l := s.Restart, s.Live
	due := r != nil && !s.restartShown && (r.Reason == "memory" || r.Reason == "crash") &&
		m.now().Sub(r.At) < RestartNotice && l != nil && l.viewer == v && !l.done()
	state := "live"
	if due {
		s.restartShown = true
		if l.Kind == KindWatch {
			state = "watching"
		}
	}
	m.mu.Unlock()
	if due {
		sendState(v, state, r.Reason)
	}
}

// warsaw is the family's time zone: times the person reads are Warsaw time.
var warsaw = func() *time.Location {
	if l, err := time.LoadLocation("Europe/Warsaw"); err == nil {
		return l
	}
	return time.UTC
}()

func safeReason(r string) string {
	if r == "memory" || r == "crash" {
		return r
	}
	return "other"
}

// maxNotReopened is how many addresses of tabs a restart could not reopen are kept.
const maxNotReopened = 20

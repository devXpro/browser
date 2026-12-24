package fakehub

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// Live sessions, the hub's side (briefs P3 with the amendment's details): live.create and live.delete over the
// requests channel, the viewer's WebSocket on the gateway, and the relay to the module's
// GET /hub/v1/live/{session} with the hub's identity (clt hub, scope live, the viewer's acc, sub, name and role).
// The relay passes every message on unchanged within the hub's limits.

// Limits of the relay (P3).
const (
	maxBinary       = 512 << 10
	maxText         = 8 << 10
	maxFrameRate    = 20              // module -> viewer frames per second
	maxByteRate     = 2 << 20         // module -> viewer bytes per second, averaged over rateWindow
	rateWindow      = 5 * time.Second //
	maxViewerRate   = 60              // viewer -> module messages per second
	liveIdle        = 120 * time.Second
	maxLivePerson   = 4
	maxLiveModule   = 64
	maxLiveTTL      = 3600
	maxLiveTitle    = 200
	scopeLive       = "live"
	closeEnded      = websocket.StatusCode(4000)
	closeExpired    = websocket.StatusCode(4001)
	closeReplaced   = websocket.StatusCode(4002)
	closeUnknown    = websocket.StatusCode(4004)
	closeLimits     = websocket.StatusCode(4008)
	closeModuleGone = websocket.StatusCode(4009)
)

// live is one live session the hub opened.
type live struct {
	ID      string
	Account string
	Person  string
	Title   string
	Expires time.Time
	Deleted bool

	viewer *relay
}

// relay is one viewer's connection and its connection to the module.
type relay struct {
	viewer *websocket.Conn
	once   sync.Once

	mu     sync.Mutex
	module *websocket.Conn
}

// close ends both connections, the viewer's with code, and returns once the close frames are out. The relay's
// reads must not be cancelled before: a cancelled read drops the connection without a close frame.
func (r *relay) close(code websocket.StatusCode, reason string) {
	r.once.Do(func() {
		r.mu.Lock()
		mod := r.module
		r.mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			if mod != nil {
				_ = mod.Close(websocket.StatusNormalClosure, "viewer gone")
			}
		}()
		_ = r.viewer.Close(code, reason)
		<-done
	})
}

func (h *Hub) liveCreate(raw json.RawMessage) result {
	var a struct {
		Account string `json:"account"`
		Person  string `json:"person"`
		TTL     int    `json:"ttl_s"`
		Title   string `json:"title"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Account == "" || a.Person == "" || a.TTL < 1 || a.TTL > maxLiveTTL ||
		utf8.RuneCountInString(a.Title) > maxLiveTitle {
		return result{Status: http.StatusBadRequest, Error: "invalid"}
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	mine, all := 0, 0
	for _, l := range h.lives {
		if l.Deleted || now.After(l.Expires) {
			continue
		}
		all++
		if l.Account == a.Account && l.Person == a.Person {
			mine++
		}
	}
	switch {
	case mine >= maxLivePerson:
		return result{Status: http.StatusTooManyRequests, Error: "too_many", Result: map[string]int{"limit": maxLivePerson}}
	case all >= maxLiveModule:
		return result{Status: http.StatusTooManyRequests, Error: "too_many", Result: map[string]int{"limit": maxLiveModule}}
	}
	l := &live{ID: "l-" + randomHex(8), Account: a.Account, Person: a.Person, Title: a.Title,
		Expires: now.Add(time.Duration(a.TTL) * time.Second)}
	h.lives[l.ID] = l
	h.stats.LiveCreated++
	return result{Status: http.StatusCreated, Result: map[string]string{"session": l.ID,
		"expires_at": l.Expires.UTC().Format(time.RFC3339), "path": "/live/" + Module + "/" + l.ID}}
}

func (h *Hub) liveDelete(raw json.RawMessage) result {
	var a struct {
		Session string `json:"session"`
	}
	if json.Unmarshal(raw, &a) != nil {
		return result{Status: http.StatusBadRequest, Error: "invalid"}
	}
	h.mu.Lock()
	l := h.lives[a.Session]
	var v *relay
	if l != nil {
		l.Deleted = true
		v, l.viewer = l.viewer, nil
	}
	h.mu.Unlock()
	if v != nil {
		go v.close(closeEnded, "ended by the module")
	}
	return result{Status: http.StatusNoContent} // idempotent, also for an unknown session
}

// LiveSession is a live session as the test sees it.
type LiveSession struct {
	ID, Account, Person, Title string
	Expires                    time.Time
	Deleted                    bool
}

// LiveSessions are the live sessions the hub opened.
func (h *Hub) LiveSessions() []LiveSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]LiveSession, 0, len(h.lives))
	for _, l := range h.lives {
		out = append(out, LiveSession{ID: l.ID, Account: l.Account, Person: l.Person, Title: l.Title,
			Expires: l.Expires, Deleted: l.Deleted})
	}
	return out
}

// serveViewer is a viewer's WebSocket: the session must be the person's and alive; a new viewer replaces the old
// one (4002); the hub dials the module (4009 when it cannot) and relays both ways until either side ends.
func (h *Hub) serveViewer(w http.ResponseWriter, r *http.Request, p person) {
	id := r.PathValue("session")
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	ws.SetReadLimit(maxText + 1)
	h.mu.Lock()
	l := h.lives[id]
	switch {
	case l == nil || l.Deleted || l.Account != p.acc || l.Person != p.id:
		h.mu.Unlock()
		_ = ws.Close(closeUnknown, "unknown session")
		return
	case time.Now().After(l.Expires):
		h.mu.Unlock()
		_ = ws.Close(closeExpired, "expired")
		return
	}
	old := l.viewer
	rl := &relay{viewer: ws}
	l.viewer = rl
	expires := l.Expires
	h.mu.Unlock()
	if old != nil {
		old.close(closeReplaced, "replaced by another viewer")
	}
	target := "/hub/v1/live/" + id
	hdr := http.Header{}
	hdr.Set("X-Hub-Identity", h.token(http.MethodGet, target, nil, p.who(scopeLive)))
	dctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	mod, _, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(h.module, "http")+target, //nolint:bodyclose // a WebSocket's response body belongs to the conn
		&websocket.DialOptions{HTTPHeader: hdr, CompressionMode: websocket.CompressionDisabled})
	cancel()
	if err != nil {
		h.log.Warn("the module's live door did not open", "error", err.Error())
		rl.close(closeModuleGone, "module unavailable")
		return
	}
	mod.SetReadLimit(maxBinary + 1)
	rl.mu.Lock()
	rl.module = mod
	rl.mu.Unlock()
	// The reads run on a context of their own, cancelled only after the close frames went out (rl.close): the
	// hijacked connections outlive the request's context.
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var last sync.Mutex
	lastSeen := time.Now()
	touch := func() {
		last.Lock()
		lastSeen = time.Now()
		last.Unlock()
	}
	done := make(chan websocket.StatusCode, 2)
	go func() { done <- h.toViewer(ctx, rl, touch) }()
	go func() { done <- h.toModule(ctx, rl, touch) }()
	expiry := time.NewTimer(time.Until(expires))
	defer expiry.Stop()
	idle := time.NewTicker(5 * time.Second)
	defer idle.Stop()
	code, reason := websocket.StatusCode(0), ""
	for code == 0 {
		select {
		case code = <-done:
			reason = closeReason(code)
		case <-expiry.C:
			code, reason = closeExpired, closeReason(closeExpired)
		case <-idle.C:
			last.Lock()
			quiet := time.Since(lastSeen)
			last.Unlock()
			if quiet > liveIdle {
				code, reason = closeLimits, "idle" // the session lives on: the viewer may connect again
			}
		}
	}
	rl.close(code, reason)
	h.dropViewer(id, rl)
}

func (h *Hub) dropViewer(id string, rl *relay) {
	h.mu.Lock()
	if l := h.lives[id]; l != nil && l.viewer == rl {
		l.viewer = nil
	}
	h.mu.Unlock()
}

func closeReason(code websocket.StatusCode) string {
	switch code {
	case closeEnded:
		return "ended by the module"
	case closeExpired:
		return "expired"
	case closeLimits:
		return "limits exceeded"
	case closeModuleGone:
		return "module unavailable"
	}
	return "closed"
}

// rate is a sliding window of sizes.
type rate struct {
	at    []time.Time
	sizes []int
}

func (r *rate) admit(now time.Time, n, perSecond, bytesPerSecond int) bool {
	i := 0
	for i < len(r.at) && now.Sub(r.at[i]) > rateWindow {
		i++
	}
	r.at, r.sizes = r.at[i:], r.sizes[i:]
	recent, total := 0, 0
	for j, t := range r.at {
		if now.Sub(t) <= time.Second {
			recent++
		}
		total += r.sizes[j]
	}
	if recent >= perSecond || bytesPerSecond > 0 && total+n > bytesPerSecond*int(rateWindow/time.Second) {
		return false
	}
	r.at, r.sizes = append(r.at, now), append(r.sizes, n)
	return true
}

// toViewer relays the module's messages; it returns the close code the viewer gets.
func (h *Hub) toViewer(ctx context.Context, rl *relay, touch func()) websocket.StatusCode {
	var frames rate
	for {
		typ, data, err := rl.module.Read(ctx)
		if err != nil {
			switch websocket.CloseStatus(err) {
			case websocket.StatusNormalClosure, closeEnded:
				return closeEnded
			}
			if strings.Contains(err.Error(), "read limited") {
				return closeLimits
			}
			return closeModuleGone
		}
		touch()
		if typ == websocket.MessageBinary {
			if len(data) > maxBinary {
				return closeLimits
			}
			if !frames.admit(time.Now(), len(data), maxFrameRate, maxByteRate) {
				h.count(func(s *Stats) { s.FramesDropped++ })
				continue
			}
			h.count(func(s *Stats) { s.FramesRelayed++ })
		} else if len(data) > maxText {
			return closeLimits
		}
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = rl.viewer.Write(wctx, typ, data)
		cancel()
		if err != nil {
			return websocket.StatusGoingAway
		}
	}
}

// toModule relays the viewer's text messages; it returns the close code the viewer gets.
func (h *Hub) toModule(ctx context.Context, rl *relay, touch func()) websocket.StatusCode {
	var msgs rate
	for {
		typ, data, err := rl.viewer.Read(ctx)
		if err != nil {
			if strings.Contains(err.Error(), "read limited") {
				return closeLimits
			}
			return websocket.StatusNormalClosure
		}
		touch()
		if typ != websocket.MessageText {
			continue
		}
		if !msgs.admit(time.Now(), len(data), maxViewerRate, 0) {
			continue // excess input is dropped
		}
		h.count(func(s *Stats) { s.InputsRelayed++ })
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = rl.module.Write(wctx, websocket.MessageText, data)
		cancel()
		if err != nil {
			return closeModuleGone
		}
	}
}

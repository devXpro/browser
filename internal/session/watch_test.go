package session_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/devXpro/browser/internal/session"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/workertest"
)

// The watch mode of the live screen (briefs/W0-watch-interface.md): the session menu's screen is view-only, the
// assistant keeps working, and the person takes control with `take`.

// watcher is the person's viewer of a live session: the state it read first, then the module's later states and
// frames.
type watcher struct {
	ws     *websocket.Conn
	first  string
	states chan string
	frames chan []byte
	// focus are the module's `focus` messages; notes its `notice` and `tap` messages.
	focus chan string
	notes chan string
}

func watchLive(t *testing.T, e *env, p store.Person, id string) *watcher {
	t.Helper()
	url := "ws" + strings.TrimPrefix(e.srv.URL, "http") + "/hub/v1/live/" + id
	ws, _, err := websocket.Dial(context.Background(), url, &websocket.DialOptions{HTTPHeader: http.Header{ //nolint:bodyclose // a 101 has no body to close
		"X-Test-Acc": {p.Acc}, "X-Test-Sub": {p.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, meta, err := ws.Read(ctx); err != nil || !bytes.Contains(meta, []byte(`"t":"meta"`)) {
		t.Fatalf("meta: %s %v", meta, err)
	}
	_, first, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w := &watcher{ws: ws, first: string(first), states: make(chan string, 100), frames: make(chan []byte, 100),
		focus: make(chan string, 100), notes: make(chan string, 100)}
	go func() {
		for {
			typ, b, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			switch {
			case typ == websocket.MessageBinary:
				w.frames <- b
			case bytes.Contains(b, []byte(`"t":"state"`)):
				w.states <- string(b)
			case bytes.Contains(b, []byte(`"t":"focus"`)):
				w.focus <- string(b)
			case bytes.Contains(b, []byte(`"t":"notice"`)), bytes.Contains(b, []byte(`"t":"tap"`)):
				w.notes <- string(b)
			}
		}
	}()
	return w
}

func (w *watcher) send(t *testing.T, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.ws.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
		t.Fatal(err)
	}
}

func (w *watcher) next(t *testing.T) string {
	t.Helper()
	return nextState(t, w.states)
}

// takeScreen connects the person's viewer to their watch screen id and takes control (`take`), as the person's
// «Взять управление».
func takeScreen(t *testing.T, e *env, p store.Person, id string) *watcher {
	t.Helper()
	v := watchLive(t, e, p, id)
	if v.first != stateWatching {
		t.Fatalf("the first state: %s, want %s", v.first, stateWatching)
	}
	v.send(t, `{"t":"take"}`)
	if got := v.next(t); got != stateLive {
		t.Fatalf("after take: %s, want %s", got, stateLive)
	}
	return v
}

const (
	stateWatching = `{"reason":"","state":"watching","t":"state"}`
	stateLive     = `{"reason":"","state":"live","t":"state"}`
	stateHandoff  = `{"reason":"handoff","state":"live","t":"state"}`
)

// liveStarts are the live.start requests main sent the worker, in order.
func liveStarts(w *workertest.Worker) []workertest.Req {
	var out []workertest.Req
	for _, r := range w.Reqs() {
		if r.Op == "live.start" {
			out = append(out, r)
		}
	}
	return out
}

// blockOp makes the worker hold op until the returned channel is closed, then answer with a page that names a secret.
func blockOp(w *workertest.Worker, op string) chan struct{} {
	release := make(chan struct{})
	w.Handle(op, func(*workertest.Worker, workertest.Req) workertest.Reply {
		<-release
		return workertest.Reply{Result: map[string]any{"url": "https://bank.example/?reset=SECRET-TOKEN",
			"title": "Reset your password"}}
	})
	return release
}

type opAnswer struct {
	res []byte
	err error
}

func callAsync(e *env, p store.Person, op string) chan opAnswer {
	got := make(chan opAnswer, 1)
	go func() {
		res, err := e.m.Call(context.Background(), p, op, map[string]any{"text": "x"})
		got <- opAnswer{res, err}
	}()
	return got
}

// The session menu's screen opens in watch: no title at the hub (its strip says what happens), `watching` to the
// viewer, a stream that stops none of the assistant's page ops, and the page tools go on, in flight or new.
func TestWatchScreenFromTheMenu(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	release := blockOp(w, "page.wait")
	inFlight := callAsync(e, alice, "page.wait")
	if _, err := w.WaitOp("page.wait", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	e.hub.mu.Lock()
	title := e.hub.titles[len(e.hub.titles)-1]
	e.hub.mu.Unlock()
	if title != "" {
		t.Fatalf("the watch screen's title at the hub: %q, want none", title)
	}
	if l := e.m.Status(alice).Live; l == nil || l.Kind != "watch" || l.Session != id {
		t.Fatalf("live: %+v", l)
	}
	v := watchLive(t, e, alice, id)
	if v.first != stateWatching {
		t.Fatalf("the first state: %s, want %s", v.first, stateWatching)
	}
	waitFor(t, "live.start", func() bool { return len(liveStarts(w)) > 0 })
	if s := liveStarts(w)[0]; s.Args["watch"] != true {
		t.Fatalf("the watch stream's live.start: %v (it would stop the assistant's page ops)", s.Args)
	}
	close(release)
	if a := <-inFlight; a.err != nil || !bytes.Contains(a.res, []byte("bank.example")) {
		t.Fatalf("the op in flight when the watch screen opened: %s %v", a.res, a.err)
	}
	if _, err := e.m.Call(context.Background(), alice, "page.snapshot", map[string]any{}); err != nil {
		t.Fatalf("a page tool while the person watches: %v", err)
	}
	if _, err := e.m.Call(context.Background(), alice, "page.wait", map[string]any{"text": "x"}); err != nil {
		t.Fatalf("another page op while the person watches: %v", err)
	}
	if n := len(e.ob.Pending(10)); n != 0 {
		t.Fatalf("%d alerts for the person's own screen", n)
	}
}

// While watching, the person's input never reaches the page (defence in depth: the viewers send none); after `take`
// it does.
func TestWatchingDropsInput(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	for _, msg := range []string{
		`{"t":"pointer","phase":"down","x":0.1,"y":0.1,"button":"left"}`,
		`{"t":"wheel","x":0.5,"y":0.5,"dx":0,"dy":100}`,
		`{"t":"key","phase":"down","key":"Enter","code":"Enter"}`,
		`{"t":"text","text":"123456"}`,
		`{"t":"take"}`,
		`{"t":"pointer","phase":"down","x":0.75,"y":0.25,"button":"left"}`,
	} {
		v.send(t, msg)
	}
	ptr, err := w.WaitOp("input.pointer", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	var inputs []string
	for _, r := range w.Reqs() {
		if strings.HasPrefix(r.Op, "input.") {
			inputs = append(inputs, r.Op)
		}
	}
	if ptr.Args["x"] != 0.75 || len(inputs) != 1 {
		t.Fatalf("input that reached the worker: %v (the first pointer: %v), want only the one after take", inputs,
			ptr.Args)
	}
}

// While watching, the frame the viewer has goes again before the hub's idle rule (120 s without a frame or input)
// could close a still page someone watches.
func TestWatchingKeepsAFrameGoing(t *testing.T) {
	e := setup(t, 2, func(c *session.Config) { c.LiveKeepalive = 50 * time.Millisecond })
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	if _, err := w.WaitOp("live.start", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	_ = w.Frame([]byte("still page"))
	for i := range 3 { // the frame, then two keep-alive frames with nothing new from the worker
		select {
		case f := <-v.frames:
			if f[0] != 0x01 || string(f[1:]) != "still page" {
				t.Fatalf("frame %d: %q", i, f)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("frame %d never came: a still page someone watches gets no keep-alive frame", i)
		}
	}
}

// Watching is no person's control: the 5-minute close without the person's input (I4) does not apply.
func TestWatchingHasNoIdleClose(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	e := setup(t, 2, func(c *session.Config) { c.Now = clk.now })
	start(t, e, alice, false)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	watchLive(t, e, alice, id)
	waitFor(t, "viewing", func() bool { return e.m.Status(alice).Live.State == session.LiveViewing })
	clk.add(session.ScreenIdle + time.Minute)
	time.Sleep(200 * time.Millisecond)
	if l := e.m.Status(alice).Live; l.State != session.LiveViewing || l.Kind != "watch" {
		t.Fatalf("a watched screen past ScreenIdle: %+v", l)
	}
}

// `take` is today's person-opened control: the op in flight answers waiting_for_human (L3), the page tools wait, the
// stream stops the worker's page ops, the input goes through. `done` hands the page back and the viewer stays, in
// watch again; once more in control, I4 applies.
func TestTakeAndDone(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	e := setup(t, 2, func(c *session.Config) { c.Now = clk.now })
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	if v.first != stateWatching {
		t.Fatalf("the first state: %s", v.first)
	}
	release := blockOp(w, "page.wait")
	inFlight := callAsync(e, alice, "page.wait")
	if _, err := w.WaitOp("page.wait", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	v.send(t, `{"t":"take"}`)
	if got := v.next(t); got != stateLive {
		t.Fatalf("after take: %s, want %s", got, stateLive)
	}
	if s := liveStarts(w); len(s) < 2 || s[len(s)-1].Args["watch"] == true {
		t.Fatalf("take's live.start: %v (it must stop the page ops in flight)", s)
	}
	close(release)
	if a := <-inFlight; !errors.Is(a.err, session.ErrHandedOver) || bytes.Contains(a.res, []byte("SECRET")) {
		t.Fatalf("the op in flight at take: %s %v", a.res, a.err)
	}
	if _, err := e.m.Call(context.Background(), alice, "page.snapshot", map[string]any{}); !errors.Is(err,
		session.ErrHandedOver) {
		t.Fatalf("a page tool while the person has control: %v", err)
	}
	if l := e.m.Status(alice).Live; l.Kind != session.KindPerson || l.State != session.LiveViewing {
		t.Fatalf("live in control: %+v", l)
	}

	before := len(w.Reqs())
	v.send(t, `{"t":"done"}`)
	if got := v.next(t); got != stateWatching {
		t.Fatalf("after done: %s, want %s", got, stateWatching)
	}
	waitFor(t, "the watch stream again", func() bool {
		var ops []workertest.Req
		for _, r := range w.Reqs()[before:] {
			if r.Op == "live.stop" || r.Op == "live.start" {
				ops = append(ops, r)
			}
		}
		// live.stop holds what the person typed into a password field (note_shown); then the watch stream.
		return len(ops) == 2 && ops[0].Op == "live.stop" && ops[1].Op == "live.start" && ops[1].Args["watch"] == true
	})
	if l := e.m.Status(alice).Live; l.Kind != "watch" || l.State != session.LiveViewing || l.Session != id {
		t.Fatalf("live after done: %+v", l)
	}
	if _, err := e.m.Call(context.Background(), alice, "page.snapshot", map[string]any{}); err != nil {
		t.Fatalf("a page tool after done: %v", err)
	}
	e.hub.mu.Lock()
	ended := slices.Contains(e.hub.ended, id)
	e.hub.mu.Unlock()
	if ended {
		t.Fatal("done deleted the watch screen at the hub")
	}

	// In control again, the person's screen closes after ScreenIdle without their input (I4).
	v.send(t, `{"t":"take"}`)
	if got := v.next(t); got != stateLive {
		t.Fatalf("after the second take: %s", got)
	}
	clk.add(session.ScreenIdle + time.Second)
	if got, want := v.next(t), `{"reason":"idle","state":"ended","t":"state"}`; got != want {
		t.Fatalf("a quiet control: %s, want %s", got, want)
	}
}

// A hand-off while the person watches switches the same screen into control with reason handoff, with today's push
// and attention card (the status the tab reads); the op in flight answers waiting_for_human. Done hands the page back
// and the viewer stays in watch.
func TestAHandoffWhileWatching(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	release := blockOp(w, "page.wait")
	inFlight := callAsync(e, alice, "page.wait")
	if _, err := w.WaitOp("page.wait", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	res, err := e.m.Handoff(context.Background(), alice, "a captcha")
	if err != nil || res.Session != id || res.Already {
		t.Fatalf("hand-off: %+v %v, want the watch screen %s", res, err, id)
	}
	if got := v.next(t); got != stateHandoff {
		t.Fatalf("the viewer after the hand-off: %s, want %s", got, stateHandoff)
	}
	if items := e.ob.Pending(10); len(items) != 1 || items[0].Live == nil || items[0].Live.Session != id ||
		!strings.Contains(items[0].Body, "a captcha") {
		t.Fatalf("the alert: %+v", items)
	}
	if l := e.m.Status(alice).Live; l.Kind != session.KindHandoff || l.State != session.LiveViewing ||
		l.Reason != "a captcha" {
		t.Fatalf("live: %+v", l)
	}
	if s := liveStarts(w); s[len(s)-1].Args["watch"] == true {
		t.Fatalf("the hand-off's live.start: %v (it must stop the page ops in flight)", s)
	}
	close(release)
	if a := <-inFlight; !errors.Is(a.err, session.ErrHandedOver) {
		t.Fatalf("the op in flight at the hand-off: %s %v", a.res, a.err)
	}
	if _, err := e.m.Call(context.Background(), alice, "page.snapshot", map[string]any{}); !errors.Is(err,
		session.ErrHandedOver) {
		t.Fatalf("a page tool during the hand-off: %v", err)
	}
	if again, _ := e.m.Handoff(context.Background(), alice, "again"); !again.Already || again.Session != id {
		t.Fatalf("a second hand-off: %+v", again)
	}
	v.send(t, `{"t":"done"}`)
	if got := v.next(t); got != stateWatching {
		t.Fatalf("after done: %s, want %s", got, stateWatching)
	}
	if n := len(e.ob.Pending(10)); n != 0 {
		t.Fatalf("%d alerts stay after the hand-off's done", n)
	}
	if _, err := e.m.Call(context.Background(), alice, "page.snapshot", map[string]any{}); err != nil {
		t.Fatalf("a page tool after the hand-off's done: %v", err)
	}
}

// A hand-off near the watch screen's end opens its own live session, as from a screen nobody watches: the person
// gets the hand-off's whole time.
func TestAHandoffNearTheWatchScreensEndOpensItsOwn(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	e := setup(t, 2, func(c *session.Config) { c.Now = clk.now })
	start(t, e, alice, false)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	clk.add(session.WatchTTL - 2*time.Minute)
	res, err := e.m.Handoff(context.Background(), alice, "a captcha")
	if err != nil || res.Session == id {
		t.Fatalf("hand-off: %+v %v", res, err)
	}
	if got := v.next(t); got != `{"reason":"","state":"ended","t":"state"}` {
		t.Fatalf("the watch screen: %s", got)
	}
}

// A watch screen lasts the hub's most, 60 minutes, not a hand-off's 15: the person watches long runs.
func TestAWatchScreenLastsAnHour(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	e := setup(t, 2, func(c *session.Config) { c.Now = clk.now })
	start(t, e, alice, false)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	waitFor(t, "viewing", func() bool { return e.m.Status(alice).Live.State == session.LiveViewing })
	clk.add(16 * time.Minute)
	time.Sleep(200 * time.Millisecond)
	if l := e.m.Status(alice).Live; l.State != session.LiveViewing || l.Session != id {
		t.Fatalf("a watch screen at 16 minutes: %+v", l)
	}
	clk.add(60*time.Minute - 16*time.Minute + time.Second)
	if got := v.next(t); got != `{"reason":"","state":"ended","t":"state"}` {
		t.Fatalf("the watch screen at 60 minutes: %s", got)
	}
	if l := e.m.Status(alice).Live; l.State != session.LiveEnded {
		t.Fatalf("live at 60 minutes: %+v", l)
	}
}

// The watch screen ends with its viewer (after the grace, as the person's own screen), and with the browser.
func TestTheWatchScreenEnds(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	e := setup(t, 2, func(c *session.Config) { c.Now = clk.now })
	start(t, e, alice, false)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	waitFor(t, "viewing", func() bool { return e.m.Status(alice).Live.State == session.LiveViewing })
	_ = v.ws.Close(websocket.StatusNormalClosure, "bye")
	waitFor(t, "waiting", func() bool { return e.m.Status(alice).Live.State == session.LiveWaiting })
	clk.add(session.ScreenGrace + time.Second)
	waitFor(t, "closed", func() bool { return e.m.Status(alice).Live.State == session.LiveClosed })
	waitFor(t, "deleted at the hub", func() bool {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return slices.Contains(e.hub.ended, id)
	})

	id, err = e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v = watchLive(t, e, alice, id)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if stopped, done := e.m.Stop(ctx, alice, session.StoppedByAssistant); !stopped || !done {
		t.Fatal("stop")
	}
	if got := v.next(t); got != `{"reason":"","state":"ended","t":"state"}` {
		t.Fatalf("the watch screen at the stop: %s", got)
	}
}

// A restart of the browser for memory or after a crash is told once, with the screen's state, to the viewer that
// watches when it happens (the page may be another one now) or to the next one within RestartNotice; another reason,
// an old restart and a second viewer get nothing.
func TestARestartIsToldOnTheScreen(t *testing.T) {
	quiet := func(t *testing.T, v *watcher) {
		t.Helper()
		select {
		case s := <-v.states:
			t.Fatalf("a state nobody asked for: %s", s)
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Run("to the viewer that watches", func(t *testing.T) {
		e := setup(t, 2, nil)
		start(t, e, alice, false)
		id, err := e.m.OpenScreen(context.Background(), alice)
		if err != nil {
			t.Fatal(err)
		}
		v := watchLive(t, e, alice, id)
		_ = e.hub.worker(alice).Event(map[string]any{"ev": "restarted", "reason": "crash", "tabs": 1})
		if got := v.next(t); got != `{"reason":"crash","state":"watching","t":"state"}` {
			t.Fatalf("the restart on the screen: %s", got)
		}
		quiet(t, v)
	})
	t.Run("to the next viewer, once", func(t *testing.T) {
		e := setup(t, 2, nil)
		start(t, e, alice, false)
		_ = e.hub.worker(alice).Event(map[string]any{"ev": "restarted", "reason": "memory", "tabs": 1})
		waitFor(t, "the restart", func() bool { return e.m.Status(alice).Restart != nil })
		id, err := e.m.OpenScreen(context.Background(), alice)
		if err != nil {
			t.Fatal(err)
		}
		v := watchLive(t, e, alice, id)
		if v.first != stateWatching {
			t.Fatalf("the first state: %s", v.first)
		}
		if got := v.next(t); got != `{"reason":"memory","state":"watching","t":"state"}` {
			t.Fatalf("the restart on the next screen: %s", got)
		}
		again := watchLive(t, e, alice, id)
		quiet(t, again)
	})
	t.Run("not another reason, nor an old one", func(t *testing.T) {
		clk := &fakeClock{t: time.Now()}
		e := setup(t, 2, func(c *session.Config) { c.Now = clk.now })
		start(t, e, alice, false)
		w := e.hub.worker(alice)
		_ = w.Event(map[string]any{"ev": "restarted", "reason": "something", "tabs": 1})
		waitFor(t, "the restart", func() bool { return e.m.Status(alice).Restart != nil })
		id, err := e.m.OpenScreen(context.Background(), alice)
		if err != nil {
			t.Fatal(err)
		}
		first := watchLive(t, e, alice, id)
		quiet(t, first)
		_ = first.ws.Close(websocket.StatusNormalClosure, "")
		waitFor(t, "no viewer", func() bool { return e.m.Status(alice).Live.State == session.LiveWaiting })
		_ = w.Event(map[string]any{"ev": "restarted", "reason": "memory", "tabs": 1})
		waitFor(t, "the memory restart", func() bool {
			r := e.m.Status(alice).Restart
			return r != nil && r.Reason == "memory"
		})
		clk.add(session.RestartNotice + time.Second)
		quiet(t, watchLive(t, e, alice, id))
	})
}

// JK: the worker's focus report goes to the person's viewer while they control the screen, as the viewer's `focus`
// message with its own fields only (never anything else the event carries); never while they watch; a malformed one
// not at all.
func TestFocusGoesToTheViewerInControlOnly(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	if _, err := w.WaitOp("live.start", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	email := map[string]any{"ev": "focus", "editable": true, "kind": "email", "mode": "email", "enter": "next",
		"otp": false, "x": 0.19, "y": 0.27, "w": 0.28, "h": 0.05, "value": "hunter2", "length": 7}
	if err := w.Event(email); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-v.focus:
		t.Fatalf("a focus report while the person watches: %s", got)
	case <-time.After(300 * time.Millisecond):
	}
	v.send(t, `{"t":"take"}`)
	if got := v.next(t); got != stateLive {
		t.Fatalf("after take: %s", got)
	}
	nextFocus := func() string {
		t.Helper()
		select {
		case got := <-v.focus:
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("no focus message")
			return ""
		}
	}
	if err := w.Event(email); err != nil {
		t.Fatal(err)
	}
	want := `{"editable":true,"enter":"next","h":0.05,"kind":"email","mode":"email","otp":false,"t":"focus","w":0.28,` +
		`"x":0.19,"y":0.27}`
	if got := nextFocus(); got != want {
		t.Fatalf("focus: %s, want %s", got, want)
	}
	for _, bad := range []map[string]any{
		{"ev": "focus", "editable": true, "kind": "<b>secret</b>", "otp": false, "x": 0.1, "y": 0.1, "w": 0.1, "h": 0.1},
		{"ev": "focus", "editable": true, "kind": "text", "mode": "hunter2", "otp": false, "x": 0.1, "y": 0.1, "w": 0.1,
			"h": 0.1},
		{"ev": "focus", "editable": true, "kind": "text", "enter": "x", "otp": false, "x": 0.1, "y": 0.1, "w": 0.1,
			"h": 0.1},
		{"ev": "focus", "editable": true, "kind": "text", "otp": false, "x": 1.5, "y": 0.1, "w": 0.1, "h": 0.1},
		{"ev": "focus", "editable": true, "kind": "text", "otp": false, "y": 0.1, "w": 0.1, "h": 0.1},
	} {
		if err := w.Event(bad); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Event(map[string]any{"ev": "focus", "editable": true, "kind": "password", "otp": false, "x": 0, "y": 0,
		"w": 1, "h": 0.5}); err != nil {
		t.Fatal(err)
	}
	if got := nextFocus(); got != `{"editable":true,"h":0.5,"kind":"password","otp":false,"t":"focus","w":1,"x":0,"y":0}` {
		t.Fatalf("after the malformed ones: %s", got)
	}
	if err := w.Event(map[string]any{"ev": "focus", "editable": false, "kind": "email"}); err != nil {
		t.Fatal(err)
	}
	if got := nextFocus(); got != `{"editable":false,"t":"focus"}` {
		t.Fatalf("blur: %s", got)
	}
}

// JK: the phone's keyboard sends Backspace, Enter and Tab as key down and up: each reaches the worker as it is.
func TestPhoneKeysReachTheWorker(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := takeScreen(t, e, alice, id)
	var want []string
	for _, k := range []string{"Backspace", "Enter", "Tab"} {
		for _, phase := range []string{"down", "up"} {
			v.send(t, `{"t":"key","phase":"`+phase+`","key":"`+k+`","code":"`+k+`"}`)
			want = append(want, phase+" "+k+" "+k)
		}
	}
	waitFor(t, "the keys", func() bool {
		n := 0
		for _, r := range w.Reqs() {
			if r.Op == "input.key" {
				n++
			}
		}
		return n == len(want)
	})
	var got []string
	for _, r := range w.Reqs() {
		if r.Op == "input.key" {
			got = append(got, r.Args["phase"].(string)+" "+r.Args["key"].(string)+" "+r.Args["code"].(string))
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("keys at the worker: %v, want %v", got, want)
	}
}

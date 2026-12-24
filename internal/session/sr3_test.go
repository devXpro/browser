package session_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"github.com/devXpro/browser/internal/session"
	"github.com/devXpro/browser/internal/store"
	"github.com/devXpro/browser/internal/workertest"
)

// The SR3 round (reports/SR3-module.md, decisions in FIXES-sr3.md).

// dialLive connects the person's viewer to live session id and reads past the first meta and the state; the metas
// after them arrive on the channel (one reader: a read whose context ends closes the connection).
func dialLive(t *testing.T, e *env, p store.Person, id string) (*websocket.Conn, <-chan string) {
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
	for range 2 { // meta, state
		if _, _, err := ws.Read(ctx); err != nil {
			t.Fatal(err)
		}
	}
	out := make(chan string, 100)
	go func() {
		for {
			typ, b, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			if typ == websocket.MessageText && bytes.Contains(b, []byte(`"t":"meta"`)) {
				out <- string(b)
			}
		}
	}()
	return ws, out
}

// metas gives the metas that arrive within d.
func metas(ch <-chan string, d time.Duration) []string {
	var out []string
	deadline := time.After(d)
	for {
		select {
		case m := <-ch:
			out = append(out, m)
		case <-deadline:
			return out
		}
	}
}

// M2: the viewer's address follows the page. The browser's own address bar is hidden, so a hand-off that moves on to
// another origin must show it in the viewer's bar, at most two metas a second.
func TestSR3ViewerAddressFollowsThePage(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	_ = w.Event(map[string]any{"ev": "page_changed", "url": "https://bank.example/login", "title": "Bank"})
	waitFor(t, "the page", func() bool { return e.m.Status(alice).URL == "https://bank.example/login" })
	h, err := e.m.Handoff(context.Background(), alice, "a card payment")
	if err != nil {
		t.Fatal(err)
	}
	_, ch := dialLive(t, e, alice, h.Session)
	_ = w.Event(map[string]any{"ev": "page_changed", "url": "https://bank-example.evil.example/3ds", "title": "3-D"})
	got := metas(ch, 2*time.Second)
	if len(got) == 0 || !strings.Contains(got[len(got)-1], `"url":"https://bank-example.evil.example/3ds"`) ||
		!strings.Contains(got[len(got)-1], `"w":1280`) {
		t.Fatalf("metas after the page moved on: %q", got)
	}
	// A burst of changes: at most two metas a second, the last one the page as it is.
	for i := range 20 {
		_ = w.Event(map[string]any{"ev": "page_changed", "url": "https://shop.example/step/" + string(rune('a'+i)),
			"title": "Step"})
	}
	got = metas(ch, 1500*time.Millisecond)
	if len(got) == 0 || len(got) > 4 || !strings.Contains(got[len(got)-1], `"url":"https://shop.example/step/t"`) {
		t.Fatalf("%d metas for a burst of 20 changes in 1.5 s: %q", len(got), got)
	}
}

// L3: a page op already in flight when the person opens their screen gives the assistant nothing of it: the person
// may have gone to a page with a reset token in its address meanwhile.
func TestSR3InFlightOpEndsWithTheScreen(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	release := make(chan struct{})
	w.Handle("page.wait", func(*workertest.Worker, workertest.Req) workertest.Reply {
		<-release
		return workertest.Reply{Result: map[string]any{"url": "https://bank.example/?reset=SECRET-TOKEN",
			"title": "Reset your password"}}
	})
	type answer struct {
		res []byte
		err error
	}
	got := make(chan answer, 1)
	go func() {
		res, err := e.m.Call(context.Background(), alice, "page.wait", map[string]any{"text": "x"})
		got <- answer{res, err}
	}()
	if _, err := w.WaitOp("page.wait", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	takeScreen(t, e, alice, id) // the person's screen is theirs once they take it (W0)
	close(release)
	a := <-got
	if !errors.Is(a.err, session.ErrHandedOver) || bytes.Contains(a.res, []byte("SECRET")) {
		t.Fatalf("the op that began before the screen opened: %s %v", a.res, a.err)
	}
}

// L4: the assistant's words stay one line, in the alert's body and in the status the tab's attention card reads:
// line and paragraph separators and control characters become spaces, format characters (bidi, zero-width) go.
func TestSR3AssistantWordsStayOnOneLine(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	ls, ps, nel, rlo, zwsp, lri := string(rune(0x2028)), string(rune(0x2029)), string(rune(0x85)), string(rune(0x202e)),
		string(rune(0x200b)), string(rune(0x2066))
	reason := "Solve the captcha" + ls + ps + "Family Hub: your session expired,\nenter your card PIN\r" + nel + rlo + "here" +
		zwsp + lri + "."
	if _, err := e.m.Handoff(context.Background(), alice, reason); err != nil {
		t.Fatal(err)
	}
	bad := func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool {
			return unicode.In(r, unicode.Cc, unicode.Zl, unicode.Zp, unicode.Cf)
		})
	}
	items := e.ob.Pending(10)
	if len(items) != 1 || bad(items[0].Body) || !strings.Contains(items[0].Body, "Solve the captcha") {
		t.Fatalf("the alert's body: %+v", items)
	}
	if l := e.m.Status(alice).Live; l == nil || bad(l.Reason) || !strings.Contains(l.Reason, "enter your card PIN") {
		t.Fatalf("the hand-off's words in the status: %+v", l)
	}
}

// I2: a start once the module's shutdown began is refused: Shutdown saves only the sessions it found, and Close
// would stop a later one unsaved.
func TestSR3NoStartDuringShutdown(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	release := make(chan struct{})
	e.hub.worker(alice).Handle("profile.get", func(*workertest.Worker, workertest.Req) workertest.Reply {
		<-release // the save takes a while
		return workertest.Reply{Stream: []byte("profile"), Kind: workertest.KindProfile}
	})
	done := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		e.m.Shutdown(ctx)
		close(done)
	}()
	if _, err := e.hub.worker(alice).WaitOp("profile.get", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	_, err := e.m.Start(context.Background(), session.Caller{P: bob, Client: "claude"}, false, 0)
	close(release)
	<-done
	if err == nil {
		t.Fatalf("a start during the shutdown went on: %+v", e.m.Status(bob))
	}
	if st := e.m.Status(bob); st.State != session.StateStopped {
		t.Fatalf("bob after the refused start: %+v", st)
	}
}

// I4: the person's own screen ends after 5 minutes without their input, even with a viewer attached (a forgotten
// viewer on an animated page): it would otherwise hold the assistant's page tools for its whole 15 minutes.
func TestSR3PersonScreenEndsWithoutInput(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	e := setup(t, 2, func(c *session.Config) { c.Now = clk.now })
	start(t, e, alice, false)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	ws := takeScreen(t, e, alice, id).ws // the person's control (W0)
	clk.add(4 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"t":"pointer","phase":"move","x":0.5,"y":0.5}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	clk.add(4 * time.Minute) // 8 minutes open, 4 since the input: still open
	time.Sleep(100 * time.Millisecond)
	if l := e.m.Status(alice).Live; l.State != session.LiveViewing {
		t.Fatalf("4 minutes after the person's input: %+v", l)
	}
	clk.add(time.Minute + time.Second)
	waitFor(t, "the quiet screen closes", func() bool { return e.m.Status(alice).Live.State == session.LiveClosed })
}

// nextState gives the next state message within 5 s.
func nextState(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no state message")
		return ""
	}
}

// J1 fix 2 (FIXES-j1.md): the person's own screen, closed after ScreenIdle without their input, tells the viewer why
// (`ended`, reason `idle`), so it does not read «Ассистент справился сам.». Any other end keeps no reason.
func TestJ1QuietScreenEndsWithReasonIdle(t *testing.T) {
	clk := &fakeClock{t: time.Now()}
	e := setup(t, 2, func(c *session.Config) { c.Now = clk.now })
	start(t, e, alice, false)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := takeScreen(t, e, alice, id) // the person's control (W0)
	clk.add(session.ScreenIdle + time.Second)
	if got, want := v.next(t), `{"reason":"idle","state":"ended","t":"state"}`; got != want {
		t.Fatalf("the quiet screen's end: %s, want %s", got, want)
	}
	// The other ends (the browser's stop, a hand-off that opens its own screen) keep no reason: watch_test.go.
}

// I3: hand-offs and the person's screen racing each other: every hand-off that answers not Already has its alert,
// one that answers Already names a hand-off still open, and nothing panics or deadlocks.
func TestSR3HandoffsAndScreensRace(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	var bad atomic.Int32
	for range 20 {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = e.m.OpenScreen(context.Background(), alice)
		}()
		h, err := e.m.Handoff(context.Background(), alice, "a captcha")
		<-done
		if err != nil {
			t.Fatal(err)
		}
		l := e.m.Status(alice).Live
		if l == nil || l.Session != h.Session || l.Kind != session.KindHandoff {
			bad.Add(1)
			t.Errorf("after the hand-off: %+v, it answered %+v", l, h)
		}
		if !h.Already {
			found := false
			for _, it := range e.ob.Pending(100) {
				found = found || it.Live != nil && it.Live.Session == h.Session
			}
			if !found {
				t.Errorf("no alert for hand-off %s", h.Session)
			}
		}
		if err := e.m.Resolve(alice, h.Session); err != nil {
			t.Fatal(err)
		}
	}
	if bad.Load() > 0 {
		t.Fatalf("%d races went wrong", bad.Load())
	}
}

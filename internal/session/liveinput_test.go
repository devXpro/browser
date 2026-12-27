package session_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/devXpro/browser/internal/session"
	"github.com/devXpro/browser/internal/tools"
	"github.com/devXpro/browser/internal/workertest"
)

// The live view's address bar, «Вставить» and the agent's ripple (LIVE-SPEC): paste in parts, navigate, reload and
// notices while the person controls the screen; taps to any viewer.

// partsOf splits text into parts of at most size UTF-8 bytes on rune boundaries, as a viewer splits a paste.
func partsOf(text string, size int) []string {
	var out []string
	var cur strings.Builder
	for _, r := range text {
		if cur.Len()+utf8.RuneLen(r) > size {
			out = append(out, cur.String())
			cur.Reset()
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func pasteMsgs(text string) []string {
	parts := partsOf(text, 6000)
	msgs := make([]string, 0, len(parts))
	for i, p := range parts {
		b, _ := json.Marshal(map[string]any{"t": "paste", "text": p, "part": i + 1, "parts": len(parts)})
		msgs = append(msgs, string(b))
	}
	return msgs
}

func (w *watcher) note(t *testing.T) string {
	t.Helper()
	select {
	case got := <-w.notes:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("no notice")
		return ""
	}
}

func (w *watcher) quiet(t *testing.T) {
	t.Helper()
	select {
	case got := <-w.notes:
		t.Fatalf("an unexpected message: %s", got)
	case <-time.After(300 * time.Millisecond):
	}
}

// fakePaste is the worker's input.paste: it records the parts and answers focused, and inserted short by short.
type fakePaste struct {
	mu      sync.Mutex
	texts   []string
	focused bool
	short   int
}

func (f *fakePaste) handle(_ *workertest.Worker, r workertest.Req) workertest.Reply {
	f.mu.Lock()
	defer f.mu.Unlock()
	text, _ := r.Args["text"].(string)
	f.texts = append(f.texts, text)
	n := utf8.RuneCountInString(text)
	if !f.focused {
		return workertest.Reply{Result: map[string]any{"focused": false, "inserted": 0, "sent": n}}
	}
	return workertest.Reply{Result: map[string]any{"focused": true, "inserted": n - f.short, "sent": n}}
}

func (f *fakePaste) set(focused bool, short int) {
	f.mu.Lock()
	f.texts, f.focused, f.short = nil, focused, short
	f.mu.Unlock()
}

func (f *fakePaste) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.texts...)
}

func TestLivePasteInParts(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	fp := &fakePaste{focused: true}
	w.Handle("input.paste", fp.handle)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	// While the person only watches, nothing of a paste reaches the page.
	for _, m := range pasteMsgs("смотрю") {
		v.send(t, m)
	}
	v.quiet(t)
	if got := fp.got(); len(got) != 0 {
		t.Fatalf("a paste while watching reached the worker: %d parts", len(got))
	}
	v.send(t, `{"t":"take"}`)
	if got := v.next(t); got != stateLive {
		t.Fatalf("after take: %s", got)
	}

	// 9000 Cyrillic characters in 6000-byte parts: each part to the worker as it comes, in order, then paste_done.
	text := strings.Repeat("Привет, форум! ", 600)
	msgs := pasteMsgs(text)
	if len(msgs) != 3 {
		t.Fatalf("parts: %d", len(msgs))
	}
	for _, m := range msgs {
		if len(m) > 8<<10 {
			t.Fatalf("a part's message is over the hub's 8 KiB: %d", len(m))
		}
		v.send(t, m)
	}
	if got := v.note(t); got != `{"t":"notice","code":"paste_done","n":9000,"of":9000}` {
		t.Fatalf("done: %s", got)
	}
	if got := fp.got(); len(got) != 3 || strings.Join(got, "") != text {
		t.Fatalf("the parts at the worker: %d, whole %v", len(got), strings.Join(got, "") == text)
	}

	// A part the field took only some of: paste_partial with the sums.
	fp.set(true, 10)
	for _, m := range msgs {
		v.send(t, m)
	}
	if got := v.note(t); got != `{"t":"notice","code":"paste_partial","n":8970,"of":9000}` {
		t.Fatalf("partial: %s", got)
	}

	// Nothing focused at the first part: nothing_focused once, and the other parts never reach the worker.
	fp.set(false, 0)
	for _, m := range msgs {
		v.send(t, m)
	}
	if got := v.note(t); got != `{"t":"notice","code":"nothing_focused"}` {
		t.Fatalf("nothing focused: %s", got)
	}
	v.quiet(t)
	if got := fp.got(); len(got) != 1 {
		t.Fatalf("parts after nothing focused: %d, want 1", len(got))
	}

	// A paste without part and parts is 1 of 1.
	fp.set(true, 0)
	v.send(t, `{"t":"paste","text":"Привет"}`)
	if got := v.note(t); got != `{"t":"notice","code":"paste_done","n":6,"of":6}` {
		t.Fatalf("one part: %s", got)
	}

	// Past 20000 characters nothing more goes in: the rest counts as sent, not inserted.
	fp.set(true, 0)
	big := strings.Repeat("я", 25000)
	for _, m := range pasteMsgs(big) {
		v.send(t, m)
	}
	if got := v.note(t); got != `{"t":"notice","code":"paste_partial","n":20000,"of":25000}` {
		t.Fatalf("capped: %s", got)
	}
	if n := utf8.RuneCountInString(strings.Join(fp.got(), "")); n != 20000 {
		t.Fatalf("characters at the worker: %d, want 20000", n)
	}

	// A part out of order, or a bad pair, is dropped without a word; the next paste starts afresh.
	fp.set(true, 0)
	for _, m := range []string{
		`{"t":"paste","text":"второй","part":2,"parts":2}`,
		`{"t":"paste","text":"x","part":3,"parts":2}`,
		`{"t":"paste","text":"x","part":1,"parts":65}`,
		`{"t":"paste","text":"x","part":0,"parts":2}`,
	} {
		v.send(t, m)
	}
	v.quiet(t)
	if got := fp.got(); len(got) != 0 {
		t.Fatalf("dropped parts reached the worker: %v", got)
	}
	v.send(t, `{"t":"paste","text":"раз","part":1,"parts":2}`)
	v.send(t, `{"t":"paste","text":"два","part":2,"parts":2}`)
	if got := v.note(t); got != `{"t":"notice","code":"paste_done","n":6,"of":6}` {
		t.Fatalf("after the dropped ones: %s", got)
	}
}

func TestLiveNavigateAndReload(t *testing.T) {
	e := setup(t, 2, func(c *session.Config) { c.Address = tools.LiveAddress([]string{"10.1.2.3"}) })
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	var mu sync.Mutex
	var urls []string
	w.Handle("page.navigate", func(_ *workertest.Worker, r workertest.Req) workertest.Reply {
		u, _ := r.Args["url"].(string)
		mu.Lock()
		urls = append(urls, u)
		mu.Unlock()
		if strings.Contains(u, "refused.example") {
			return workertest.Reply{Code: "address_refused", Msg: "navigation refused: refused.example is private"}
		}
		return workertest.Reply{Result: map[string]any{"url": u, "title": "Forum"}}
	})
	navigated := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), urls...)
	}
	reloads := func() int {
		n := 0
		for _, r := range w.Reqs() {
			if r.Op == "page.reload" {
				n++
			}
		}
		return n
	}
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	v.send(t, `{"t":"navigate","url":"4pda.to"}`)
	v.send(t, `{"t":"reload"}`)
	v.quiet(t)
	if len(navigated()) != 0 || reloads() != 0 {
		t.Fatalf("a watcher's navigate or reload reached the worker: %v, %d reloads", navigated(), reloads())
	}
	v.send(t, `{"t":"take"}`)
	if got := v.next(t); got != stateLive {
		t.Fatalf("after take: %s", got)
	}

	v.send(t, `{"t":"navigate","url":"4pda.to/forum/index.php?act=post"}`)
	waitFor(t, "the navigation", func() bool { return len(navigated()) == 1 })
	if got := navigated()[0]; got != "https://4pda.to/forum/index.php?act=post" {
		t.Fatalf("navigated to %s", got)
	}
	for _, bad := range []string{"javascript:alert(1)", "http://127.0.0.1:8080/", "http://10.1.2.3/", "localhost:3000",
		"file:///etc/passwd", "https://user:pass@bank.example/", "", "https://refused.example/"} {
		b, _ := json.Marshal(map[string]string{"t": "navigate", "url": bad})
		v.send(t, string(b))
		if got := v.note(t); got != `{"t":"notice","code":"address_refused"}` {
			t.Fatalf("navigate %q: %s", bad, got)
		}
	}
	if got := navigated(); len(got) != 2 || got[1] != "https://refused.example/" {
		t.Fatalf("navigations at the worker: %v (only the worker's refusal may reach it)", got)
	}
	v.send(t, `{"t":"reload"}`)
	waitFor(t, "the reload", func() bool { return reloads() == 1 })
	v.quiet(t)
}

func TestAgentTapsReachTheViewer(t *testing.T) {
	e := setup(t, 2, nil)
	start(t, e, alice, false)
	w := e.hub.worker(alice)
	id, err := e.m.OpenScreen(context.Background(), alice)
	if err != nil {
		t.Fatal(err)
	}
	v := watchLive(t, e, alice, id)
	for _, bad := range []map[string]any{
		{"ev": "tap", "x": 1.5, "y": 0.2},
		{"ev": "tap", "y": 0.2},
		{"ev": "tap", "x": "0.4", "y": 0.2},
	} {
		if err := w.Event(bad); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Event(map[string]any{"ev": "tap", "x": 0.42, "y": 0.31, "secret": "hunter2"}); err != nil {
		t.Fatal(err)
	}
	// A watcher sees the agent's clicks too: that is what it watches.
	if got := v.note(t); got != `{"by":"agent","t":"tap","x":0.42,"y":0.31}` {
		t.Fatalf("tap: %s", got)
	}
	v.quiet(t)
}

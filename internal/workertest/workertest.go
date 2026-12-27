// Package workertest is a fake worker for main's tests: it dials main's /worker/connect as the worker container
// does (design §2), sends ready, answers ops from a table, streams profiles, downloads, screenshots and live frames,
// plays a site for vault's fill engine (Page), and records everything main sent. Only tests import it.
package workertest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Kinds of a binary frame (as package worker has them).
const (
	KindLive       byte = 0x01
	KindProfile    byte = 0x02
	KindFile       byte = 0x03
	KindScreenshot byte = 0x04
)

// Req is a request main sent, with the bytes it streamed under its id.
type Req struct {
	ID   uint32
	Op   string
	Args map[string]any
	Data []byte
}

// Reply is a handler's answer: a result, or an error code and message.
type Reply struct {
	Result any
	Code   string
	Msg    string
	// Stream is sent as binary frames of Kind under the request's id before the answer, whose result then carries its
	// size and sha256 (unless the result already has them).
	Stream []byte
	Kind   byte
	// Chunk is the size of the stream's binary frames (100 KiB when zero).
	Chunk int
	// NoAnswer leaves the request unanswered (a hung worker).
	NoAnswer bool
}

// Handler answers one op.
type Handler func(w *Worker, r Req) Reply

// Worker is a fake worker connection.
type Worker struct {
	ws *websocket.Conn

	mu       sync.Mutex
	handlers map[string]Handler
	reqs     []Req
	waiting  map[uint32]*Req // streams to the worker that are still coming
	// Profile is what profile.put received last (and what profile.get sends back).
	Profile []byte
	// Downloads are the files downloads.get serves, by id.
	Downloads map[string][]byte
	// Page is the browser the engine.* ops act on (engine.go).
	Page *Page
	done chan struct{}
}

// Dial connects to main as worker id with token, sends ready and serves until the connection ends.
func Dial(ctx context.Context, url, id, token string, handlers map[string]Handler) (*Worker, error) {
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if id != "" {
		h.Set("X-Worker-Id", id)
	}
	ws, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(32 << 20)
	w := &Worker{ws: ws, handlers: map[string]Handler{}, waiting: map[uint32]*Req{},
		Downloads: map[string][]byte{}, Page: newPage(), done: make(chan struct{})}
	for op, fn := range Defaults() {
		w.handlers[op] = fn
	}
	for op, fn := range handlers {
		w.handlers[op] = fn
	}
	go w.serve() //nolint:gosec // G118: the connection outlives the dial
	if err := w.Event(map[string]any{"ev": "ready", "engine": "fake"}); err != nil {
		return nil, err
	}
	return w, nil
}

// Done is closed when the connection ended.
func (w *Worker) Done() <-chan struct{} { return w.done }

// Close drops the connection (a crash when main did not ask for it).
func (w *Worker) Close() { _ = w.ws.Close(websocket.StatusGoingAway, "bye") }

// Handle replaces an op's handler.
func (w *Worker) Handle(op string, fn Handler) {
	w.mu.Lock()
	w.handlers[op] = fn
	w.mu.Unlock()
}

// Reqs are the requests main sent so far.
func (w *Worker) Reqs() []Req {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]Req(nil), w.reqs...)
}

// Ops are the ops main sent so far, in order.
func (w *Worker) Ops() []string {
	var out []string
	for _, r := range w.Reqs() {
		out = append(out, r.Op)
	}
	return out
}

// Event sends an event.
func (w *Worker) Event(ev map[string]any) error {
	b, _ := json.Marshal(ev)
	return w.ws.Write(context.Background(), websocket.MessageText, b)
}

// Frame sends a live frame.
func (w *Worker) Frame(jpeg []byte) error {
	return w.ws.Write(context.Background(), websocket.MessageBinary, frame(KindLive, 0, jpeg))
}

func frame(kind byte, id uint32, payload []byte) []byte {
	b := make([]byte, 5+len(payload))
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:5], id)
	copy(b[5:], payload)
	return b
}

func (w *Worker) serve() {
	defer close(w.done)
	for {
		typ, data, err := w.ws.Read(context.Background())
		if err != nil {
			return
		}
		if typ == websocket.MessageBinary {
			if len(data) < 5 {
				continue
			}
			id := binary.BigEndian.Uint32(data[1:5])
			w.mu.Lock()
			r := w.waiting[id]
			if r != nil {
				r.Data = append(r.Data, data[5:]...)
				if size, ok := r.Args["size"].(float64); ok && len(r.Data) >= int(size) {
					delete(w.waiting, id)
					w.mu.Unlock()
					w.run(*r)
					continue
				}
			}
			w.mu.Unlock()
			continue
		}
		var in struct {
			ID   uint32         `json:"id"`
			Op   string         `json:"op"`
			Args map[string]any `json:"args"`
		}
		if json.Unmarshal(data, &in) != nil {
			continue
		}
		r := Req{ID: in.ID, Op: in.Op, Args: in.Args}
		if size, ok := in.Args["size"].(float64); ok && size > 0 && (in.Op == "profile.put" || in.Op == "upload") {
			w.mu.Lock()
			w.waiting[in.ID] = &r
			w.mu.Unlock()
			continue
		}
		w.run(r)
	}
}

func (w *Worker) run(r Req) {
	w.mu.Lock()
	w.reqs = append(w.reqs, r)
	fn := w.handlers[r.Op]
	w.mu.Unlock()
	go func() {
		var rep Reply
		if fn == nil {
			rep = Reply{Code: "unknown_op", Msg: "unknown op"}
		} else {
			rep = fn(w, r)
		}
		if rep.NoAnswer {
			return
		}
		w.answer(r, rep)
	}()
}

func (w *Worker) answer(r Req, rep Reply) {
	ctx := context.Background()
	if rep.Code != "" {
		b, _ := json.Marshal(map[string]any{"id": r.ID, "ok": false, "error": map[string]string{"code": rep.Code,
			"message": rep.Msg}})
		_ = w.ws.Write(ctx, websocket.MessageText, b)
		return
	}
	res := rep.Result
	if rep.Stream != nil || rep.Kind != 0 {
		chunk := rep.Chunk
		if chunk <= 0 {
			chunk = 100 << 10
		}
		for off := 0; off < len(rep.Stream); off += chunk {
			end := min(off+chunk, len(rep.Stream))
			_ = w.ws.Write(ctx, websocket.MessageBinary, frame(rep.Kind, r.ID, rep.Stream[off:end]))
		}
		sum := sha256.Sum256(rep.Stream)
		m, _ := res.(map[string]any)
		if m == nil {
			m = map[string]any{}
		}
		if _, ok := m["size"]; !ok {
			m["size"] = len(rep.Stream)
		}
		if _, ok := m["sha256"]; !ok {
			m["sha256"] = hex.EncodeToString(sum[:])
		}
		res = m
	}
	if res == nil {
		res = map[string]any{}
	}
	b, _ := json.Marshal(map[string]any{"id": r.ID, "ok": true, "result": res})
	_ = w.ws.Write(ctx, websocket.MessageText, b)
}

// WaitOp waits until main sent op, or the timeout.
func (w *Worker) WaitOp(op string, timeout time.Duration) (Req, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, r := range w.Reqs() {
			if r.Op == op {
				return r, nil
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return Req{}, errors.New("workertest: main never sent " + op)
}

// Defaults are the handlers of a well-behaved worker on one page.
func Defaults() map[string]Handler {
	page := func(_ *Worker, _ Req) Reply {
		return Reply{Result: map[string]any{"url": "https://example.com/", "title": "Example Domain"}}
	}
	ok := func(*Worker, Req) Reply { return Reply{Result: map[string]any{}} }
	h := map[string]Handler{
		"profile.put": func(w *Worker, r Req) Reply {
			w.mu.Lock()
			w.Profile = append([]byte(nil), r.Data...)
			w.mu.Unlock()
			sum := sha256.Sum256(r.Data)
			return Reply{Result: map[string]any{"size": len(r.Data), "sha256": hex.EncodeToString(sum[:])}}
		},
		"profile.get": func(w *Worker, _ Req) Reply {
			w.mu.Lock()
			p := append([]byte(nil), w.Profile...)
			w.mu.Unlock()
			if len(p) == 0 {
				p = []byte("a fresh profile archive")
			}
			return Reply{Stream: p, Kind: KindProfile}
		},
		"site.clear":     ok,
		"browser.launch": page,
		"browser.close":  ok,
		"page.navigate": func(w *Worker, r Req) Reply {
			u, _ := r.Args["url"].(string)
			w.Page.Navigate(u)
			return Reply{Result: map[string]any{"url": u, "title": "Page at " + u}}
		},
		"page.back":    page,
		"page.forward": page,
		"page.reload":  page,
		"page.snapshot": func(*Worker, Req) Reply {
			return Reply{Result: map[string]any{"url": "https://example.com/", "title": "Example Domain",
				"tree": "- heading \"Example Domain\" [ref=e1]\n- link \"More information...\" [ref=e2]"}}
		},
		"page.screenshot": func(*Worker, Req) Reply {
			return Reply{Stream: []byte("\xff\xd8\xff\xe0fake jpeg\xff\xd9"), Kind: KindScreenshot,
				Result: map[string]any{"mime": "image/jpeg", "width": 1280, "height": 800}}
		},
		"page.click": ok,
		"page.hover": ok,
		"page.drag":  ok,
		"page.type": func(_ *Worker, r Req) Reply {
			n := len([]rune(fmt.Sprint(r.Args["text"])))
			return Reply{Result: map[string]any{"url": "https://example.com/", "title": "Example Domain",
				"length": n, "expected": n, "complete": true}}
		},
		"page.fill": func(_ *Worker, r Req) Reply {
			fields, _ := r.Args["fields"].([]any)
			checks := []map[string]any{}
			for _, f := range fields {
				m, _ := f.(map[string]any)
				n := len([]rune(fmt.Sprint(m["value"])))
				checks = append(checks, map[string]any{"ref": m["ref"], "length": n, "expected": n, "complete": true})
			}
			return Reply{Result: map[string]any{"filled": len(fields), "fields": checks}}
		},
		"page.select": ok,
		"page.press":  ok,
		"page.scroll": ok,
		"page.find": func(*Worker, Req) Reply {
			return Reply{Result: map[string]any{"matches": []map[string]any{{"ref": "e2", "text": "More information..."}}}}
		},
		"page.wait":   func(*Worker, Req) Reply { return Reply{Result: map[string]any{"found": true}} },
		"page.dialog": ok,
		"tabs.list": func(*Worker, Req) Reply {
			return Reply{Result: map[string]any{"tabs": []map[string]any{{"index": 0, "url": "https://example.com/",
				"title": "Example Domain", "active": true}}}}
		},
		"tabs.open":      page,
		"tabs.select":    page,
		"tabs.close":     ok,
		"downloads.list": func(*Worker, Req) Reply { return Reply{Result: map[string]any{"downloads": []any{}}} },
		"downloads.get": func(w *Worker, r Req) Reply {
			id := fmt.Sprint(r.Args["id"]) // a string or a number, as main got it in the event
			w.mu.Lock()
			data, ok := w.Downloads[id]
			w.mu.Unlock()
			if !ok {
				return Reply{Code: "not_found", Msg: "no such download"}
			}
			return Reply{Stream: data, Kind: KindFile}
		},
		"upload": ok,
		// The page's area of the display, as Camoufox's window holds it below its hidden toolbar.
		"live.start": func(*Worker, Req) Reply {
			return Reply{Result: map[string]any{"w": 1280, "h": 715, "fps": 8, "quality": 60}}
		},
		"live.stop":     ok,
		"input.pointer": ok,
		"input.wheel":   ok,
		"input.key":     ok,
		"input.text":    ok,
	}
	for _, op := range []string{"engine.tabs", "engine.new_tab", "engine.close_tab", "engine.evaluate", "engine.reload",
		"engine.snapshot", "engine.upload", "engine.begin", "engine.end", "engine.protect"} {
		h[op] = func(w *Worker, r Req) Reply { return w.Page.engine(r) }
	}
	return h
}

// Data returns everything main streamed to the worker, joined, for leak checks.
func (w *Worker) Data() []byte {
	var b bytes.Buffer
	for _, r := range w.Reqs() {
		b.Write(r.Data)
	}
	return b.Bytes()
}

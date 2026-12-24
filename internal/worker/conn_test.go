package worker_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/devXpro/browser/internal/worker"
	"github.com/devXpro/browser/internal/workertest"
)

type pair struct {
	conn   *worker.Conn
	fake   *workertest.Worker
	events chan worker.Event
	frames chan []byte
}

func connect(t *testing.T, handlers map[string]workertest.Handler) *pair {
	t.Helper()
	p := &pair{events: make(chan worker.Event, 16), frames: make(chan []byte, 16)}
	ready := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c := worker.New(ws, nil)
		c.OnEvent = func(e worker.Event) { p.events <- e }
		c.OnFrame = func(b []byte) { p.frames <- append([]byte(nil), b...) }
		p.conn = c
		close(ready)
		_ = c.Run(context.Background())
	}))
	t.Cleanup(srv.Close)
	fake, err := workertest.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), "w-1", "tok", handlers)
	if err != nil {
		t.Fatal(err)
	}
	p.fake = fake
	<-ready
	t.Cleanup(func() { p.conn.Close("test over") })
	select {
	case e := <-p.events:
		if e.Name != worker.EventReady {
			t.Fatalf("first event %q", e.Name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no ready event")
	}
	return p
}

func TestCallAnswerAndRefusal(t *testing.T) {
	p := connect(t, map[string]workertest.Handler{
		"page.click": func(*workertest.Worker, workertest.Req) workertest.Reply {
			return workertest.Reply{Code: "no_element", Msg: "no element e9 on https://evil.example/"}
		},
	})
	res, err := p.conn.Call(context.Background(), worker.OpNavigate, map[string]string{"url": "https://example.com/a"}, 0)
	if err != nil || !strings.Contains(string(res), "https://example.com/a") {
		t.Fatalf("navigate: %s %v", res, err)
	}
	_, err = p.conn.Call(context.Background(), worker.OpClick, map[string]string{"ref": "e9"}, 0)
	var we *worker.Error
	if !errors.As(err, &we) || we.Code != "no_element" || strings.Contains(err.Error(), "evil") {
		t.Fatalf("refusal: %v (the error text must hold the code only)", err)
	}
	if got := p.fake.Ops(); len(got) != 2 || got[0] != worker.OpNavigate {
		t.Fatalf("ops: %v", got)
	}
}

func TestTimeoutAndClose(t *testing.T) {
	p := connect(t, map[string]workertest.Handler{
		"page.hover": func(*workertest.Worker, workertest.Req) workertest.Reply { return workertest.Reply{NoAnswer: true} },
	})
	start := time.Now()
	_, err := p.conn.Call(context.Background(), worker.OpHover, map[string]string{"ref": "e1"}, 200*time.Millisecond)
	if !errors.Is(err, worker.ErrTimeout) || time.Since(start) > time.Second {
		t.Fatalf("hung op: %v after %v", err, time.Since(start))
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := p.conn.Call(context.Background(), worker.OpHover, map[string]string{"ref": "e1"}, 5*time.Second)
		if !errors.Is(err, worker.ErrClosed) {
			t.Errorf("a call when the worker went away: %v", err)
		}
	}()
	time.Sleep(100 * time.Millisecond)
	p.fake.Close()
	wg.Wait()
	select {
	case <-p.conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the connection did not end")
	}
	if _, err := p.conn.Call(context.Background(), worker.OpClick, nil, 0); !errors.Is(err, worker.ErrClosed) {
		t.Fatalf("a call after the end: %v", err)
	}
}

func TestStreamsBothWays(t *testing.T) {
	p := connect(t, nil)
	archive := bytes.Repeat([]byte("tar.zst bytes "), 100000) // 1.4 MB: several chunks each way
	sum := sha256.Sum256(archive)
	res, err := p.conn.Put(context.Background(), worker.OpProfilePut, nil, worker.KindProfile, bytes.NewReader(archive),
		int64(len(archive)), sum)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	var si worker.StreamInfo
	_ = json.Unmarshal(res, &si)
	if si.Size == nil || *si.Size != int64(len(archive)) || !bytes.Equal(p.fake.Profile, archive) {
		t.Fatal("the worker did not get the archive")
	}
	s, err := p.conn.Fetch(context.Background(), worker.OpProfileGet, nil, worker.KindProfile, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(got, archive) {
		t.Fatalf("fetch: %d bytes, %v", len(got), err)
	}
	if _, err := s.Result(); err != nil {
		t.Fatal(err)
	}
	img, _, err := p.conn.FetchAll(context.Background(), worker.OpScreenshot, map[string]int{"quality": 60},
		worker.KindScreenshot, 1<<20)
	if err != nil || !bytes.HasPrefix(img, []byte("\xff\xd8")) {
		t.Fatalf("screenshot: %v", err)
	}
}

func TestStreamThatLiesIsRefused(t *testing.T) {
	p := connect(t, map[string]workertest.Handler{
		"downloads.get": func(*workertest.Worker, workertest.Req) workertest.Reply {
			return workertest.Reply{Stream: []byte("the file"), Kind: worker.KindFile,
				Result: map[string]any{"size": 8, "sha256": strings.Repeat("0", 64)}}
		},
	})
	s, err := p.conn.Fetch(context.Background(), worker.OpDownloadsGet, map[string]string{"id": "d1"}, worker.KindFile, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(s); !errors.Is(err, worker.ErrStream) {
		t.Fatalf("a stream whose hash lies: %v", err)
	}
}

func TestEventsAndFrames(t *testing.T) {
	p := connect(t, nil)
	_ = p.fake.Event(map[string]any{"ev": "page_changed", "url": "https://example.com/next", "title": "Next"})
	_ = p.fake.Frame([]byte("jpeg-1"))
	select {
	case e := <-p.events:
		var pc worker.PageChanged
		if e.Name != worker.EventPageChanged || e.Decode(&pc) != nil || pc.URL != "https://example.com/next" {
			t.Fatalf("event: %+v", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event")
	}
	select {
	case f := <-p.frames:
		if string(f) != "jpeg-1" {
			t.Fatalf("frame %q", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no frame")
	}
}

func TestFrames(t *testing.T) {
	b := worker.Frame(worker.KindFile, 0x01020304, []byte("xy"))
	kind, id, payload, err := worker.ParseFrame(b)
	if err != nil || kind != worker.KindFile || id != 0x01020304 || string(payload) != "xy" {
		t.Fatalf("frame: %v %v %v %v", kind, id, payload, err)
	}
	if _, _, _, err := worker.ParseFrame([]byte{1, 2}); !errors.Is(err, worker.ErrFrame) {
		t.Fatal("a short frame parsed")
	}
	if worker.Timeout(worker.OpNavigate) != 45*time.Second || worker.Timeout(worker.OpClick) != 30*time.Second {
		t.Fatal("timeouts")
	}
}

// A stream nobody reads yet never stalls the link (SR1 H3): other calls answer meanwhile, the stream's bytes wait,
// sealed, in a file that is already unlinked, and a stream past its max ends with ErrTooLarge.
func TestAStreamNeverStallsTheLink(t *testing.T) {
	before := worker.Spooled() // what earlier tests left open
	p := connect(t, nil)
	dir := t.TempDir()
	p.conn.SpoolDir = dir
	big := bytes.Repeat([]byte("profile bytes "), 300<<10) // 4 MiB: many chunks
	p.fake.Profile = big
	s, err := p.conn.Fetch(context.Background(), worker.OpProfileGet, nil, worker.KindProfile, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The stream is not read: a call on the same link still answers.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := p.conn.Call(ctx, worker.OpTabsList, map[string]any{}, 0); err != nil {
		t.Fatalf("a call behind an unread stream: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("the spool left %d files in its directory", len(left))
	}
	got, err := io.ReadAll(s)
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("the stream: %d of %d bytes, %v", len(got), len(big), err)
	}
	if _, err := s.Result(); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	small, err := p.conn.Fetch(context.Background(), worker.OpProfileGet, nil, worker.KindProfile, 0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for wait := time.Now().Add(2 * time.Second); worker.Spooled() == before && time.Now().Before(wait); {
		time.Sleep(5 * time.Millisecond) // the chunks are on their way
	}
	if worker.Spooled() == before {
		t.Fatal("an open spool counts nothing against the disk budget")
	}
	if _, err := io.ReadAll(small); !errors.Is(err, worker.ErrTooLarge) {
		t.Fatalf("a stream past its max: %v", err)
	}
	_ = small.Close()
	if n := worker.Spooled() - before; n != 0 {
		t.Fatalf("closed spools still count %d bytes", n)
	}
}

// What a worker sends is capped per message (SR2 L6): an event past MaxEvent and a frame past MaxFrame are dropped,
// a stream chunk past ChunkSize fails its stream, and a message past MaxMessage ends the link.
func TestWorkerMessagesAreCapped(t *testing.T) {
	p := connect(t, map[string]workertest.Handler{
		"downloads.get": func(*workertest.Worker, workertest.Req) workertest.Reply {
			return workertest.Reply{Stream: bytes.Repeat([]byte("x"), 600<<10), Kind: worker.KindFile, Chunk: 300 << 10}
		},
	})
	if err := p.fake.Event(map[string]any{"ev": "page_changed", "url": "https://example.com/",
		"title": strings.Repeat("t", worker.MaxEvent)}); err != nil {
		t.Fatal(err)
	}
	if err := p.fake.Frame(bytes.Repeat([]byte{0xff}, worker.MaxFrame+1)); err != nil {
		t.Fatal(err)
	}
	if err := p.fake.Event(map[string]any{"ev": "page_changed", "url": "https://example.com/small"}); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-p.events:
		if !strings.Contains(string(e.Raw), "/small") {
			t.Fatalf("an oversized event came through: %d bytes", len(e.Raw))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no event at all")
	}
	select {
	case f := <-p.frames:
		t.Fatalf("an oversized frame came through: %d bytes", len(f))
	default:
	}
	s, err := p.conn.Fetch(context.Background(), worker.OpDownloadsGet, map[string]string{"id": "d1"}, worker.KindFile,
		0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(s); !errors.Is(err, worker.ErrStream) {
		t.Fatalf("a stream of oversized chunks: %v", err)
	}
	_ = s.Close()
	// A message past MaxMessage ends the link.
	_ = p.fake.Event(map[string]any{"ev": "page_changed", "title": strings.Repeat("t", worker.MaxMessage)})
	select {
	case <-p.conn.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the link outlived a message past MaxMessage")
	}
}

package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/devXpro/browser/internal/outbox"
	"github.com/devXpro/browser/internal/store"
)

// A viewer that does not read (a slow phone) never stalls the worker's read loop: an agent's tap waits in its
// one-slot channel, it is not written from onEvent.
func TestATapNeverWaitsForASlowViewer(t *testing.T) {
	conns := make(chan *websocket.Conn, 1)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conns <- ws
		<-done
	}))
	t.Cleanup(func() {
		close(done)
		srv.Close()
	})
	client, _, err := websocket.Dial(context.Background(), "ws"+srv.URL[4:], nil) //nolint:bodyclose // a 101 has no body
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.CloseNow() })
	ws := <-conns
	// The viewer never reads: frames fill the way to it until a write blocks, holding the connection's write lock,
	// as frames to a slow phone do.
	big := make([]byte, 1<<20)
	var wrote atomic.Int64
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			err := ws.Write(ctx, websocket.MessageBinary, big)
			cancel()
			if err != nil {
				return
			}
			wrote.Add(1)
		}
	}()
	deadline := time.Now().Add(20 * time.Second)
	last, still := int64(-1), time.Now()
	for {
		if n := wrote.Load(); n != last {
			last, still = n, time.Now()
		} else if time.Since(still) > 500*time.Millisecond {
			break // no write finished for half a second: the writer is stuck
		}
		if time.Now().After(deadline) {
			t.Skip("the socket buffers never filled")
		}
		time.Sleep(20 * time.Millisecond)
	}

	m := New(Config{Hub: liveHub{deleted: make(chan string, 1)}, Outbox: outbox.New()})
	t.Cleanup(m.Close)
	v := &viewer{ws: ws, frames: make(chan []byte, 1), meta: make(chan struct{}, 1), focus: make(chan []byte, 1),
		taps: make(chan []byte, 1), nav: make(chan viewerMsg, 1), closed: make(chan struct{})}
	s := &Session{ID: "s-1", P: store.Person{Acc: "acc_one", ID: "per_alice"}, State: StateRunning}
	s.Live = &Live{Session: "l-1", Kind: KindWatch, State: LiveViewing, ExpiresAt: time.Now().Add(LiveTTL), viewer: v}
	started := time.Now()
	for range 3 {
		m.relayTap(s, 0.5, 0.5)
	}
	if took := time.Since(started); took > 200*time.Millisecond {
		t.Fatalf("three taps to a slow viewer held the worker's loop for %v", took)
	}
	close(v.closed)
}

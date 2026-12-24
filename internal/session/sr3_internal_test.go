package session

import (
	"context"
	"testing"
	"time"

	"github.com/devXpro/browser/internal/hubapi"
	"github.com/devXpro/browser/internal/outbox"
	"github.com/devXpro/browser/internal/store"
)

// I1: the frame slot keeps the latest frame: a viewer the writer has not caught up with gets the screen as it is
// now, never an older one in its place (the worker sends a still screen only once).
func TestSR3FrameSlotKeepsTheLatest(t *testing.T) {
	ch := make(chan []byte, 1)
	for _, f := range []string{"old", "older than now", "now"} {
		offerLatest(ch, []byte(f))
	}
	if got := string(<-ch); got != "now" {
		t.Fatalf("the slot gave %q", got)
	}
	select {
	case f := <-ch:
		t.Fatalf("a second frame waited: %q", f)
	default:
	}
}

// liveHub is the hub as expireLive needs it: live sessions it deletes.
type liveHub struct{ deleted chan string }

func (h liveHub) CreateWorker(context.Context, string, string) (hubapi.Worker, error) {
	return hubapi.Worker{}, nil
}
func (h liveHub) DeleteWorker(context.Context, string) error { return nil }
func (h liveHub) CreateLive(context.Context, string, string, time.Duration, string) (hubapi.Live, error) {
	return hubapi.Live{}, nil
}
func (h liveHub) DeleteLive(_ context.Context, id string) error { h.deleted <- id; return nil }
func (h liveHub) ListWorkers(context.Context) (int, []hubapi.WorkerInfo, error) {
	return 0, nil, nil
}
func (h liveHub) HoldWorker(context.Context, string, time.Time) error { return nil }

// I3: the expiry of a live session ends that one only. The person may have finished it and the assistant opened a
// new hand-off in between: that one keeps its own 15 minutes.
func TestSR3ExpiryEndsItsOwnLiveSessionOnly(t *testing.T) {
	hub := liveHub{deleted: make(chan string, 4)}
	m := New(Config{Hub: hub, Outbox: outbox.New()})
	t.Cleanup(m.Close)
	s := &Session{ID: "s-1", P: store.Person{Acc: "acc_one", ID: "per_alice"}, State: StateRunning}
	s.Live = &Live{Session: "l-new", Kind: KindHandoff, State: LiveWaiting, ExpiresAt: time.Now().Add(LiveTTL)}
	m.expireLive(s, "l-old") // the expiry the tick saw for the previous hand-off
	if s.Live.State != LiveWaiting {
		t.Fatalf("the newer hand-off ended with the old one's expiry: %+v", s.Live)
	}
	m.expireLive(s, "l-new")
	if s.Live.State != LiveEnded {
		t.Fatalf("its own expiry: %+v", s.Live)
	}
	if id := <-hub.deleted; id != "l-new" {
		t.Fatalf("deleted %q", id)
	}
}

package session

import (
	"context"
	"testing"
	"time"
)

// The gate is first come, first served: ops share it, a fill holds it alone, and an op asked for during a fill (or
// behind a waiting fill) goes only after it.
func TestGateOrder(t *testing.T) {
	var g opGate
	ctx := context.Background()
	if err := g.acquire(ctx, false); err != nil { // an op in flight
		t.Fatal(err)
	}
	fill := make(chan struct{})
	go func() {
		_ = g.acquire(ctx, true)
		close(fill)
	}()
	time.Sleep(20 * time.Millisecond)
	late := make(chan struct{})
	go func() {
		_ = g.acquire(ctx, false) // asked for after the fill
		close(late)
	}()
	time.Sleep(20 * time.Millisecond)
	select {
	case <-fill:
		t.Fatal("the fill went while an op was in flight")
	case <-late:
		t.Fatal("an op went past a waiting fill")
	default:
	}
	g.release(false)
	<-fill
	time.Sleep(20 * time.Millisecond)
	select {
	case <-late:
		t.Fatal("an op went while the fill held the gate")
	default:
	}
	g.release(true)
	<-late
	g.release(false)
	// A waiter whose context ends leaves the queue, and the ones behind it go.
	_ = g.acquire(ctx, true)
	cctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := g.acquire(cctx, false); err == nil {
		t.Fatal("an op went during a fill")
	}
	g.release(true)
	if err := g.acquire(ctx, true); err != nil {
		t.Fatal(err)
	}
	g.release(true)
}

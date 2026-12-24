package session

import (
	"context"
	"errors"
	"sync"
	"time"
)

// opGate orders a session's page ops around its Vault fills (SR2 H1). Page ops share it; a fill holds it alone, from
// its check of the tab until the worker answered. It is first come, first served: an op asked for while a fill runs
// or waits queues behind it, and a fill waits for the ops already in flight. So nothing the assistant does (a back,
// a navigation, a click that moves the focus) can reach the page while a login is typed into it.
type opGate struct {
	mu      sync.Mutex
	shared  int  // ops holding it
	alone   bool // a fill holds it
	waiters []*gateWaiter
}

type gateWaiter struct {
	alone bool
	ready chan struct{}
}

// gateWait bounds how long a page op waits behind a fill: a fill's own deadline (45 s) and some room.
const gateWait = 60 * time.Second

// ErrFilling is a page op that waited gateWait for a Vault fill of its session.
var ErrFilling = errors.New("session: a Vault login is being filled in")

// acquire takes the gate, alone for a fill; it waits in turn until ctx ends.
func (g *opGate) acquire(ctx context.Context, alone bool) error {
	g.mu.Lock()
	if len(g.waiters) == 0 && g.free(alone) {
		g.take(alone)
		g.mu.Unlock()
		return nil
	}
	w := &gateWaiter{alone: alone, ready: make(chan struct{})}
	g.waiters = append(g.waiters, w)
	g.mu.Unlock()
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
	}
	g.mu.Lock()
	select {
	case <-w.ready: // granted as ctx ended: give it back
		g.mu.Unlock()
		g.release(alone)
		return ctx.Err()
	default:
	}
	for i, x := range g.waiters {
		if x == w {
			g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
			break
		}
	}
	g.grant() // the ones behind it may go now
	g.mu.Unlock()
	return ctx.Err()
}

// release gives back what acquire took.
func (g *opGate) release(alone bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if alone {
		g.alone = false
	} else {
		g.shared--
	}
	g.grant()
}

func (g *opGate) free(alone bool) bool {
	if alone {
		return !g.alone && g.shared == 0
	}
	return !g.alone
}

func (g *opGate) take(alone bool) {
	if alone {
		g.alone = true
	} else {
		g.shared++
	}
}

// grant lets the waiters at the head go, in order, as long as they can. g.mu is held.
func (g *opGate) grant() {
	for len(g.waiters) > 0 && g.free(g.waiters[0].alone) {
		w := g.waiters[0]
		g.waiters = g.waiters[1:]
		g.take(w.alone)
		close(w.ready)
	}
}

// pageOp takes s's gate for one page op, waiting at most gateWait behind a fill; release it with done. An op is
// checked again once it has the gate (SR2 N-I1, N-L1): one whose session began to stop, or was handed over, while it
// waited gets none, so nothing of it reaches the worker during a stop's save or the person's live view. still, after
// the worker answered, says ErrHandedOver when a live session opened meanwhile (SR3 L3): the answer may hold the page
// the person went to, and the person's screen cut the op short anyway (the worker cancels it on live.start).
func (m *Manager) pageOp(ctx context.Context, s *Session) (done func(), still func() error, err error) {
	wctx, cancel := context.WithTimeout(ctx, gateWait)
	defer cancel()
	defer context.AfterFunc(s.end, cancel)()
	if err := s.gate.acquire(wctx, false); err != nil {
		switch {
		case s.end.Err() != nil:
			return nil, nil, ErrStopping
		case ctx.Err() != nil:
			return nil, nil, ctx.Err()
		}
		return nil, nil, ErrFilling
	}
	if s.end.Err() != nil {
		s.gate.release(false)
		return nil, nil, ErrStopping
	}
	m.mu.Lock()
	open, epoch := s.Live.holds(), s.liveEpoch // one look: no screen opens between the two
	m.mu.Unlock()
	if open {
		s.gate.release(false)
		return nil, nil, ErrHandedOver
	}
	still = func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if s.liveEpoch != epoch {
			return ErrHandedOver
		}
		return nil
	}
	return func() { s.gate.release(false) }, still, nil
}

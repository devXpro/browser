// Package hubreq is the module's side of the hub-opened requests channel (amendment 1 of the browser work): the hub
// never accepts a call from a module, so the module queues what it wants from the hub (start a worker, open a live
// session) and the hub picks it up with a long poll and posts the result back.
//
//	hub ── GET  /hub/v1/requests?wait_s=25 ──▶ module   {"requests":[{"id":"r-…","op":"workers.create","args":{…}}]}
//	hub ── POST /hub/v1/requests/{id}/result ─▶ module   {"status":201,"result":{…}} | {"status":429,"error":"busy",…}
//
// Do queues a request and waits for its result. An answered request leaves the queue; an unanswered one is handed
// out again on a later poll (the hub answers a repeated id with the result it stored), and after Timeout the call
// fails locally with ErrUnavailable. Both doors take the hub's identity with scope "requests" (package hubauth).
package hubreq

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// Paths of the channel.
const (
	PathRequests = "/hub/v1/requests"
	PathResult   = "/hub/v1/requests/{id}/result"
)

// Limits of the channel.
const (
	MaxPerAnswer = 16               // requests in one poll answer
	MaxWait      = 25               // seconds a poll may be held
	MaxArgs      = 64 << 10         // bytes of a request's args
	MaxInFlight  = 32               // requests queued at once
	Timeout      = 60 * time.Second // a request without a result fails locally
	// Reoffer is how long a handed-out request waits for its result before a poll hands it out again: the hub may
	// have lost it in a reconnect. Shorter would make the hub's poll loop spin while it works on the request.
	Reoffer   = 10 * time.Second
	maxResult = 256 << 10
	// MaxPerPerson is how many requests of one person may be queued at once, and MaxReleases how many deletes may be
	// queued beyond MaxInFlight: a give-back always finds room (SR1 M3, H2).
	MaxPerPerson = 4
	MaxReleases  = 16
)

// Owner is whose a request is, for the channel's fair shares: the family (account) and the person.
type Owner struct{ Account, Person string }

type ownerKey struct{}

// WithOwner marks the requests made with ctx as acc's and person's.
func WithOwner(ctx context.Context, acc, person string) context.Context {
	return context.WithValue(ctx, ownerKey{}, Owner{Account: acc, Person: person})
}

// release reports whether op gives something back to the hub: it is handed out first and has room of its own.
func release(op string) bool { return op == "workers.delete" || op == "live.delete" }

// Errors of Do.
var (
	// ErrUnavailable: no result within Timeout (the hub does not poll this module, or lost the request).
	ErrUnavailable = errors.New("hubreq: the hub did not answer the request")
	// ErrBusy: MaxInFlight requests are queued already, or MaxPerPerson of the person's.
	ErrBusy = errors.New("hubreq: too many requests in flight")
	// ErrTooLarge: the args are over MaxArgs.
	ErrTooLarge = errors.New("hubreq: the request's args are too large")
)

// Request is one request as a poll answer carries it.
type Request struct {
	ID   string          `json:"id"`
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args,omitempty"`
}

// Result is what the hub answers to one request: the status, error code and body the HTTP version of the op would
// have.
type Result struct {
	Status int             `json:"status"`
	Error  string          `json:"error,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

type pending struct {
	req     Request
	owner   Owner
	created time.Time
	offered time.Time // zero: not handed out yet
	done    chan Result
}

// Channel is the queue of a module's requests. It is safe for concurrent use.
type Channel struct {
	log *slog.Logger
	now func() time.Time
	// Timeout and Reoffer may be shortened by tests.
	Timeout time.Duration
	Reoffer time.Duration

	mu       sync.Mutex
	queue    []*pending
	wake     chan struct{} // closed and replaced when a request is queued
	closing  chan struct{} // closed by Close: polls answer at once
	closed   sync.Once
	lastPoll time.Time
}

// New is an empty channel.
func New(log *slog.Logger) *Channel {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Channel{log: log, now: time.Now, Timeout: Timeout, Reoffer: Reoffer, wake: make(chan struct{}),
		closing: make(chan struct{})}
}

var idPattern = regexp.MustCompile(`^r-[0-9a-f]{16}$`)

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "r-" + hex.EncodeToString(b)
}

// Close makes every poll, waiting or new, answer at once with what is queued (an empty list when nothing is): the
// module stops within its grace instead of holding the hub's long poll open (up to MaxWait) past it. Call it once the
// requests that the stop itself needs (the workers' deletes) are done.
func (c *Channel) Close() { c.closed.Do(func() { close(c.closing) }) }

// LastPoll is when the hub last polled (zero: never since the module started).
func (c *Channel) LastPoll() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPoll
}

// Do queues op with args and waits for the hub's result, at most Timeout (ErrUnavailable) or until ctx ends.
func (c *Channel) Do(ctx context.Context, op string, args any) (Result, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return Result{}, err
	}
	if len(raw) > MaxArgs {
		return Result{}, ErrTooLarge
	}
	owner, _ := ctx.Value(ownerKey{}).(Owner)
	p := &pending{req: Request{ID: newID(), Op: op, Args: raw}, owner: owner, created: c.now(),
		done: make(chan Result, 1)}
	c.mu.Lock()
	if !c.room(p) {
		c.mu.Unlock()
		return Result{}, ErrBusy
	}
	c.queue = append(c.queue, p)
	close(c.wake)
	c.wake = make(chan struct{})
	timeout := c.Timeout
	c.mu.Unlock()
	defer c.drop(p)
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case res := <-p.done:
		return res, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-t.C:
		c.log.Warn("a request to the hub got no result", "op", op, "id", p.req.ID)
		return Result{}, ErrUnavailable
	}
}

func (c *Channel) drop(p *pending) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, q := range c.queue {
		if q == p {
			c.queue = append(c.queue[:i], c.queue[i+1:]...)
			return
		}
	}
}

// room reports whether p may join the queue (SR1 M3): a give-back has MaxReleases places of its own; any other
// request needs one of the MaxInFlight places and its person fewer than MaxPerPerson in the queue. c.mu is held.
func (c *Channel) room(p *pending) bool {
	releases, others, mine := 0, 0, 0
	for _, q := range c.queue {
		if release(q.req.Op) {
			releases++
		} else {
			others++
		}
		if p.owner.Person != "" && q.owner == p.owner {
			mine++
		}
	}
	if release(p.req.Op) {
		return releases < MaxReleases
	}
	return others < MaxInFlight && mine < MaxPerPerson
}

// take gives the requests a poll may hand out now (not handed out yet, or handed out longer than Reoffer ago), and
// when none, the channel to wait on and when the next one is due again. Give-backs go first, then one request of
// each family in turn, the oldest first, so that one family's requests never keep another's waiting (SR1 M3).
func (c *Channel) take(now time.Time) ([]Request, <-chan struct{}, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastPoll = now
	var releases []*pending
	families := map[string][]*pending{}
	var order []string
	next := time.Duration(-1)
	for _, p := range c.queue {
		if !p.offered.IsZero() && now.Sub(p.offered) < c.Reoffer {
			if left := c.Reoffer - now.Sub(p.offered); next < 0 || left < next {
				next = left
			}
			continue
		}
		if release(p.req.Op) {
			releases = append(releases, p)
			continue
		}
		if _, seen := families[p.owner.Account]; !seen {
			order = append(order, p.owner.Account)
		}
		families[p.owner.Account] = append(families[p.owner.Account], p)
	}
	picked := releases[:min(len(releases), MaxPerAnswer)]
	for len(picked) < MaxPerAnswer {
		took := false
		for _, acc := range order {
			if q := families[acc]; len(q) > 0 && len(picked) < MaxPerAnswer {
				picked, families[acc], took = append(picked, q[0]), q[1:], true
			}
		}
		if !took {
			break
		}
	}
	var out []Request
	for _, p := range picked {
		p.offered = now
		out = append(out, p.req)
	}
	return out, c.wake, next
}

// ServePoll is GET /hub/v1/requests?wait_s=N: the requests to hand out, at once when there are any, else after N
// seconds (at most MaxWait) with an empty list. A poll whose hub went away is dropped without an answer.
func (c *Channel) ServePoll(w http.ResponseWriter, r *http.Request) {
	wait := 0
	if s := r.URL.Query().Get("wait_s"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "wait_s is a number of seconds"})
			return
		}
		wait = min(n, MaxWait)
	}
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	for {
		reqs, wake, next := c.take(c.now())
		if len(reqs) > 0 || wait == 0 {
			if reqs == nil {
				reqs = []Request{}
			}
			writeJSON(w, http.StatusOK, map[string][]Request{"requests": reqs})
			return
		}
		if !c.sleep(r.Context(), deadline.C, wake, next) {
			if r.Context().Err() == nil {
				writeJSON(w, http.StatusOK, map[string][]Request{"requests": {}})
			}
			return
		}
	}
}

// sleep waits for a queued request (wake), a handed-out one coming due again (after next, when next >= 0), the
// poll's deadline, the channel's Close or the poll's end; false for the last three.
func (c *Channel) sleep(ctx context.Context, deadline <-chan time.Time, wake <-chan struct{}, next time.Duration) bool {
	var due <-chan time.Time
	if next >= 0 {
		t := time.NewTimer(next)
		defer t.Stop()
		due = t.C
	}
	select {
	case <-ctx.Done():
		return false
	case <-deadline:
		return false
	case <-c.closing:
		return false
	case <-wake:
	case <-due:
	}
	return true
}

// ServeResult is POST /hub/v1/requests/{id}/result: the hub's result of a request. 204 also for an id the module no
// longer waits for (a repeat, or one that timed out).
func (c *Channel) ServeResult(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idPattern.MatchString(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "not a request id"})
		return
	}
	var res Result
	body, err := io.ReadAll(io.LimitReader(r.Body, maxResult+1))
	if err != nil || len(body) > maxResult || json.Unmarshal(body, &res) != nil || res.Status < 100 || res.Status > 599 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "not a result"})
		return
	}
	c.mu.Lock()
	for _, p := range c.queue {
		if p.req.ID == id {
			select {
			case p.done <- res:
			default: // a repeated result: the first one counts
			}
			break
		}
	}
	c.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

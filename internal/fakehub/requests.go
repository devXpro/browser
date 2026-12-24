package fakehub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// The requests channel, the hub's side (briefs P5, amendment 1): one long poll open at a time, a result posted for
// every request, a repeated request id answered with the stored result for 10 minutes, the P2 and P3 statuses and
// bodies unchanged.

// Limits of the channel on the hub's side.
const (
	pollWait     = 25 // seconds the module may hold a poll
	maxArgs      = 64 << 10
	maxInFlight  = 32
	resultTries  = 4 // the first post and 3 retries
	rememberFor  = 10 * time.Minute
	scopeRequest = "requests"
)

// request is one request of a poll answer.
type request struct {
	ID   string          `json:"id"`
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args"`
}

// result is what the hub posts back: exactly the status, error code and body of the op's HTTP form.
type result struct {
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
}

// outcome is a request the hub has seen: the stored result once done.
type outcome struct {
	done chan struct{}
	res  result
	at   time.Time
}

func (h *Hub) pollRequests(ctx context.Context) {
	backoff := time.Second
	slots := make(chan struct{}, maxInFlight)
	for ctx.Err() == nil {
		target := fmt.Sprintf("/hub/v1/requests?wait_s=%d", pollWait)
		pctx, cancel := context.WithTimeout(ctx, (pollWait+15)*time.Second)
		status, body, err := h.call(pctx, http.MethodGet, target, nil, who{scope: scopeRequest})
		cancel()
		var ans struct {
			Requests []request `json:"requests"`
		}
		if err == nil && status == http.StatusOK {
			err = json.Unmarshal(body, &ans)
		} else if err == nil {
			err = fmt.Errorf("poll answered %d", status)
		}
		if err != nil {
			if ctx.Err() == nil {
				h.log.Warn("the requests poll failed", "error", err.Error())
			}
			select { // the back-off, unless main is known to be up again
			case <-ctx.Done():
			case <-time.After(backoff):
			case <-h.repoll:
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		h.count(func(s *Stats) { s.Polls++ })
		for _, r := range ans.Requests {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			h.wg.Go(func() {
				defer func() { <-slots }()
				h.answer(ctx, r)
			})
		}
	}
}

// answer runs a request once (a repeated id waits for and posts the stored result) and posts its result.
func (h *Hub) answer(ctx context.Context, r request) {
	h.mu.Lock()
	h.stats.Requests[r.Op]++
	o, dup := h.seen[r.ID]
	if !dup {
		o = &outcome{done: make(chan struct{})}
		h.seen[r.ID] = o
	}
	h.mu.Unlock()
	if !dup {
		res := h.dispatch(ctx, r)
		h.mu.Lock()
		o.res, o.at = res, time.Now()
		h.mu.Unlock()
		close(o.done)
	} else {
		select {
		case <-o.done:
		case <-ctx.Done():
			return
		}
	}
	body, _ := json.Marshal(o.res)
	for try := range resultTries {
		status, _, err := h.call(ctx, http.MethodPost, "/hub/v1/requests/"+r.ID+"/result", body, who{scope: scopeRequest})
		if err == nil && status/100 == 2 {
			return
		}
		if ctx.Err() != nil || try == resultTries-1 {
			h.log.Warn("a result could not be posted", "op", r.Op, "id", r.ID)
			return
		}
		h.count(func(s *Stats) { s.ResultRetries++ })
		_ = sleep(ctx, time.Duration(250<<try)*time.Millisecond)
	}
}

// prune forgets request ids after rememberFor.
func (h *Hub) prune(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		h.mu.Lock()
		for id, o := range h.seen {
			if !o.at.IsZero() && time.Since(o.at) > rememberFor {
				delete(h.seen, id)
			}
		}
		h.mu.Unlock()
	}
}

func (h *Hub) dispatch(ctx context.Context, r request) result {
	if len(r.Args) > maxArgs {
		return result{Status: http.StatusBadRequest, Error: "invalid"}
	}
	switch r.Op {
	case "workers.create":
		return h.workersCreate(ctx, r.Args)
	case "workers.list":
		return h.workersList()
	case "workers.delete":
		return h.workersDelete(ctx, r.Args)
	case "workers.hold":
		return h.workersHold(r.Args)
	case "live.create":
		return h.liveCreate(r.Args)
	case "live.delete":
		return h.liveDelete(r.Args)
	}
	return result{Status: http.StatusBadRequest, Error: "unknown_op"}
}

// ---- workers (P2) ----

func (h *Hub) workersCreate(ctx context.Context, raw json.RawMessage) result {
	var a struct {
		Worker  string `json:"worker"`
		Account string `json:"account"`
		Person  string `json:"person"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Account == "" || a.Person == "" {
		return result{Status: http.StatusBadRequest, Error: "invalid"}
	}
	if _, ok := h.man.Workers[a.Worker]; !ok {
		return result{Status: http.StatusBadRequest, Error: "unknown_worker"}
	}
	h.mu.Lock()
	if n := len(h.workers); n >= h.cfg.Limit {
		h.mu.Unlock()
		return result{Status: http.StatusTooManyRequests, Error: "busy",
			Result: map[string]any{"running": n, "limit": h.cfg.Limit}}
	}
	ip, ok := h.freeIP()
	if !ok {
		h.mu.Unlock()
		return result{Status: http.StatusServiceUnavailable, Error: "unavailable",
			Result: map[string]string{"reason": "no free worker address"}}
	}
	w := &worker{ID: "w-" + randomHex(8), Account: a.Account, Person: a.Person, State: "starting", IP: ip}
	h.workers[w.ID] = w
	h.mu.Unlock()
	tok := make([]byte, 32)
	_, _ = rand.Read(tok)
	token := base64.RawURLEncoding.EncodeToString(tok)
	clear(tok)
	sum := sha256.Sum256([]byte(a.Account))
	args, err := h.workerArgs(*w, hex.EncodeToString(sum[:8]))
	if err == nil {
		_, err = docker(ctx, []string{"HUB_WORKER_TOKEN=" + token}, args...)
	}
	if err != nil {
		h.log.Warn("a worker did not start", "error", err.Error())
		_ = h.removeWorker(context.WithoutCancel(ctx), w.ID)
		h.mu.Lock()
		delete(h.workers, w.ID)
		h.mu.Unlock()
		return result{Status: http.StatusServiceUnavailable, Error: "unavailable",
			Result: map[string]string{"reason": "the worker did not start"}}
	}
	now := time.Now().UTC()
	h.mu.Lock()
	w.State, w.StartedAt = "running", now
	h.stats.WorkersStarted++
	h.mu.Unlock()
	h.log.Info("worker started", "worker", w.ID, "ip", ip)
	return result{Status: http.StatusCreated, Result: map[string]string{"id": w.ID, "token": token,
		"started_at": now.Format(time.RFC3339)}}
}

func (h *Hub) workersList() result {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := []map[string]string{}
	for _, w := range h.workers {
		list = append(list, map[string]string{"id": w.ID, "worker": WorkerKind, "account": w.Account,
			"person": w.Person, "started_at": w.StartedAt.Format(time.RFC3339), "state": w.State})
	}
	return result{Status: http.StatusOK, Result: map[string]any{"limit": h.cfg.Limit, "workers": list}}
}

func (h *Hub) workersDelete(ctx context.Context, raw json.RawMessage) result {
	var a struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &a) != nil || a.ID == "" {
		return result{Status: http.StatusBadRequest, Error: "invalid"}
	}
	h.mu.Lock()
	w := h.workers[a.ID]
	if w != nil {
		w.State = "stopping"
	}
	h.mu.Unlock()
	if w == nil {
		return result{Status: http.StatusNoContent} // idempotent
	}
	if err := h.removeWorker(ctx, a.ID); err != nil {
		h.log.Warn("a worker could not be removed", "worker", a.ID, "error", err.Error())
		return result{Status: http.StatusServiceUnavailable, Error: "unavailable",
			Result: map[string]string{"reason": "the worker could not be removed"}}
	}
	h.mu.Lock()
	delete(h.workers, a.ID)
	h.stats.WorkersRemoved++
	h.mu.Unlock()
	h.log.Info("worker removed", "worker", a.ID)
	return result{Status: http.StatusNoContent}
}

// maxHold is the hub's bound of a hold: now + 3600 s and 60 s of skew (UI0 §2.2).
const maxHold = time.Hour + time.Minute

// workersHold records the module's hold of a worker (UI0 §2.2): 204 also for an unknown worker; 400 for a bad id or
// time, or one past maxHold; null, or a time not after now, clears it.
func (h *Hub) workersHold(raw json.RawMessage) result {
	var a struct {
		ID    string  `json:"id"`
		Until *string `json:"until"`
	}
	if json.Unmarshal(raw, &a) != nil || !strings.HasPrefix(a.ID, "w-") || len(a.ID) != 18 {
		return result{Status: http.StatusBadRequest, Error: "invalid"}
	}
	var until time.Time
	if a.Until != nil {
		t, err := time.Parse(time.RFC3339, *a.Until)
		if err != nil || t.After(time.Now().Add(maxHold)) {
			return result{Status: http.StatusBadRequest, Error: "invalid"}
		}
		if t.After(time.Now()) {
			until = t
		}
	}
	h.mu.Lock()
	if w := h.workers[a.ID]; w != nil {
		w.HoldUntil = until
	}
	h.mu.Unlock()
	return result{Status: http.StatusNoContent}
}

// HoldOf is a worker's hold as the module last reported it; zero for none.
func (h *Hub) HoldOf(id string) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if w := h.workers[id]; w != nil {
		return w.HoldUntil
	}
	return time.Time{}
}

// releaseGrace is how long after a release the hub removes the worker whether the module deleted it or not (P2).
const releaseGrace = 30 * time.Second

// Release is the hub's release of a worker (POST /hub/v1/workers/{id}/release, P2) with a reason: admin (the
// superadmin's Stop), module, access or route (its way to the internet would change). It carries scope workers with
// the worker's account and person. The module answers 202 and saves; the hub removes the worker anyway releaseGrace
// later.
func (h *Hub) Release(ctx context.Context, id, reason string) (int, error) {
	h.mu.Lock()
	w := h.workers[id]
	h.mu.Unlock()
	if w == nil {
		return 0, fmt.Errorf("fakehub: no worker %s", id)
	}
	body, _ := json.Marshal(map[string]string{"reason": reason})
	status, _, err := h.call(ctx, http.MethodPost, "/hub/v1/workers/"+id+"/release", body,
		who{scope: "workers", acc: w.Account, sub: w.Person})
	h.wg.Go(func() {
		if sleep(h.ctx, releaseGrace) != nil {
			return
		}
		h.mu.Lock()
		_, still := h.workers[id]
		h.mu.Unlock()
		if still {
			h.log.Warn("a released worker is still there: removed", "worker", id)
			_ = h.removeWorker(h.ctx, id)
			h.mu.Lock()
			delete(h.workers, id)
			h.stats.ForcedRemovals++
			h.mu.Unlock()
		}
	})
	return status, err
}

// Workers are the workers the hub runs now.
func (h *Hub) Workers() []WorkerInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]WorkerInfo, 0, len(h.workers))
	for _, w := range h.workers {
		out = append(out, WorkerInfo{ID: w.ID, Account: w.Account, Person: w.Person, State: w.State, IP: w.IP,
			Container: h.container(w.ID)})
	}
	return out
}

// WorkerInfo is a running worker as the test sees it.
type WorkerInfo struct {
	ID, Account, Person, State, IP, Container string
}

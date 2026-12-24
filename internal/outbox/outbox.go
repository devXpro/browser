// Package outbox is the module's outbox (family-hub docs/CONTRACT.md, "Notifications"): the alerts it asks the hub
// to push, kept until the hub acknowledges them, and the doors GET /hub/v1/outbox and POST /hub/v1/outbox/ack.
//
// An item is contract.OutboxItem plus "live": {"session": "l-…"} (P3-live-interface.md, "Notifications"), which
// the vendored contract does not have yet: a hand-off alert opens the person's live view. The outbox lives in
// memory: an alert of a hand-off whose browser went away with a restart is worth nothing anyway.
package outbox

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/devXpro/family-hub/pkg/contract"
)

// LiveRef names a live session an alert opens.
type LiveRef struct {
	Session string `json:"session"`
}

// Item is one outbox item.
type Item struct {
	contract.OutboxItem
	Live *LiveRef `json:"live,omitempty"`
}

// MaxItems is the most the outbox keeps; the oldest go first past it.
const MaxItems = 500

// Store is the outbox. It is safe for concurrent use.
type Store struct {
	mu    sync.Mutex
	items []Item
	wake  chan struct{} // closed and replaced when an item is added
}

// New is an empty outbox.
func New() *Store { return &Store{wake: make(chan struct{})} }

// Add queues an item; an id already queued is ignored. created_at defaults to now.
func (s *Store) Add(it Item) {
	if it.CreatedAt == "" {
		it.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.ContainsFunc(s.items, func(x Item) bool { return x.ID == it.ID }) {
		return
	}
	s.items = append(s.items, it)
	if len(s.items) > MaxItems {
		s.items = s.items[len(s.items)-MaxItems:]
	}
	close(s.wake)
	s.wake = make(chan struct{})
}

// Pending gives the items not acknowledged, oldest first, at most limit.
func (s *Store) Pending(limit int) []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := max(0, min(limit, len(s.items)))
	return append([]Item(nil), s.items[:n]...)
}

// Ack forgets the items with these ids.
func (s *Store) Ack(ids []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = slices.DeleteFunc(s.items, func(it Item) bool { return slices.Contains(ids, it.ID) })
}

// Remove drops every item of a person (a person deleted, a hand-off ended).
func (s *Store) Remove(match func(Item) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = slices.DeleteFunc(s.items, match)
}

type outbox struct {
	Items []Item `json:"items"`
}

// ServeGet is GET /hub/v1/outbox?wait=N (scope outbox, checked before).
func (s *Store) ServeGet(w http.ResponseWriter, r *http.Request) {
	wait := 0
	if q := r.URL.Query().Get("wait"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "wait is seconds"})
			return
		}
		wait = min(n, contract.OutboxMaxWait)
	}
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	for {
		items := s.Pending(contract.OutboxMaxItems)
		if len(items) > 0 || wait == 0 {
			if items == nil {
				items = []Item{}
			}
			writeJSON(w, http.StatusOK, outbox{Items: items})
			return
		}
		s.mu.Lock()
		wake := s.wake
		s.mu.Unlock()
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			writeJSON(w, http.StatusOK, outbox{Items: []Item{}})
			return
		case <-wake:
		}
	}
}

// ServeAck is POST /hub/v1/outbox/ack (scope outbox, checked before).
func (s *Store) ServeAck(w http.ResponseWriter, r *http.Request) {
	var ack contract.OutboxAck
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&ack); err != nil ||
		len(ack.IDs) > contract.OutboxMaxAck {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid", "message": "not an acknowledgement"})
		return
	}
	s.Ack(ack.IDs)
	w.WriteHeader(http.StatusNoContent)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

package session

import (
	"slices"
	"time"

	"github.com/devXpro/browser/internal/store"
)

// Status is a person's browser as browser_status and the tab show it. URL, Title, Dialog and Notes hold page text
// (Notes are the module's own sentences).
type Status struct {
	State     string
	SessionID string
	Position  int // in the queue, from 1
	QueueLen  int
	Incognito bool
	StartedAt time.Time
	LastCall  time.Time
	IdleAt    time.Time // when it stops if nothing happens (zero while held or live)
	HoldUntil time.Time
	URL       string
	Title     string
	Dialog    *Dialog
	Live      *LiveStatus
	LastLogin *Login
	Notes     []string
	Ended     *Ended
	// StartError is why the last start from the queue failed: no_access, unavailable, failed.
	StartError string
	// NotReopened are the addresses of the tabs the last browser restart could not reopen (page text).
	NotReopened []string
	// Restart is the browser's last restart in this session; nil for none.
	Restart *Restart

	// TunnelChanging: the person waits in the queue because the family's tunnel is being changed, not for a slot.
	TunnelChanging bool
}

// LiveStatus is a hand-off as the status shows it.
type LiveStatus struct {
	Session   string
	Kind      string // handoff, person (the person's control of their screen from the tab), or watch
	State     string // waiting, viewing, resumed, ended, closed
	Reason    string
	Since     time.Time
	ExpiresAt time.Time
	Path      string
	// Returned is the kind (handoff, person) whose Done last gave a watch screen back to watch; "" for none.
	Returned string
}

// Status is the person's browser now.
func (m *Manager) Status(p store.Person) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Status{State: StateStopped, QueueLen: len(m.queue), StartError: m.errs[p]}
	if i := m.queueIndex(p); i >= 0 {
		st.State, st.Position = StateQueued, i+1
		st.Incognito, st.TunnelChanging = m.queue[i].incognito, m.queue[i].tunnel
		m.queue[i].lastSeen = m.now()
	}
	if s := m.sessions[p]; s != nil {
		st.State, st.SessionID, st.Incognito = s.State, s.ID, s.Incognito
		st.StartedAt, st.LastCall, st.HoldUntil = s.StartedAt, s.LastCall, s.HoldUntil
		st.URL, st.Title, st.LastLogin = s.URL, s.Title, s.LastLogin
		st.Notes = append([]string(nil), s.Notes...)
		st.NotReopened = append([]string(nil), s.NotReopened...)
		if r := s.Restart; r != nil {
			c := *r
			st.Restart = &c
		}
		if s.Dialog != nil {
			d := *s.Dialog
			st.Dialog = &d
		}
		if l := s.Live; l != nil {
			st.Live = &LiveStatus{Session: l.Session, Kind: l.Kind, State: l.State, Reason: l.Reason, Since: l.Since,
				ExpiresAt: l.ExpiresAt, Path: l.Path, Returned: l.Returned}
		}
		if s.State == StateRunning && !m.now().Before(s.HoldUntil) && (s.Live == nil || s.Live.done()) {
			st.IdleAt = s.LastCall.Add(m.cfg.IdleAfter)
		}
	}
	if e, ok := m.ended[p]; ok && st.State == StateStopped {
		st.Ended = &e
	}
	return st
}

// Running reports how many sessions run or start, and how many people wait.
func (m *Manager) Running() (running, queued int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions), len(m.queue)
}

// PeopleOf gives the people of an account who have a session or a queue place now.
func (m *Manager) PeopleOf(acc string) []store.Person {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Person
	for p := range m.sessions {
		if p.Acc == acc {
			out = append(out, p)
		}
	}
	for _, q := range m.queue {
		if q.p.Acc == acc && !slices.Contains(out, q.p) {
			out = append(out, q.p)
		}
	}
	return out
}

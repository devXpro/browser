package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// The polling lease (vault PROTOCOL §8.10: a sealed receiver MUST NOT poll from two processes at once). During a
// swap the outgoing and the incoming main process share /data, so the lease lives there, one per person:
//
//	people/<person hash>/vault.lease        {"owner": "<process id>", "beat": <unix ms>}, rewritten every heartbeat
//	people/<person hash>/vault.lease.take   a short critical section, created with O_EXCL
//
// Every change of the lease (taking it, renewing it, taking over an expired one, releasing it) happens inside the
// critical section, which a process enters by creating vault.lease.take with O_EXCL, and a lease is written by a
// rename, so it is never seen half written. Two processes therefore never both believe they hold it: each reads the
// lease again inside the section before it writes. A section left behind by a crash is broken after takeStale. The
// lease holds no secret: a random process id and a time.

// Lease is a lease file's content.
type Lease struct {
	Owner string `json:"owner"`
	Beat  int64  `json:"beat"` // unix milliseconds of the last heartbeat
}

// ErrLeaseBusy is a critical section another process holds right now: try again shortly.
var ErrLeaseBusy = errors.New("store: the lease is being changed by another process")

const takeStale = 10 * time.Second

func (s *Store) leasePath(p Person) string { return filepath.Join(s.peopleDir(p), "vault.lease") }

// TryLease takes or renews the person's lease for owner at now: true when owner holds it afterwards (it was absent,
// owner's own, or older than ttl). False when another owner holds a fresh one. The person's directory must exist (a
// person with a pairing has one): a lease never makes a deleted person's directory again.
func (s *Store) TryLease(p Person, owner string, now time.Time, ttl time.Duration) (bool, error) {
	mine := Lease{Owner: owner, Beat: now.UnixMilli()}
	path := s.leasePath(p)
	unlock, err := s.takeSection(p)
	if err != nil {
		return false, err
	}
	defer unlock()
	cur, err := readLease(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		// A lease that does not parse (a torn write cannot happen: writes are renames) counts as expired.
	case cur.Owner != owner && now.Sub(time.UnixMilli(cur.Beat)) < ttl:
		return false, nil
	}
	return true, writeLease(path, mine)
}

// ReleaseLease drops the person's lease when owner holds it.
func (s *Store) ReleaseLease(p Person, owner string) error {
	unlock, err := s.takeSection(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the person is gone, and the lease with them
	}
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := readLease(s.leasePath(p))
	if err != nil || cur.Owner != owner {
		return nil //nolint:nilerr // no lease, or another's: nothing of owner's to drop
	}
	err = os.Remove(s.leasePath(p))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// LeaseOf is the person's lease as it is on disk (for tests and the status).
func (s *Store) LeaseOf(p Person) (Lease, bool) {
	l, err := readLease(s.leasePath(p))
	return l, err == nil
}

// takeWait is how long a process waits to enter a section another process holds (it holds it for one read and one
// rename).
const takeWait = 2 * time.Second

// takeSection enters the person's critical section, waiting up to takeWait while another process is in it
// (ErrLeaseBusy after that). A section older than takeStale was left behind by a crash and is broken.
func (s *Store) takeSection(p Person) (func(), error) {
	take := s.leasePath(p) + ".take"
	deadline := time.Now().Add(takeWait)
	for {
		f, err := os.OpenFile(take, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: a path the store built
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(take) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if st, serr := os.Stat(take); serr == nil && time.Since(st.ModTime()) >= takeStale {
			_ = os.Remove(take)
			continue
		}
		if time.Now().After(deadline) {
			return nil, ErrLeaseBusy
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readLease(path string) (Lease, error) {
	var l Lease
	b, err := os.ReadFile(path) //nolint:gosec // G304: a path the store built
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(b, &l); err != nil || l.Owner == "" {
		return Lease{}, errors.New("store: a lease that does not parse")
	}
	return l, nil
}

func writeLease(path string, l Lease) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return writeAtomic(path, b)
}

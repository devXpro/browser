package store

import (
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLeaseRules(t *testing.T) {
	s := leaseStore(t)
	now := time.Date(2026, 12, 21, 22, 0, 0, 0, time.UTC)
	ttl := 15 * time.Second
	take := func(owner string, at time.Time) bool {
		t.Helper()
		ok, err := s.TryLease(alice, owner, at, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !take("a", now) {
		t.Fatal("an absent lease was not taken")
	}
	if take("b", now.Add(5*time.Second)) {
		t.Fatal("b took a's fresh lease")
	}
	if !take("a", now.Add(5*time.Second)) {
		t.Fatal("a could not renew its lease")
	}
	if take("b", now.Add(19*time.Second)) {
		t.Fatal("b took a lease renewed 14 s before")
	}
	if !take("b", now.Add(21*time.Second)) {
		t.Fatal("b did not take over an expired lease")
	}
	if take("a", now.Add(22*time.Second)) {
		t.Fatal("a took back the lease b holds")
	}
	if err := s.ReleaseLease(alice, "a"); err != nil {
		t.Fatal(err)
	}
	if l, ok := s.LeaseOf(alice); !ok || l.Owner != "b" {
		t.Fatal("a released b's lease")
	}
	if err := s.ReleaseLease(alice, "b"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.LeaseOf(alice); ok {
		t.Fatal("the released lease is still there")
	}
	if !take("a", now.Add(23*time.Second)) {
		t.Fatal("a released lease was not free at once")
	}
	// Leases are per person.
	ok, err := s.TryLease(bob, "b", now, ttl)
	if err != nil || !ok {
		t.Fatal("bob's lease is not his own")
	}
}

func TestLeaseOneHolderUnderRace(t *testing.T) {
	s := leaseStore(t)
	now := time.Now()
	var holders atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			ok, err := s.TryLease(alice, "p"+strconv.Itoa(i), now, time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				holders.Add(1)
			}
		})
	}
	wg.Wait()
	if holders.Load() != 1 {
		t.Fatalf("%d processes hold the lease", holders.Load())
	}
}

func TestLeaseSectionLeftByACrash(t *testing.T) {
	s := leaseStore(t)
	take := s.leasePath(alice) + ".take"
	writeFile(t, take, nil)
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(take, old, old); err != nil {
		t.Fatal(err)
	}
	ok, err := s.TryLease(alice, "a", time.Now(), 15*time.Second)
	if err != nil || !ok {
		t.Fatalf("a section left by a crash blocks the lease: %v %v", ok, err)
	}
	// A fresh section held by another process makes the caller wait, then answer busy.
	writeFile(t, take, nil)
	start := time.Now()
	if _, err := s.TryLease(alice, "b", time.Now(), 15*time.Second); !errors.Is(err, ErrLeaseBusy) {
		t.Fatalf("a busy section: %v", err)
	}
	if time.Since(start) < takeWait {
		t.Fatal("it did not wait for the section")
	}
}

// leaseStore is a store where alice and bob have a state, so their directories exist (as for anyone paired).
func leaseStore(t *testing.T) *Store {
	t.Helper()
	s, _ := newStore(t, nil)
	for _, p := range []Person{alice, bob} {
		if err := s.UpdateState(p, func(*State) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestLeaseOfAGonePerson(t *testing.T) {
	s := leaseStore(t)
	if ok, err := s.TryLease(alice, "a", time.Now(), 15*time.Second); err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if err := s.DeletePerson(alice); err != nil {
		t.Fatal(err)
	}
	// A keeper that renews late neither fails its release nor makes the deleted person's directory again.
	if err := s.ReleaseLease(alice, "a"); err != nil {
		t.Fatalf("release after the delete: %v", err)
	}
	if ok, err := s.TryLease(alice, "a", time.Now(), 15*time.Second); err == nil || ok {
		t.Fatalf("a lease of a deleted person: %v %v", ok, err)
	}
	if _, err := os.Stat(s.peopleDir(alice)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the deleted person's directory is back: %v", err)
	}
}

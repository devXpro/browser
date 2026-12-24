package receiver

import (
	"testing"
	"time"
)

// One person's calls that are not urgent spend only their own share; another person's, and anyone's urgent call (a
// key, a report), still go (SR1 M5).
func TestPeopleShareTheVaultCalls(t *testing.T) {
	l := newLimiter(defaultLimits)
	now := time.Now()
	for i := range int(personBurst) {
		if d := l.takeFor(now, false, "acc/alice"); d > 0 {
			t.Fatalf("alice's call %d waits %s within her share", i+1, d)
		}
	}
	if d := l.takeFor(now, false, "acc/alice"); d <= 0 {
		t.Fatal("alice's share is spent, yet another call of hers went")
	}
	if d := l.takeFor(now, false, "acc/bob"); d > 0 {
		t.Fatalf("bob waits %s for alice's calls", d)
	}
	if d := l.takeFor(now, true, "acc/alice"); d > 0 {
		t.Fatalf("alice's key waits %s", d)
	}
	if d := l.takeFor(now.Add(defaultLimits.ShareEvery), false, "acc/alice"); d > 0 {
		t.Fatalf("alice's share did not refill: %s", d)
	}
}

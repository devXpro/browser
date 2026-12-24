package session

import (
	"context"
	"testing"
	"time"
)

// A save tells the worker to wait for downloads only as long as its deadline leaves room for the save itself.
func TestDownloadsWait(t *testing.T) {
	for budget, want := range map[time.Duration]int{20 * time.Second: 10, 25 * time.Second: 15, 90 * time.Second: 30,
		5 * time.Second: 0} {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		if got := downloadsWait(ctx); got < want-1 || got > want {
			t.Errorf("a budget of %s: %d s", budget, got)
		}
		cancel()
	}
	if got := downloadsWait(context.Background()); got != 30 {
		t.Errorf("no deadline: %d s", got)
	}
}

package joblock

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// TestNextPingWaitPacesFailedPings verifies that ping retries are paced from
// the last attempt rather than the last successful ping. lastPing is frozen
// while pings fail, so a wait computed from it goes negative and busy-loops.
func TestNextPingWaitPacesFailedPings(t *testing.T) {
	interval := 10 * time.Second

	jl := Lock{
		pingInterval: interval,
		// Last successful ping long overdue, as during a database
		// outage.
		lastPing: time.Now().Add(-3 * interval),
		// A ping attempt just failed.
		lastAttempt: time.Now(),
	}

	wait := jl.nextPingWait()

	if wait < interval-time.Second || wait > interval {
		t.Fatalf("expected wait close to %s after a failed ping, got %s",
			interval, wait)
	}
}

// TestNextPingWaitHealthy verifies the normal cadence: with a fresh
// successful ping the next one is due a ping interval later.
func TestNextPingWaitHealthy(t *testing.T) {
	interval := 10 * time.Second

	jl := Lock{
		pingInterval: interval,
		lastPing:     time.Now(),
	}

	wait := jl.nextPingWait()

	if wait < interval-time.Second || wait > interval {
		t.Fatalf("expected wait close to %s, got %s", interval, wait)
	}
}

// TestClosedStateChannelIsLockLoss verifies that the lock loop exiting
// without a final state cancels the function. The loop closes its state
// channel when it returns, and it returns without sending a state when the
// channel is full. The closed channel's zero value is StateNone, which the
// holder ignores, so it used to leave the function running after the lock
// had been released under it.
func TestClosedStateChannelIsLockLoss(t *testing.T) {
	jl := Lock{
		out:       make(chan State, 1),
		abort:     make(chan struct{}),
		cleanedUp: make(chan struct{}),
		timeout:   100 * time.Millisecond,
	}

	// Stand in for the lock loop: the test drives the state channel
	// itself, and there is nothing to clean up.
	jl.once.Do(func() {})
	close(jl.cleanedUp)

	jl.out <- StateHeld

	err := jl.RunWithContext(t.Context(), func(ctx context.Context) error {
		close(jl.out)

		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			return errors.New("still running after the lock loop exited")
		}

		if !errors.Is(context.Cause(ctx), ErrLockLost) {
			return fmt.Errorf("cancelled with cause %w, not the loss of the lock",
				context.Cause(ctx))
		}

		return ctx.Err()
	})
	if !errors.Is(err, ErrLockLost) {
		t.Fatalf("expected ErrLockLost, got: %v", err)
	}
}

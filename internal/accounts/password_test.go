package accounts

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// However many passwords are hashed and checked at once, only as many run as there are slots.
func TestPasswordHashesRunAFewAtATime(t *testing.T) {
	t.Parallel()
	h := newPasswordHasher(3)
	var running, peak atomic.Int64
	h.key = func(_, _ []byte, _, _ uint32, _ uint8, size uint32) []byte {
		n := running.Add(1)
		defer running.Add(-1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(2 * time.Millisecond)
		return make([]byte, size)
	}
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			var err error
			if i%2 == 0 {
				_, err = h.hash(t.Context(), "a password")
			} else {
				_, err = h.verify(t.Context(), dummyHash, "a password")
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if p := peak.Load(); p < 2 || p > 3 {
		t.Errorf("%d ran at once, want at most 3 and more than one", p)
	}
	if n := len(h.slots); n != 0 {
		t.Errorf("%d slots are still held", n)
	}
}

// A canceled caller stops waiting at once, hashes nothing and leaves its place to the next.
func TestACanceledCallerLeavesTheLineForASlot(t *testing.T) {
	t.Parallel()
	h := newPasswordHasher(1)
	var hashed atomic.Int64
	h.key = func(_, _ []byte, _, _ uint32, _ uint8, size uint32) []byte {
		hashed.Add(1)
		return make([]byte, size)
	}
	h.slots <- struct{}{} // someone else is hashing
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := h.verify(ctx, dummyHash, "a password")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("it did not wait for the slot: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a canceled caller got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a canceled caller still waits")
	}
	<-h.slots
	if _, err := h.hash(ctx, "a password"); !errors.Is(err, context.Canceled) || hashed.Load() != 0 || len(h.slots) != 0 {
		t.Errorf("canceled before it began: %v, %d hashed, %d slots held", err, hashed.Load(), len(h.slots))
	}
	if _, err := h.hash(t.Context(), "a password"); err != nil || hashed.Load() != 1 {
		t.Errorf("the next caller: %v, %d hashed", err, hashed.Load())
	}
}

// The hash checked for an unknown username costs what a new account's does, and matches nothing.
func TestTheUnknownUsernamesHashCostsTheSame(t *testing.T) {
	t.Parallel()
	h := newPasswordHasher(1)
	key := h.key
	var costs [][4]uint32
	h.key = func(pw, salt []byte, passes, memory uint32, lanes uint8, size uint32) []byte {
		costs = append(costs, [4]uint32{passes, memory, uint32(lanes), size})
		return key(pw, salt, passes, memory, lanes, size)
	}
	if _, err := h.hash(t.Context(), "a password"); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.verify(t.Context(), dummyHash, "a password"); ok || err != nil {
		t.Errorf("verify = %v, %v", ok, err)
	}
	if len(costs) != 2 || costs[0] != costs[1] {
		t.Errorf("costs = %v, want two the same", costs)
	}
}

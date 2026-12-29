package bot

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestSchedulerWait(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		e := NewEngine(&Store{})
		tick := make(chan time.Time, 1)
		last := time.Now()
		check := func(ctx context.Context, want bool, delay time.Duration) {
			t.Helper()
			before := time.Now()
			got := e.wait(ctx, tick, last)
			if elapsed := time.Since(before); got != want || elapsed != delay {
				t.Fatalf("wait returned %v after %s, want %v after %s", got, elapsed, want, delay)
			}
			last = time.Now()
		}
		time.Sleep(2 * minPassGap)
		e.Kick()
		check(t.Context(), true, 0)
		time.Sleep(minPassGap / 4)
		e.Kick()
		e.Kick()
		time.AfterFunc(minPassGap/4, e.Kick)
		check(t.Context(), true, 3*minPassGap/4)
		if len(e.kick) != 0 {
			t.Fatal("burst left another pass pending")
		}
		e.Kick()
		time.AfterFunc(minPassGap/4, func() { tick <- time.Now() })
		check(t.Context(), true, minPassGap/4)
		e.wakeIn(2 * minPassGap)
		check(t.Context(), true, 2*minPassGap)
		e.resetWake()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(minPassGap/2, cancel)
		e.Kick()
		check(ctx, false, minPassGap/2)
		check(ctx, false, 0)
	})
}

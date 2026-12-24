package workflow

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// A pass that left a run locked is followed by another within seconds, not at the next minute.
func TestModelQuotaWatcherReturnsSoonToALockedRun(t *testing.T) {
	t.Parallel()
	locked := errors.Join(errors.New("other"), fmt.Errorf("resume model wait: %w", errRunLocked))
	if got := modelQuotaNextCheck(locked); got > 10*time.Second {
		t.Errorf("after a locked run: %v", got)
	}
	for _, err := range []error{nil, errors.New("other")} {
		if got := modelQuotaNextCheck(err); got != modelQuotaCheckEvery {
			t.Errorf("after %v: %v, want %v", err, got, modelQuotaCheckEvery)
		}
	}
}

// Locked runs get one more call, after the rest, with what is left of the pass's wait.
func TestSweepRunsReturnsToLockedRunsLast(t *testing.T) {
	t.Parallel()
	e := &Engine{SweepLockWait: 40 * time.Millisecond}
	var calls []string
	err := e.sweepRuns("sweep", []string{"a", "b", "c"}, func(id string, wait time.Duration) error {
		calls = append(calls, fmt.Sprint(id, wait > 0))
		switch {
		case id == "a": // locked throughout
			time.Sleep(max(wait, 0))
			return errRunLocked
		case id == "b" && len(calls) < 4:
			return errRunLocked
		}
		return nil
	})
	if want := []string{"afalse", "bfalse", "cfalse", "atrue", "bfalse"}; !slices.Equal(calls, want) {
		t.Errorf("calls = %v, want %v", calls, want)
	}
	if !errors.Is(err, errRunLocked) || err.Error() != "sweep a: "+errRunLocked.Error() {
		t.Errorf("err = %v, want run a's alone", err)
	}
}

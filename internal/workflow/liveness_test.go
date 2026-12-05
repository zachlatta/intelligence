package workflow

import (
	"testing"
	"time"
)

// Only idle and container_down count toward a stall, and only an unchanged observation twelve
// minutes old stalls.
func TestDecideContainerStall(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) *time.Time { v := now.Add(-ago); return &v }
	for _, tc := range []struct {
		state string
		since *time.Time
		same  bool
		want  containerStallAction
	}{
		{"working_silently", at(time.Hour), true, containerClearIdle},
		{"streaming", at(time.Hour), true, containerClearIdle},
		{"calling", nil, false, containerClearIdle},
		{"no_signal", at(time.Hour), true, containerClearIdle},
		{"gateway_down", at(time.Hour), true, containerClearIdle},
		{"starting", at(time.Hour), true, containerClearIdle},
		{"model_wait", at(time.Hour), true, containerClearIdle},
		{"idle", nil, false, containerStartIdle},
		{"idle", at(time.Hour), false, containerStartIdle},
		{"idle", at(11*time.Minute + 59*time.Second), true, containerWait},
		{"idle", at(12 * time.Minute), true, containerMarkStalled},
		{"container_down", at(12 * time.Minute), true, containerMarkStalled},
	} {
		if got := decideContainerStall(tc.state, tc.since, tc.same, now); got != tc.want {
			t.Errorf("%s since %v same %v: %v, want %v", tc.state, tc.since, tc.same, got, tc.want)
		}
	}
}

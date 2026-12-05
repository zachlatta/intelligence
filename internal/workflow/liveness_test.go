package workflow

import (
	"testing"
	"time"
)

// Only idle and container_down count toward a stall. An idle run's orchestrator is asked to
// continue on V1's schedule (two minutes into the idle window, then ten), and stalls twelve
// minutes in after two continuations; a run whose container is down cannot be asked, and stalls
// twelve minutes in.
func TestDecideContainerStall(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) *time.Time { v := now.Add(-ago); return &v }
	for _, tc := range []struct {
		state string
		since *time.Time
		same  bool
		sent  int // continuations already sent since the step's last transition
		want  containerStallAction
	}{
		{"working_silently", at(time.Hour), true, 0, containerClearIdle},
		{"streaming", at(time.Hour), true, 0, containerClearIdle},
		{"calling", nil, false, 0, containerClearIdle},
		{"no_signal", at(time.Hour), true, 0, containerClearIdle},
		{"gateway_down", at(time.Hour), true, 0, containerClearIdle},
		{"starting", at(time.Hour), true, 0, containerClearIdle},
		{"model_wait", at(time.Hour), true, 0, containerClearIdle},
		{"idle", nil, false, 0, containerStartIdle},
		{"idle", at(time.Hour), false, 0, containerStartIdle},
		{"idle", at(time.Minute + 59*time.Second), true, 0, containerWait},
		{"idle", at(2 * time.Minute), true, 0, containerContinue},
		{"idle", at(9 * time.Minute), true, 1, containerWait},
		{"idle", at(10 * time.Minute), true, 1, containerContinue},
		{"idle", at(11*time.Minute + 59*time.Second), true, 2, containerWait},
		{"idle", at(12 * time.Minute), true, 2, containerMarkStalled},
		{"container_down", at(11*time.Minute + 59*time.Second), true, 0, containerWait},
		{"container_down", at(12 * time.Minute), true, 0, containerMarkStalled},
	} {
		if got := decideContainerStall(tc.state, tc.since, tc.same, tc.sent, now); got != tc.want {
			t.Errorf("%s since %v same %v sent %d: %v, want %v", tc.state, tc.since, tc.same, tc.sent, got, tc.want)
		}
	}
}

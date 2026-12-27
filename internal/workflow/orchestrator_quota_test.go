package workflow

import "testing"

// The watchdog skips held runs. Check the event decision even if a caller
// reports the same hold again or learns a different reason for it.
func TestQuotaWaitEvent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ status, from, to, why, want string }{
		{Running, "", "waiting", "empty", "stalled"},
		{Running, "resumed", "held", "again", "stalled"},
		{Stalled, "waiting", "archiving", "archive", "model_wait"},
		{Stalled, "archiving", "creating", "create", "model_wait"},
		{Stalled, "waiting", "held", "expired", "stalled"},
		{Stalled, "archiving", "held", "failed", "stalled"},
		{Stalled, "creating", "held", "timeout", "stalled"},
		{Stalled, "held", "held", "expired", ""},
		{Stalled, "held", "held", "changed", "model_wait"},
		{Stalled, "waiting", "waiting", "expired", ""},
	} {
		r := run{Status: tc.status}
		if tc.from != "" {
			r.Recovery = &quotaRecovery{Phase: tc.from, Reason: "expired"}
		}
		if got := r.quotaWaitEvent(tc.to, tc.why); got != tc.want {
			t.Errorf("%s %q to %q (%s): got %q, want %q", tc.status, tc.from, tc.to, tc.why, got, tc.want)
		}
	}
}

package hostsweb

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// A run that goes home because its agent asked to says why in the agent's own words, and says so
// when the agent gave no reason: the moved event is what its owner reads.
func TestARunGoesHomeForTheReasonItsAgentGave(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, why, want string }{
		{"a reason", "The example tool is not\ninstalled here.", "its agent asked to: The example tool is not installed here."},
		{"no reason", "  ", "its agent asked to, and gave no reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newHandoverRig(t)
			var logged strings.Builder
			r.h.App.Workflows().Logf = func(format string, args ...any) { fmt.Fprintf(&logged, format+"\n", args...) }
			// An ask is the move that can come without words.
			code, msg := move(t, r.h, keyOf(t, r.h, moveBox), r.run, map[string]string{"move": "ask", "note": tc.why, "blockedBy": "credential"})
			if code != http.StatusOK {
				t.Fatalf("ask = %d %s", code, msg)
			}
			r.exec(`INSERT INTO run_handovers (account_id, run_id, from_host, branch, head, started_at, stored_at)
				SELECT account_id, id, host, branch, repeat('1', 40), now(), now() FROM workflow_runs WHERE id = $1`, r.run)
			if err := r.h.App.Workflows().ReconcileDevboxReturns(t.Context()); err != nil {
				t.Fatal(err)
			}
			moved := r.str(`SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'moved' ORDER BY id DESC LIMIT 1`, r.run)
			if want := "moved from " + moveBox + " to " + moveHome + ": " + tc.want; !strings.HasPrefix(moved, want+" (re-queued") {
				t.Errorf("moved says %q, want %q", moved, want)
			}
			if l := logged.String(); !strings.Contains(l, "decision=move") || strings.Contains(l, "example") || !strings.Contains(l, "its agent asked to") {
				t.Errorf("the log has the agent's words, or no reason:\n%s", l)
			}
			if strings.Contains(r.events(), "login this run needs is missing") {
				t.Errorf("the run still guesses at a login:\n%s", r.events())
			}
		})
	}
}

// A run that leaves to land says so, in its moved event and in the log alike.
func TestARunThatGoesHomeToLandSaysSo(t *testing.T) {
	t.Parallel()
	r := newHandoverRig(t)
	var logged strings.Builder
	r.h.App.Workflows().Logf = func(format string, args ...any) { fmt.Fprintf(&logged, format+"\n", args...) }
	r.exec(`UPDATE workflow_runs SET burst_barred = 'landing' WHERE id = $1`, r.run)
	r.exec(`INSERT INTO run_handovers (account_id, run_id, from_host, branch, head, started_at, stored_at)
		SELECT account_id, id, host, branch, repeat('1', 40), now(), now() FROM workflow_runs WHERE id = $1`, r.run)
	if err := r.h.App.Workflows().ReconcileDevboxReturns(t.Context()); err != nil {
		t.Fatal(err)
	}
	const want = "landing and deploying run on its own computer"
	if !strings.Contains(r.events(), want) || !strings.Contains(logged.String(), want) {
		t.Errorf("events:\n%s\nlog:\n%s", r.events(), logged.String())
	}
}

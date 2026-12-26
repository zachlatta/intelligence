package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// A refused status line changes nothing of the run, at work or stalled, and the next one is taken.
func TestARefusedStatusLeavesTheRunAsItWas(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	g.must(map[string]any{"move": "status", "now": "Testing the login fix"})
	state := func() (s string) {
		t.Helper()
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT (to_jsonb(r) || jsonb_build_object('events',
			(SELECT count(*) FROM workflow_run_events WHERE run_id = r.id)))::text FROM workflow_runs r WHERE id = $1`, g.run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, status := range []string{workflow.Running, workflow.Stalled} {
		g.exec(`UPDATE workflow_runs SET status = $2 WHERE id = $1`, g.run, status)
		before := state()
		for _, m := range []map[string]any{
			{"move": "status", "now": "Testing commit 0a1b2c3d"},
			{"move": "status", "now": "Waiting for run 00000000-0000-4000-8000-000000000001"},
			{"move": "status", "now": "Builder running db tests for M1 fix"},
			{"move": "status", "now": "Waiting for Batch C to land", "paused": true, "waitingOn": "room on the host"},
			{"move": "status", "now": "Stopped to make room", "paused": true},
		} {
			code, msg := moveAny(t, g.h, g.key, g.run, m)
			if code != http.StatusBadRequest || len(msg) > 400 {
				t.Errorf("%s: %v = %d %s", status, m, code, msg)
			}
			if after := state(); after != before {
				t.Errorf("%s: the refusal of %v changed the run:\n%s\n%s", status, m, before, after)
			}
		}
	}
	g.must(map[string]any{"move": "status", "now": "Testing the login fix again"})
}

func TestAPausedRunSaysWhatItWaitsFor(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	code, msg := moveAny(t, g.h, g.key, g.run, map[string]any{"move": "status", "now": "Stopped", "paused": true, "waitingOn": "  "})
	if code != http.StatusBadRequest || !strings.Contains(msg, "--waiting-on") || g.pausedAt() != nil {
		t.Fatalf("paused without a reason: %d %s", code, msg)
	}
	g.must(map[string]any{"move": "status", "now": "Stopped", "paused": true, "waitingOn": "room on the host"})
	if g.pausedAt() == nil {
		t.Fatal("not paused")
	}
}

// The status line that a refused ask suggests is taken as it is written, and what it waits on is saved.
func TestTheStatusLineARefusedAskSuggestsIsTaken(t *testing.T) {
	t.Parallel()
	g := newPausedRig(t)
	g.exec(`UPDATE workflow_runs SET repo = '/w/app' WHERE id = $1`, g.run)
	var holder string
	if err := g.d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, repo, created_at, updated_at)
		SELECT account_id, workflow_id, version, host, 'Paint the fence', 'x', 'waiting', repo, now(), now() FROM workflow_runs WHERE id = $1 RETURNING id::text`, g.run).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	g.exec(`INSERT INTO workflow_run_claims (account_id, run_id, deliverable, claimed_at) SELECT account_id, id, 'land-0a1b2c3d', now() FROM workflow_runs WHERE id = $1`, holder)
	code, msg := moveAny(t, g.h, g.key, g.run, map[string]any{"move": "ask", "note": "land-0a1b2c3d is held. Wait?"})
	m := regexp.MustCompile(`status --run (\S+) --now '([^']*)' --waiting-on (\S+),`).FindStringSubmatch(msg)
	if code != http.StatusBadRequest || m == nil || m[1] != g.run || m[3] != holder {
		t.Fatalf("the ask = %d %s", code, msg)
	}
	g.must(map[string]any{"move": "status", "now": m[2], "waitingOn": m[3]})
	var now, on string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT current_activity, activity_waiting_on FROM workflow_runs WHERE id = $1`, g.run).Scan(&now, &on); err != nil {
		t.Fatal(err)
	}
	if now != m[2] || on != holder {
		t.Errorf("saved %q, waiting on %q", now, on)
	}
}

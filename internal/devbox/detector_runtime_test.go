package devbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/devbox"
)

// A queued V2 container run is never started by the Paseo queue, so it is not queue pressure for a
// burst Paseo host: only paseo runs count.
func TestDetectorIgnoresContainerRuns(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	fake := devbox.NewFakeProvider("hetzner_auction")
	push := &fakePush{}
	_, det := newTestDetector(f, fake, push, &now)
	detect := func(want int, why string) {
		t.Helper()
		props, err := det.Detect(context.Background())
		if err != nil {
			t.Fatalf("Detect: %v", err)
		}
		if len(props) != want {
			t.Fatalf("%s: proposed %d boxes, want %d", why, len(props), want)
		}
	}

	// Alone, a container run queued 20 minutes would be enough (one run over 10 minutes).
	container := f.queueForBox(now.Add(-20 * time.Minute))
	f.exec(`UPDATE workflow_runs SET runtime = 'container' WHERE id = $1`, container)
	detect(0, "a container run alone")

	// With a paseo run queued 6 minutes it would make two runs over 5 minutes; the paseo run alone
	// is below both thresholds.
	f.queueForBox(now.Add(-6 * time.Minute))
	detect(0, "a container run beside a paseo run")

	// The control: the same run on paseo is counted.
	f.exec(`UPDATE workflow_runs SET runtime = 'paseo' WHERE id = $1`, container)
	detect(1, "two paseo runs")
}

// A run queued for its model group's quota needs no box: a box would share the quota.
func TestDetectorIgnoresRunsWaitingForAModel(t *testing.T) {
	t.Parallel()
	f := setup(t)
	now := t0
	_, det := newTestDetector(f, devbox.NewFakeProvider("hetzner_auction"), &fakePush{}, &now)
	run := f.queueForBox(now.Add(-20 * time.Minute))
	f.exec(`WITH g AS (INSERT INTO model_groups(account_id, name, token) SELECT account_id, 'Everyday', 'everyday_model' FROM workflow_runs WHERE id = $1 RETURNING id)
		INSERT INTO workflow_model_waits(account_id, run_id, host, step, group_id, token, role, since, last_checked_at)
		SELECT r.account_id, r.id, r.host, 0, g.id, 'everyday_model', 'orchestrator', now(), now() FROM workflow_runs r, g WHERE r.id = $1`, run)
	props, err := det.Detect(context.Background())
	if err != nil || len(props) != 0 {
		t.Fatalf("waiting for a model: %d boxes proposed (%v), want none", len(props), err)
	}
	f.exec(`UPDATE workflow_model_waits SET resolved_at = now() WHERE run_id = $1`, run)
	if props, err = det.Detect(context.Background()); err != nil || len(props) != 1 {
		t.Fatalf("waiting for room: %d boxes proposed (%v), want 1", len(props), err)
	}
}

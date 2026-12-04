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
	container := f.insertRun("seed-host", "queued", now.Add(-20*time.Minute))
	f.exec(`UPDATE workflow_runs SET runtime = 'container' WHERE id = $1`, container)
	detect(0, "a container run alone")

	// With a paseo run queued 6 minutes it would make two runs over 5 minutes; the paseo run alone
	// is below both thresholds.
	f.insertRun("seed-host", "queued", now.Add(-6*time.Minute))
	detect(0, "a container run beside a paseo run")

	// The control: the same run on paseo is counted.
	f.exec(`UPDATE workflow_runs SET runtime = 'paseo' WHERE id = $1`, container)
	detect(1, "two paseo runs")
}

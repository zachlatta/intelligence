package workflow

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// commitToBase puts files on the base branch of the rig's repository, as a person's push would.
func (g *releaseRig) commitToBase(files map[string]string) {
	g.t.Helper()
	dir := g.t.TempDir()
	g.git(dir, "clone", "-q", g.a.host.Remote, ".")
	for name, body := range files {
		putReleaseFile(g.t, dir, name, body)
	}
	g.git(dir, "add", ".")
	g.git(dir, "commit", "-qm", "base")
	g.git(dir, "push", "-q", "origin", "HEAD:stable")
	g.base = g.tip()
}

// ticksUntil ticks until q, a query of one text value, says want, at most n times.
func (g *releaseRig) ticksUntil(n int, want, q string, args ...any) {
	g.t.Helper()
	for range n {
		if g.one(q, args...) == want {
			return
		}
		g.tick()
	}
	g.t.Fatalf("%s is not %s: %s / %s", q, want, g.one("SELECT coalesce(string_agg(release_phase||': '||why,', '),'') FROM repo_merge_trains"),
		g.one("SELECT coalesce(string_agg(kind||' '||ok::text||' '||detail,', ' ORDER BY id),'') FROM repo_merge_train_steps"))
}

// TestTrainCapsTriageWithoutVerdict: a check that always runs out of time fails the train's tests, and no
// triage can say which change fails it. The release tries a bounded number of times, then stops the
// queue with a reason a person can read, and tells the change's run.
func TestTrainCapsTriageWithoutVerdict(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.commitToBase(map[string]string{".intelligence/gates.yaml": "checks:\n  - name: slow\n    run: sleep 5\n    timeout: 1s\n"})
	id := g.add("first", "one", "a")
	g.hand(id)
	g.ticksUntil(30, "true", "SELECT stopped::text FROM repo_queue_settings")
	if got := g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='no_verdict' AND NOT ok"); got != fmt.Sprint(maxTrainRetries) {
		t.Fatalf("%s triages without a verdict, want %d", got, maxTrainRetries)
	}
	why := g.one("SELECT stopped_reason FROM repo_queue_settings")
	if !strings.Contains(why, "slow") || !strings.Contains(why, fmt.Sprintf("%d times", maxTrainRetries)) ||
		g.one("SELECT release_phase FROM repo_merge_trains") != "blocked" {
		t.Fatalf("stopped without a reason a person can read: %q", why)
	}
	if g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", id) != landCanceled ||
		g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='land_refused'", id) != "1" {
		t.Fatal("the change's run was not told")
	}
	if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases") != "0" {
		t.Fatal("pushed or reserved without a verdict")
	}
}

// TestTrainCapsBuildTimeouts: rebuilding a change's generated files that runs out of time each time stops
// at the cap, with why, instead of assembling again for ever.
func TestTrainCapsBuildTimeouts(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.hand(g.add("first", "one", "a"))
	g.ticksUntil(3, "assembling", "SELECT coalesce(max(release_phase),'') FROM repo_merge_trains")
	e := g.engine()
	timedOut := fmt.Errorf("putting a change on the base: %w", &runner.BuildError{Command: "make built", Outcome: runner.GateOutcome{Name: "build", Result: runner.GateTimeout}})
	for i := 1; i <= maxTrainRetries; i++ {
		if err := pgx.BeginFunc(t.Context(), g.p, func(tx pgx.Tx) error {
			rows, err := tx.Query(t.Context(), "SELECT "+releaseColumns+" FROM repo_merge_trains WHERE state='releasing' FOR UPDATE")
			if err != nil {
				return err
			}
			tr, err := pgx.CollectExactlyOneRow(rows, readRelease)
			if err != nil {
				return err
			}
			return e.finishTrainJob(t.Context(), tx, g.k, tr, tr.Build, runner.TrainProof{}, "", "", timedOut, nil)
		}); err != nil {
			t.Fatal(err)
		}
		if i < maxTrainRetries && (g.one("SELECT release_phase FROM repo_merge_trains") != "assembling" || g.one("SELECT stopped::text FROM repo_queue_settings") != "false") {
			t.Fatalf("stopped after %d build timeouts", i)
		}
	}
	why := g.one("SELECT stopped_reason FROM repo_queue_settings")
	if g.one("SELECT stopped::text FROM repo_queue_settings") != "true" || g.one("SELECT release_phase FROM repo_merge_trains") != "blocked" ||
		!strings.Contains(why, "ran out of time") || !strings.Contains(why, fmt.Sprintf("%d times", maxTrainRetries)) {
		t.Fatalf("no stop at the cap: %q", why)
	}
	if got := g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='time_limit' AND NOT ok"); got != fmt.Sprint(maxTrainRetries) {
		t.Fatalf("%s build timeouts recorded", got)
	}
}

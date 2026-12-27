package workflow

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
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
	id := g.add("first", "one", "a")
	g.hand(id)
	request := g.one("SELECT id::text FROM repo_land_requests")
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
			n, err := strconv.ParseInt(request, 10, 64)
			if err != nil {
				return err
			}
			return e.finishTrainJob(t.Context(), tx, g.k, tr, tr.Build, runner.TrainProof{}, "", "", timedOut, map[string]int64{id: n})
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
	g.tick()
	if got := g.one("SELECT status||': '||detail FROM repo_land_requests"); got != landCanceled+": "+why {
		t.Fatalf("the request says %q, want %q", got, why)
	}
	g.wantTold(id, 0, "left your change out", why)
}

// longPath is a path of about 1000 bytes under docs.
func longPath(name string, i int) string {
	part := strings.Repeat("d", 240) + "/"
	return "docs/" + strings.Repeat(part, 4) + fmt.Sprint(name, i)
}

// TestTrainTakesWhatFits: changes whose signed file lists do not all fit in one command to the host go in
// the order they came, as many as fit; the rest keep their handover and go in the next release.
func TestTrainTakesWhatFits(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	var ids []string
	g.more = 200 // about 200 KiB of signed file list
	for i, name := range []string{"one", "two", "three"} {
		id := g.add([]string{"first", "second", "container"}[i], name, name)
		g.hand(id)
		ids = append(ids, id)
	}
	const landed = "SELECT coalesce(string_agg(i.run_id::text,',' ORDER BY i.place),'') FROM repo_merge_train_items i JOIN repo_merge_trains t ON t.id=i.train_id WHERE t.release_phase='closed'"
	g.until("ready")
	if got := g.one("SELECT string_agg(run_id::text,',' ORDER BY place) FROM repo_merge_train_items"); got != ids[0]+","+ids[1] {
		t.Fatalf("the release has %s of %v", got, ids)
	}
	if why := g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1 AND status='landing' AND train_id IS NULL", ids[2]); !strings.Contains(why, "next release") {
		t.Fatalf("the change left over does not say what it waits for: %q", why)
	}
	g.until("watching")
	g.watchTicks()
	g.until("closed")
	if got := g.one(landed); got != ids[0]+","+ids[1] {
		t.Fatalf("landed %s", got)
	}
	g.until("watching")
	if got := g.one("SELECT string_agg(i.run_id::text,',') FROM repo_merge_train_items i JOIN repo_merge_trains t ON t.id=i.train_id WHERE t.release_phase='watching'"); got != ids[2] {
		t.Fatalf("the next release has %s", got)
	}
}

// TestTrainRefusesWhatNeverFits: a change too large for any command is told so, and does not hold up the
// changes behind it.
func TestTrainRefusesWhatNeverFits(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.more = 600
	big := g.add("first", "one", "a")
	g.more = 0
	small := g.add("second", "two", "b")
	g.hand(big)
	g.hand(small)
	refused := g.listenForRefusals()
	g.until("ready")
	refused(map[string]expectedTrainRefusal{big: {landCanceled, "land the ordinary way"}})
	if got := g.one("SELECT string_agg(run_id::text,',') FROM repo_merge_train_items"); got != small {
		t.Fatalf("the release has %s", got)
	}
}

// TestTrainFittingIsExact: the count is of the command's own bytes, to the last one.
func TestTrainFittingIsExact(t *testing.T) {
	t.Parallel()
	item := func(n int) runner.PlanItem {
		return runner.PlanItem{RunID: "00000000-0000-0000-0000-000000000001", Patch: []string{strings.Repeat("a", n)}}
	}
	size := func(items ...runner.PlanItem) int {
		const id = "00000000-0000-0000-0000-000000000000"
		raw, err := json.Marshal(hostclient.TrainArgs{Protocol: 1, Op: "assemble", Attempt: 1, TrainID: id, Epoch: id, InputDigest: strings.Repeat("0", 64), Items: items})
		if err != nil {
			t.Fatal(err)
		}
		return len(raw)
	}
	first := item(1000)
	room := hostclient.MaxTrainArgsBytes - size(first, item(0))
	for extra, want := range map[int]int{0: 2, 1: 1} {
		if got, err := (trainAuthority{}).fitting([]runner.PlanItem{first, item(room + extra)}); err != nil || got != want {
			t.Errorf("%d bytes over: %d fit, want %d (%v)", extra, got, want, err)
		}
	}
}

// TestTrainCapsLocalDeadline: the service's own worker counts a step that uses up the worker's whole time
// too, over the releases that follow it.
func TestTrainCapsLocalDeadline(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "sleep 5")
	id := g.add("first", "one", "a")
	g.hand(id)
	for range maxTrainRetries {
		g.ticksUntil(6, "testing", "SELECT release_phase FROM repo_merge_trains UNION ALL SELECT '' ORDER BY 1 DESC LIMIT 1")
		g.a.budget = 500 * time.Millisecond
		g.tick()
		g.a.budget = 0
	}
	g.tick()
	why := g.one("SELECT stopped_reason FROM repo_queue_settings WHERE stopped")
	if !strings.Contains(why, "ran out of time") || !strings.Contains(why, "3 times") {
		t.Fatalf("no reason a person can read: %q", why)
	}
	g.wantTold(id, 0, "left your change out", why)
}

package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// uploaded has the host of V1 run id hand over the commits it signed, as an ask or a land does.
func (g *lineRig) uploaded(id string) {
	g.t.Helper()
	g.exec(`INSERT INTO repo_change_bundles(account_id,run_id,repo,host,head,base,object_key,size_bytes,sha256,created_at,upload_expires_at,uploaded_at,expires_at)
		SELECT 1,run_id,$2,'worker-a',sha,base,'change-bundles/1/'||run_id::text,2048,$3,$4,$4,$4,$5 FROM signoff_changes WHERE run_id=$1 ORDER BY id DESC LIMIT 1`,
		id, g.k.repo, strings.Repeat("7", 64), g.now, g.now.Add(24*time.Hour))
}

// signedV1 is a V1 run at its land step with its signed commits handed over.
func (g *lineRig) signedV1() string {
	g.t.Helper()
	g.wait(time.Second) // a sign-off counts from after the owner turned landing on
	id := g.addV1()
	g.uploaded(id)
	return id
}

// queues lands V1 run id, which goes in the merge queue; direct has it told to push, and says why.
func (g *lineRig) queues(id string) {
	g.t.Helper()
	msg, err := g.landV1(id)
	if err != nil || !strings.Contains(msg, "Do not push") || !strings.Contains(msg, "A message says") {
		g.t.Fatalf("not queued because %s: %q %v", g.one("SELECT coalesce((SELECT text FROM workflow_run_events WHERE run_id=$1 AND kind='land_direct' ORDER BY id DESC LIMIT 1),'')", id), msg, err)
	}
	if got := g.one("SELECT status||':'||(handover IS NOT NULL)::text||':'||sha||':'||direct_why FROM repo_land_requests WHERE run_id=$1 ORDER BY id DESC LIMIT 1", id); got != "landing:true:"+g.signed(id)+":" {
		g.t.Fatal(got)
	}
	if g.one("SELECT count(*)::text FROM repo_land_leases WHERE worker_run_id=$1 AND released_at IS NULL", id) != "0" {
		g.t.Fatal("a queued run holds the branch for a push of its own")
	}
}

func (g *lineRig) signed(id string) string {
	g.t.Helper()
	return g.one("SELECT sha FROM signoff_changes WHERE run_id=$1 ORDER BY id DESC LIMIT 1", id)
}

func (g *lineRig) direct(id, why string) {
	g.t.Helper()
	g.goes(id)
	if got := g.one("SELECT text FROM workflow_run_events WHERE run_id=$1 AND kind='land_direct' ORDER BY id DESC LIMIT 1", id); !strings.Contains(got, why) {
		g.t.Fatalf("goes the ordinary way because %q, want %q", got, why)
	}
}

func (g *lineRig) told(id, text string) {
	g.t.Helper()
	if n := g.one("SELECT count(*)::text FROM commands WHERE args::text LIKE '%'||$1||'%' AND args::text LIKE '%'||$2||'%'", id, text); n != "1" {
		g.t.Fatalf("told %q %s times", text, n)
	}
}

// drop takes the change of run out of the queue, as its bot does for an urgent repair.
func (g *lineRig) drop(id, why string) {
	g.t.Helper()
	g.exec(`INSERT INTO repo_queue_items(run_id,account_id,repo,removed_at,removed_by,removed_why,updated_at) VALUES($1,1,$2,$3,'helper',$4,$3)
		ON CONFLICT(run_id) DO UPDATE SET removed_at=$3,removed_by='helper',removed_why=$4`, id, g.k.repo, g.now, why)
	g.exec("INSERT INTO repo_queue_events(account_id,repo,at,kind,actor,run_id,text) VALUES(1,$1,$2,'taken_out','helper',$3,$4)", g.k.repo, g.now, id, why)
}

// A V1 run's plain land from its worktree goes in the queue, lands with it, and finishes.
func TestRouteV1LandsThroughTheQueue(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	id := g.signedV1()
	// The worktree was rebased and compared before the land, by a CLI of any age and whoever lands.
	rebased := strings.Repeat("e", 40)
	signed := g.heads[id]
	msg, err := g.e.MoveRun(WithCallerAgentID(t.Context(), "worker"), "worker-a", id, Move{Move: "land",
		Check: &runner.LandCheck{Head: rebased, Approved: signed, Base: strings.Repeat("b", 40), From: g.base, Moved: true, Branch: "main", Tested: true}})
	if err != nil || !strings.Contains(msg, "Do not push") {
		t.Fatalf("%q %v", msg, err)
	}
	train := g.train(id)
	if train == "" {
		t.Fatal("no release started")
	}
	if got := g.one("SELECT args->'items'->0->>'headSha' FROM commands WHERE kind='run_container_train'"); got != signed {
		t.Fatalf("the release has %s, want the signed commit", got)
	}
	// Meanwhile it waits: a second land says so, it may not report a push, and nobody calls it idle.
	if msg, err := g.landV1(id); err != nil || !strings.Contains(msg, "pending") {
		t.Fatalf("%q %v", msg, err)
	}
	if _, err := g.e.MoveRun(WithCallerAgentID(t.Context(), "orch-1"), "worker-a", id, Move{Move: "landed", Landed: &LandReport{Base: g.base, Landed: signed, Files: 1}}); err == nil {
		t.Fatal("reported a push of its own")
	}
	if g.one("SELECT count(*)::text FROM workflow_runs r WHERE r.id=$1 AND "+stallEligible, id) != "0" {
		t.Error("it can stall while the queue has its change")
	}
	g.push(train, id)
	g.told(id, "Your change landed in the release")
	if got := g.one("SELECT status||':'||pushed::text||':'||direct_why FROM repo_land_requests WHERE run_id=$1", id); got != "landed:true:" {
		t.Fatal(got)
	}
	// Its worktree has the commits under other ids than the branch.
	finish := func(head string, count int) error {
		_, err := g.e.MoveRun(WithCallerAgentID(t.Context(), "orch-1"), "worker-a", id, Move{Move: "next", Finish: &FinishReport{
			Unlanded: runner.Unlanded{BaseRef: "origin/main", Head: head, Count: count, Commits: []string{head}}}})
		return err
	}
	if err := finish(strings.Repeat("f", 40), 1); err == nil || !strings.Contains(err.Error(), "not on origin/main") {
		t.Fatalf("finished with a commit that nobody landed: %v", err)
	}
	if err := finish(rebased, 2); err == nil || !strings.Contains(err.Error(), "not on origin/main") {
		t.Fatalf("finished with a commit beside the landed ones: %v", err)
	}
	if err := finish(rebased, 1); err == nil || !strings.Contains(err.Error(), "live check") {
		t.Fatalf("want only its live check missing: %v", err)
	}
}

// Gates count as in an ordinary landing: passed or skipped, at whatever commit the sign-off then approved.
func TestRouteV1GatesAtEarlierCommits(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	g.exec(`UPDATE workflow_versions SET definition='{"steps":[{"id":"sign","kind":"signoff"},{"id":"a","kind":"gate"},{"id":"b","kind":"gate"},{"id":"land","kind":"step"}]}' WHERE workflow_id=$1`, g.v1)
	add := func(moves ...string) string {
		id := g.signedV1()
		g.exec("UPDATE workflow_runs SET step=3 WHERE id=$1", id)
		for i, kind := range moves {
			ev := g.one("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,$2,$3,$4,$5,'') RETURNING id::text", id, g.now, kind, i+1, i+2)
			g.exec("INSERT INTO workflow_run_gate_heads(event_id,run_id,account_id,step,sha) VALUES($1::text::bigint,$2,1,$3,$4)", ev, id, i+1, strings.Repeat("9", 40))
		}
		return id
	}
	g.queues(add("next", "next"))
	g.queues(add("skip", "next"))
	g.queues(add("next", "skip"))

	// Held to verdicts (gate_reviews), the run left each gate on one, and an ordinary landing does not ask again:
	// whatever they were on, also for a gate left unchecked, and with a failed one that stands on the signed commit.
	held := func() string {
		id := add("next", "next")
		g.exec("UPDATE workflow_runs SET gate_reviews=true WHERE id=$1", id)
		return id
	}
	verdict := func(id string, step int, work, sha, result string) {
		g.exec(`INSERT INTO gate_attestations(account_id,run_id,step,sha,kind,check_name,result,agent_id,work) VALUES(1,$1,$2,$3,'review','review',$4,'checker',$5)`, id, step, sha, result, work)
	}
	earlier := held()
	verdict(earlier, 1, "commit", strings.Repeat("9", 40), runner.GatePass)
	verdict(earlier, 2, "report", strings.Repeat("9", 64), runner.GatePass)
	unchecked := held()
	g.exec("INSERT INTO gate_passes(account_id,run_id,step,unchecked,passed_at) VALUES(1,$1,1,'the setting for gate verdicts was off',$2)", unchecked, g.now)
	failed := held()
	verdict(failed, 1, "commit", g.signed(failed), runner.GateFail)
	for name, id := range map[string]string{"earlier": earlier, "unchecked": unchecked, "failed": failed} {
		t.Run(name, func(t *testing.T) {
			g.exec("UPDATE repo_queue_settings SET mode='off'")
			if msg, err := g.landV1(id); err != nil || !strings.Contains(msg, "Push now") {
				t.Fatalf("the ordinary landing refuses it: %q %v", msg, err)
			}
		})
	}
}

// The queue takes the same runs that are held to verdicts, and a verdict for a gate that the run did not pass is
// no pass of it.
func TestRouteV1HeldToVerdicts(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	g.exec(`UPDATE workflow_versions SET definition='{"steps":[{"id":"sign","kind":"signoff"},{"id":"a","kind":"gate"},{"id":"land","kind":"step"}]}' WHERE workflow_id=$1`, g.v1)
	add := func(moves [][2]int, sha, result string) string {
		id := g.signedV1()
		g.exec("UPDATE workflow_runs SET step=2,gate_reviews=true WHERE id=$1", id)
		for _, m := range moves {
			kind := "next"
			if m[1] < m[0] {
				kind = "back"
			}
			g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,$2,$3,$4,$5,'')", id, g.now, kind, m[0], m[1])
		}
		if sha == "" {
			sha = g.signed(id)
		}
		g.exec(`INSERT INTO gate_attestations(account_id,run_id,step,sha,kind,check_name,result,agent_id) VALUES(1,$1,1,$2,'review','review',$3,'checker')`, id, sha, result)
		return id
	}
	g.queues(add([][2]int{{1, 2}}, strings.Repeat("9", 40), runner.GatePass))
	g.queues(add([][2]int{{1, 2}}, "", runner.GateFail))
	var passed string
	if err := pgx.BeginFunc(t.Context(), g.p, func(tx pgx.Tx) (err error) {
		passed, err = gateEvidence(t.Context(), tx, g.k, add([][2]int{{1, 2}, {2, 1}}, "", runner.GatePass), "a", g.base)
		return err
	}); err != nil || passed != "fail" {
		t.Fatalf("a recorded verdict stands for a gate that was not left on it: %q %v", passed, err)
	}
}

// What is refused today goes in no queue either.
func TestRouteV1Refused(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	none := func(id string) {
		t.Helper()
		if g.one("SELECT count(*)::text FROM repo_land_requests WHERE run_id=$1", id) != "0" {
			t.Fatal("queued")
		}
	}
	check := func(id string) runner.LandCheck {
		return runner.LandCheck{Head: g.heads[id], Approved: g.heads[id], Base: g.base, From: g.base, Branch: "main", Tested: true}
	}
	land := func(id string, c runner.LandCheck) (string, error) {
		return g.e.MoveRun(WithCallerAgentID(t.Context(), "orch-1"), "worker-a", id, Move{Move: "land", Check: &c})
	}

	changed := g.signedV1()
	c := check(changed)
	c.Changed = "the patch differs in f.go"
	if msg, err := land(changed, c); err != nil || !strings.Contains(msg, "Not landed") || g.one("SELECT step::text FROM workflow_runs WHERE id=$1", changed) != "0" {
		t.Fatalf("a changed patch did not go back to the sign-off: %q %v", msg, err)
	}
	none(changed)

	review := g.signedV1()
	c = check(review)
	c.Moved, c.Shared, c.Base = true, []string{"f.go"}, strings.Repeat("b", 40)
	if msg, err := land(review, c); err != nil || !strings.Contains(msg, "review") || !strings.Contains(msg, "Do not push yet") {
		t.Fatalf("%q %v", msg, err)
	}
	none(review)
	if _, err := g.e.MoveRun(WithCallerAgentID(t.Context(), "checker"), "worker-a", review,
		Move{Move: "review", Verdict: "pass", Change: &SignoffChange{Head: g.heads[review]}}); err != nil {
		t.Fatal(err)
	}
	c.Shared, c.Moved, c.From = nil, false, c.Base
	if msg, err := land(review, c); err != nil || !strings.Contains(msg, "Do not push") {
		t.Fatalf("%q %v", msg, err)
	}
	if got := g.one("SELECT handover->'Item'->>'reviewedOn' FROM repo_land_requests WHERE run_id=$1", review); got != c.Base {
		t.Fatalf("the release does not know the review: %q", got)
	}

	untested := g.signedV1()
	c = check(untested)
	c.Tested = false
	if _, err := land(untested, c); err == nil {
		t.Fatal("landed without its checks")
	}
	none(untested)

	denied := g.signedV1()
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,$2,'denied',0,'')", denied, g.now)
	if _, err := land(denied, check(denied)); err == nil || !strings.Contains(err.Error(), "not approved") {
		t.Fatalf("landed after a denial: %v", err)
	}
	none(denied)
}

// What still goes the ordinary way has its reason in the one table, for V1 and V2.
func TestRouteDirectReasons(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set func(*lineRig, string)
		why string
	}{
		"environment": {func(g *lineRig, id string) {
			g.exec("UPDATE signoff_changes SET patch=$2 WHERE run_id=$1", id, []string{"a " + runner.EnvironmentFile})
		}, runner.EnvironmentLandReason},
		"workflows": {func(g *lineRig, id string) {
			g.exec("UPDATE signoff_changes SET patch=$2 WHERE run_id=$1", id, []string{"a .github/workflows/ci.yml"})
		}, runner.WorkflowLandReason},
		"taken out": {func(g *lineRig, id string) { g.drop(id, "the site is down") }, "helper took it out of the merge queue: the site is down"},
		"no commits": {func(g *lineRig, id string) {
			g.exec("UPDATE repo_change_bundles SET deleted_at=now(),deleted_why='expired' WHERE run_id=$1", id)
			g.exec("DELETE FROM run_artifacts WHERE run_id=$1", id)
		}, "commits were not handed over"},
		"stopped": {func(g *lineRig, _ string) {
			g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now(),stopped_reason='a look first'")
		}, "The merge queue is stopped: a look first"},
		"off":     {func(g *lineRig, _ string) { g.exec("UPDATE repo_queue_settings SET mode='off'") }, "its mode is off"},
		"no host": {func(g *lineRig, _ string) { g.exec("UPDATE hosts SET last_seen=$1", g.now.Add(-releaseHostSeen)) }, noReleaseHost},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLineRig(t)
			v1 := g.signedV1()
			c.set(g, v1)
			g.direct(v1, c.why)
			g.landedV1(v1)
			g.exec("UPDATE hosts SET last_seen=$1", g.now)
			if got := g.one("SELECT status||':'||land_range||':'||direct_why FROM repo_land_requests WHERE run_id=$1", v1); !strings.HasPrefix(got, "landed:"+g.base+".."+g.heads[v1]+":") || !strings.Contains(got, c.why) {
				t.Errorf("V1: %s", got)
			}
			v2, sha, _, _ := g.addV2Run("worker-a", nil, "")
			c.set(g, v2)
			if msg, err := g.handV2Land("worker-a", v2, sha, false); err != nil || strings.Contains(msg, "merge queue") {
				t.Fatalf("%q %v", msg, err)
			}
			if got := g.one("SELECT (handover IS NULL)::text||':'||direct_why FROM repo_land_requests WHERE run_id=$1", v2); !strings.HasPrefix(got, "true:") || name != "no commits" && !strings.Contains(got, c.why) {
				t.Errorf("V2: %s", got)
			}
		})
	}
	// A push that nobody asked about is told apart.
	g := newLineRig(t)
	g.exec("UPDATE repo_queue_settings SET mode='off'")
	id := g.addV1()
	g.landedV1(id)
	if got := g.one("SELECT direct_why FROM repo_land_requests WHERE run_id=$1", id); got != "It pushed without asking to land." {
		t.Error(got)
	}
}

// Runs that sit at their land step as this version comes in: one that was told to push finishes that, and one
// whose push was refused as the branch moved goes in the queue. Neither lands twice.
func TestRouteV1AtItsLandStepDuringTheDeploy(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	pushing := g.signedV1()
	g.exec(`INSERT INTO repo_land_leases(account_id,repo,worker_run_id,worker_base,worker_head,release_lane,acquired_at,expires_at) VALUES(1,$1,$2,$3,$4,'app-lane',$5,$6)`,
		g.k.repo, pushing, g.base, g.heads[pushing], g.now, g.now.Add(time.Hour))
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,$2,'land_reserved',1,$3)", pushing, g.now, "Range "+g.base+".."+g.heads[pushing]+".")
	if msg, _ := g.landV1(pushing); strings.Contains(msg, queuedText) || g.one("SELECT count(*)::text FROM repo_land_requests WHERE handover IS NOT NULL") != "0" {
		t.Fatalf("queued what it may be pushing: %q", msg)
	}
	g.landedV1(pushing)
	if got := g.one("SELECT status||':'||direct_why FROM repo_land_requests WHERE run_id=$1", pushing); !strings.HasPrefix(got, "landed:") {
		t.Fatal(got)
	}

	unshared := g.signedV1()
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,$2,'land_unshared',1,$3)", unshared, g.now, "Range "+g.base+".."+g.heads[unshared]+".")
	g.direct(unshared, "told to push before")
	g.landedV1(unshared)

	moved := g.signedV1()
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,$2,'land_unshared',1,$3)", moved, g.now, "Range "+strings.Repeat("b", 40)+".."+g.heads[moved]+".")
	g.queues(moved)
}

// A change that fails goes out after that one try, with what the check said, and its run is told. The one beside
// it goes on. What is nobody's fault costs neither its place.
func TestRouteOneTryForAFault(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	bad, good := g.signedV1(), g.signedV1()
	g.queues(bad)
	train := g.train(bad)
	g.queues(good)
	g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved, Detail: "base moved"})
	train = g.train(bad)
	if train == "" || g.train(good) != train {
		t.Fatal("the two are not in one release")
	}
	g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeTriageEjected, CulpritRunID: bad,
		Items:  []runner.ContainerTrainItemResult{{RunID: bad, Status: "culprit", Culprit: true, Why: "failed check lint"}, applied(good)},
		Checks: []runner.GateOutcome{{Name: "lint", Result: runner.GateFail, Output: "f.go:1: unused"}}})
	if got := g.one("SELECT status||':'||detail FROM repo_land_requests WHERE run_id=$1", bad); !strings.HasPrefix(got, "checks_failed:failed check lint") || !strings.Contains(got, "f.go:1: unused") {
		t.Fatal(got)
	}
	g.told(bad, "The merge queue left your change out")
	next := g.train(good)
	if next == "" || next == train {
		t.Fatal("the good change did not go on")
	}
	if got := g.one("SELECT status||':'||release_tries FROM repo_land_requests WHERE run_id=$1", good); got != "landing:0" {
		t.Fatalf("the good change paid for it: %s", got)
	}
	g.push(next, good)
	if g.status(good) != landLanded {
		t.Fatal(g.status(good))
	}
}

// A check that the branch fails by itself is no fault of the change. It is tried a few times, and then the run
// lands the ordinary way, with that as the reason.
func TestRouteNoVerdict(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	id := g.signedV1()
	g.queues(id)
	for range maxTrainRetries {
		train := g.train(id)
		if train == "" || g.status(id) != landLanding {
			t.Fatalf("no release: %s", g.status(id))
		}
		g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeChecksFailed, Detail: "check lint failed on base", Items: []runner.ContainerTrainItemResult{applied(id)}})
		g.wait(time.Minute)
		g.reconcile()
	}
	if g.status(id) != landFailed {
		t.Fatal(g.status(id))
	}
	g.told(id, "Nothing shows that the change is at fault")
	g.direct(id, "check lint failed on base")
}

// The plan's word on a change ends its handover at once: with a review that runs again, and an unknown one.
func TestRoutePlanRefusals(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	id := g.signedV1()
	g.queues(id)
	g.finish(g.train(id), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Detail: "nothing to release",
		Items: []runner.ContainerTrainItemResult{{RunID: id, Status: runner.PlanReview, Why: "the base branch changed files this run changes: f.go"}}})
	if g.status(id) != runner.LandReviewNeeded {
		t.Fatal(g.status(id))
	}
	g.told(id, "The sign-off stays")
	v2 := g.queueChange()
	g.reconcile()
	g.finish(g.train(v2), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Items: []runner.ContainerTrainItemResult{{RunID: v2, Status: runner.PlanReview, Why: "f.go"}}})
	if _, err := g.handV2Land("worker-a", v2, g.signed(v2), false); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT (handover IS NULL)::text||':'||direct_why FROM repo_land_requests WHERE run_id=$1 ORDER BY id DESC LIMIT 1", v2); !strings.HasPrefix(got, "true:Its review has to run again") {
		t.Fatal(got) // the land service compares, and asks for the review
	}
}

// A handed-over run is never left with nobody to land it: the queue stops, or its computers go.
func TestRouteGivesBack(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	id := g.signedV1()
	other, train := g.release()
	g.exec("UPDATE hosts SET client_version='older'") // it updates itself after a deploy, so the change waits
	g.queues(id)
	g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved})
	for range 3 {
		g.reconcile()
		if g.status(id) != landLanding || g.events(id, noHostEvent) != "1" {
			t.Fatalf("%s, %s notes", g.status(id), g.events(id, noHostEvent))
		}
		g.wait(5 * time.Minute)
	}
	g.now = g.now.Add(releaseHostWait) // and the host is silent
	g.reconcile()
	for _, run := range []string{id, other} {
		if g.status(run) != landCanceled {
			t.Fatal(g.status(run))
		}
		g.told(run, noReleaseHost)
	}
	g.direct(id, noReleaseHost)
	g.landedV1(id)

	g.exec("UPDATE hosts SET client_version='current'")
	g.wait(0)
	stopped := g.signedV1()
	g.queues(stopped)
	g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now(),stopped_reason='a look first'")
	g.reconcile()
	if g.status(stopped) != landCanceled {
		t.Fatal(g.status(stopped))
	}
	g.told(stopped, "a look first")
	g.direct(stopped, "a look first")
}

// Why a migration goes alone is found as its release is put together, and /queue shows it from the release.
func TestRouteSaysWhyAReleaseIsOneChange(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	id := g.signedV1()
	g.queues(id)
	it := applied(id)
	it.SoloWhy = "the live version cannot be sure to run on its migration: DROP COLUMN"
	if lease := g.arm(g.train(id), it); !lease.Acquired {
		t.Fatal(lease.RefusedReason)
	}
	if got := g.one("SELECT solo_why FROM repo_merge_trains WHERE id=$1", g.train(id)); got != it.SoloWhy {
		t.Fatal(got)
	}
}

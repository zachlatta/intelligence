package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
)

const landingRows = `SELECT coalesce(string_agg(status||'/'||CASE WHEN handover IS NULL THEN 'direct' ELSE 'queue' END||'/'||landed_sha||'/'||direct_why, ' ; ' ORDER BY id),'')
	FROM repo_land_requests WHERE run_id=$1 AND status IN ('landed','uncertain')`

func (g *lineRig) rows(id string) string {
	g.t.Helper()
	return g.one(landingRows, id)
}

func (g *lineRig) wantRows(id, want string) {
	g.t.Helper()
	if got := g.rows(id); got != want {
		g.t.Fatalf("its landings are\n%q, want\n%q", got, want)
	}
}

// around has the change of run id go around the queue.
func (g *lineRig) around(id string) {
	g.t.Helper()
	g.exec("UPDATE signoff_changes SET patch=$2 WHERE run_id=$1", id, []string{"a .github/workflows/ci.yml"})
}

func (g *lineRig) report(id, base, landed string) (string, error) {
	g.t.Helper()
	return g.e.MoveRun(WithCallerAgentID(g.t.Context(), "orch-1"), "worker-a", id, Move{Move: "landed", Landed: &LandReport{Base: base, Landed: landed, Files: 1}})
}

// finishes ends run id on what Git says: the commits of its own that the branch has, newest first, and lacks.
func (g *lineRig) finishes(id string, landed, lacks []string) {
	g.t.Helper()
	f := &FinishReport{Unlanded: runner.Unlanded{BaseRef: "origin/main", Head: append(append([]string{}, landed...), g.heads[id])[0], Landed: landed, Pushed: append([]string{}, landed...),
		Count: len(lacks), Commits: lacks}}
	if len(lacks) > 0 {
		g.exec(`INSERT INTO workflow_run_landing_answers(run_id,account_id,kind,reason,commits,at) VALUES($1,1,'nothing','not needed',$2,$3)`, id, lacks, g.now)
	}
	ctx := WithCallerAgentID(g.t.Context(), "orch-1")
	g.now = g.now.Add(time.Second)
	if _, err := g.e.RecordLiveCheck(ctx, "worker-a", id, LiveCheck{Done: "seen", Finish: f}); err != nil {
		g.t.Fatal(err)
	}
	if _, err := g.e.MoveRun(ctx, "worker-a", id, Move{Move: "next", Finish: f}); err != nil {
		g.t.Fatal(err)
	}
	if got := g.one("SELECT status FROM workflow_runs WHERE id=$1", id); got != Succeeded {
		g.t.Fatalf("the run is %s", got)
	}
}

// Z1: a direct push is on record from the moment the run is told to make it, and Git's word at the finish does
// for a report that never came.
func TestLandingRecordedWithoutAReport(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	id := g.signedV1()
	g.around(id)
	g.goes(id)
	head := g.heads[id]
	g.wantRows(id, "uncertain/direct/"+head+"/"+runner.WorkflowLandReason)
	g.finishes(id, []string{head}, nil)
	g.wantRows(id, "landed/direct/"+head+"/"+runner.WorkflowLandReason)
	if got := g.one("SELECT land_range||' '||pushed::text FROM repo_land_requests WHERE run_id=$1", id); got != g.base+".."+head+" true" {
		t.Fatal(got)
	}

	// Reported as well: still one row, and the finish changes nothing of it.
	both := g.signedV1()
	g.around(both)
	g.goes(both)
	g.landedV1(both)
	g.finishes(both, []string{g.heads[both]}, nil)
	g.wantRows(both, "landed/direct/"+g.heads[both]+"/"+runner.WorkflowLandReason)

	// Told, and never pushed: no landing.
	never := g.signedV1()
	g.around(never)
	g.goes(never)
	g.finishes(never, nil, []string{g.heads[never]})
	g.wantRows(never, "")
	if g.status(never) != landCanceled {
		t.Fatal(g.status(never))
	}

	// Pushed with nobody asked or told.
	own := strings.Repeat("5", 40)
	untold := g.signedV1()
	g.finishes(untold, []string{own}, nil)
	g.wantRows(untold, "landed/direct/"+own+"/On the base branch as the run finished; nothing says who pushed it.")

	// A run that ended with its push unknown stays on record as that.
	failed := g.signedV1()
	g.around(failed)
	g.goes(failed)
	if _, err := g.e.MoveRun(WithCallerAgentID(t.Context(), "orch-1"), "worker-a", failed, Move{Move: "fail", Why: "stuck"}); err != nil {
		t.Fatal(err)
	}
	g.wantRows(failed, "uncertain/direct/"+g.heads[failed]+"/"+runner.WorkflowLandReason)
}

// Z2: a change that was on the branch already is reported as its run is told to, and has the reason of then.
func TestLandingReportedAfterTheQueueFoundIt(t *testing.T) {
	t.Parallel()
	const reason = "The merge queue is stopped: a look first"
	for name, reserved := range map[string]bool{"told by this server": false, "told by the one before": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLineRig(t)
			id := g.signedV1()
			why := reason
			if reserved {
				why = landToldBefore
				g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,$2,'land_unshared',1,$3)", id, g.now, "Range "+g.base+".."+g.heads[id]+".")
			} else {
				g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now(),stopped_reason='a look first'")
				g.goes(id)
				g.exec("UPDATE repo_queue_settings SET stopped=false,stopped_at=NULL,stopped_reason=''")
			}
			c := runner.LandCheck{Head: strings.Repeat("e", 40), Approved: g.heads[id], Base: strings.Repeat("b", 40), From: g.base, Moved: true, Branch: "main", Tested: true}
			if msg, err := g.e.MoveRun(WithCallerAgentID(t.Context(), "orch-1"), "worker-a", id, Move{Move: "land", Check: &c}); err != nil || !strings.Contains(msg, "Queued") {
				t.Fatalf("%q %v", msg, err)
			}
			if _, err := g.report(id, g.base, g.heads[id]); err == nil {
				t.Fatal("took a report while the queue has the change")
			}
			g.finish(g.one("SELECT train_id::text FROM repo_land_requests WHERE run_id=$1 AND handover IS NOT NULL", id), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun,
				Items: []runner.ContainerTrainItemResult{{RunID: id, Status: runner.PlanOnMain, Why: "main has all of it"}}})
			g.told(id, "Only if that push went through, report it: intelligence workflow landed --run "+id+" --range "+g.base+".."+g.heads[id])
			// The fence is as it was for any other range.
			for _, r := range [][2]string{{g.base, strings.Repeat("6", 40)}, {strings.Repeat("6", 40), g.heads[id]}, {c.Base, c.Head}} {
				if _, err := g.report(id, r[0], r[1]); err == nil {
					t.Fatalf("took a push that nobody told it to make: %v", r)
				}
			}
			if msg, err := g.report(id, g.base, g.heads[id]); err != nil {
				t.Fatalf("the report it was told to make: %q %v", msg, err)
			}
			g.wantRows(id, "landed/direct/"+g.heads[id]+"/"+why)
		})
	}

	// One that never was told to push is not told to report one.
	g := newLineRig(t)
	id := g.signedV1()
	g.queues(id)
	g.finish(g.train(id), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Items: []runner.ContainerTrainItemResult{{RunID: id, Status: runner.PlanOnMain, Why: "main has all of it"}}})
	g.told(id, "Another landing brought it")
}

// Z3: what the queue landed is no landing of the run's own, whatever it reports and whether the queue still lands.
func TestLandingOfTheQueueReportedAgain(t *testing.T) {
	t.Parallel()
	for _, stopped := range []bool{false, true} {
		g := newLineRig(t)
		id := g.signedV1()
		g.queues(id)
		g.push(g.train(id), id)
		if stopped {
			g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now(),stopped_reason='a look first'")
		}
		tip := strings.Repeat("d", 40)
		for _, landed := range []string{tip, g.signed(id)} {
			if msg, err := g.report(id, g.base, landed); err != nil || !strings.Contains(msg, "The merge queue landed this change") || strings.Contains(msg, "Told ") {
				t.Fatalf("stopped %t: %q %v", stopped, msg, err)
			}
		}
		g.finishes(id, []string{g.signed(id)}, nil)
		g.wantRows(id, "landed/queue/"+tip+"/")
		if n := g.events(id, "landed"); n != "0" {
			t.Fatalf("%s pushes of its own", n)
		}
	}
}

// One landing, one row: reported twice, two landings of a run, and two runs with the same commit.
func TestLandingHasOneRow(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	g.exec("UPDATE repo_queue_settings SET mode='off'")
	const off = "The merge queue does not land: its mode is off."
	id := g.signedV1()
	g.goes(id)
	g.goes(id) // told twice
	g.landedV1(id)
	if msg, err := g.report(id, g.base, g.heads[id]); err != nil || !strings.Contains(msg, "recorded already") {
		t.Fatalf("%q %v", msg, err)
	}
	first := g.heads[id]
	g.wantRows(id, "landed/direct/"+first+"/"+off)
	if n := g.events(id, "landed"); n != "1" {
		t.Fatalf("%s reports", n)
	}
	// It lands once more: that one is seen at the finish.
	second := strings.Repeat("8", 40)
	g.exec("UPDATE signoff_changes SET sha=$2 WHERE run_id=$1", id, second)
	g.heads[id] = second
	g.goes(id)
	g.finishes(id, []string{second, first}, nil)
	g.wantRows(id, "landed/direct/"+first+"/"+off+" ; landed/direct/"+second+"/"+off)

	// Two runs with one commit: the first to report has the landing, the other pushed nothing.
	one, two := g.signedV1(), g.signedV1()
	same := strings.Repeat("7", 40)
	for _, run := range []string{one, two} {
		g.exec("UPDATE signoff_changes SET sha=$2 WHERE run_id=$1", run, same)
		g.heads[run] = same
		g.goes(run)
	}
	done := make(chan error, 2)
	for _, run := range []string{one, two} {
		go func() {
			_, err := g.report(run, g.base, same)
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got := g.one("SELECT count(*) FILTER (WHERE pushed)||' '||count(*) FILTER (WHERE NOT pushed) FROM repo_land_requests WHERE landed_sha=$1 AND status='landed'", same); got != "1 1" {
		t.Fatalf("pushed and not: %s", got)
	}
}

// A report without a reservation is taken for what the queue found on the branch, and not for what it refused.
func TestLandingReportedAfterAnotherRefusal(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	id := g.signedV1()
	g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now(),stopped_reason='a look first'")
	g.goes(id)
	g.exec("UPDATE repo_queue_settings SET stopped=false,stopped_at=NULL,stopped_reason=''")
	c := runner.LandCheck{Head: strings.Repeat("e", 40), Approved: g.heads[id], Base: strings.Repeat("b", 40), From: g.base, Moved: true, Branch: "main", Tested: true}
	if msg, err := g.e.MoveRun(WithCallerAgentID(t.Context(), "orch-1"), "worker-a", id, Move{Move: "land", Check: &c}); err != nil || !strings.Contains(msg, "Queued") {
		t.Fatalf("%q %v", msg, err)
	}
	g.finish(g.one("SELECT train_id::text FROM repo_land_requests WHERE run_id=$1 AND handover IS NOT NULL", id), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun,
		Items: []runner.ContainerTrainItemResult{{RunID: id, Status: runner.PlanChanged, Why: "the patch differs in f.go"}}})
	if msg, err := g.report(id, g.base, g.heads[id]); err == nil || !strings.Contains(err.Error(), "No matching worktree push reservation") {
		t.Fatalf("%q %v", msg, err)
	}
}

// A landing seen only as its run finished may be far older than that, so it does not account for what another run
// committed meanwhile. One that was reported does, and one that the queue made.
func TestLandingSeenAtTheFinishDatesNothing(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	ctx := WithCallerAgentID(t.Context(), "orch-1")
	// by has run id, with a commit of its own made at the time committed, name carrier for it, and finish.
	by := func(id, carrier string, committed time.Time) (named, finished error) {
		own := strings.Repeat("4", 40)
		f := &FinishReport{Unlanded: runner.Unlanded{BaseRef: "origin/main", Head: own, Count: 1, Commits: []string{own}, Newest: committed.Unix(), Pushed: []string{}}}
		_, named = g.e.MoveRun(ctx, "worker-a", id, Move{Move: "landed", By: carrier, Finish: f})
		if _, err := g.e.RecordLiveCheck(ctx, "worker-a", id, LiveCheck{Done: "seen", Finish: f}); err != nil {
			t.Fatal(err)
		}
		_, finished = g.e.MoveRun(ctx, "worker-a", id, Move{Move: "next", Finish: f})
		return named, finished
	}

	unreported := g.signedV1()
	g.around(unreported)
	g.goes(unreported) // and pushes
	later := g.signedV1()
	g.wait(5 * time.Minute)
	committed := g.now
	g.wait(5 * time.Minute)
	g.finishes(unreported, []string{g.heads[unreported]}, nil)
	g.wait(time.Minute)
	named, finished := by(later, unreported, committed)
	if named == nil || !strings.Contains(named.Error(), "no landing recorded since this run's last commit") {
		t.Errorf("the push is older than the commit it is named for: %v", named)
	}
	if finished == nil || !strings.Contains(finished.Error(), "not on origin/main") {
		t.Errorf("finished with a commit that never landed: %v", finished)
	}

	for name, land := range map[string]func(string){
		"reported": func(id string) { g.around(id); g.goes(id); g.landedV1(id) },
		"queue":    func(id string) { g.queues(id); g.push(g.train(id), id) },
	} {
		id, carried := g.signedV1(), g.signedV1()
		committed := g.now
		g.wait(time.Minute)
		land(id)
		if named, finished := by(carried, id, committed); named != nil || finished != nil {
			t.Errorf("%s: %v, %v", name, named, finished)
		}
	}
}

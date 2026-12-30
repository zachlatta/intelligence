package workflow

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
)

// lineRig is a repository whose queue lands in containers, with V1 and V2 runs beside it.
type lineRig struct {
	*containerTrainRig
	v1    string
	heads map[string]string
}

func newLineRig(t *testing.T) *lineRig {
	t.Helper()
	g := &lineRig{containerTrainRig: newContainerTrainRig(t), heads: map[string]string{}}
	g.exec(`UPDATE hosts SET projects=$1 WHERE name='worker-a'`, mustJSON([]map[string]string{
		{"directory": "app", "kind": "git", "originUrl": "https://github.com/acme/app"},
		{"directory": "site", "kind": "git", "originUrl": "https://github.com/acme/site"}}))
	g.v1 = g.one(`INSERT INTO workflows(account_id,name,version,created_at,updated_at) VALUES(1,'v1-task',1,$1,$1) RETURNING id::text`, g.now)
	g.exec(`INSERT INTO workflow_versions(workflow_id,version,account_id,definition,created_at)
		VALUES($1,1,1,'{"steps":[{"id":"sign","kind":"signoff"},{"id":"land","kind":"step"}]}',$2)`, g.v1, g.now)
	g.checkAndConfirmLand()
	return g
}

// sibling is another repository of the account, released through the same lane.
func (g *lineRig) sibling() *lineRig {
	g.t.Helper()
	c := *g.containerTrainRig
	c.k.repo, c.seq = "github.com/acme/site", 500
	s := &lineRig{containerTrainRig: &c, v1: g.v1, heads: map[string]string{}}
	s.exec(`INSERT INTO repo_queue_settings(account_id,repo,mode,file_mode) VALUES(1,$1,'shadow','shadow')`, c.k.repo)
	s.checkAndConfirmLand()
	return s
}

// wait lets d pass, with the host still there.
func (g *lineRig) wait(d time.Duration) {
	g.t.Helper()
	g.now = g.now.Add(d)
	g.exec("UPDATE hosts SET last_seen=$1", g.now)
}

func (g *lineRig) addV1() string {
	g.t.Helper()
	g.seq++
	dir := "app"
	if strings.HasSuffix(g.k.repo, "site") {
		dir = "site"
	}
	id := g.one(`INSERT INTO workflow_runs(account_id,workflow_id,version,host,title,input,status,step,repo,runtime,created_at,updated_at,orchestrator_id)
		VALUES(1,$1,1,'worker-a','task','in','running',1,$2,'paseo',$3,$3,'orch-1') RETURNING id::text`, g.v1, dir, g.now)
	sha := strings.Repeat("0", 28) + strings.ReplaceAll(id, "-", "")[:12]
	ev := g.one(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) VALUES($1,1,$2,'signoff_approved',0,'') RETURNING id::text`, id, g.now)
	g.exec(`INSERT INTO signoff_changes(account_id,run_id,step,sha,base,created_at,approved_at,approved_event_id,patch)
		VALUES(1,$1,0,$2,$3,$4,$4,$5::text::bigint,$6)`, id, sha, g.base, g.now, ev, []string{sha + " f.go"})
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) VALUES($1,1,$2,'next',0,1,'')", id, g.now)
	g.heads[id] = sha
	return id
}

func (g *lineRig) landV1(id string) (string, error) {
	g.t.Helper()
	return g.e.MoveRun(WithCallerAgentID(g.t.Context(), "orch-1"), "worker-a", id, Move{Move: "land",
		Check: &runner.LandCheck{Head: g.heads[id], Approved: g.heads[id], Base: g.base, From: g.base, Branch: "main", Tested: true}})
}

// goes has the V1 run id told to push; waits has it refused for a release, in one line.
func (g *lineRig) goes(id string) {
	g.t.Helper()
	if msg, err := g.landV1(id); err != nil || !strings.Contains(msg, "Push now") || strings.Contains(msg, "without the merge queue's reservation") {
		g.t.Fatalf("not told to push: %q %v", msg, err)
	}
}

func (g *lineRig) waits(id string) {
	g.t.Helper()
	msg, err := g.landV1(id)
	if err == nil || !strings.Contains(err.Error(), "Do not push") || strings.Contains(err.Error(), "\n") {
		g.t.Fatalf("did not wait: %q %v", msg, err)
	}
}

func (g *lineRig) landedV1(id string) {
	g.t.Helper()
	if _, err := g.e.MoveRun(WithCallerAgentID(g.t.Context(), "orch-1"), "worker-a", id,
		Move{Move: "landed", Landed: &LandReport{Base: g.base, Landed: g.heads[id], Files: 1}}); err != nil {
		g.t.Fatal(err)
	}
}

// askV2 asks for the ordinary land of a new V2 run: its commits are in no bundle, so no release takes it.
func (g *lineRig) askV2() string {
	g.t.Helper()
	id, sha, _, _ := g.addV2Run("worker-a", nil, "")
	g.exec("DELETE FROM run_artifacts WHERE run_id=$1", id)
	msg, err := g.handV2Land("worker-a", id, sha, false)
	if err != nil {
		g.t.Fatal(err)
	}
	g.heads[id] = msg
	return id
}

func (g *lineRig) status(id string) string {
	g.t.Helper()
	return g.one("SELECT status FROM repo_land_requests WHERE run_id=$1 ORDER BY id DESC LIMIT 1", id)
}

// doneV2 has the V2 land of id push, and the server look again.
func (g *lineRig) doneV2(id string) {
	g.t.Helper()
	g.exec("UPDATE repo_land_leases SET released_at=$2 WHERE run_id=$1", id, g.now)
	g.exec("UPDATE commands SET status='succeeded',finished_at=$2 WHERE id=(SELECT command_id FROM repo_land_requests WHERE run_id=$1)", id, g.now)
	g.exec("UPDATE repo_land_requests SET status='landed',base_sha=$3,landed_sha=sha,finished_at=$2 WHERE run_id=$1", id, g.now, g.base)
	g.reconcile()
}

// train is the release that run is in, "" for none.
func (g *lineRig) train(run string) string {
	g.t.Helper()
	return g.one("SELECT coalesce(train_id::text,'') FROM repo_land_requests WHERE run_id=$1", run)
}

func (g *lineRig) release() (run, train string) {
	g.t.Helper()
	run = g.queueChange()
	g.reconcile()
	if train = g.train(run); train == "" {
		g.t.Fatal("no release started: " + g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1", run))
	}
	return run, train
}

func (g *lineRig) request(items ...runner.ContainerTrainItemResult) runner.TrainLeaseRequest {
	return runner.TrainLeaseRequest{ContainerID: "container-1", Base: g.base, Tip: strings.Repeat("d", 40), RulesDigest: runner.TrainDigest(g.rules), Items: items}
}

// arm has the checks of train done, and asks for its push.
func (g *lineRig) arm(train string, items ...runner.ContainerTrainItemResult) runner.TrainLeaseResponse {
	g.t.Helper()
	cred, err := g.e.MintTrainCredentials(g.t.Context(), 1, "worker-a", train, "container-1", g.image)
	if err != nil {
		g.t.Fatal(err)
	}
	resp, err := g.e.AcquireTrainLease(g.t.Context(), 1, "worker-a", train, cred.RootToken, g.request(items...))
	if err != nil {
		g.t.Fatal(err)
	}
	return resp
}

func (g *lineRig) finish(train string, res runner.ContainerTrainResult) {
	g.t.Helper()
	if err := g.e.CommandUpdated(g.t.Context(), g.finishCommand(train, 1, res)); err != nil {
		g.t.Fatal(err)
	}
}

func applied(run string) runner.ContainerTrainItemResult {
	return runner.ContainerTrainItemResult{RunID: run, Status: "applied", RebasedSHA: strings.Repeat("d", 40)}
}

// push has train go out with run.
func (g *lineRig) push(train, run string) {
	g.t.Helper()
	lease := g.arm(train, applied(run))
	if !lease.Acquired {
		g.t.Fatal("no push: " + lease.RefusedReason)
	}
	g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomePushed, Base: g.base, Tip: strings.Repeat("d", 40), LeaseID: lease.LeaseID,
		Items: []runner.ContainerTrainItemResult{applied(run)}})
}

func (g *lineRig) events(id, kind string) string {
	g.t.Helper()
	return g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind=$2", id, kind)
}

func (g *lineRig) called(id string) string {
	g.t.Helper()
	return g.one("SELECT count(*)::text FROM commands WHERE args::text LIKE '%The branch is free for this run%' AND args::text LIKE '%'||$1||'%'", id)
}

// A release that is under way keeps both kinds of ordinary landing waiting. They wait in good order, and
// land once it is over without anyone asking again.
func TestLineReleaseFirst(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	run, train := g.release()
	v2, v1 := g.askV2(), g.addV1()
	if !strings.Contains(g.heads[v2], "A release of this repository is under way") {
		t.Errorf("the V2 run was not told: %q", g.heads[v2])
	}
	for range 12 { // longer than sharedLeaseWait, which is no way past a release
		g.wait(time.Minute)
		g.waits(v1)
		g.reconcile()
	}
	if got := g.one("SELECT status||':'||attempts||':'||detail FROM repo_land_requests WHERE run_id=$1", v2); !strings.HasPrefix(got, "waiting:0:A release of this repository is under way") {
		t.Fatal(got)
	}
	if a, b := g.events(v1, landTurnEvent), g.events(v2, landTurnEvent); a != "1" || b != "1" {
		t.Errorf("%s and %s notes of the wait", a, b)
	}
	for id, eligible := range map[string]string{v1: stallEligible, v2: containerStallEligible} {
		if g.one("SELECT count(*)::text FROM workflow_runs r WHERE r.id=$1 AND r.status='running'", id) != "1" ||
			g.one("SELECT count(*)::text FROM workflow_runs r WHERE r.id=$1 AND "+eligible, id) != "0" {
			t.Error("a run that waits for its turn can stall")
		}
	}
	if g.called(v1) != "0" {
		t.Error("called too early")
	}
	g.push(train, run)
	if got := g.status(v2); got != landLanding {
		t.Fatalf("after the release the V2 land is %s", got)
	}
	g.doneV2(v2)
	if g.called(v1) != "1" || g.events(v1, landTurnCameEvent) != "1" {
		t.Fatal("the V1 run was not woken")
	}
	if g.one("SELECT count(*)::text FROM workflow_runs r WHERE r.id=$1 AND "+stallEligible, v1) != "1" {
		t.Error("nobody watches the V1 run now")
	}
	g.reconcile()
	if g.called(v1) != "1" {
		t.Error("woken twice")
	}
	g.goes(v1)
}

// While an ordinary landing has the branch, no release starts, and the queue says why.
func TestLineOrdinaryFirst(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"v1", "v2", "deploy check"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := newLineRig(t)
			var id string
			if kind == "v1" {
				id = g.addV1()
				g.goes(id)
			} else if id = g.askV2(); g.status(id) != landLanding {
				t.Fatal("the V2 land did not start")
			}
			run := g.queueChange()
			for range 3 {
				g.wait(10 * time.Minute)
				g.reconcile()
				if g.train(run) != "" || g.one("SELECT count(*)::text FROM repo_merge_trains") != "0" {
					t.Fatal("a release started under an ordinary landing")
				}
			}
			if got := g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1", run); !strings.Contains(got, "ordinary landing that has the branch") {
				t.Errorf("the queue says %q", got)
			}
			switch kind {
			case "v1":
				g.landedV1(id)
			case "v2":
				g.doneV2(id)
			case "deploy check":
				g.exec(`INSERT INTO repo_deploy_verifications(account_id,run_id,land_request_id,repo,step,sha,version_url,timeout_seconds,started_at)
					SELECT 1,run_id,id,repo,2,sha,'https://app.example.com/healthz',60,$2 FROM repo_land_requests WHERE run_id=$1`, id, g.now)
				g.doneV2(id)
				if g.train(run) != "" {
					t.Fatal("a release started while the deploy may still be reverted")
				}
				g.exec("UPDATE repo_deploy_verifications SET status='verified',finished_at=$1", g.now)
			}
			g.reconcile()
			if g.train(run) == "" {
				t.Fatal("no release after the landing")
			}
		})
	}
}

// Two repositories share a lane for their pushes and deploys, and nothing before that.
func TestLineIsOneRepositorys(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	s := g.sibling()
	run, train := g.release()
	v1 := s.addV1()
	s.goes(v1)
	other := g.addV1()
	g.waits(other)
	// The lane is still one: the release has to wait for that push.
	cred, err := g.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "container-1", g.image)
	if err != nil {
		t.Fatal(err)
	}
	acquire := func() runner.TrainLeaseResponse {
		t.Helper()
		resp, err := g.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, g.request(applied(run)))
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if got := acquire(); got.Acquired || !got.LaneBusy {
		t.Fatalf("pushed over the other repository: %+v", got)
	}
	s.landedV1(v1)
	if got := acquire(); !got.Acquired {
		t.Fatal(got.RefusedReason)
	}
	s.waits(s.addV1())
	// A V2 land beside another repository's checks.
	g2 := newLineRig(t)
	s2 := g2.sibling()
	g2.release()
	if id := s2.askV2(); s2.status(id) != landLanding {
		t.Error("held up by another repository's checks")
	}
}

// What holds the others is a release that is known to go on, and for a limited time.
func TestLineBoundedByFacts(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]func(g *lineRig, train string){
		"never ran, past the limit": func(g *lineRig, train string) {
			if g.one("SELECT container_id||':'||(SELECT status FROM commands c WHERE c.id=command_id) FROM repo_merge_trains WHERE id=$1", train) != ":queued" {
				g.t.Fatal("it ran")
			}
			g.wait(releaseHoldLimit - time.Second)
			g.waits(g.addV1())
			g.wait(time.Second)
		},
		"hangs in its checks": func(g *lineRig, train string) {
			if _, err := g.e.MintTrainCredentials(g.t.Context(), 1, "worker-a", train, "container-1", g.image); err != nil {
				g.t.Fatal(err)
			}
			g.exec("UPDATE commands SET status='running' WHERE id=(SELECT command_id FROM repo_merge_trains WHERE id=$1)", train)
			g.waits(g.addV1())
			g.wait(releaseHoldLimit)
		},
		"its host is silent":   func(g *lineRig, _ string) { g.exec("UPDATE hosts SET last_seen=$1", g.now.Add(-2*time.Minute)) },
		"its host is archived": func(g *lineRig, _ string) { g.exec("UPDATE hosts SET archived_at=$1", g.now) },
		"its command failed": func(g *lineRig, train string) {
			g.exec("UPDATE commands SET status='failed',finished_at=$2 WHERE id=(SELECT command_id FROM repo_merge_trains WHERE id=$1)", train, g.now)
		},
		"its container is gone": func(g *lineRig, train string) {
			if _, err := g.e.MintTrainCredentials(g.t.Context(), 1, "worker-a", train, "container-1", g.image); err != nil {
				g.t.Fatal(err)
			}
			g.waits(g.addV1())
			if err := g.e.RevokeTrainCredentials(g.t.Context(), 1, "worker-a", train, "container_exit"); err != nil {
				g.t.Fatal(err)
			}
		},
		"it ended": func(g *lineRig, train string) {
			g.exec("UPDATE repo_land_requests SET status='failed',finished_at=$1", g.now)
			g.exec("UPDATE repo_merge_trains SET state='failed',release_phase='blocked',ended_at=$1", g.now)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newLineRig(t)
			_, train := g.release()
			v1 := g.addV1()
			g.waits(v1)
			tc(g, train)
			g.goes(v1)
		})
	}
	// The same for a V2 land, which nobody has to ask again.
	g := newLineRig(t)
	g.release()
	id := g.askV2()
	g.wait(releaseHoldLimit - time.Second)
	g.reconcile()
	if got := g.status(id); got != landWaiting {
		t.Fatal(got)
	}
	g.wait(time.Second)
	g.reconcile()
	if got := g.status(id); got != landLanding {
		t.Fatal(got)
	}
}

// They land in the order they asked, whatever they are.
func TestLineOrder(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	run, train := g.release()
	g.wait(time.Second)
	first := g.askV2()
	g.wait(time.Minute)
	next := g.queueChange()
	g.wait(time.Minute)
	last, v1 := g.askV2(), g.addV1()
	g.waits(v1)
	g.wait(time.Minute)
	check := func(when, a, b string, started bool) {
		t.Helper()
		g.reconcile()
		if x, y, z := g.status(first), g.status(last), g.train(next) != ""; x != a || y != b || z != started {
			t.Fatalf("%s: first %s, last %s, release started %v: %s", when, x, y, z, g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1", next))
		}
	}
	check("while the release checks", landWaiting, landWaiting, false)
	g.push(train, run)
	check("after it", landLanding, landWaiting, false)
	g.waits(v1)
	g.wait(time.Minute)
	g.doneV2(first)
	check("after the first landing", landLanded, landWaiting, true)
	g.waits(v1)
	g.wait(time.Minute)
	g.push(g.train(next), next)
	check("after the second release", landLanded, landLanding, true)
	g.doneV2(last)
	g.goes(v1)
}

// A V1 landing keeps its place while it rebases and tests again, but not for good; and once it stalled, or
// went back, it has none.
func TestLineWaitsForAWorker(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"in time", "too late", "stalled", "went back"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			g := newLineRig(t)
			run, train := g.release()
			v1 := g.addV1()
			g.waits(v1)
			g.wait(time.Minute)
			next := g.queueChange()
			g.push(train, run)
			if g.reconcile(); g.train(next) != "" {
				t.Fatal("the release went first")
			}
			started := true
			switch how {
			case "in time":
				g.wait(landTurnLimit - time.Second)
				g.goes(v1)
				started = false
			case "too late":
				g.wait(landTurnLimit)
			case "stalled":
				g.exec("UPDATE workflow_runs SET status='stalled' WHERE id=$1", v1)
			case "went back":
				g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step) VALUES($1,1,$2,'back',1,0)", v1, g.now)
			}
			if g.reconcile(); g.train(next) != "" != started {
				t.Fatalf("release started: %v", !started)
			}
		})
	}
}

// A release that failed asks anew: whoever waited goes before its next try, and it before any later one.
func TestLineFailedReleaseGoesToTheBack(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{runner.TrainOutcomeNotRun, runner.TrainOutcomeBaseMoved} {
		g := newLineRig(t)
		run, train := g.release()
		g.wait(time.Minute)
		waiting := g.askV2()
		g.wait(time.Minute)
		g.finish(train, runner.ContainerTrainResult{Outcome: outcome, Detail: "the container ended"})
		if g.status(waiting) != landLanding || g.train(run) != "" {
			t.Fatalf("%s: the landing is %s", outcome, g.status(waiting))
		}
		g.wait(time.Minute)
		later := g.askV2()
		g.doneV2(waiting)
		if g.train(run) == "" || g.status(later) != landWaiting {
			t.Fatalf("%s: the release starves", outcome)
		}
	}
}

// A release that cannot start keeps nobody waiting: at once when no host or image is there for it, and
// after a few passes whatever else is wrong.
func TestLineReleaseThatNeverStarts(t *testing.T) {
	t.Parallel()
	for _, why := range []string{"no image", "not ready"} {
		g := newLineRig(t)
		if why == "no image" {
			g.exec("DELETE FROM runtime_images")
		}
		run := g.queueChange()
		if why == "not ready" { // as when a pass has not come round yet
			v1 := g.addV1()
			g.waits(v1)
			g.wait(releaseTurnLimit)
			g.goes(v1)
			continue
		}
		g.reconcile()
		if g.train(run) != "" {
			t.Fatal("it started")
		}
		g.goes(g.addV1())
	}
}

// A release whose push has an unknown outcome holds ordinary landings until its lease is over, as ever.
func TestLineUncertainRelease(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	run, train := g.release()
	lease := g.arm(train, applied(run))
	if !lease.Acquired {
		t.Fatal(lease.RefusedReason)
	}
	g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeUncertain, Base: g.base, Tip: strings.Repeat("d", 40), LeaseID: lease.LeaseID, Detail: "no answer"})
	g.wantUncertain(train, run)
	v1, v2 := g.addV1(), g.askV2()
	g.waits(v1)
	g.wait(containerTrainPushTTL - time.Second)
	g.waits(v1)
	g.reconcile()
	if g.status(v2) != landWaiting || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL AND train_id IS NOT NULL") != "1" {
		t.Fatal("lost the lease of an uncertain push")
	}
	g.wait(time.Second)
	g.goes(v1)
	g.wantUncertain(train, run)
}

func (g *lineRig) takeOut(id, why string) {
	g.t.Helper()
	g.exec("INSERT INTO repo_queue_items(run_id,account_id,repo,updated_at) VALUES($1,1,$2,$3) ON CONFLICT DO NOTHING", id, g.k.repo, g.now)
	if err := g.e.RemoveFromQueue(g.t.Context(), releaseOwner(), id, false, why); err != nil {
		g.t.Fatal(err)
	}
}

// A change that was taken out of the queue with a reason goes ahead of a release that only checks. The
// event says so, and the release starts again on the new base.
func TestLineUrgentRepair(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"v1", "v2"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := newLineRig(t)
			run, train := g.release()
			patient, event := g.askV2(), "land_reserved"
			var id string
			if kind == "v1" {
				id = g.addV1()
				g.takeOut(id, "")
				g.waits(id) // no reason, no right
				g.takeOut(id, "repairs the sign-in page")
				if err := g.e.RemoveFromQueue(t.Context(), releaseOwner(), id, true, ""); err != nil {
					t.Fatal(err)
				}
				g.waits(id) // put back
				g.takeOut(id, "repairs the sign-in page")
				g.goes(id)
			} else {
				event = "land_started"
				var sha string
				id, sha, _, _ = g.addV2Run("worker-a", nil, "")
				g.takeOut(id, "repairs the sign-in page")
				if _, err := g.handV2Land("worker-a", id, sha, false); err != nil {
					t.Fatal(err)
				}
				if got := g.status(id); got != landLanding {
					t.Fatalf("the repair is %s", got)
				}
			}
			said := g.one("SELECT text FROM workflow_run_events WHERE run_id=$1 AND kind=$2", id, event)
			for _, want := range []string{"went ahead of release " + shortSha(train), "account:owner", "repairs the sign-in page"} {
				if !strings.Contains(said, want) {
					t.Errorf("the event lacks %q: %s", want, said)
				}
			}
			if g.status(patient) != landWaiting {
				t.Error("another landing went along")
			}
			if kind == "v1" {
				g.landedV1(id)
			} else {
				g.doneV2(id)
			}
			g.exec("UPDATE repo_land_requests SET status='canceled',finished_at=$2 WHERE run_id=$1", patient, g.now)
			old := g.base
			g.check.BaseSHA = strings.Repeat("9", 40)
			lease := g.arm(train, applied(run))
			if lease.Acquired || !strings.Contains(lease.RefusedReason, "base moved") {
				t.Fatalf("the release went on: %+v", lease)
			}
			g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved, Base: old, Tip: strings.Repeat("d", 40), Detail: lease.RefusedReason})
			if again := g.train(run); again == "" || again == train {
				t.Fatal("the release did not start again")
			}
		})
	}
	// Its right ends where the push begins.
	for _, phase := range []string{"reserved", "pushing", "uncertain"} {
		g := newLineRig(t)
		_, train := g.release()
		id := g.addV1()
		g.takeOut(id, "repairs the sign-in page")
		g.sending(train, phase)
		if _, err := g.landV1(id); err == nil {
			t.Errorf("went over a release that is %s", phase)
		}
	}
}

// What the plan leaves out, or leaves for later, does not cost the release its round. Nor does a change
// that the plan left out and that has gone meanwhile.
func TestLineReleaseGoesOnWithoutARefusedChange(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	runs := map[string]string{}
	for _, status := range []string{"applied", runner.PlanConflict, runner.PlanLater, "queued", "gone"} {
		runs[status] = g.queueChange()
	}
	g.reconcile()
	train := g.train(runs["applied"])
	var items []runner.ContainerTrainItemResult
	for status, run := range runs {
		if g.train(run) != train {
			t.Fatal("not in one release")
		}
		it := runner.ContainerTrainItemResult{RunID: run, Status: status, Why: "as planned"}
		switch status {
		case "applied":
			it = applied(run)
		case runner.PlanConflict:
			it.ConflictFiles = []string{"shared.go"}
		case "gone":
			it.Status = runner.PlanSchema
		}
		items = append(items, it)
	}
	g.exec("UPDATE repo_land_requests SET status='canceled',finished_at=$2,train_id=NULL WHERE run_id=$1", runs["gone"], g.now)
	lease := g.arm(train, items...)
	if !lease.Acquired {
		t.Fatal(lease.RefusedReason)
	}
	g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomePushed, Base: g.base, Tip: strings.Repeat("d", 40), LeaseID: lease.LeaseID, Items: items})
	if g.one("SELECT state FROM repo_merge_trains WHERE id=$1", train) != "superseded" || g.status(runs["applied"]) != landLanded || g.status(runs[runner.PlanConflict]) != "conflict" {
		t.Fatal("the release did not go out with what was left: " + g.one("SELECT why FROM repo_merge_trains WHERE id=$1", train))
	}
	for _, later := range []string{runner.PlanLater, "queued"} {
		if got := g.one("SELECT status||':'||release_tries FROM repo_land_requests WHERE run_id=$1", runs[later]); got != "landing:0" || slices.Contains([]string{"", train}, g.train(runs[later])) {
			t.Errorf("%s is %s", later, got)
		}
	}
	// One whose commits are in what was checked is another matter.
	g = newLineRig(t)
	stays, gone := g.queueChange(), g.queueChange()
	g.reconcile()
	g.exec("UPDATE repo_land_requests SET status='canceled',finished_at=$2 WHERE run_id=$1", gone, g.now)
	if lease := g.arm(g.train(stays), applied(stays), applied(gone)); lease.Acquired {
		t.Fatal("pushed a change that had left")
	}
}

// failDeploy has the deploy of the landed V2 land id fail, and asks for its revert as finishVerify does.
func (g *lineRig) failDeploy(id string) {
	g.t.Helper()
	g.exec("UPDATE repo_deploy_verifications SET status='timed_out',finished_at=$1", g.now)
	g.exec(`INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,kind,requested_at)
		SELECT account_id,run_id,repo,step,$2,'revert',$3 FROM repo_land_requests WHERE run_id=$1`, id, strings.Repeat("7", 40), g.now)
}

func (g *lineRig) grant() {
	g.t.Helper()
	if err := pgx.BeginFunc(g.t.Context(), g.p, func(tx pgx.Tx) error { return g.e.grantLand(g.t.Context(), tx, 1, g.k.repo) }); err != nil {
		g.t.Fatal(err)
	}
}

// deployed is a V2 land that is on the branch, with its deploy still being verified.
func (g *lineRig) deployed() string {
	g.t.Helper()
	id := g.askV2()
	if g.status(id) != landLanding {
		g.t.Fatal("the V2 land did not start")
	}
	g.exec(`INSERT INTO repo_deploy_verifications(account_id,run_id,land_request_id,repo,step,sha,version_url,timeout_seconds,started_at)
		SELECT 1,run_id,id,repo,2,sha,'https://app.example.com/healthz',60,$2 FROM repo_land_requests WHERE run_id=$1`, id, g.now)
	g.doneV2(id)
	return id
}

// The revert of a failed deploy goes before any release that has not come to its push, and none starts on
// the broken commit while it waits.
func TestLineRevert(t *testing.T) {
	t.Parallel()
	t.Run("before a queued release", func(t *testing.T) {
		t.Parallel()
		g := newLineRig(t)
		id := g.deployed()
		queued := g.queueChange()
		g.wait(time.Minute)
		g.failDeploy(id)
		if g.grant(); g.status(id) != landLanding {
			t.Fatal("the revert waits: " + g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1 ORDER BY id DESC LIMIT 1", id))
		}
		if g.reconcile(); g.train(queued) != "" {
			t.Fatal("a release started under the revert")
		}
		g.exec("UPDATE repo_land_leases SET released_at=$1 WHERE released_at IS NULL", g.now)
		g.exec("UPDATE repo_land_requests SET status='canceled',finished_at=$2 WHERE run_id=$1 AND kind='revert'", id, g.now)
		if g.reconcile(); g.train(queued) == "" {
			t.Fatal("no release after the revert")
		}
	})
	t.Run("before a release that checks", func(t *testing.T) {
		t.Parallel()
		g := newLineRig(t)
		id := g.deployed()
		g.exec("UPDATE repo_deploy_verifications SET status='verified',finished_at=$1", g.now)
		_, train := g.release()
		g.failDeploy(id)
		if g.grant(); g.status(id) != landLanding {
			t.Fatal("the revert waits")
		}
		if said := g.one("SELECT text FROM workflow_run_events WHERE run_id=$1 AND kind='land_started' ORDER BY id DESC LIMIT 1", id); !strings.Contains(said, "went ahead of release "+shortSha(train)) || !strings.Contains(said, "revert") {
			t.Errorf("the event does not say so: %s", said)
		}
	})
	t.Run("no release starts while it waits", func(t *testing.T) {
		t.Parallel()
		g := newLineRig(t)
		s := g.sibling()
		id := g.deployed()
		queued := g.queueChange()
		g.failDeploy(id)
		other := s.addV1()
		s.goes(other) // the shared lane keeps the revert waiting
		for range 5 {
			g.wait(landTurnLimit)
			if g.reconcile(); g.status(id) != landWaiting || g.train(queued) != "" {
				t.Fatalf("the revert is %s, release started: %v", g.status(id), g.train(queued) != "")
			}
		}
		if got := g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1", queued); !strings.Contains(got, "revert") {
			t.Errorf("the queue says %q", got)
		}
		s.now = g.now
		g.exec("UPDATE repo_land_leases SET released_at=$2 WHERE worker_run_id=$1", other, g.now)
		if g.reconcile(); g.status(id) != landLanding || g.train(queued) != "" {
			t.Fatal("the revert did not go next")
		}
	})
	for _, phase := range []string{"reserved", "pushing", "uncertain"} {
		t.Run("not over a release that is "+phase, func(t *testing.T) {
			t.Parallel()
			g := newLineRig(t)
			id := g.deployed()
			g.exec("UPDATE repo_deploy_verifications SET status='verified',finished_at=$1", g.now)
			_, train := g.release()
			g.sending(train, phase)
			g.failDeploy(id)
			if g.reconcile(); g.status(id) != landWaiting {
				t.Fatal("the revert went over it")
			}
		})
	}
}

// sending has train hold the lane in phase.
func (g *lineRig) sending(train, phase string) {
	g.t.Helper()
	g.exec(`WITH l AS (INSERT INTO repo_land_leases(account_id,repo,train_id,release_lane,acquired_at,expires_at) VALUES(1,$1,$2,'app-lane',$3,$4) RETURNING id)
		UPDATE repo_merge_trains SET release_phase=$5,release_lease=l.id FROM l WHERE repo_merge_trains.id=$2`, g.k.repo, train, g.now, g.now.Add(time.Hour), phase)
}

// The reservation of a run that ended holds nothing, so its expiry, hours away, stops no turn from passing.
func TestLineAfterAnEndedReservation(t *testing.T) {
	t.Parallel()
	ended := func(t *testing.T) (*lineRig, string) {
		t.Helper()
		g := newLineRig(t)
		a, b := g.addV1(), g.addV1()
		g.goes(a)
		g.waits(b)
		g.exec("UPDATE workflow_runs SET status='canceled',finished_at=$2 WHERE id=$1", a, g.now)
		if g.one("SELECT (expires_at>$1)::text FROM repo_land_leases WHERE released_at IS NULL", g.now.Add(time.Hour)) != "true" {
			t.Fatal("the reservation is not there any more")
		}
		return g, b
	}
	t.Run("a landing's turn passes", func(t *testing.T) {
		t.Parallel()
		g, _ := ended(t)
		run := g.queueChange()
		g.wait(landTurnLimit - time.Second)
		if g.reconcile(); g.train(run) != "" {
			t.Fatal("the release did not leave the landing its turn")
		}
		g.wait(time.Second)
		if g.reconcile(); g.train(run) == "" {
			t.Fatal("no release: " + g.one("SELECT detail FROM repo_land_requests WHERE run_id=$1", run))
		}
	})
	t.Run("a release's turn passes", func(t *testing.T) {
		t.Parallel()
		g, b := ended(t)
		g.exec("UPDATE workflow_runs SET status='stalled' WHERE id=$1", b)
		g.wait(time.Minute)
		g.queueChange() // no pass comes round to start it
		g.wait(time.Second)
		c := g.addV1()
		g.waits(c)
		g.wait(releaseTurnLimit - 2*time.Second)
		g.waits(c)
		g.wait(time.Second)
		g.goes(c)
	})
	// A run that lives on and never reports its push keeps the branch from releases, as ever. A release
	// that can so not start keeps no other landing from the way past that reservation.
	t.Run("a reservation nobody reports", func(t *testing.T) {
		t.Parallel()
		g := newLineRig(t)
		g.goes(g.addV1())
		run := g.queueChange()
		c := g.addV1()
		g.waits(c)
		g.wait(landTurnLimit + releaseTurnLimit)
		g.waits(c)
		g.wait(sharedLeaseWait)
		if msg, err := g.landV1(c); err != nil || !strings.Contains(msg, "without the merge queue's reservation") {
			t.Fatalf("%q %v", msg, err)
		}
		if g.reconcile(); g.train(run) != "" {
			t.Fatal("a release started under a reservation")
		}
	})
}

func TestStillWaiting(t *testing.T) {
	t.Parallel()
	at := func(m int) time.Time { return time.Unix(0, 0).Add(time.Duration(m) * time.Minute) }
	land, release := int(landTurnLimit/time.Minute), int(releaseTurnLimit/time.Minute)
	a, r, b := landClaim{run: "a", asked: at(0)}, landClaim{run: "", asked: at(1)}, landClaim{run: "b", asked: at(2)}
	for _, tc := range []struct{ free, now, left int }{
		{10, 10, 3}, {10, 9 + land, 3}, {10, 10 + land, 2}, {10, 9 + land + release, 2}, {10, 10 + land + release, 1}, {10, 10 + 2*land + release, 0},
		{0, land, 2},
	} {
		if got := stillWaiting([]landClaim{a, r, b}, at(tc.free), at(tc.now)); len(got) != tc.left {
			t.Errorf("free at %d, now %d: %d wait, want %d", tc.free, tc.now, len(got), tc.left)
		}
	}
	if left := stillWaiting([]landClaim{b}, at(0), at(3)); len(left) != 1 {
		t.Error("a turn began before it was asked for")
	}
}

// A release that hosts of its own make, without a container, stands in the same line.
func TestLineHostReleases(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	first := g.add("first", "one", "new")
	if _, err := g.landV1(first); err != nil {
		t.Fatal(err)
	}
	g.hand(g.add("second", "two", "new"))
	g.tick()
	if n := g.one("SELECT count(*)::text FROM repo_merge_trains"); n != "0" {
		t.Fatal("a release started under an ordinary landing")
	}
	g.exec("UPDATE repo_land_leases SET released_at=$1", g.now)
	g.until("ready")
	id := g.add("first", "three", "new")
	if _, err := g.landV1(id); err == nil || !strings.Contains(err.Error(), "release of this repository") {
		t.Fatal("landed under a release", err)
	}
	g.overdue()
	if msg, err := g.landV1(id); err != nil || !strings.Contains(msg, "Push now") {
		t.Fatal(msg, err)
	}
}

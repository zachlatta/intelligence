package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// One route for every landing, with the evidence of a V2 run's automatic risk review and of its running checks.

// riskReviewed has the policy approve V2 run id's signed commit after it read paths.
func (g *lineRig) riskReviewed(id, sha string, paths ...string) {
	g.t.Helper()
	files := make([]map[string]any, len(paths))
	for i, p := range paths {
		files[i] = map[string]any{"path": p, "status": "M"}
	}
	g.exec("UPDATE workflow_run_events SET kind='signoff_auto' WHERE run_id=$1 AND kind='signoff_approved'", id)
	g.exec("UPDATE signoff_changes SET ask_event_id=NULL, patch=DEFAULT WHERE run_id=$1", id)
	g.exec(`INSERT INTO signoff_reviews(account_id,run_id,step,policy,decision,files,truncated,sha,created_at,decided_at) VALUES(1,$1,1,'risk','auto',$2,false,$3,$4,$4)`,
		id, mustJSON(files), sha, g.now)
}

const itemDigest = `SELECT coalesce((SELECT i->>'reviewDigest' FROM repo_merge_trains t JOIN commands c ON c.id=t.command_id, jsonb_array_elements(c.args->'items') i
	WHERE t.id=(SELECT train_id FROM repo_land_requests WHERE run_id=$1 ORDER BY id DESC LIMIT 1) AND i->>'runId'=$1::text),'')`

// What an automatic review read goes with the change from its handover to the plan. A person approves a V1 run's
// sign-off, and so there is no such review to hold it to. A review that changes ends the handover.
func TestJoinRiskReviewGoesToThePlan(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	auto, sha, _, _ := g.addV2Run("worker-a", nil, "")
	g.riskReviewed(auto, sha, "docs/b.md", "docs/a.md")
	if msg, err := g.handV2Land("worker-a", auto, sha, false); err != nil || !strings.Contains(msg, "Queued") {
		t.Fatalf("%q %v", msg, err)
	}
	digest := runner.TrainDigest([]string{"docs/a.md", "docs/b.md"})
	if got := g.one("SELECT handover->'Item'->>'reviewDigest' FROM repo_land_requests WHERE run_id=$1", auto); got != digest {
		t.Fatalf("handed over with %q", got)
	}
	if got := g.one(itemDigest, auto); got != digest {
		t.Fatalf("planned with %q", got)
	}
	v1 := g.signedV1()
	g.queues(v1)
	g.finish(g.train(auto), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved})
	if g.train(v1) == "" || g.train(v1) != g.train(auto) || g.one(itemDigest, auto) != digest || g.one(itemDigest, v1) != "" {
		t.Fatalf("beside a V1 change: %q and %q", g.one(itemDigest, auto), g.one(itemDigest, v1))
	}

	g.riskReviewed(auto, sha, "docs/a.md")
	g.finish(g.train(auto), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved})
	if got := g.status(auto); got != landCanceled {
		t.Fatalf("another review than the one it was handed over with: %s", got)
	}
	g.reconcile() // the minute's pass tells it
	g.told(auto, "The handover no longer matches")
	if g.status(v1) != landLanding || g.train(v1) == "" {
		t.Fatal("the V1 change does not go on")
	}
}

// A path that the review did not read ends the handover after that one try, and the run is told. The V1 change
// beside it goes on, and pays nothing.
func TestJoinUnreadPathIsRefusedOnce(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	auto, sha, _, _ := g.addV2Run("worker-a", nil, "")
	g.riskReviewed(auto, sha, "docs/a.md")
	if _, err := g.handV2Land("worker-a", auto, sha, false); err != nil {
		t.Fatal(err)
	}
	v1 := g.signedV1()
	g.queues(v1)
	g.finish(g.train(auto), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved})
	const why = "the automatic review must cover all committed paths"
	g.push2(g.train(v1), v1, runner.ContainerTrainItemResult{RunID: auto, Status: runner.PlanEdited, HeadSHA: sha, Why: why})
	if got := g.one("SELECT status||':'||release_tries||':'||detail FROM repo_land_requests WHERE run_id=$1", auto); got != "failed:0:edited "+why {
		t.Fatal(got)
	}
	g.told(auto, why)
	if g.status(v1) != landLanded {
		t.Fatal(g.status(v1))
	}
}

// push2 has train go out with run, and with out left out of it.
func (g *lineRig) push2(train, run string, out runner.ContainerTrainItemResult) {
	g.t.Helper()
	lease := g.arm(train, applied(run), out)
	if !lease.Acquired {
		g.t.Fatal("no push: " + lease.RefusedReason)
	}
	g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomePushed, Base: g.base, Tip: strings.Repeat("d", 40), LeaseID: lease.LeaseID,
		Items: []runner.ContainerTrainItemResult{applied(run), out}})
}

// A member whose checks still run keeps the whole release waiting, which is nobody's fault: no try is counted,
// however often it happens, nothing is given back for want of a verdict, and the others go on without it.
func TestJoinRunningChecksCostNoTry(t *testing.T) {
	t.Parallel()
	g := newLineRig(t)
	g.exec(`UPDATE workflow_versions SET definition=jsonb_set(definition,'{steps,0,kind}','"gate"') WHERE workflow_id=$1`, g.wf)
	v2, sha, _, _ := g.addV2Run("worker-a", nil, "")
	g.exec(`INSERT INTO signoff_reviews(account_id,run_id,step,policy,decision,sha,created_at,decided_at) VALUES(1,$1,1,'risk','human',$2,$3,$3)`, v2, sha, g.now)
	g.exec(`INSERT INTO gate_attestations(account_id,run_id,step,sha,kind,check_name,result,agent_id) VALUES(1,$1,0,$2,'review','review','pass','checker')`, v2, sha)
	start := func() string {
		g.wait(time.Second)
		return g.one(`INSERT INTO commands(host,kind,run_id,args,status,created_at,expires_at) VALUES('worker-a',$1,$2::text::uuid,jsonb_build_object('runId',$2::text,'sha',$3::text),'sent',$4,$5) RETURNING id::text`,
			hostclient.RunContainerGateKind, v2, sha, g.now, g.now.Add(time.Hour))
	}
	pass := func(cmd string) {
		g.exec("UPDATE commands SET status='succeeded',finished_at=$2 WHERE id=$1", cmd, g.now)
		g.exec(`INSERT INTO gate_attestations(account_id,run_id,step,sha,kind,check_name,result,command_id) VALUES(1,$1,0,$2,'check','test','pass',$3)`, v2, sha, cmd)
	}
	pass(start())
	if _, err := g.handV2Land("worker-a", v2, sha, false); err != nil {
		t.Fatal(err)
	}
	v1 := g.signedV1()
	g.queues(v1)
	g.finish(g.train(v2), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved})
	tries := func(id string) string {
		return g.one("SELECT status||':'||release_tries||':'||(handover IS NOT NULL)::text FROM repo_land_requests WHERE run_id=$1 ORDER BY id DESC LIMIT 1", id)
	}
	for i := range maxTrainRetries + 1 {
		train := g.train(v2)
		if train == "" || g.train(v1) != train {
			t.Fatalf("round %d: not in one release", i)
		}
		running := start()
		lease := g.arm(train, applied(v2), applied(v1))
		if lease.Acquired || !lease.Waiting {
			t.Fatalf("round %d: want a wait, got %+v", i, lease)
		}
		g.finish(train, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, LeaseWaiting: lease.Waiting, Detail: "lease refused: " + lease.RefusedReason,
			Items: []runner.ContainerTrainItemResult{applied(v2), applied(v1)}})
		if a, b := tries(v2), tries(v1); a != "landing:0:true" || b != "landing:0:true" {
			t.Fatalf("round %d: %s and %s", i, a, b)
		}
		if g.train(v2) != "" || g.train(v1) == "" {
			t.Fatalf("round %d: the V1 change waits for the checks of the other", i)
		}
		pass(running)
		g.finish(g.train(v1), runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved})
	}
	if n := g.one("SELECT count(*)::text FROM workflow_run_events WHERE kind='land_refused'"); n != "0" {
		t.Fatalf("%s refusals", n)
	}
}

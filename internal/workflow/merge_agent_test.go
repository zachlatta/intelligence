package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

func newMergeAgentRig(t *testing.T) *mergeRig {
	t.Helper()
	g := newMergeRig(t)
	g.exec(`UPDATE hosts SET docker_version = '29.0.0', arch = 'amd64', disk_total = 100000000000, disk_free = 90000000000 WHERE name = 'worker-a'`)
	return g
}

func TestMergeAgentWakesOnConflictAndCarriesOriginalRunToLive(t *testing.T) {
	t.Parallel()
	g := newMergeAgentRig(t)
	sent := &sentPushes{}
	g.e.Push = sent

	runID, head := g.reviewed()
	g.mustPush(runID, head)
	g.ends(runID)

	w := g.begins(runID)
	// Plain-Go merge hits a conflict: must wake a merge agent instead of marking stuck on try 1.
	g.reports(w, runner.ContainerTrainResult{
		Outcome: runner.TrainOutcomeConflict,
		Detail:  "conflicts in header.css",
		Items:   []runner.ContainerTrainItemResult{{RunID: runID, HeadSHA: head, Status: runner.PlanConflict, ConflictFiles: []string{"header.css"}}},
	})

	var branchID int64
	var state, agentRun, agentReason string
	var agentTries int
	if err := g.p.QueryRow(t.Context(), `SELECT id, state, coalesce(agent_run_id::text, ''), agent_tries, agent_reason FROM merge_branches WHERE run_id = $1`, runID).
		Scan(&branchID, &state, &agentRun, &agentTries, &agentReason); err != nil {
		t.Fatal(err)
	}
	if state != mergeAgent || agentRun == "" || agentTries != 1 || agentReason != agentReasonConflict {
		t.Fatalf("after conflict: state=%q agentRun=%q tries=%d reason=%q, want state=agent with woken run", state, agentRun, agentTries, agentReason)
	}
	// Agent run has merge_target locked to "main" and can fetch the sealed bundle of the original branch.
	if target := g.one(`SELECT merge_target FROM workflow_runs WHERE id = $1`, agentRun); target != "main" {
		t.Fatalf("merge agent merge_target=%q, want main", target)
	}
	inputs, err := g.e.MergeAgentInputs(t.Context(), 1, agentRun)
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 1 || inputs[0].BranchID != branchID || inputs[0].SHA != head {
		t.Fatalf("MergeAgentInputs = %+v, want branch %d sha %s", inputs, branchID, head)
	}
	raw, err := g.e.MergeAgentBundle(t.Context(), 1, agentRun, branchID)
	if err != nil || string(raw) != "bundle of "+head {
		t.Fatalf("MergeAgentBundle = %q, %v", raw, err)
	}

	// Merge agent passes review + signoff and pushes its resolution branch.
	resSHA := commitID(910001)
	g.approveForPush(agentRun, resSHA)
	g.mustPush(agentRun, resSHA)
	g.ends(agentRun)

	var carriedBy *int64
	if err := g.p.QueryRow(t.Context(), `SELECT carried_by FROM merge_branches WHERE id = $1`, branchID).Scan(&carriedBy); err != nil {
		t.Fatal(err)
	}
	if carriedBy == nil || *carriedBy <= 0 {
		t.Fatalf("original branch carried_by = %v, want carrier branch id", carriedBy)
	}

	// Plain Go merges the carrier branch.
	cw := g.begins(agentRun)
	lease := g.mustLease(cw)
	g.pushed(cw, lease)
	g.pass()

	g.want(runID, mergeLive)
	// MergeTimesSQL reports merged_at, merged_sha, live_at for the original run ONLY (carrier excluded).
	rows, err := g.p.Query(t.Context(), MergeTimesSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var rid, repo, tgt, msha string
		var pushed, merged, live *time.Time
		if err := rows.Scan(&rid, &repo, &tgt, &pushed, &merged, &msha, &live); err != nil {
			t.Fatal(err)
		}
		if msha != cw.tip || merged == nil || live == nil {
			t.Fatalf("MergeTimesSQL row incomplete: run=%s sha=%s merged=%v live=%v", rid, msha, merged, live)
		}
		got = append(got, rid)
	}
	if len(got) != 1 || got[0] != runID {
		t.Fatalf("MergeTimesSQL runs = %v, want only original run %s", got, runID)
	}
	// Owner notified once for the original run (not duplicated by the carrier branch).
	if len(*sent) != 1 {
		t.Fatalf("sent notifications = %d (%q), want 1 (no duplicate carrier notice)", len(*sent), *sent)
	}
}

func TestMergeAgentWakesOnFailedCheckAndMarksStuckOnRepeatedFailure(t *testing.T) {
	t.Parallel()
	g := newMergeAgentRig(t)
	sent := &sentPushes{}
	g.e.Push = sent

	runID, head := g.reviewed()
	g.mustPush(runID, head)
	g.ends(runID)

	w := g.begins(runID)
	// Culprit check failure wakes a merge agent (try 1).
	g.reports(w, runner.ContainerTrainResult{
		Outcome: runner.TrainOutcomeChecksFailed,
		Detail:  "unit test failed",
		Checks:  []runner.GateOutcome{{Name: "test", Required: true, Result: runner.GateFail, Output: "FAIL TestFoo"}},
		Items:   []runner.ContainerTrainItemResult{{RunID: runID, HeadSHA: head, Status: "checks_failed", Culprit: true}},
	})

	var state, agent1, reason string
	var tries int
	if err := g.p.QueryRow(t.Context(), `SELECT state, coalesce(agent_run_id::text, ''), agent_tries, agent_reason FROM merge_branches WHERE run_id = $1`, runID).
		Scan(&state, &agent1, &tries, &reason); err != nil {
		t.Fatal(err)
	}
	if state != mergeAgent || agent1 == "" || tries != 1 || reason != agentReasonChecksFailed {
		t.Fatalf("try 1: state=%q agent=%q tries=%d reason=%q", state, agent1, tries, reason)
	}

	// Simulate first merge agent failing without pushing -> cools off briefly, then retries up to mergeAgentTries (try 2).
	g.exec(`UPDATE workflow_runs SET status = 'failed', error = 'could not resolve', finished_at = $2 WHERE id = $1`, agent1, g.now)
	g.pass()
	var agentAfterSettle string
	if err := g.p.QueryRow(t.Context(), `SELECT state, coalesce(agent_run_id::text, '') FROM merge_branches WHERE run_id = $1`, runID).
		Scan(&state, &agentAfterSettle); err != nil {
		t.Fatal(err)
	}
	if state != mergeAgent || agentAfterSettle != "" {
		t.Fatalf("during backoff: state=%q agent=%q, want state=agent with empty agent_run_id", state, agentAfterSettle)
	}
	g.now = g.now.Add(5 * time.Minute)
	g.pass()

	var agent2 string
	if err := g.p.QueryRow(t.Context(), `SELECT state, coalesce(agent_run_id::text, ''), agent_tries FROM merge_branches WHERE run_id = $1`, runID).
		Scan(&state, &agent2, &tries); err != nil {
		t.Fatal(err)
	}
	if state != mergeAgent || agent2 == "" || agent2 == agent1 || tries != 2 {
		t.Fatalf("try 2: state=%q agent=%q (prev %q) tries=%d", state, agent2, agent1, tries)
	}

	// Second merge agent also fails -> must mark stuck and notify owner!
	g.exec(`UPDATE workflow_runs SET status = 'failed', error = 'still broken', finished_at = $2 WHERE id = $1`, agent2, g.now)
	g.now = g.now.Add(5 * time.Minute)
	g.pass()

	var detail, told string
	if err := g.p.QueryRow(t.Context(), `SELECT state, detail, told FROM merge_branches WHERE run_id = $1`, runID).
		Scan(&state, &detail, &told); err != nil {
		t.Fatal(err)
	}
	if state != mergeStuck || told != mergeStuck || !strings.Contains(detail, "still broken") {
		t.Fatalf("after repeated failure: state=%q told=%q detail=%q", state, told, detail)
	}
	if len(*sent) != 1 {
		t.Fatalf("sent notifications = %d (%q), want 1", len(*sent), *sent)
	}
}

func TestMergeAgentBatchesThreeOrMoreWaitingBranches(t *testing.T) {
	t.Parallel()
	g := newMergeAgentRig(t)

	// 2 waiting branches: plain Go merges 1 at a time, NO merge agent woken.
	r1, h1 := g.reviewed()
	r2, h2 := g.reviewed()
	g.mustPush(r1, h1)
	g.mustPush(r2, h2)
	g.pass()
	g.want(r1, mergeMerging)
	g.want(r2, mergeWaiting)

	// Complete r1 cleanly, then pause merging to stage 3 waiting branches (r2, r3, r4) together.
	w1 := mergeWork{run: r1, sha: h1, base: g.history[0].SHA, tip: commitID(920001)}
	w1.train = g.one(`SELECT train_id::text FROM merge_branches WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, r1)
	w1.command = g.one(`SELECT command_id::text FROM repo_merge_trains WHERE id = $1`, w1.train)
	cred, err := g.e.MintTrainCredentials(t.Context(), 1, "worker-a", w1.train, "it-1", g.image)
	if err != nil {
		t.Fatal(err)
	}
	w1.root = cred.RootToken
	lease1 := g.mustLease(w1)

	owner := QueueActor{Account: 1, Username: "owner", SessionID: "s"}
	if err := g.e.SwitchMerging(t.Context(), owner, false, "pause"); err != nil {
		t.Fatal(err)
	}
	g.pushed(w1, lease1)
	r3, h3 := g.reviewed()
	r4, h4 := g.reviewed()
	g.mustPush(r3, h3)
	g.mustPush(r4, h4)

	// While switch is off, reconcileMerges must NOT wake an agent.
	g.pass()
	if got := g.one(`SELECT count(*)::text FROM merge_branches WHERE state = 'agent'`); got != "0" {
		t.Fatalf("woke merge agent while switch off: count=%s", got)
	}

	// Switch merging back on: 3 waiting branches (r2, r3, r4) for main wake ONE batch merge agent!
	if err := g.e.SwitchMerging(t.Context(), owner, true, "resume"); err != nil {
		t.Fatal(err)
	}
	g.pass()

	rows, err := g.p.Query(t.Context(), `SELECT run_id::text, state, coalesce(agent_run_id::text, ''), agent_reason FROM merge_branches WHERE run_id IN ($1, $2, $3) ORDER BY id`, r2, r3, r4)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var batchAgent string
	count := 0
	for rows.Next() {
		var rid, st, ar, why string
		if err := rows.Scan(&rid, &st, &ar, &why); err != nil {
			t.Fatal(err)
		}
		if st != mergeAgent || ar == "" || why != agentReasonBatch {
			t.Fatalf("batch branch %s: state=%q agent=%q reason=%q", rid, st, ar, why)
		}
		if batchAgent == "" {
			batchAgent = ar
		} else if batchAgent != ar {
			t.Fatalf("batch branches split across two agents: %s vs %s", batchAgent, ar)
		}
		count++
	}
	if count != 3 {
		t.Fatalf("batch count = %d, want 3", count)
	}
	inputs, err := g.e.MergeAgentInputs(t.Context(), 1, batchAgent)
	if err != nil || len(inputs) != 3 {
		t.Fatalf("MergeAgentInputs = %d, err=%v, want 3", len(inputs), err)
	}

	// Batch agent pushes combined branch -> plain Go merges -> all 3 original runs become live with individual MergeTimesSQL rows!
	batchSHA := commitID(920099)
	g.approveForPush(batchAgent, batchSHA)
	g.mustPush(batchAgent, batchSHA)
	g.ends(batchAgent)
	bw := g.begins(batchAgent)
	g.pushed(bw, g.mustLease(bw))
	g.pass()
	for _, rid := range []string{r2, r3, r4} {
		g.want(rid, mergeLive)
	}
}

func TestPushedV2RunSkipsLegacyShadowQueue(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	runID, _ := g.reviewed()
	// Ensure no repo_queue_settings row is auto-created by findV2Queues for a V2 run with merge_target.
	if err := g.e.findV2Queues(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.one(`SELECT count(*)::text FROM repo_queue_settings WHERE account_id = 1 AND repo = $1`, g.k.repo); got != "0" {
		t.Fatalf("findV2Queues created %s legacy repo_queue_settings rows for pushed V2 run, want 0", got)
	}
	// Even if a repo_queue_settings row exists (for V1), queueLine must exclude V2 runs with merge_target.
	g.exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES (1, $1, 'shadow', 'shadow')`, g.k.repo)
	if err := g.e.reconcileQueue(t.Context(), g.k); err != nil {
		t.Fatal(err)
	}
	if got := g.one(`SELECT count(*)::text FROM repo_queue_items WHERE run_id = $1`, runID); got != "0" {
		t.Fatalf("V2 run with merge_target entered legacy repo_queue_items (%s rows), want 0", got)
	}
}

func TestMergeAgentInputsFailClosed(t *testing.T) {
	t.Parallel()
	g := newMergeAgentRig(t)
	runID, head := g.reviewed()
	otherRun, _ := g.reviewed()
	g.mustPush(runID, head)
	w := g.begins(runID)
	g.reports(w, runner.ContainerTrainResult{
		Outcome: runner.TrainOutcomeConflict,
		Detail:  "conflict in a.go",
		Items:   []runner.ContainerTrainItemResult{{RunID: runID, HeadSHA: head, Status: runner.PlanConflict, ConflictFiles: []string{"a.go"}}},
	})
	var branchID int64
	if err := g.p.QueryRow(t.Context(), `SELECT id FROM merge_branches WHERE run_id = $1`, runID).Scan(&branchID); err != nil {
		t.Fatal(err)
	}
	// Another run must see 0 inputs and get ErrNotFound for the bundle.
	inputs, err := g.e.MergeAgentInputs(t.Context(), 1, otherRun)
	if err != nil || len(inputs) != 0 {
		t.Fatalf("other run got inputs=%+v err=%v, want empty", inputs, err)
	}
	if _, err := g.e.MergeAgentBundle(t.Context(), 1, otherRun, branchID); err == nil {
		t.Fatal("other run was allowed to read merge agent bundle")
	}
}

func TestMergeAgentCarrierFailureUncarriesAndAllowsOwnerRetry(t *testing.T) {
	t.Parallel()
	g := newMergeAgentRig(t)
	sent := &sentPushes{}
	g.e.Push = sent

	runID, head := g.reviewed()
	g.mustPush(runID, head)
	g.ends(runID)

	w := g.begins(runID)
	g.reports(w, runner.ContainerTrainResult{
		Outcome: runner.TrainOutcomeConflict,
		Detail:  "conflicts in a.go",
		Items:   []runner.ContainerTrainItemResult{{RunID: runID, HeadSHA: head, Status: runner.PlanConflict, ConflictFiles: []string{"a.go"}}},
	})
	var branchID int64
	var agentRun string
	if err := g.p.QueryRow(t.Context(), `SELECT id, agent_run_id::text FROM merge_branches WHERE run_id = $1`, runID).Scan(&branchID, &agentRun); err != nil {
		t.Fatal(err)
	}

	// Merge agent pushes carrier C1, then pushes replacement C2 while C1 is still waiting.
	c1SHA, c2SHA := commitID(930001), commitID(930002)
	g.approveForPush(agentRun, c1SHA)
	g.mustPush(agentRun, c1SHA)
	g.approveForPush(agentRun, c2SHA)
	g.mustPush(agentRun, c2SHA)
	g.ends(agentRun)

	var c2ID int64
	if err := g.p.QueryRow(t.Context(), `SELECT id FROM merge_branches WHERE run_id = $1 AND sha = $2`, agentRun, c2SHA).Scan(&c2ID); err != nil {
		t.Fatal(err)
	}
	var carriedBy *int64
	if err := g.p.QueryRow(t.Context(), `SELECT carried_by FROM merge_branches WHERE id = $1`, branchID).Scan(&carriedBy); err != nil {
		t.Fatal(err)
	}
	if carriedBy == nil || *carriedBy != c2ID {
		t.Fatalf("after carrier replacement: carried_by = %v, want %d", carriedBy, c2ID)
	}

	// Plain Go tries to merge C2 and hits a conflict -> C2 is retired, original branch goes stuck with carried_by cleared, owner notified once.
	cw := g.begins(agentRun)
	g.reports(cw, runner.ContainerTrainResult{
		Outcome: runner.TrainOutcomeConflict,
		Detail:  "conflicts in b.go",
		Items:   []runner.ContainerTrainItemResult{{RunID: agentRun, HeadSHA: c2SHA, Status: runner.PlanConflict, ConflictFiles: []string{"b.go"}}},
	})
	if got := g.one(`SELECT state FROM merge_branches WHERE id = $1`, c2ID); got != mergeRemoved {
		t.Fatalf("failed carrier state = %q, want removed", got)
	}
	if err := g.p.QueryRow(t.Context(), `SELECT carried_by FROM merge_branches WHERE id = $1`, branchID).Scan(&carriedBy); err != nil {
		t.Fatal(err)
	}
	if carriedBy != nil {
		t.Fatalf("original branch carried_by after carrier failure = %v, want nil", *carriedBy)
	}
	g.want(runID, mergeStuck)
	if len(*sent) != 1 {
		t.Fatalf("sent notifications = %d (%q), want 1", len(*sent), *sent)
	}

	// Owner can retry the original stuck branch cleanly (bundle is still intact and carried_by is nil).
	owner := QueueActor{Account: 1, Username: "owner", SessionID: "s"}
	if err := g.e.RetryMerge(t.Context(), owner, branchID); err != nil {
		t.Fatalf("RetryMerge on uncarried stuck branch: %v", err)
	}
	g.want(runID, mergeWaiting)
}

func TestMergeAgentFallenCarrierUncarriesAndFallenPendingAgentDrops(t *testing.T) {
	t.Parallel()
	g := newMergeAgentRig(t)
	sent := &sentPushes{}
	g.e.Push = sent

	// Case 1: Carrier hits branchFell while waiting -> carrier is removed, original branch is
	// uncarried to stuck, owner is notified once, and RetryMerge works.
	runID, head := g.reviewed()
	g.mustPush(runID, head)
	g.ends(runID)

	w := g.begins(runID)
	g.reports(w, runner.ContainerTrainResult{
		Outcome: runner.TrainOutcomeConflict,
		Detail:  "conflicts in a.go",
		Items:   []runner.ContainerTrainItemResult{{RunID: runID, HeadSHA: head, Status: runner.PlanConflict, ConflictFiles: []string{"a.go"}}},
	})
	var branchID int64
	var agentRun string
	if err := g.p.QueryRow(t.Context(), `SELECT id, agent_run_id::text FROM merge_branches WHERE run_id = $1`, runID).Scan(&branchID, &agentRun); err != nil {
		t.Fatal(err)
	}
	carrierSHA := commitID(940001)
	g.approveForPush(agentRun, carrierSHA)
	g.mustPush(agentRun, carrierSHA)
	var carrierID int64
	if err := g.p.QueryRow(t.Context(), `SELECT id FROM merge_branches WHERE run_id = $1 AND sha = $2`, agentRun, carrierSHA).Scan(&carrierID); err != nil {
		t.Fatal(err)
	}
	// Revoke the carrier's sign-off (branchFell) before plain Go starts merging it.
	g.exec(`INSERT INTO signoff_reviews (account_id, run_id, step, policy, decision, sha, created_at, decided_at) VALUES (1, $1, 2, 'risk', 'stale', $2, $3, $3)`, agentRun, carrierSHA, g.now)
	g.pass()

	if got := g.one(`SELECT state FROM merge_branches WHERE id = $1`, carrierID); got != mergeRemoved {
		t.Fatalf("fallen carrier state = %q, want removed", got)
	}
	var carriedBy *int64
	if err := g.p.QueryRow(t.Context(), `SELECT carried_by FROM merge_branches WHERE id = $1`, branchID).Scan(&carriedBy); err != nil {
		t.Fatal(err)
	}
	if carriedBy != nil {
		t.Fatalf("original branch carried_by after fallen carrier = %v, want nil", *carriedBy)
	}
	g.want(runID, mergeStuck)
	if len(*sent) != 1 {
		t.Fatalf("sent notifications = %d (%q), want 1", len(*sent), *sent)
	}
	owner := QueueActor{Account: 1, Username: "owner", SessionID: "s"}
	if err := g.e.RetryMerge(t.Context(), owner, branchID); err != nil {
		t.Fatalf("RetryMerge after fallen carrier: %v", err)
	}
	g.want(runID, mergeWaiting)

	// Case 2: Unlaunched pending agent branch (state='agent', agent_run_id IS NULL, carried_by IS NULL)
	// whose run is canceled (branchFell) is dropped to removed instead of staying orphaned in agent.
	run2, head2 := g.reviewed()
	g.mustPush(run2, head2)
	var branch2 int64
	if err := g.p.QueryRow(t.Context(), `SELECT id FROM merge_branches WHERE run_id = $1`, run2).Scan(&branch2); err != nil {
		t.Fatal(err)
	}
	g.exec(`UPDATE merge_branches SET state = 'agent', agent_run_id = NULL, carried_by = NULL, next_try = $2 WHERE id = $1`, branch2, g.now.Add(time.Hour))
	g.exec(`UPDATE workflow_runs SET status = 'canceled' WHERE id = $1`, run2)
	g.pass()

	g.want(run2, mergeRemoved)
	if got := g.one(`SELECT count(*)::text FROM merge_bundles WHERE branch_id = $1`, branch2); got != "0" {
		t.Fatalf("dropped pending agent branch still has %s bundle rows, want 0", got)
	}
}

func (g *mergeRig) approveForPush(runID, sha string) {
	g.t.Helper()
	g.exec(`UPDATE workflow_runs SET status = 'running', step = 3 WHERE id = $1`, runID)
	g.exec(`INSERT INTO signoff_reviews (account_id, run_id, step, policy, decision, sha, created_at, decided_at) VALUES (1, $1, 2, 'risk', 'auto', $2, $3, $3)`, runID, sha, g.now)
	g.exec(`INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id) VALUES (1, $1, 1, $2, 'review', 'review', 'pass', 'fresh-reviewer')`, runID, sha)
	cmd := g.one(`INSERT INTO commands (host, kind, run_id, args, status, created_at, expires_at, finished_at) VALUES ('worker-a', $1, $2::text::uuid, jsonb_build_object('runId', $2::text, 'sha', $3::text), 'succeeded', $4, $5, $4) RETURNING id::text`,
		hostclient.RunContainerGateKind, runID, sha, g.now, g.now.Add(time.Hour))
	g.exec(`INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, command_id) VALUES (1, $1, 1, $2, 'check', 'test', 'pass', $3)`, runID, sha, cmd)
}

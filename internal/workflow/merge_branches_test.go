package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/gitproxy"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// mergeRig is a server with one repository that nothing was set up for, and a GitHub that says what history has.
type mergeRig struct {
	*containerTrainRig
	history []secretbroker.GitHubCommit // newest first
	unread  error
	reads   int
	seqTip  int
}

func newMergeRig(t *testing.T) *mergeRig {
	t.Helper()
	g := &mergeRig{containerTrainRig: newContainerTrainRig(t)}
	g.exec(`DELETE FROM repo_queue_settings`) // no file, setup or confirmation
	g.exec(`UPDATE workflow_versions SET definition = '{"runtime":"v2","steps":[{"id":"build","kind":"step","title":"Build"},{"id":"review","kind":"gate","title":"Review"},{"id":"sign","kind":"signoff","title":"Sign-off"},{"id":"land","kind":"step","title":"Land"}]}' WHERE workflow_id = $1`, g.wf)
	g.history = []secretbroker.GitHubCommit{{SHA: g.base}}
	g.e.ReadBranch = func(_ context.Context, _ int64, _, branch string) (secretbroker.GitHubRepoCheck, error) {
		g.reads++
		return secretbroker.GitHubRepoCheck{OK: true, Branch: branch, BaseSHA: g.history[0].SHA, History: g.history}, g.unread
	}
	return g
}

func commitID(n int) string { return fmt.Sprintf("%040x", n) }

// reviewed is a run at its land step whose commit was reviewed, checked and signed off.
func (g *mergeRig) reviewed() (id, sha string) {
	g.t.Helper()
	id, sha, _, _ = g.addV2Run("worker-a", nil, "")
	g.exec(`UPDATE workflow_runs SET step = 3, merge_target = 'main' WHERE id = $1`, id)
	g.exec(`UPDATE workflow_run_events SET step = 2, to_step = CASE WHEN to_step IS NULL THEN NULL ELSE 3 END WHERE run_id = $1`, id)
	g.exec(`UPDATE signoff_changes SET step = 2 WHERE run_id = $1`, id)
	g.exec(`INSERT INTO signoff_reviews (account_id, run_id, step, policy, decision, sha, created_at, decided_at) VALUES (1, $1, 2, 'risk', 'human', $2, $3, $3)`, id, sha, g.now)
	g.exec(`INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, agent_id) VALUES (1, $1, 1, $2, 'review', 'review', 'pass', 'checker')`, id, sha)
	cmd := g.one(`INSERT INTO commands (host, kind, run_id, args, status, created_at, expires_at, finished_at) VALUES ('worker-a', $1, $2::text::uuid, jsonb_build_object('runId', $2::text, 'sha', $3::text), 'succeeded', $4, $5, $4) RETURNING id::text`,
		hostclient.RunContainerGateKind, id, sha, g.now, g.now.Add(time.Hour))
	g.exec(`INSERT INTO gate_attestations (account_id, run_id, step, sha, kind, check_name, result, command_id) VALUES (1, $1, 1, $2, 'check', 'test', 'pass', $3)`, id, sha, cmd)
	return id, sha
}

func (g *mergeRig) push(run, ref, sha string, files ...string) error {
	g.t.Helper()
	gate, p := MergeGate{g.e}, gitproxy.Push{Account: 1, Run: run, Repo: g.k.repo, Ref: ref, SHA: sha, RefsCount: 1}
	if err := gate.Check(g.t.Context(), p); err != nil {
		return err
	}
	return gate.Accept(g.t.Context(), p, gitproxy.Commits{TargetHead: g.base, Files: append(files, "app.go"), Bundle: []byte("bundle of " + sha)})
}

func (g *mergeRig) mustPush(run, sha string) {
	g.t.Helper()
	if err := g.push(run, "refs/heads/merge/main/"+run, sha); err != nil {
		g.t.Fatalf("pushing: %v", err)
	}
}

// ends ends the run as its last move does.
func (g *mergeRig) ends(run string) {
	g.t.Helper()
	g.exec(`UPDATE workflow_runs SET status = 'succeeded', step = 4, finished_at = $2 WHERE id = $1`, run, g.now)
}

func (g *mergeRig) pass() {
	g.t.Helper()
	g.exec(`UPDATE hosts SET last_seen = $1, capacity_at = $1`, g.now) // the host still answers
	if err := g.e.ReconcileLand(g.t.Context()); err != nil {
		g.t.Fatalf("reconcile: %v", err)
	}
}

func (g *mergeRig) state(run string) string {
	g.t.Helper()
	return g.one(`SELECT state FROM merge_branches WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run)
}

func (g *mergeRig) detail(run string) string {
	g.t.Helper()
	return g.one(`SELECT detail FROM merge_branches WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run)
}

func (g *mergeRig) want(run, state string) {
	g.t.Helper()
	if got := g.state(run); got != state {
		g.t.Fatalf("the branch is %s (%s), want %s", got, g.detail(run), state)
	}
}

// mergeWork is a container that merges a run's branch.
type mergeWork struct{ run, sha, train, command, root, base, tip string }

// begins has the queue start run's merge, and its container report in.
func (g *mergeRig) begins(run string) mergeWork {
	g.t.Helper()
	g.pass()
	g.want(run, mergeMerging)
	w := mergeWork{run: run, base: g.history[0].SHA}
	w.sha = g.one(`SELECT sha FROM merge_branches WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run)
	w.train = g.one(`SELECT train_id::text FROM merge_branches WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run)
	w.command = g.one(`SELECT command_id::text FROM repo_merge_trains WHERE id = $1`, w.train)
	g.seqTip++
	w.tip = commitID(700000 + g.seqTip)
	cred, err := g.e.MintTrainCredentials(g.t.Context(), 1, "worker-a", w.train, "it-1", g.image)
	if err != nil {
		g.t.Fatalf("logins: %v", err)
	}
	w.root = cred.RootToken
	return w
}

func (w mergeWork) request() runner.TrainLeaseRequest {
	return runner.TrainLeaseRequest{ContainerID: "it-1", CommandID: w.command, Base: w.base, Tip: w.tip, Checks: []runner.GateOutcome{{Name: "test", Required: true, Result: runner.GatePass}},
		Items: []runner.ContainerTrainItemResult{{RunID: w.run, HeadSHA: w.sha, Status: "applied", BaseSHA: w.base, RebasedSHA: w.tip}}}
}

func (g *mergeRig) lease(w mergeWork, change func(*runner.TrainLeaseRequest)) (runner.TrainLeaseResponse, error) {
	g.t.Helper()
	req := w.request()
	if change != nil {
		change(&req)
	}
	return g.e.AcquireTrainLease(g.t.Context(), 1, "worker-a", w.train, w.root, req)
}

func (g *mergeRig) mustLease(w mergeWork) string {
	g.t.Helper()
	got, err := g.lease(w, nil)
	if err != nil || !got.Acquired || got.PushGatewayToken == "" {
		g.t.Fatalf("lease: %+v %v", got, err)
	}
	return got.LeaseID
}

func (g *mergeRig) refused(what string, w mergeWork, change func(*runner.TrainLeaseRequest)) {
	g.t.Helper()
	if got, err := g.lease(w, change); err == nil && got.Acquired {
		g.t.Fatalf("%s: got the lease", what)
	}
	if n := g.one(`SELECT count(*)::text FROM repo_land_leases WHERE train_id = $1`, w.train); n != "0" {
		g.t.Fatalf("%s: %s leases", what, n)
	}
}

func (g *mergeRig) reports(w mergeWork, res runner.ContainerTrainResult) {
	g.t.Helper()
	g.exec(`UPDATE commands SET status = 'succeeded', finished_at = $2, result = $3 WHERE id = $1`, w.command, g.now,
		mustJSON(hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Train: &res}}))
	g.pass()
}

func (g *mergeRig) pushed(w mergeWork, lease string) {
	g.t.Helper()
	g.history = append([]secretbroker.GitHubCommit{{SHA: w.tip, Parents: []string{w.base, w.sha}, Title: "Merge"}, {SHA: w.sha}}, g.history...)
	g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomePushed, Base: w.base, Tip: w.tip, LeaseID: lease})
}

func wantRefused(t *testing.T, what string, err error, words ...string) {
	t.Helper()
	var no gitproxy.Refused
	if !errors.As(err, &no) {
		t.Fatalf("%s: %v", what, err)
	}
	for _, w := range words {
		if !strings.Contains(string(no), w) {
			t.Fatalf("%s: %q lacks %q", what, no, w)
		}
	}
}

// Catch 2 and 3: a run pushes its own branch for the target it was started with, and nothing else.
func TestARunPushesOnlyItsOwnBranch(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	run, sha := g.reviewed()
	other, _ := g.reviewed()
	right := "git push origin HEAD:merge/main/" + run
	for what, ref := range map[string]string{"main": "refs/heads/main", "another run's branch": "refs/heads/merge/main/" + other,
		"another target": "refs/heads/merge/release/" + run, "a tag": "refs/tags/v1", "the mirror": "refs/mirror/main"} {
		wantRefused(t, what, g.push(run, ref, sha), right)
	}
	gate := MergeGate{g.e}
	own := gitproxy.Push{Account: 1, Run: run, Repo: g.k.repo, Ref: "refs/heads/merge/main/" + run, SHA: sha, RefsCount: 1}
	deletes, two, elsewhere := own, own, own
	deletes.Deletes, two.RefsCount, elsewhere.Repo = true, 2, "github.com/acme/other"
	wantRefused(t, "a delete", gate.Check(t.Context(), deletes), right)
	wantRefused(t, "two refs", gate.Check(t.Context(), two), right)
	wantRefused(t, "another repository", gate.Check(t.Context(), elsewhere), "own repository")
	g.exec(`UPDATE workflow_runs SET step = 0 WHERE id = $1`, run)
	wantRefused(t, "main, before its land step", g.push(run, "refs/heads/main", sha), "at step 4 (Land)", right)
	wantRefused(t, "before its land step", g.push(run, own.Ref, sha), "Not pushed yet", right)
	g.exec(`UPDATE workflow_runs SET step = 3, status = 'succeeded', finished_at = $2 WHERE id = $1`, run, g.now)
	wantRefused(t, "a run that is over", g.push(run, own.Ref, sha), "over")
	if n := g.one(`SELECT count(*)::text FROM merge_branches`); n != "0" {
		t.Fatalf("%s branches in line", n)
	}
}

// Catch 4: the commit in line is the one that was reviewed, checked and signed off.
func TestOnlyReviewedWorkGetsInLine(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	run, sha := g.reviewed()
	ref := "refs/heads/merge/main/" + run
	wantRefused(t, "a commit made after the review", g.push(run, ref, commitID(99)), "not the change the run's gates reviewed")
	for what, undo := range map[string]string{
		"a failed check":     `UPDATE gate_attestations SET result = $R WHERE run_id = $1 AND kind = 'check'|fail|pass`,
		"a failed review":    `UPDATE gate_attestations SET result = $R WHERE run_id = $1 AND kind = 'review'|fail|pass`,
		"an open sign-off":   `UPDATE signoff_reviews SET decision = $R WHERE run_id = $1|pending|human`,
		"a hold that stands": `UPDATE signoff_changes SET hold_state = $R, hold_kind = CASE WHEN $R::text = '' THEN '' ELSE 'lands' END WHERE run_id = $1|waiting|`,
	} {
		f := strings.Split(undo, "|")
		set := func(v string) {
			g.exec(strings.ReplaceAll(f[0], "$R", "$2"), run, v)
		}
		set(f[1])
		wantRefused(t, what, g.push(run, ref, sha))
		set(f[2])
	}
	wantRefused(t, "its environment file", g.push(run, ref, sha, runner.EnvironmentFile), "intelligence workflow land --run "+run)
	g.exec(`UPDATE workflow_runs SET land_service_sha = '' WHERE id = $1`, run)
	g.mustPush(run, sha)
	g.mustPush(run, sha) // the answer was lost, and Git pushes again
	if n := g.one(`SELECT count(*)::text FROM merge_branches`); n != "1" {
		t.Fatalf("%s branches in line", n)
	}
	// The land service takes only the commit whose push was refused for its files, and nothing else of this run.
	other, otherSHA := g.reviewed()
	if _, err := g.handV2Land("worker-a", other, otherSHA, false); err == nil || !strings.Contains(err.Error(), "git push origin HEAD:merge/main/"+other) {
		t.Fatalf("an ordinary change to the land service: %v", err)
	}
	if _, err := g.handV2Land("worker-a", other, otherSHA, true); err == nil {
		t.Fatal("an ordinary change into a release")
	}
	if n := g.one(`SELECT count(*)::text FROM repo_land_requests`); n != "0" {
		t.Fatalf("%s landings asked for", n)
	}
	wantRefused(t, "a workflow file", g.push(other, "refs/heads/merge/main/"+other, otherSHA, ".github/workflows/ci.yml"), "intelligence workflow land --run "+other)
	if _, err := g.handV2Land("worker-a", other, otherSHA, false); err != nil {
		t.Fatalf("that commit with the land service: %v", err)
	}
	g.exec(`UPDATE repo_land_requests SET status = 'canceled', finished_at = now()`)
	g.exec(`UPDATE repo_land_leases SET released_at = now()`)

	// The run's part is done: it may finish, and is told not to land again.
	if got, err := g.handV2Land("worker-a", run, sha, false); err != nil || !strings.Contains(got, "waits in line") {
		t.Fatalf("land after the push: %q %v", got, err)
	}
	ctx := WithRunnerReport(WithCallerAgentID(t.Context(), "orch-1"), RunnerReport{Head: sha, Ahead: 1, HasDelivery: true, HasAgents: true})
	if _, err := g.e.MoveRun(ctx, "worker-a", run, Move{Move: "next"}); err != nil {
		t.Fatalf("finishing after the push: %v", err)
	}
	if got := g.one(`SELECT status FROM workflow_runs WHERE id = $1`, run); got != Succeeded {
		t.Fatalf("the run is %s", got)
	}
	g.want(run, mergeMerging) // it goes on without the run

	// Nor is a run asked anything whose branch has merged before it finished.
	quick, quickSHA := g.reviewed()
	g.exec(`UPDATE merge_branches SET state = 'removed' WHERE run_id = $1`, run)
	g.exec(`UPDATE repo_merge_trains SET state = 'unmerged', release_phase = NULL, ended_at = now() WHERE state = 'merging'`)
	g.mustPush(quick, quickSHA)
	w := g.begins(quick)
	lease, err := g.lease(w, func(r *runner.TrainLeaseRequest) {
		r.Deploy = &runner.DeployConfig{VersionURL: runner.SelfDeployURL, Timeout: time.Hour}
	})
	if err != nil || !lease.Acquired {
		t.Fatalf("%+v %v", lease, err)
	}
	g.pushed(w, lease.LeaseID)
	g.want(quick, mergeMerged)
	ctx = WithRunnerReport(WithCallerAgentID(t.Context(), "orch-1"), RunnerReport{Head: quickSHA, Landed: quickSHA, HasDelivery: true, HasAgents: true})
	if _, err := g.e.MoveRun(ctx, "worker-a", quick, Move{Move: "next"}); err != nil {
		t.Fatalf("finishing after the merge, before the deploy: %v", err)
	}
}

// The checks take longer than a login may be idle, and the run that pushed is long over. The one worker that merges the
// branch still gets the lease, once, for exactly what it checked; the watchdog leaves the finished run alone.
func TestALongCheckStillMergesOnceAfterItsRunEnded(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	run, sha := g.reviewed()
	idle, _ := g.reviewed() // a live run beside it that nobody drives
	g.mustPush(run, sha)
	g.ends(run)
	w := g.begins(run)

	events := g.one(`SELECT count(*)::text FROM workflow_run_events WHERE run_id = $1`, run)
	for range 14 { // 70 minutes of checks, with every sweep and watchdog there is
		g.now = g.now.Add(5 * time.Minute)
		g.exec(`UPDATE containers SET running = true, cpu_rate = 0, cpu_sampled_at = $1`, g.now)
		if _, err := g.e.RunCreds.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(g.e.ReconcileContainerStalls(t.Context()), g.e.ReconcileStalls(t.Context())); err != nil {
			t.Fatal(err)
		}
		g.pass()
	}
	if got := g.one(`SELECT status || ' ' || (SELECT count(*) FROM workflow_run_continuations c WHERE c.run_id = r.id) || ' ' || coalesce(idle_since::text, 'never idle') FROM workflow_runs r WHERE id = $1`, run); got != "succeeded 0 never idle" {
		t.Fatalf("the finished run: %s", got)
	}
	if got := g.one(`SELECT count(*)::text FROM workflow_run_events WHERE run_id = $1`, run); got != events {
		t.Fatalf("the finished run has %s events, had %s", got, events)
	}
	if got := g.one(`SELECT status FROM workflow_runs WHERE id = $1`, idle); got != Stalled {
		t.Fatalf("the idle live run is %s: the watchdog must still see it", got)
	}
	g.want(run, mergeMerging)

	// Who may not: another container, another command, another host, a wrong result.
	g.refused("a stale container", w, func(r *runner.TrainLeaseRequest) { r.ContainerID = "it-2" })
	g.refused("an old command", w, func(r *runner.TrainLeaseRequest) { r.CommandID = "0123abcd-0000-4000-8000-000000000001" })
	g.refused("another commit", w, func(r *runner.TrainLeaseRequest) { r.Items[0].HeadSHA = commitID(5) })
	g.refused("another result", w, func(r *runner.TrainLeaseRequest) { r.Items[0].RebasedSHA = commitID(6) })
	g.refused("a failed check", w, func(r *runner.TrainLeaseRequest) { r.Checks[0].Result = runner.GateFail })
	if _, err := g.e.AcquireTrainLease(t.Context(), 1, "worker-b", w.train, w.root, w.request()); err == nil {
		t.Fatal("another host got the lease")
	}
	g.history = append([]secretbroker.GitHubCommit{{SHA: commitID(8), Parents: []string{g.base}}}, g.history...)
	g.refused("a target that moved", w, nil)
	g.history = g.history[1:]
	g.unread = errors.New("GitHub is away")
	g.refused("a target nobody could read", w, nil)
	g.unread = nil
	g.exec(`INSERT INTO merge_switch (account_id, stopped, at) VALUES (1, true, $1)`, g.now)
	g.refused("with the switch off", w, nil)
	g.exec(`DELETE FROM merge_switch`)

	lease := g.mustLease(w)
	if again, err := g.lease(w, nil); err != nil || again.Acquired {
		t.Fatalf("a second lease for one push: %+v %v", again, err)
	}
	g.pushed(w, lease)
	g.want(run, mergeLive)
	g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomePushed, Base: w.base, Tip: w.tip, LeaseID: lease})
	if n := g.one(`SELECT count(*)::text FROM repo_land_requests WHERE run_id = $1 AND status = 'landed'`, run); n != "1" {
		t.Fatalf("%s landings", n)
	}
	// Its login ended with it.
	if _, err := g.lease(w, nil); err == nil {
		t.Fatal("the login works after the merge")
	}
	if n := g.one(`SELECT count(*)::text FROM run_credentials WHERE train_id = $1 AND revoked_at IS NULL`, w.train); n != "0" {
		t.Fatalf("%s logins live", n)
	}
}

// A login that was taken back stays so, and the branch is tried again by another worker.
func TestARevokedWorkerCannotPush(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	run, sha := g.reviewed()
	g.mustPush(run, sha)
	g.ends(run)
	w := g.begins(run)
	if err := g.e.RevokeTrainCredentials(t.Context(), 1, "worker-a", w.train, "manual"); err != nil {
		t.Fatal(err)
	}
	g.refused("a revoked worker", w, nil)
	g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Detail: "lease refused"})
	g.want(run, mergeWaiting)
	g.now = g.now.Add(mergeTryAgain + time.Second)
	next := g.begins(run)
	if next.train == w.train {
		t.Fatal("the same worker goes on")
	}
	g.refused("the old worker, once another merges", w, nil)
	g.pushed(next, g.mustLease(next))
	g.want(run, mergeLive)
}

// Catch 5: an approval that was taken back, or a run that went back to work, is seen up to the push.
func TestTheApprovalIsCheckedAgainRightBeforeThePush(t *testing.T) {
	t.Parallel()
	for what, undo := range map[string]string{
		"canceled":     `UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`,
		"back to work": `INSERT INTO workflow_run_events (account_id, run_id, step, to_step, kind, at, text) VALUES (1, $1, 3, 0, 'back', now() + interval '1 day', 'again')`,
		"denied":       `INSERT INTO signoff_reviews (account_id, run_id, step, policy, decision, created_at) VALUES (1, $1, 2, 'risk', 'pending', now())`,
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			g := newMergeRig(t)
			run, sha := g.reviewed()
			g.mustPush(run, sha)
			w := g.begins(run)
			g.exec(undo, run)
			g.refused(what, w, nil)
			g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotRun, Detail: "lease refused"})
			g.pass()
			g.want(run, mergeRemoved)
			if n := g.one(`SELECT count(*)::text FROM merge_bundles`); n != "0" {
				t.Fatal("its commits are kept")
			}
		})
	}
}

// Catch 5 and 6: a moved target costs a branch nothing. A push nobody heard of stops the project until GitHub says.
func TestAnUnclearPushStopsTheProjectUntilGitHubSettlesIt(t *testing.T) {
	t.Parallel()
	for _, arrived := range []bool{true, false} {
		t.Run(fmt.Sprintf("arrived=%v", arrived), func(t *testing.T) {
			t.Parallel()
			g := newMergeRig(t)
			run, sha := g.reviewed()
			next, nextSHA := g.reviewed()
			g.mustPush(run, sha)
			g.mustPush(next, nextSHA)
			w := g.begins(run)
			g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved, Base: w.base, Tip: w.tip})
			if got := g.one(`SELECT tries::text FROM merge_branches WHERE run_id = $1`, run); got != "0" {
				t.Fatalf("a moved target cost it %s tries", got)
			}
			w = g.begins(run)
			g.mustLease(w)
			g.exec(`UPDATE commands SET status = 'failed', finished_at = $2, error = 'the computer restarted' WHERE id = $1`, w.command, g.now)
			g.unread = errors.New("GitHub is away")
			for range 3 {
				g.now = g.now.Add(mergeSettle + time.Minute)
				g.pass()
				g.want(run, mergeMerging)
				g.want(next, mergeWaiting)
			}
			if !strings.Contains(g.detail(run), "not clear") {
				t.Fatalf("the page says %q", g.detail(run))
			}
			if arrived {
				g.history = append([]secretbroker.GitHubCommit{{SHA: w.tip, Parents: []string{w.base, sha}}}, g.history...)
			}
			g.unread = nil
			g.now = g.now.Add(mergeSettle + time.Minute)
			g.pass()
			if arrived {
				g.want(run, mergeLive)
				g.want(next, mergeMerging)
				return
			}
			g.want(next, mergeMerging) // the next goes on, and this one is tried again after it
			if got := g.one(`SELECT count(*)::text FROM repo_merge_trains WHERE state = 'unmerged'`); got != "2" {
				t.Fatalf("%s merges ended without a push", got)
			}
		})
	}
}

// A push that GitHub refuses each time ends with somebody, not in a loop. A project that GitHub does not let us read
// costs no container.
func TestAMergeWithoutAResultIsNotTriedForever(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	run, sha := g.reviewed()
	g.mustPush(run, sha)
	g.unread = errors.New("the App is not installed")
	g.pass()
	g.want(run, mergeWaiting)
	if n := g.one(`SELECT count(*)::text FROM repo_merge_trains`); n != "0" || !strings.Contains(g.detail(run), "not installed") {
		t.Fatalf("%s containers, and it says %q", n, g.detail(run))
	}
	g.unread = nil
	for try := 1; try <= mergeTries; try++ {
		w := g.begins(run)
		g.mustLease(w)
		g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeUncertain, Base: w.base, Tip: w.tip, Detail: "a protected branch"})
		g.want(run, mergeMerging)
		g.now = g.now.Add(mergeSettle + time.Second)
		g.pass()
		if try < mergeTries {
			g.want(run, mergeWaiting)
			g.now = g.now.Add(time.Duration(try)*mergeTryAgain + time.Second)
		}
	}
	g.want(run, mergeStuck)
	if !strings.Contains(g.detail(run), "a protected branch") {
		t.Fatalf("it says %q", g.detail(run))
	}
}

func TestAConflictOrAFailedCheckIsStuckAndSomebodyHears(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	sent := &sentPushes{}
	g.e.Push = sent
	run, sha := g.reviewed()
	next, nextSHA := g.reviewed()
	g.mustPush(run, sha)
	g.mustPush(next, nextSHA)
	// Exhaust agent tries so the conflict immediately becomes stuck and notifies the owner.
	g.exec(`UPDATE merge_branches SET agent_tries = $2 WHERE run_id = $1`, run, mergeAgentTries)
	w := g.begins(run)
	g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeConflict, Items: []runner.ContainerTrainItemResult{{RunID: run, Status: runner.PlanConflict, ConflictFiles: []string{"app.go"}}}})
	g.want(run, mergeStuck)
	if !strings.Contains(g.detail(run), "app.go") || len(*sent) != 1 || !strings.Contains((*sent)[0], "app.go") {
		t.Fatalf("%q, sent %q", g.detail(run), *sent)
	}
	g.pass()
	if len(*sent) != 1 {
		t.Fatalf("told again: %q", *sent)
	}
	g.want(next, mergeMerging) // the others go on
	owner := QueueActor{Account: 1, Username: "owner", SessionID: "s"}
	id := int64(0)
	if err := g.p.QueryRow(t.Context(), `SELECT id FROM merge_branches WHERE run_id = $1`, run).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := g.e.RetryMerge(t.Context(), QueueActor{Account: 1, BotID: "x"}, id); err == nil {
		t.Fatal("a bot put it back")
	}
	if err := g.e.RetryMerge(t.Context(), owner, id); err != nil {
		t.Fatal(err)
	}
	g.want(run, mergeWaiting)
	if err := g.e.RemoveMerge(t.Context(), owner, id, "not wanted"); err != nil {
		t.Fatal(err)
	}
	g.want(run, mergeRemoved)
}

// Catch 8: one switch stops every project, and what is pushed meanwhile waits in line.
func TestOneSwitchStopsAllMerging(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	owner := QueueActor{Account: 1, Username: "owner", SessionID: "s"}
	run, sha := g.reviewed()
	g.mustPush(run, sha)
	if err := g.e.SwitchMerging(t.Context(), QueueActor{Account: 1, BotID: "b"}, false, ""); err == nil {
		t.Fatal("a bot switched it off")
	}
	if err := g.e.SwitchMerging(t.Context(), owner, false, "a bad deploy"); err != nil {
		t.Fatal(err)
	}
	g.pass()
	g.want(run, mergeWaiting)
	late, lateSHA := g.reviewed()
	g.mustPush(late, lateSHA)
	g.want(late, mergeWaiting)
	if err := g.e.SwitchMerging(t.Context(), owner, true, ""); err != nil {
		t.Fatal(err)
	}
	g.pass()
	g.want(run, mergeMerging) // the oldest first, and one at a time
	g.want(late, mergeWaiting)
}

// The switch also holds the land service, which V2 runs from before and changes of the environment file go through: no
// lease while it is off, no push for one that has it, and each keeps its place.
func TestTheSwitchHoldsTheLandServiceUpToThePush(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	owner := QueueActor{Account: 1, Username: "owner", SessionID: "s"}
	flip := func(on bool) {
		t.Helper()
		if err := g.e.SwitchMerging(t.Context(), owner, on, "x"); err != nil {
			t.Fatal(err)
		}
	}
	run, sha := g.reviewed()
	g.exec(`UPDATE workflow_runs SET merge_target = '' WHERE id = $1`, run) // started before
	standing := func() string {
		return g.one(`SELECT q.status || ' lease ' || (q.lease_id IS NOT NULL) || ' ' || q.detail FROM repo_land_requests q WHERE run_id = $1`, run)
	}
	flip(false)
	if _, err := g.handV2Land("worker-a", run, sha, false); err != nil {
		t.Fatal(err)
	}
	g.pass()
	if got := standing(); got != "waiting lease false "+switchedOff {
		t.Fatalf("switched off before the lease: %s", got)
	}
	flip(true)
	g.pass()
	if got := standing(); !strings.HasPrefix(got, "landing lease true") {
		t.Fatalf("switched on: %s", got)
	}
	held := func() bool {
		t.Helper()
		held, err := g.e.LandingHeld(t.Context(), "worker-a", "run-"+run[:8])
		if err != nil {
			t.Fatal(err)
		}
		return held
	}
	if held() {
		t.Fatal("held while it is on")
	}
	flip(false)
	if !held() {
		t.Fatal("a landing under way gets its push login")
	}
	cmd := g.one(`SELECT command_id::text FROM repo_land_requests WHERE run_id = $1`, run)
	var args hostclient.RunContainerLandArgs
	if err := g.p.QueryRow(t.Context(), `SELECT args FROM commands WHERE id = $1`, cmd).Scan(&args); err != nil {
		t.Fatal(err)
	}
	g.exec(`UPDATE commands SET status = 'succeeded', finished_at = $2, result = $3 WHERE id = $1`, cmd, g.now, mustJSON(hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{
		Land: &runner.LandResult{Outcome: runner.LandNotRun, Sha: sha, Protocol: runner.LandProtocol, Detail: "the land token: merging is switched off",
			Receipt: &runner.LandReceipt{RunID: run, Repo: args.Repo, RequestID: args.RequestID, CommandID: cmd, Sha: sha, Attested: args.Attested, Generation: 1, Settled: true}}}}))
	g.pass()
	if got := standing(); got != "waiting lease false "+switchedOff {
		t.Fatalf("switched off before the push: %s", got)
	}
	flip(true)
	g.pass()
	if got := standing(); !strings.HasPrefix(got, "landing lease true") {
		t.Fatalf("on again: %s", got)
	}
}

// A release with a V2 change does not start, or push, while the switch is off. A V1 change's does.
func TestTheSwitchHoldsAV2ChangeInARelease(t *testing.T) {
	t.Parallel()
	r := newContainerTrainRig(t)
	r.checkAndConfirmLand()
	stop := func(on bool) {
		r.exec(`INSERT INTO merge_switch (account_id, stopped, at) VALUES (1, $1, now()) ON CONFLICT (account_id) DO UPDATE SET stopped = $1`, on)
	}
	run := r.queueChange()
	stop(true)
	r.reconcile()
	assigned := func() string {
		return r.one(`SELECT coalesce(train_id::text, '') FROM repo_land_requests WHERE run_id = $1 AND status = 'landing'`, run)
	}
	if got := assigned(); got != "" {
		t.Fatal("a release started")
	}
	stop(false)
	r.reconcile()
	train := assigned()
	cred, err := r.e.MintTrainCredentials(t.Context(), 1, "worker-a", train, "container-1", r.image)
	if err != nil {
		t.Fatal(err)
	}
	stop(true)
	lease, err := r.e.AcquireTrainLease(t.Context(), 1, "worker-a", train, cred.RootToken, runner.TrainLeaseRequest{ContainerID: "container-1", Base: r.base, Tip: strings.Repeat("b", 40), RulesDigest: runner.TrainDigest(r.rules)})
	if err != nil || lease.Acquired || !lease.Waiting {
		t.Fatalf("right before its push: %+v %v", lease, err)
	}
}

// v1Asks has a V1 run ask to push head on base now, and says whether it may.
func (g *mergeRig) v1Asks(id, base, head string) error {
	g.t.Helper()
	g.exec(`UPDATE hosts SET last_seen = $1, capacity_at = $1`, g.now) // the host still answers
	err := pgx.BeginFunc(g.t.Context(), g.p, func(tx pgx.Tx) error {
		r, err := g.e.lockRun(g.t.Context(), tx, 1, id)
		if err != nil {
			return err
		}
		_, err = g.e.reserveWorker(g.t.Context(), tx, g.k, r, runner.LandCheck{Base: base, Head: head, Branch: "main", Tested: true})
		return err
	})
	g.e.noteSharedWait(g.t.Context(), id, err)
	return err
}

// Pushed branches and V1 landings take turns in the order they asked, with and without the older queue's setup.
func TestAPushedBranchHasItsPlaceInTheLine(t *testing.T) {
	t.Parallel()
	for _, releases := range []bool{true, false} {
		t.Run(fmt.Sprintf("releases=%v", releases), func(t *testing.T) {
			t.Parallel()
			g := newMergeRig(t)
			if releases {
				g.exec(`INSERT INTO repo_queue_settings (account_id, repo, mode, file_mode) VALUES (1, $1, 'shadow', 'shadow')`, g.k.repo)
				g.checkAndConfirmLand()
			}
			v1 := func(name string) string {
				return g.one(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, runtime, repo, title, input, status, step, orchestrator_id, created_at, updated_at)
					VALUES (1, $1, 1, 'worker-a', 'paseo', $4, $2, 'x', 'running', 3, 'orch-1', $3, $3) RETURNING id::text`, g.wf, name, g.now, "https://"+g.k.repo)
			}
			run, sha := g.reviewed()
			g.mustPush(run, sha)
			g.now = g.now.Add(time.Minute)
			later := v1("later")
			if err := g.v1Asks(later, g.base, commitID(900)); err == nil || !strings.Contains(err.Error(), "A branch that a run pushed asked to land first") {
				t.Fatalf("a V1 landing before the branch that was pushed earlier: %v", err)
			}
			w := g.begins(run)
			g.now = g.now.Add(8 * time.Minute)
			if err := g.v1Asks(later, g.base, commitID(900)); err == nil || !strings.Contains(err.Error(), "is being merged") {
				t.Fatalf("a V1 landing while the merge is checked: %v", err)
			}
			next, nextSHA := g.reviewed()
			g.mustPush(next, nextSHA) // after the V1 run asked
			g.pushed(w, g.mustLease(w))
			g.want(run, mergeLive)
			g.pass()
			g.want(next, mergeWaiting) // the V1 run's turn
			if err := g.v1Asks(later, w.tip, commitID(901)); err != nil {
				t.Fatalf("the V1 run in its turn: %v", err)
			}
			g.exec(`UPDATE repo_land_leases SET released_at = $1 WHERE released_at IS NULL`, g.now)
			g.exec(`INSERT INTO workflow_run_events (account_id, run_id, step, kind, at, text) VALUES (1, $1, 3, 'landed', $2, 'x')`, later, g.now)
			g.pass()
			g.want(next, mergeMerging)
			// A merge that takes too long does not keep the others out for good.
			slow := v1("after a slow one")
			g.now = g.now.Add(releaseHoldLimit + time.Minute)
			if err := g.v1Asks(slow, w.tip, commitID(902)); err != nil {
				t.Fatalf("past the limit: %v", err)
			}
		})
	}
}

// What pushes to the target by itself is in no line. A branch that it keeps out shows that, and somebody hears, once.
func TestATargetThatKeepsMovingIsSaid(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	sent := &sentPushes{}
	g.e.Push = sent
	run, sha := g.reviewed()
	g.mustPush(run, sha)
	for i := range mergeMoves + 2 {
		w := g.begins(run)
		g.now = g.now.Add(8 * time.Minute)
		g.history = append([]secretbroker.GitHubCommit{{SHA: commitID(900 + i), Parents: []string{w.base}, Title: "direct"}}, g.history...)
		g.refused("a target that moved", w, nil)
		g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved, Base: w.base, Tip: w.tip})
	}
	if got := g.one(`SELECT moves || ' ' || tries || ' ' || told FROM merge_branches WHERE run_id = $1`, run); got != fmt.Sprintf("%d 0 moving", mergeMoves+2) {
		t.Fatalf("moves, tries, told: %s", got)
	}
	said := 0
	for _, s := range *sent {
		if strings.Contains(s, "keeps missing its turn") {
			said++
		}
	}
	if said != 1 {
		t.Fatalf("sent %q", *sent)
	}
	w := g.begins(run)
	g.pushed(w, g.mustLease(w))
	g.want(run, mergeLive)
}

// Catch 7, and a V1 job that pushes straight to main: its commit shows as one without a merge record. To the queue its
// target moved, and it goes on.
func TestAPushThatGotRoundTheQueueShowsAndStopsNothing(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	sent := &sentPushes{}
	g.e.Push = sent
	run, sha := g.reviewed()
	g.mustPush(run, sha)
	g.pass() // the line on the target begins here
	w := g.begins(run)
	direct := commitID(4242)
	g.history = append([]secretbroker.GitHubCommit{{SHA: direct, Parents: []string{g.base}, Title: "Scheduled update"}}, g.history...)
	if got, err := g.lease(w, nil); err != nil || got.Acquired || !strings.Contains(got.RefusedReason, "base moved") {
		t.Fatalf("a target that a direct push moved: %+v %v", got, err)
	}
	g.reports(w, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeBaseMoved, Base: w.base, Tip: w.tip})
	w = g.begins(run)
	if w.base != direct {
		t.Fatalf("merged on %s", w.base)
	}
	g.pushed(w, g.mustLease(w))
	g.want(run, mergeLive)
	g.now = g.now.Add(mergeReadEvery + time.Minute)
	g.pass()
	if got := g.one(`SELECT string_agg(sha || ' ' || title, ',') FROM merge_strays`); got != direct+" Scheduled update" {
		t.Fatalf("without a record: %s", got)
	}
	if n := g.one(`SELECT count(*)::text FROM merge_switch`); n != "0" {
		t.Fatal("it switched merging off")
	}
	if len(*sent) != 2 || !strings.Contains((*sent)[0]+(*sent)[1], "got round the queue") { // and that the branch is live
		t.Fatalf("sent %q", *sent)
	}
	g.history = append([]secretbroker.GitHubCommit{{SHA: commitID(4243), Parents: []string{w.tip}, Title: "Another"}}, g.history...)
	g.now = g.now.Add(mergeReadEvery + time.Minute)
	g.pass()
	if n := g.one(`SELECT count(*)::text FROM merge_strays`); n != "2" || len(*sent) != 2 {
		t.Fatalf("%s without a record, sent %q: the owner hears once", n, *sent)
	}
}

// Matching runs in the same loop as every landing, so a GitHub that does not answer holds it for a moment only.
func TestMatchingWaitsForGitHubOnlyAMoment(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	run, sha := g.reviewed()
	g.mustPush(run, sha)
	g.pass()
	reads := 0
	g.e.ReadBranch = func(ctx context.Context, _ int64, _, _ string) (secretbroker.GitHubRepoCheck, error) {
		reads++
		if at, ok := ctx.Deadline(); !ok || time.Until(at) > matchReadWithin {
			t.Errorf("read %d may take until %v (%v)", reads, at, ok)
		}
		return secretbroker.GitHubRepoCheck{}, context.DeadlineExceeded
	}
	g.now = g.now.Add(mergeReadEvery + time.Minute)
	if err := g.e.matchTargets(t.Context()); err != nil || reads != 1 {
		t.Fatalf("%d reads, %v", reads, err)
	}
	if got := g.one(`SELECT problem FROM merge_targets`); !strings.Contains(got, "could not be read") {
		t.Fatalf("the page does not hear it: %q", got)
	}
}

// Every original run has its own row with its times, also when one branch carried several.
func TestTheTimesOfEachOriginalRun(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	one, oneSHA := g.reviewed()
	two, twoSHA := g.reviewed()
	both, bothSHA := g.reviewed() // what an agent pushed for the two
	for run, sha := range map[string]string{one: oneSHA, two: twoSHA, both: bothSHA} {
		g.mustPush(run, sha)
	}
	g.exec(`UPDATE merge_branches SET state = 'agent', carried_by = (SELECT id FROM merge_branches WHERE run_id = $1) WHERE run_id IN ($2, $3)`, both, one, two)
	w := g.begins(both)
	lease, err := g.lease(w, func(r *runner.TrainLeaseRequest) {
		r.Deploy = &runner.DeployConfig{VersionURL: runner.SelfDeployURL, Timeout: 30 * time.Minute}
	})
	if err != nil || !lease.Acquired {
		t.Fatalf("%+v %v", lease, err)
	}
	mergedAt := g.now
	g.pushed(w, lease.LeaseID)
	g.want(one, mergeMerged)
	g.now = g.now.Add(10 * time.Minute)
	g.e.Version = w.tip // the server's next version has it
	g.exec(`UPDATE hosts SET client_version = $1`, w.tip)
	g.pass()
	rows, err := g.p.Query(t.Context(), MergeTimesSQL)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var run, repo, target, commit string
		var pushed, merged time.Time
		var live *time.Time
		if err := rows.Scan(&run, &repo, &target, &pushed, &merged, &commit, &live); err != nil {
			t.Fatal(err)
		}
		if commit != w.tip || !merged.Equal(mergedAt) || live == nil || !live.Equal(g.now) {
			t.Fatalf("run %s: merged %v as %s, live %v", run, merged, commit, live)
		}
		seen[run] = true
	}
	if len(seen) != 2 || !seen[one] || !seen[two] {
		t.Fatalf("times of %v, want the two original runs alone", seen)
	}
	if n := g.one(`SELECT count(*)::text FROM repo_deploy_verifications WHERE status = 'verified'`); n != "3" {
		t.Fatalf("%s runs are seen live", n)
	}
}

// A run that waits for another starts once that run's branch has merged.
func TestADependentRunWaitsForTheMerge(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	run, sha := g.reviewed()
	waits, _ := g.reviewed()
	g.exec(`INSERT INTO workflow_run_dependencies (account_id, run_id, depends_on_run_id, condition, created_at) VALUES (1, $1, $2, 'on_success', $3)`, waits, run, g.now)
	state := func() string {
		return g.one(`SELECT state FROM workflow_run_dependency_status WHERE run_id = $1`, waits)
	}
	g.mustPush(run, sha)
	g.ends(run)
	if got := state(); got != "waiting" {
		t.Fatalf("after the push: %s", got)
	}
	w := g.begins(run)
	g.pushed(w, g.mustLease(w))
	if got := state(); got != "satisfied" {
		t.Fatalf("after the merge: %s", got)
	}
}

// A deploy that a container has to look at is looked at beside the line, and whoever asked hears why it is not live.
func TestTheDeployIsLookedAtWithoutTheRun(t *testing.T) {
	t.Parallel()
	g := newMergeRig(t)
	sent := &sentPushes{}
	g.e.Push = sent
	run, sha := g.reviewed()
	next, nextSHA := g.reviewed()
	g.mustPush(run, sha)
	g.mustPush(next, nextSHA)
	g.ends(run)
	w := g.begins(run)
	lease, err := g.lease(w, func(r *runner.TrainLeaseRequest) {
		r.Deploy = &runner.DeployConfig{VersionURL: "https://app.example.com/version", Timeout: 10 * time.Minute}
	})
	if err != nil || !lease.Acquired {
		t.Fatalf("%+v %v", lease, err)
	}
	g.pushed(w, lease.LeaseID)
	g.pass()
	g.want(run, mergeMerged)
	g.want(next, mergeMerging) // nobody waits for a deploy
	look := w
	look.command = g.one(`SELECT command_id::text FROM repo_merge_trains WHERE state = 'merging' AND release_phase = 'watching'`)
	if got := g.one(`SELECT args->'merge'->>'sha' FROM commands WHERE id = $1`, look.command); got != w.tip {
		t.Fatalf("it looks for %s", got)
	}
	g.reports(look, runner.ContainerTrainResult{Outcome: runner.TrainOutcomeNotLive, Detail: "the site never reported it"})
	g.want(run, mergeMerged)
	if len(*sent) != 1 || !strings.Contains((*sent)[0], "never reported") {
		t.Fatalf("sent %q", *sent)
	}
	g.pass()
	if n := g.one(`SELECT count(*)::text FROM repo_merge_trains WHERE merge_branch_id = (SELECT id FROM merge_branches WHERE run_id = $1) AND release_phase = 'watching'`, run); n != "0" {
		t.Fatal("it looks again after an answer")
	}
}

type sentPushes []string

func (s *sentPushes) SendAccount(_ context.Context, _ int64, m webpush.Message) (sent, expired int, err error) {
	*s = append(*s, m.Title+": "+m.Body)
	return 1, 0, nil
}

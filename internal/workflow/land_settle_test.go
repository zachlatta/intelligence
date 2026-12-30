package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// heldRig is a container run whose land has the lease of a repository that lands through its queue.
type heldRig struct {
	*lineRig
	run, sha, lease, command string
	request                  int64
	tip                      string          // where the branch is
	has                      map[string]bool // what the branch has beside its tip
	unread                   bool
	reads                    int
}

func newHeldRig(t *testing.T) *heldRig {
	t.Helper()
	g := &heldRig{lineRig: newLineRig(t), has: map[string]bool{}}
	g.tip = g.base
	g.run, g.sha, _, _ = g.addV2Run("worker-a", nil, "")
	g.lease = g.one(`INSERT INTO repo_land_leases(account_id,repo,run_id,release_lane,acquired_at,expires_at) VALUES(1,$1,$2,'app-lane',$3,$4) RETURNING id::text`,
		g.k.repo, g.run, g.now, g.now.Add(landTTL))
	args, _ := json.Marshal(hostclient.RunContainerLandArgs{RunID: g.run, Sha: g.sha, RequestID: 1, Repo: "https://" + g.k.repo})
	g.command = g.one(`INSERT INTO commands(host,kind,args,status,attempts,created_at,sent_at,expires_at) VALUES('worker-a',$1,$2,'running',2,$3,$3,$4) RETURNING id::text`,
		hostclient.RunContainerLandKind, args, g.now, g.now.Add(landTTL))
	if err := g.p.QueryRow(t.Context(), `INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,status,lease_id,command_id,requested_at,started_at)
		VALUES(1,$1,$2,2,$3,'landing',$4,$5,$6,$6) RETURNING id`, g.run, g.k.repo, g.sha, g.lease, g.command, g.now).Scan(&g.request); err != nil {
		t.Fatal(err)
	}
	g.e.Delivery.Tip = func(_ context.Context, repo, branch, commit string) (BranchTip, error) {
		g.reads++
		if repo != g.k.repo || (branch != "" && branch != "main") {
			t.Errorf("read %s of %s", branch, repo)
		}
		if g.unread {
			return BranchTip{}, errors.New("no answer")
		}
		return BranchTip{Branch: "main", Tip: g.tip, Contains: commit == g.tip || g.has[commit]}, nil
	}
	return g
}

// answer has the host answer the land with l, bound to it.
func (g *heldRig) answer(l runner.LandResult, settled bool) {
	g.t.Helper()
	l.Sha, l.Protocol = g.sha, runner.LandProtocol
	l.Receipt = &runner.LandReceipt{RequestID: g.request, CommandID: g.command, RunID: g.run, Repo: "https://" + g.k.repo, Branch: l.Branch, Sha: g.sha, Settled: settled}
	b, _ := json.Marshal(hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Land: &l}})
	if err := g.e.reg.UpdateCommand(g.t.Context(), "worker-a", hostclient.CommandUpdate{ID: g.command, Status: hostclient.CommandSucceeded, Result: b}, g.now); err != nil {
		g.t.Fatal(err)
	}
	if err := g.e.CommandUpdated(g.t.Context(), g.command); err != nil {
		g.t.Fatal(err)
	}
}

// token gives the run a token it can push with, from at until ends.
func (g *heldRig) token(at, ends time.Time) {
	g.t.Helper()
	g.exec(`WITH c AS (INSERT INTO run_credentials(account_id,run_id,host,container_id,generation,token_hash,created_at,hard_expires_at) VALUES(1,$1,'worker-a','c',1,decode(repeat('ab',32),'hex'),$2,$2::timestamptz+interval '1 day') RETURNING id)
		INSERT INTO derived_credentials(account_id,run_credential_id,kind,host,token_hash,delivery,routes,minted_at,expires_at)
		SELECT 1,id,'gateway','worker-a',decode(repeat('cd',32),'hex'),'exec_env','{git,land}',$2,$3 FROM c`, g.run, at, ends)
}

func (g *heldRig) settle() {
	g.t.Helper()
	if err := g.e.SettleUncertainLands(g.t.Context()); err != nil {
		g.t.Fatal(err)
	}
}

func (g *heldRig) want(status string, held bool) {
	g.t.Helper()
	if got := g.one("SELECT status FROM repo_land_requests WHERE id=$1", g.request); got != status {
		g.t.Errorf("the land is %s, want %s: %s", got, status, g.one("SELECT detail FROM repo_land_requests WHERE id=$1", g.request))
	}
	if got := g.one("SELECT (released_at IS NULL)::text FROM repo_land_leases WHERE id=$1", g.lease) == "true"; got != held {
		g.t.Errorf("its lease is held: %v, want %v", got, held)
	}
}

func uncertainPush(candidate string) runner.LandResult {
	l := runner.LandResult{Outcome: runner.LandUncertain, Attempts: 1, Detail: "git reported no outcome"}
	if candidate != "" {
		l.Base, l.Candidate, l.Branch = strings.Repeat("d", 40), candidate, "main"
	}
	return l
}

// A land that was delivered twice and pushed nothing ends as failed and frees its lease at once, when the
// host vouches for every delivery. Without that word it stays uncertain and held, with releases on.
func TestLandDeliveredTwice(t *testing.T) {
	t.Parallel()
	notRun := runner.LandResult{Outcome: runner.LandNotRun, Detail: "the land token: server answered 502"}
	for name, tc := range map[string]struct {
		l       runner.LandResult
		settled bool
		status  string
		held    bool
	}{
		"nothing ran, and the host vouches for it": {notRun, true, landFailed, false},
		"nothing ran, as an older host says":       {notRun, false, landUncertain, true},
		"refused by the remote itself": {runner.LandResult{Outcome: runner.LandPushFailed, Attempts: 1,
			Detail: "the remote refused the push, so nothing was pushed: !\tx:refs/heads/main\t[remote rejected] (hook declined)"}, true, landFailed, false},
		"the remote gave no word on the branch": {runner.LandResult{Outcome: runner.LandPushFailed, Attempts: 1,
			Detail: "the remote refused the push, so nothing was pushed: !\tx:refs/heads/main\t[remote failure] (remote failed to report status)"}, true, landUncertain, true},
		"the remote gave a reason that proves nothing": {runner.LandResult{Outcome: runner.LandPushFailed, Attempts: 1,
			Detail: "the remote refused the push, so nothing was pushed: !\tx:refs/heads/main\t[remote rejected] (reference already exists)"}, true, landUncertain, true},
		"the push gave no clear answer": {uncertainPush(strings.Repeat("e", 40)), true, landUncertain, true},
		"the first delivery is unknown": {runner.LandResult{Outcome: runner.LandUncertain, InFlight: true, Detail: "no receipt of it"}, true, landUncertain, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newHeldRig(t)
			g.answer(tc.l, tc.settled)
			g.want(tc.status, tc.held)
		})
	}
}

// An uncertain land settles both ways from the branch, and only once nothing can push for it.
func TestUncertainLandSettlesFromTheBranch(t *testing.T) {
	t.Parallel()
	const (
		rebased = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		moved   = "ffffffffffffffffffffffffffffffffffffffff"
	)
	ended := func(g *heldRig) {
		g.token(g.now, g.now.Add(time.Minute))
		g.now = g.now.Add(time.Minute + landPushOver)
	}
	for name, tc := range map[string]struct {
		candidate string
		inFlight  bool // the host's push may still run
		unsettled bool // the host does not vouch for its receipt
		set       func(*heldRig)
		status    string
		landed    string // "sha" for the run's own commit
	}{
		"the branch has the rebased commit": {candidate: rebased, set: func(g *heldRig) { ended(g); g.tip, g.has[rebased] = moved, true }, status: landLanded, landed: rebased},
		"the branch has the commit itself":  {set: func(g *heldRig) { ended(g); g.tip, g.has[g.sha] = moved, true }, status: landLanded, landed: "sha"},
		"the branch has neither":            {candidate: rebased, set: func(g *heldRig) { ended(g); g.tip = moved }, status: landFailed},
		"no token was ever there to push":   {set: func(g *heldRig) { g.tip = moved }, status: landFailed},
		"the branch did not move": {set: func(g *heldRig) {
			g.exec(`INSERT INTO repo_land_leases(account_id,repo,worker_run_id,worker_base,worker_head,release_lane,acquired_at,expires_at,released_at)
				VALUES(1,$1,$2,$3,$4,'app-lane',$5,$5::timestamptz+interval '1 hour',$5)`, g.k.repo, g.run, strings.Repeat("c", 40), g.tip, g.now.Add(-time.Minute))
			ended(g)
		}, status: landFailed},
		"the branch moved, and nobody knows what was pushed": {set: func(g *heldRig) { ended(g); g.tip = moved }, status: landUncertain},
		"it is known from after the lease only": {set: func(g *heldRig) {
			ended(g)
			g.tip = moved
			g.exec(`INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,landed_sha,status,requested_at,finished_at) VALUES(1,$1,$2,1,$3,$4,'landed',$5,$5)`,
				g.run, g.k.repo, g.sha, moved, g.now)
		}, status: landUncertain},
		"its token still lives":        {candidate: rebased, set: func(g *heldRig) { g.token(g.now, g.now.Add(time.Hour)) }, status: landUncertain},
		"its token ended a moment ago": {candidate: rebased, set: func(g *heldRig) { ended(g); g.now = g.now.Add(-time.Second) }, status: landUncertain},
		"its token has no end":         {candidate: rebased, set: func(g *heldRig) { ended(g); g.exec("UPDATE derived_credentials SET expires_at=NULL") }, status: landUncertain},
		"its push may still run":       {candidate: rebased, inFlight: true, unsettled: true, set: ended, status: landUncertain},
		"the host does not vouch":      {candidate: rebased, unsettled: true, set: ended, status: landUncertain},
		"the branch cannot be read":    {candidate: rebased, set: func(g *heldRig) { ended(g); g.unread = true }, status: landUncertain},
		"the command is not over": {candidate: rebased, set: func(g *heldRig) {
			ended(g)
			g.exec("UPDATE commands SET status='running',finished_at=NULL WHERE id=$1", g.command)
		}, status: landUncertain},
		"its run ended, the branch not": {candidate: rebased, set: func(g *heldRig) { ended(g); g.exec("UPDATE workflow_runs SET status='canceled',finished_at=now()") }, status: landFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newHeldRig(t)
			l := uncertainPush(tc.candidate)
			l.InFlight = tc.inFlight
			g.answer(l, !tc.unsettled)
			g.want(landUncertain, true)
			tc.set(g)
			g.settle()
			g.want(tc.status, tc.status == landUncertain)
			if tc.status == landUncertain {
				return
			}
			want := strings.Replace(tc.landed, "sha", g.sha, 1)
			if got := g.one("SELECT landed_sha FROM repo_land_requests WHERE id=$1", g.request); got != want {
				t.Errorf("landed %q, want %q", got, want)
			}
			if got := g.one("SELECT coalesce(pushed::text,'unknown') FROM repo_land_requests WHERE id=$1", g.request); got != map[string]string{landLanded: "unknown", landFailed: "false"}[tc.status] {
				t.Errorf("pushed is %s", got)
			}
			// Another server, or the next pass, finds nothing to do.
			g.settle()
			if n := g.one("SELECT count(*)::text FROM audit_events WHERE action='merge_queue.land_settled'"); n != "1" {
				t.Errorf("settled %s times", n)
			}
		})
	}
}

// A run that asked to land again while its first land was unknown gets the lease as that settles, and is
// not told of the first one again.
func TestSettledLandLetsItsOwnRetryGo(t *testing.T) {
	t.Parallel()
	g := newHeldRig(t)
	g.answer(uncertainPush(""), true)
	g.exec(`INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,status,requested_at) VALUES(1,$1,$2,2,$3,'waiting',$4)`, g.run, g.k.repo, g.sha, g.now)
	told := g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='message'", g.run)
	if err := g.e.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT status FROM repo_land_requests ORDER BY id DESC LIMIT 1"); got != landWaiting {
		t.Fatalf("the retry is %s beside an unknown land", got)
	}
	g.settle()
	if err := g.e.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.want(landFailed, false)
	if got := g.one("SELECT status FROM repo_land_requests ORDER BY id DESC LIMIT 1"); got != landLanding {
		t.Errorf("the retry is %s", got)
	}
	if got := g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='message'", g.run); got != told {
		t.Errorf("the run was told again: %s messages, had %s", got, told)
	}
}

// One server leads at a time, but the work of one that stops may outlive its lead for a moment: two that
// settle the same land at once do it once.
func TestTwoServersSettleALandOnce(t *testing.T) {
	t.Parallel()
	g := newHeldRig(t)
	g.answer(uncertainPush(""), true)
	other := NewEngine(g.p, g.e.Now)
	var both sync.WaitGroup
	both.Add(2)
	read := func(context.Context, string, string, string) (BranchTip, error) {
		both.Done()
		both.Wait() // each has read the branch before either settles
		return BranchTip{Branch: "main", Tip: g.tip}, nil
	}
	g.e.Delivery.Tip, other.Delivery.Tip = read, read
	errs := make(chan error, 2)
	for _, e := range []*Engine{g.e, other} {
		go func() { errs <- e.SettleUncertainLands(t.Context()) }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	g.want(landFailed, false)
	if n := g.one("SELECT count(*)::text FROM audit_events WHERE action='merge_queue.land_settled'"); n != "1" {
		t.Errorf("settled %s times", n)
	}
}

// As an unknown land settles, or one ends that pushed nothing on any delivery, the branch goes to whoever
// asked first in the line, at once. Nobody lost a turn while the land had the branch, however long that was.
func TestTheLineGoesOnAfterAHeldLand(t *testing.T) {
	t.Parallel()
	for how, end := range map[string]func(*heldRig){
		"settled": func(g *heldRig) { g.settle() },
		"pushed nothing": func(g *heldRig) {
			g.answer(runner.LandResult{Outcome: runner.LandNotRun, Detail: "the server was away"}, true)
		},
	} {
		for _, first := range []string{"landing", "release", "worktree"} {
			t.Run(how+"/"+first, func(t *testing.T) {
				t.Parallel()
				g := newHeldRig(t)
				if how == "settled" {
					g.answer(uncertainPush(""), true)
				}
				g.wait(time.Minute)
				var landing, change, worktree string
				switch first {
				case "landing":
					landing = g.askV2()
					g.wait(time.Second)
					change = g.queueChange()
				case "release":
					change = g.queueChange()
					g.wait(time.Second)
					landing = g.askV2()
				case "worktree":
					worktree = g.addV1()
					g.waits(worktree)
				}
				g.wait(time.Hour)
				g.reconcile()
				if landing != "" && (g.status(landing) != landWaiting || g.train(change) != "") {
					t.Fatalf("beside a held branch the landing is %s and the release %q", g.status(landing), g.train(change))
				}
				if worktree != "" {
					g.waits(worktree)
				}
				end(g)
				g.want(landFailed, false)
				switch first {
				case "landing":
					if g.status(landing) != landLanding || g.train(change) != "" {
						t.Errorf("the landing is %s, the release %q", g.status(landing), g.train(change))
					}
				case "release":
					if g.train(change) == "" || g.status(landing) != landWaiting {
						t.Errorf("the release is %q, the landing %s", g.train(change), g.status(landing))
					}
				case "worktree":
					if err := g.e.ReconcileLand(t.Context()); err != nil { // the same pass of the watchdog
						t.Fatal(err)
					}
					if n := g.called(worktree); n != "1" {
						t.Errorf("the worktree's run was called %s times", n)
					}
					g.goes(worktree)
				}
			})
		}
	}
}

// A reading that proved nothing, or failed, is not repeated every minute.
func TestUncertainLandIsNotReadEveryMinute(t *testing.T) {
	t.Parallel()
	g := newHeldRig(t)
	g.answer(uncertainPush(""), true)
	g.unread = true
	g.settle()
	g.now = g.now.Add(time.Minute)
	g.settle()
	if g.reads != 1 {
		t.Fatalf("%d readings in a minute", g.reads)
	}
	g.unread, g.now = false, g.now.Add(landLookRetry)
	g.settle()
	g.want(landFailed, false)
}

// Where releases run in containers no release host reads the branch: the owner clears a single run's
// unknown land by what the server reads. Nobody else does, and not while something may still push.
func TestOwnerClearsAHeldLand(t *testing.T) {
	t.Parallel()
	g := newHeldRig(t)
	g.answer(uncertainPush(""), false)
	g.token(g.now, g.now.Add(time.Minute))
	ctx, owner := t.Context(), releaseOwner()
	c := QueueSettingsChange{Repo: g.k.repo, ResolveLease: g.lease, ObservedTip: g.tip, SendersDrained: true, Resolution: "looked at the branch"}
	refused := func(what string, a QueueActor, c QueueSettingsChange, says string) {
		t.Helper()
		if err := g.e.SetQueue(ctx, a, c); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v", what, err)
		}
		g.want(landUncertain, true)
	}
	refused("the push may come", owner, c, "may still be accepted")
	g.now = g.now.Add(time.Minute + landPushOver)
	refused("the queue runs", owner, c, "Stop the queue")
	if err := g.e.StopQueue(ctx, owner, g.k.repo, true, "review"); err != nil {
		t.Fatal(err)
	}
	next := g.askV2()
	refused("a bot", QueueActor{Account: 1, BotID: "helper"}, c, "only the owner")
	refused("no browser session", QueueActor{Account: 1, Username: "owner"}, c, "Only the queue owner")
	refused("another account", QueueActor{Account: 2, Username: "other", SessionID: "s"}, c, "")
	other := c
	other.ObservedTip = strings.Repeat("9", 40)
	refused("another tip", owner, other, "moved to")
	g.unread = true
	refused("a branch that cannot be read", owner, c, "could not be read")
	g.unread = false
	g.exec("UPDATE commands SET status='running',finished_at=NULL WHERE id=$1", g.command)
	refused("a land that runs", owner, c, "unknown result")
	g.exec("UPDATE commands SET status='succeeded',finished_at=now() WHERE id=$1", g.command)
	if err := g.e.SetQueue(ctx, owner, c); err != nil {
		t.Fatal(err)
	}
	g.want(landUncertain, false)
	if got := g.status(next); got != landLanding {
		t.Errorf("the next landing is %s", got)
	}
	if n := g.one("SELECT count(*)::text FROM audit_events WHERE action='merge_queue.resolve_lease' AND result='done'"); n != "1" {
		t.Errorf("%s records", n)
	}
	if err := g.e.SetQueue(ctx, owner, c); err == nil {
		t.Error("cleared twice")
	}
}

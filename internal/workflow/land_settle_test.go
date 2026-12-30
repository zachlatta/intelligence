package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	branches                 []string // what was read
}

func newHeldRig(t *testing.T) *heldRig {
	t.Helper()
	g := &heldRig{lineRig: newLineRig(t), has: map[string]bool{}}
	g.tip = g.base
	g.run, g.sha, _, _ = g.addV2Run("worker-a", nil, "")
	g.lease = g.one(`INSERT INTO repo_land_leases(account_id,repo,run_id,release_lane,acquired_at,expires_at) VALUES(1,$1,$2,'app-lane',$3,$4) RETURNING id::text`,
		g.k.repo, g.run, g.now, g.now.Add(landTTL))
	gen := 3
	args, _ := json.Marshal(hostclient.RunContainerLandArgs{RunID: g.run, Sha: g.sha, RequestID: 1, Repo: "https://" + g.k.repo, Generation: &gen})
	g.command = g.one(`INSERT INTO commands(host,kind,args,status,attempts,created_at,sent_at,expires_at) VALUES('worker-a',$1,$2,'running',2,$3,$3,$4) RETURNING id::text`,
		hostclient.RunContainerLandKind, args, g.now, g.now.Add(landTTL))
	if err := g.p.QueryRow(t.Context(), `INSERT INTO repo_land_requests(account_id,run_id,repo,step,sha,status,lease_id,command_id,requested_at,started_at)
		VALUES(1,$1,$2,2,$3,'landing',$4,$5,$6,$6) RETURNING id`, g.run, g.k.repo, g.sha, g.lease, g.command, g.now).Scan(&g.request); err != nil {
		t.Fatal(err)
	}
	g.e.Delivery.Tip = func(_ context.Context, repo, branch, commit string) (BranchTip, error) {
		g.reads++
		g.branches = append(g.branches, branch)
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
	g.answerBent(l, settled, nil)
}

// answerBent is answer with something of the bound result changed by bend.
func (g *heldRig) answerBent(l runner.LandResult, settled bool, bend func(*runner.LandResult)) {
	g.t.Helper()
	g.answerAs(hostclient.CommandSucceeded, l, settled, bend)
}

// answerAs is answerBent of a command that ended as status.
func (g *heldRig) answerAs(status string, l runner.LandResult, settled bool, bend func(*runner.LandResult)) {
	g.t.Helper()
	l.Sha, l.Protocol = g.sha, runner.LandProtocol
	l.Receipt = &runner.LandReceipt{RequestID: g.request, CommandID: g.command, RunID: g.run, Generation: 3, Repo: "https://" + g.k.repo, Branch: l.Branch, Sha: g.sha, Settled: settled}
	if bend != nil {
		bend(&l)
	}
	b, _ := json.Marshal(hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Land: &l}})
	if err := g.e.reg.UpdateCommand(g.t.Context(), "worker-a", hostclient.CommandUpdate{ID: g.command, Status: status, Result: b}, g.now); err != nil {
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
		"refused by the remote itself": {runner.LandResult{Outcome: runner.LandPushFailed, Attempts: 1, Refused: "[remote rejected] (hook declined)",
			Detail: "the remote refused the push"}, true, landFailed, false},
		"the branch moved before every push": {runner.LandResult{Outcome: runner.LandPushFailed, Attempts: 5, Refused: "moved",
			Detail: "main moved before each of 5 pushes"}, true, landFailed, false},
		"refused, as a host says that read no branch": {runner.LandResult{Outcome: runner.LandPushFailed, Attempts: 1,
			Detail: "the remote refused the push, so nothing was pushed: !\tx:refs/heads/main\t[remote rejected] (hook declined)"}, true, landUncertain, true},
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

// A host that does not settle its answers went to another try without reading the branch: after one, it cannot
// say that nothing was pushed. A first try's answer stands, and so does a landed commit.
func TestOlderHostAnswersOnlyForItsFirstTry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tries   int
		settled bool
		status  string
	}{{1, false, runner.LandConflict}, {2, false, landUncertain}, {2, true, runner.LandConflict}} {
		t.Run(fmt.Sprintf("%d/%v", tc.tries, tc.settled), func(t *testing.T) {
			t.Parallel()
			g := newHeldRig(t)
			g.answer(runner.LandResult{Outcome: runner.LandConflict, Attempts: tc.tries, Conflict: "a.txt"}, tc.settled)
			g.want(tc.status, tc.status == landUncertain)
		})
	}
	g := newHeldRig(t)
	d, e := strings.Repeat("d", 40), strings.Repeat("e", 40)
	g.answer(runner.LandResult{Outcome: runner.LandLanded, Attempts: 2, Base: d, Landed: e, Range: d + ".." + e, Pushed: true, Branch: "main",
		RecheckSkipped: "it declares none"}, false)
	g.want(landLanded, false)
}

// Not run is no exception: an older host said so with no count, also when its time ran out before another try.
// Only a counted first try, or an answer that the host settles, proves that no try pushed.
func TestNotRunNeedsAKnownFirstTry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tries, deliveries int
		replayed, settled bool
		status            string
	}{
		{0, 1, false, false, landUncertain},
		{0, 2, true, false, landUncertain},
		{2, 1, false, false, landUncertain},
		{2, 2, true, false, landUncertain},
		{1, 2, false, false, landUncertain}, // another delivery may have pushed
		{1, 1, false, false, landFailed},
		{1, 2, true, false, landFailed},
		{0, 1, false, true, landFailed},
		{0, 2, false, true, landFailed},
		{0, 2, true, true, landFailed},
		{3, 2, true, true, landFailed},
	} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			t.Parallel()
			g := newHeldRig(t)
			g.exec("UPDATE commands SET attempts=$1", tc.deliveries)
			g.answerBent(runner.LandResult{Outcome: runner.LandNotRun, Attempts: tc.tries, Detail: "the land ran out of time before its next try"}, tc.settled,
				func(l *runner.LandResult) { l.Receipt.Replayed = tc.replayed })
			g.want(tc.status, tc.status == landUncertain)
		})
	}
}

// What a command that failed or expired left behind is no evidence, as for the land itself (finishLand): only a
// succeeded one's answer settles. The owner can clear any of them.
func TestOnlyASucceededCommandsAnswerSettles(t *testing.T) {
	t.Parallel()
	candidate := strings.Repeat("e", 40)
	for _, status := range []string{hostclient.CommandSucceeded, hostclient.CommandFailed, hostclient.CommandExpired} {
		for _, there := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/there=%v", status, there), func(t *testing.T) {
				t.Parallel()
				g := newHeldRig(t)
				g.answerAs(hostclient.CommandSucceeded, uncertainPush(candidate), true, nil)
				g.exec("UPDATE commands SET status=$1", status)
				if there {
					g.tip = candidate
				}
				g.settle()
				if status == hostclient.CommandSucceeded {
					g.want(map[bool]string{true: landLanded, false: landFailed}[there], false)
					return
				}
				g.want(landUncertain, true)
				if g.reads != 0 {
					t.Errorf("read %q", g.branches)
				}
				if err := g.e.StopQueue(t.Context(), releaseOwner(), g.k.repo, true, "review"); err != nil {
					t.Fatal(err)
				}
				c := QueueSettingsChange{Repo: g.k.repo, ResolveLease: g.lease, ObservedTip: g.tip, SendersDrained: true, Resolution: "looked at the branch"}
				if err := g.e.SetQueue(t.Context(), releaseOwner(), c); err != nil {
					t.Fatal(err)
				}
				g.want(landUncertain, false)
			})
		}
	}
	g := newHeldRig(t)
	g.answerAs(hostclient.CommandFailed, uncertainPush(candidate), true, nil)
	g.tip = candidate
	g.settle()
	g.want(landUncertain, true)
}

// A branch may move between the readings for the two commits. That it has one is so at the tip it was seen at; that
// it has neither takes one tip for both, and waits for the next look otherwise.
func TestSettlingIsOfOneTip(t *testing.T) {
	t.Parallel()
	candidate, first, second := strings.Repeat("e", 40), strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name   string
		second BranchTip
		status string
	}{
		{"moved, with the candidate", BranchTip{"main", second, true}, landLanded},
		{"moved, without it", BranchTip{"main", second, false}, landUncertain},
		{"another branch, with it", BranchTip{"stable", first, true}, landUncertain},
		{"no tip", BranchTip{"main", "", true}, landUncertain},
		{"one tip, with it", BranchTip{"main", first, true}, landLanded},
		{"one tip, without it", BranchTip{"main", first, false}, landFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newHeldRig(t)
			g.answer(uncertainPush(candidate), true)
			g.e.Delivery.Tip = func(_ context.Context, _, _, commit string) (BranchTip, error) {
				if commit == g.sha {
					return BranchTip{Branch: "main", Tip: first}, nil
				}
				return tc.second, nil
			}
			g.settle()
			g.want(tc.status, tc.status == landUncertain)
			if tc.status == landUncertain {
				if n := g.one("SELECT count(*)::text FROM audit_events WHERE action='merge_queue.land_settled'"); n != "0" {
					t.Errorf("%s records", n)
				}
				// It is one tip again by the next look.
				g.e.Delivery.Tip = func(context.Context, string, string, string) (BranchTip, error) {
					return BranchTip{Branch: "main", Tip: second}, nil
				}
				g.now = g.now.Add(landLookRetry)
				g.settle()
				g.want(landFailed, false)
				return
			}
			if detail := g.one("SELECT detail FROM repo_land_requests WHERE id=$1", g.request); !strings.Contains(detail, "read at "+shortSha(tc.second.Tip)) {
				t.Errorf("it says %s", detail)
			}
			if tip := g.one("SELECT summary->>'tip' FROM audit_events WHERE action='merge_queue.land_settled'"); tip != tc.second.Tip {
				t.Errorf("the record is of %s", tip)
			}
		})
	}
}

// Where a release host reads the branch, clearing an unknown land goes by the same rules: not on an answer whose
// branches contradict, nor one for a branch that host does not read. Once cleared, the next landing goes at once.
func TestReleaseHostClearsAHeldLand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, result, receipt, refused string }{
		{"the release branch", "stable", "stable", ""},
		{"no branch named", "", "", ""},
		{"branches that contradict", "main", "stable", "contradict"},
		{"only its receipt has a branch", "", "stable", "contradict"},
		{"another branch", "main", "main", "reads stable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			e, ctx := g.engine(), t.Context()
			ask := func(name string) string {
				id := g.add("container", name, "new")
				report := WithRunnerReport(WithCallerAgentID(ctx, "operator"), RunnerReport{Head: g.heads[id], HasDelivery: true})
				if _, err := e.MoveRun(report, "builder", id, Move{Move: "land"}); err != nil {
					t.Fatal(err)
				}
				return id
			}
			id := ask("ordinary")
			var command string
			var args hostclient.RunContainerLandArgs
			if err := g.p.QueryRow(ctx, "SELECT id::text,args FROM commands WHERE id IN (SELECT command_id FROM repo_land_requests)").Scan(&command, &args); err != nil {
				t.Fatal(err)
			}
			rc := &runner.LandReceipt{RunID: id, Repo: args.Repo, RequestID: args.RequestID, CommandID: command, Sha: args.Sha, Attested: args.Attested, Branch: tc.receipt, Settled: true}
			if args.Generation != nil {
				rc.Generation = *args.Generation
			}
			b, _ := json.Marshal(hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Land: &runner.LandResult{Outcome: runner.LandUncertain,
				Protocol: runner.LandProtocol, Branch: tc.result, Attempts: 1, Sha: args.Sha, Receipt: rc}}})
			if err := e.reg.UpdateCommand(ctx, "builder", hostclient.CommandUpdate{ID: command, Status: hostclient.CommandSucceeded, Result: b}, g.now); err != nil {
				t.Fatal(err)
			}
			if err := e.CommandUpdated(ctx, command); err != nil {
				t.Fatal(err)
			}
			lease := g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL")
			if err := e.StopQueue(ctx, releaseOwner(), g.k.repo, true, "review"); err != nil {
				t.Fatal(err)
			}
			next := ask("other")
			want := func(status string, held string) {
				t.Helper()
				if got := g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", next); got != status {
					t.Errorf("the next landing is %s, want %s", got, status)
				}
				if got := g.one("SELECT (released_at IS NULL)::text FROM repo_land_leases WHERE id=$1", lease); got != held {
					t.Errorf("the lease is held: %s", got)
				}
			}
			want(landWaiting, "true")
			c := QueueSettingsChange{Repo: g.k.repo, ResolveLease: lease, ObservedTip: strings.Repeat("9", 40), SendersDrained: true, Resolution: "looked at the branch"}
			if err := e.SetQueue(ctx, releaseOwner(), c); err == nil {
				t.Fatal("cleared at another tip")
			}
			want(landWaiting, "true")
			c.ObservedTip = g.tip()
			err := e.SetQueue(ctx, releaseOwner(), c)
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Errorf("cleared: %v", err)
				}
				want(landWaiting, "true")
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want(landLanding, "false")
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

// Only an answer that judgeLand would take settles its land: one bound to anything else, that contradicts itself
// or says that a delivery may still run, leaves the lease as it is, wherever the branch is.
func TestUntrustedAnswerSettlesNothing(t *testing.T) {
	t.Parallel()
	const rebased = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	other := strings.Repeat("9", 40)
	for name, tc := range map[string]struct {
		bend    func(*runner.LandResult)
		settles bool
	}{
		"as it should be":           {func(*runner.LandResult) {}, true},
		"replayed, too":             {func(l *runner.LandResult) { l.Receipt.Replayed = true }, true},
		"replayed by an older host": {func(l *runner.LandResult) { l.Receipt.Replayed, l.Receipt.Settled = true, false }, true},
		"that, with no branch named": {func(l *runner.LandResult) {
			l.Receipt.Replayed, l.Receipt.Settled, l.Branch, l.Receipt.Branch = true, false, "", ""
		}, false},
		"another repository":                  {func(l *runner.LandResult) { l.Receipt.Repo = "https://github.com/acme/other" }, false},
		"no repository":                       {func(l *runner.LandResult) { l.Receipt.Repo = "" }, false},
		"another request":                     {func(l *runner.LandResult) { l.Receipt.RequestID++ }, false},
		"another command":                     {func(l *runner.LandResult) { l.Receipt.CommandID = "00000000-0000-4000-8000-000000000000" }, false},
		"another run":                         {func(l *runner.LandResult) { l.Receipt.RunID = "00000000-0000-4000-8000-000000000000" }, false},
		"another generation":                  {func(l *runner.LandResult) { l.Receipt.Generation = 2 }, false},
		"another attestation":                 {func(l *runner.LandResult) { l.Receipt.Attested = other }, false},
		"another commit":                      {func(l *runner.LandResult) { l.Receipt.Sha = other }, false},
		"a result for another commit":         {func(l *runner.LandResult) { l.Sha = other }, false},
		"no receipt":                          {func(l *runner.LandResult) { l.Receipt = nil }, false},
		"an older protocol":                   {func(l *runner.LandResult) { l.Protocol = runner.LandProtocol - 1 }, false},
		"its receipt on another branch":       {func(l *runner.LandResult) { l.Receipt.Branch = "release" }, false},
		"only its receipt has a branch":       {func(l *runner.LandResult) { l.Branch = "" }, false},
		"only its result has a branch":        {func(l *runner.LandResult) { l.Receipt.Branch = "" }, false},
		"a branch that is none":               {func(l *runner.LandResult) { l.Branch, l.Receipt.Branch = "a..b", "a..b" }, false},
		"a commit it may have pushed is none": {func(l *runner.LandResult) { l.Candidate = "main" }, false},
		"an unknown outcome that pushed":      {func(l *runner.LandResult) { l.Pushed = true }, false},
		"a land that is not complete": {func(l *runner.LandResult) {
			l.Outcome, l.Candidate, l.Landed, l.Range, l.RecheckSkipped = runner.LandLanded, "", rebased, l.Base+".."+rebased, "none declared"
		}, false},
		"settled, and in flight":  {func(l *runner.LandResult) { l.InFlight = true }, false},
		"replayed, and in flight": {func(l *runner.LandResult) { l.InFlight, l.Receipt.Replayed, l.Receipt.Settled = true, true, false }, false},
	} {
		for _, there := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/there=%v", name, there), func(t *testing.T) {
				t.Parallel()
				g := newHeldRig(t)
				g.answerBent(uncertainPush(rebased), true, tc.bend)
				g.want(landUncertain, true)
				g.token(g.now, g.now.Add(time.Minute))
				g.now = g.now.Add(time.Minute + landPushOver)
				g.tip = strings.Repeat("d", 40) // the base it was pushed on
				if there {
					g.tip = rebased
				}
				g.settle()
				switch {
				case !tc.settles:
					g.want(landUncertain, true)
					if g.reads != 0 {
						t.Errorf("it read %q", g.branches)
					}
				case there:
					g.want(landLanded, false)
				default:
					g.want(landFailed, false)
				}
			})
		}
	}
}

// The base that an older host names after several tries may have the first one's commit: a branch that is still
// there proves nothing then.
func TestOlderReplayAfterSeveralTriesNeedsMoreThanItsBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tries   int
		settled bool
		status  string
	}{{1, false, landFailed}, {2, false, landUncertain}, {2, true, landFailed}} {
		t.Run(fmt.Sprintf("%d/%v", tc.tries, tc.settled), func(t *testing.T) {
			t.Parallel()
			g := newHeldRig(t)
			g.answerBent(uncertainPush(""), tc.settled, func(l *runner.LandResult) {
				l.Base, l.Attempts, l.Branch, l.Receipt.Branch, l.Receipt.Replayed = strings.Repeat("d", 40), tc.tries, "main", "main", true
			})
			g.token(g.now, g.now.Add(time.Minute))
			g.now, g.tip = g.now.Add(time.Minute+landPushOver), strings.Repeat("d", 40)
			g.settle()
			g.want(tc.status, tc.status == landUncertain)
		})
	}
}

// Nor is the owner shown, or asked to confirm, the default branch when the answer's branches contradict.
func TestOwnerIsNotShownAnotherBranch(t *testing.T) {
	t.Parallel()
	g := newHeldRig(t)
	g.answerBent(uncertainPush(strings.Repeat("e", 40)), true, func(l *runner.LandResult) { l.Receipt.Branch = "release" })
	held, err := HeldLands(t.Context(), g.p, g.k.repo, g.now)
	if err != nil || len(held) != 1 {
		t.Fatalf("%+v %v", held, err)
	}
	if tip := g.e.HeldTip(t.Context(), held[0]); tip != "" {
		t.Errorf("shown %s", tip)
	}
	if err := g.e.StopQueue(t.Context(), releaseOwner(), g.k.repo, true, "review"); err != nil {
		t.Fatal(err)
	}
	c := QueueSettingsChange{Repo: g.k.repo, ResolveLease: g.lease, ObservedTip: g.tip, SendersDrained: true, Resolution: "looked at the branch"}
	if err := g.e.SetQueue(t.Context(), releaseOwner(), c); err == nil || !strings.Contains(err.Error(), "contradict") {
		t.Errorf("cleared: %v", err)
	}
	g.want(landUncertain, true)
	if g.reads != 0 {
		t.Errorf("read %q", g.branches)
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

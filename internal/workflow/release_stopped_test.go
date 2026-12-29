package workflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// stoppedRelease is a rig whose release was delivered, and halted as a non-CI deployment check
// failed (with CI also red). Its push is long over. ci is what CI answers of the release's commit
// from then on.
func stoppedRelease(t *testing.T) (g *releaseRig, lease string, ci func(result string)) {
	t.Helper()
	g = releaseFixture(t, "true")
	g.hand(g.add("first", "one", "new"))
	g.until("deploying")
	g.probe = func(sha, name string) (string, string) {
		if strings.HasPrefix(name, "post:") || strings.HasPrefix(name, "ci:") {
			return sha, "fail"
		}
		return sha, "pass"
	}
	g.until("stopped")
	ci = func(result string) {
		g.probe = func(sha, name string) (string, string) {
			if !strings.HasPrefix(name, "ci:") {
				return sha, "pass"
			}
			if result == "unknown" {
				return "", result
			}
			return sha, result
		}
	}
	ci("fail")
	g.now = g.now.Add(5 * time.Minute)
	if why := g.one("SELECT why FROM repo_merge_trains"); why != "failed deployment check: post:smoke" {
		t.Fatalf("it stopped for %q", why)
	}
	return g, g.one("SELECT id::text FROM repo_land_leases WHERE released_at IS NULL"), ci
}

func (g *releaseRig) clear(lease, tip string) QueueSettingsChange {
	return QueueSettingsChange{Repo: g.k.repo, ResolveLease: lease, ObservedTip: tip, SendersDrained: true, Resolution: "looked at the deployment"}
}

// pushLater puts another commit on the branch, by an ordinary land.
func (g *releaseRig) pushLater() {
	g.t.Helper()
	dir := g.t.TempDir()
	g.git(dir, "clone", "-q", g.a.host.Remote, ".")
	g.git(dir, "commit", "--allow-empty", "-qm", "later")
	g.git(dir, "push", "-q", "origin", "HEAD:stable")
}

func clearedAlready(t *testing.T, err error) {
	t.Helper()
	var no *Refusal
	if !errors.As(err, &no) || !no.Conflict || !strings.Contains(no.Msg, "cleared already") {
		t.Errorf("a repeated press: %v", err)
	}
}

// The record says what is true of the release: on the branch or not, and CI as it was at the press. Why and
// when it stopped stay, nothing passes, nothing is pushed and the queue stays stopped.
func TestClearStoppedRelease(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ ci, phase, branch, says string }{
		"green later":            {"pass", "closed", "", "CI on its commit was green."},
		"still red":              {"fail", "closed", "", "CI on its commit was still red: checks."},
		"not finished":           {"waiting", "closed", "", "It was not known that CI on its commit passed: checks."},
		"unknown":                {"unknown", "closed", "", "It was not known that CI on its commit passed: checks."},
		"the branch moved on":    {"pass", "closed", "later", "had the release."},
		"the branch lost it":     {"pass", "blocked", "gone", "did not have the release."},
		"lost, and CI still red": {"fail", "blocked", "gone", "CI on its commit was still red: checks."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, lease, ci := stoppedRelease(t)
			ci(tc.ci)
			switch tc.branch {
			case "later":
				g.pushLater()
			case "gone":
				g.git(g.a.host.Remote, "update-ref", "refs/heads/stable", g.base)
			}
			const ended = `SELECT string_agg(concat_ws(' ',q.status,q.detail,q.finished_at,q.pushed,v.status,v.detail,v.finished_at),';' ORDER BY q.id)
				FROM repo_land_requests q JOIN repo_deploy_verifications v ON v.land_request_id=q.id`
			const queue = "SELECT concat_ws(' ',stopped,stopped_reason,stopped_by,stopped_at) FROM repo_queue_settings"
			const pushes = "SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='push'"
			tip, before, stop, pushed := g.tip(), g.one(ended), g.one(queue), g.one(pushes)

			e, c := g.engine(), g.clear(lease, tip)
			if err := e.SetQueue(t.Context(), releaseOwner(), c); err != nil {
				t.Fatal(err)
			}
			// Once more, from a page that was not loaded again.
			clearedAlready(t, e.SetQueue(t.Context(), releaseOwner(), c))
			if got := g.one("SELECT concat_ws(' ',release_phase,(SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL),ended_at IS NOT NULL) FROM repo_merge_trains"); got != tc.phase+" 0 t" {
				t.Errorf("it is %s", got)
			}
			if why := g.one("SELECT why FROM repo_merge_trains"); why != "failed deployment check: post:smoke" {
				t.Errorf("why it stopped became %q", why)
			}
			if got := g.one("SELECT count(*)||' '||bool_and(s.at=(SELECT min(finished_at) FROM repo_land_requests) AND NOT s.ok AND s.detail='failed deployment check: post:smoke') FROM repo_merge_train_steps s WHERE kind='stopped'"); got != "1 true" {
				t.Errorf("the stop is recorded as %s", got)
			}
			cleared := g.one("SELECT string_agg(detail,'|') FROM repo_merge_train_steps WHERE kind='cleared'")
			for _, part := range []string{tc.says, "By account:owner.", "Reason: looked at the deployment", shortSha(tip)} {
				if strings.Count(cleared, part) != 1 {
					t.Errorf("the record %q does not say %q once", cleared, part)
				}
			}
			if n := g.one("SELECT count(*)::text FROM audit_events WHERE action='merge_queue.resolve_lease' AND result='done' AND strpos(summary::text,$1)>0", tc.says); n != "1" {
				t.Errorf("%s audit rows", n)
			}
			if g.one(ended) != before || g.one(queue) != stop || !strings.HasPrefix(stop, "t ") || g.tip() != tip || g.one(pushes) != pushed {
				t.Errorf("clearing it changed more: %s, %s", g.one(ended), g.one(queue))
			}
			if tc.branch == "gone" {
				return
			}
			// Only a start by the owner has the next release go.
			g.tick()
			if n := g.one("SELECT count(*)::text FROM repo_merge_trains"); n != "1" {
				t.Fatal("clearing it started a release")
			}
			ci("pass")
			if err := g.engine().StopQueue(t.Context(), releaseOwner(), g.k.repo, false, ""); err != nil {
				t.Fatal(err)
			}
			g.hand(g.add("second", "other", "next"))
			g.until("watching")
		})
	}
}

// What the server can check, the owner's word does not stand for. A refusal changes nothing.
func TestClearStoppedReleaseRefuses(t *testing.T) {
	t.Parallel()
	g, lease, ci := stoppedRelease(t)
	ci("pass")
	id, tip := g.one("SELECT id::text FROM repo_merge_trains"), g.tip()
	good := g.clear(lease, tip)
	over := g.now.Add(-3 * time.Minute)
	g.exec("UPDATE repo_merge_trains SET release_until=$1", over)
	const state = `SELECT concat_ws(' ',(SELECT string_agg(concat_ws(' ',release_phase,why,ended_at),';') FROM repo_merge_trains),(SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL),
		(SELECT count(*) FROM repo_merge_train_steps),(SELECT count(*) FROM repo_queue_events),(SELECT count(*) FROM audit_events))`
	refused := func(what string, e *Engine, a QueueActor, c QueueSettingsChange, says string) {
		t.Helper()
		before := g.one(state)
		if err := e.SetQueue(t.Context(), a, c); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v, want %q", what, err, says)
		}
		if after := g.one(state); after != before {
			t.Fatalf("%s: a refusal changed %s to %s", what, before, after)
		}
	}
	mine := func(what, says string) {
		t.Helper()
		refused(what, g.engine(), releaseOwner(), good, says)
	}

	refused("no browser session", g.engine(), QueueActor{Account: 1, Username: "owner"}, good, "in a browser")
	refused("a bot", g.engine(), QueueActor{Account: 1, BotID: "helper", Username: "owner", SessionID: "x"}, good, "only the owner")
	refused("another account", g.engine(), QueueActor{Account: 2, Username: "other", SessionID: "x"}, good, "not found")
	c := good
	c.SendersDrained = false
	refused("no word on the senders", g.engine(), releaseOwner(), c, "confirmation that all senders stopped")
	c = good
	c.Resolution = " "
	refused("no reason", g.engine(), releaseOwner(), c, "a reason")
	c = good
	c.ResolveLease = "00000000-0000-4000-8000-000000000001"
	refused("another lease", g.engine(), releaseOwner(), c, "not held here")

	g.exec("UPDATE repo_queue_settings SET stopped=false,stopped_at=NULL")
	mine("the queue runs", "Stop the queue")
	g.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")

	g.exec("UPDATE repo_merge_trains SET release_until=$1", g.now.Add(10*time.Second))
	mine("its push is allowed", "may still be under way")
	g.exec("UPDATE repo_merge_trains SET release_until=$1", g.now.Add(-stuckAfter+time.Second))
	mine("its push was allowed until just now", "may still be under way")
	g.exec("UPDATE repo_merge_trains SET release_until=$1", over)
	g.exec(`WITH c AS (INSERT INTO commands(host,kind,args,status,created_at,expires_at) VALUES('builder','merge_queue_release','{}','running',now(),$2) RETURNING id)
		UPDATE repo_merge_trains SET command_id=(SELECT id FROM c) WHERE id=$1`, id, g.now.Add(5*time.Minute))
	mine("the command that pushes it runs", "may still be under way")
	g.exec("UPDATE repo_merge_trains SET command_id=NULL,release_until=NULL")
	mine("nothing says when its push ended", "may still be sent")
	g.exec("UPDATE repo_merge_trains SET release_until=$1", over)

	// The branch answers, and its history does not: a copy that is cut short proves nothing.
	shallow := filepath.Join(g.a.host.Remote, "shallow")
	putReleaseFile(t, g.a.host.Remote, "shallow", g.base+"\n")
	mine("the history cannot be read", "Nobody can say now")
	if err := os.Remove(shallow); err != nil {
		t.Fatal(err)
	}
	g.git(g.a.host.Remote, "config", "receive.denyDeletes", "false")
	mine("the branch cannot be read", "Nothing was changed")
	g.git(g.a.host.Remote, "config", "receive.denyDeletes", "true")
	g.exec("UPDATE hosts SET connected=false,last_seen=now()-interval '1 day'")
	mine("no host can read it", "No release host is online")
	g.exec("UPDATE hosts SET connected=true,last_seen=now()")

	// Reading takes so long that what was read first is old by the time it would count.
	var late atomic.Bool
	slow, was := g.engine(), g.a.observe
	now := slow.Now()
	slow.Now = func() time.Time {
		if late.Load() {
			return now.Add(21 * time.Second)
		}
		return now
	}
	a := g.a
	a.observe = func(ctx context.Context, sha, name string) trainSample { late.Store(true); return was(ctx, sha, name) }
	slow.trains = map[queueRepo]trainAuthority{g.k: a}
	refused("old evidence", slow, releaseOwner(), good, "not fresh any more")

	g.pushLater()
	mine("the branch moved since the page was read", "The branch moved to "+shortSha(g.tip()))
	good.ObservedTip = g.tip()
	if err := g.engine().SetQueue(t.Context(), releaseOwner(), good); err != nil {
		t.Fatalf("with everything in order: %v", err)
	}
}

// The branch and CI are read again while a release is stopped, for /queue, and what its watch saw stays. An
// answer that does not come is saved as unknown.
func TestStoppedReleaseIsReadAgain(t *testing.T) {
	t.Parallel()
	g, _, ci := stoppedRelease(t)
	read := func() string {
		t.Helper()
		g.tick()
		return g.one(`SELECT concat_ws(' ',release_samples->'now:current'->>'Result',release_samples->'now:contains'->>'Result',release_samples->'now:ci:checks'->>'Result',
			release_samples->'ci:checks'->>'Result',release_phase) FROM repo_merge_trains`)
	}
	if got := read(); got != "pass pass fail fail stopped" {
		t.Fatalf("first: %s", got)
	}
	if at := g.one("SELECT (abs(extract(epoch FROM (release_samples->'now:current'->>'At')::timestamptz-$1::timestamptz))<0.001)::text FROM repo_merge_trains", g.now); at != "true" {
		t.Error("it does not say when it was read")
	}
	if head := g.one("SELECT release_samples->'now:current'->>'Head' FROM repo_merge_trains"); head != g.tip() {
		t.Errorf("the branch is at %s", head)
	}
	ci("pass")
	g.now = g.now.Add(time.Minute)
	if got := read(); got != "pass pass fail fail stopped" {
		t.Errorf("a minute later it was read again: %s", got)
	}
	g.now = g.now.Add(3 * time.Minute)
	if got := read(); got != "pass pass pass fail stopped" {
		t.Errorf("CI passed: %s", got)
	}
	g.git(g.a.host.Remote, "config", "receive.denyDeletes", "false")
	g.now = g.now.Add(4 * time.Minute)
	if got := read(); got != "unknown unknown pass fail stopped" {
		t.Errorf("the branch cannot be read: %s", got)
	}
}

// Two presses that both read everything, and both saw the lease held, before either could write: one
// clears it, and the other hears just that.
func TestTwoPressesAtOnceClearAStoppedReleaseOnce(t *testing.T) {
	t.Parallel()
	g, lease, ci := stoppedRelease(t)
	ci("pass")
	hold, err := g.p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.Background()) }()
	if err := g.k.lock(t.Context(), hold); err != nil {
		t.Fatal(err)
	}
	c, answers := g.clear(lease, g.tip()), make(chan error, 2)
	for range 2 {
		e := g.engine() // as two servers would
		go func() { answers <- e.SetQueue(t.Context(), releaseOwner(), c) }()
	}
	waiting := "0"
	for end := time.Now().Add(30 * time.Second); waiting != "2" && time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		waiting = g.one("SELECT count(*)::text FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())")
	}
	if waiting != "2" {
		t.Fatalf("%s presses wait", waiting)
	}
	if err := hold.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	first, second := <-answers, <-answers
	if first != nil {
		first, second = second, first
	}
	if first != nil {
		t.Fatalf("neither cleared it: %v, %v", first, second)
	}
	clearedAlready(t, second)
	if got := g.one(`SELECT concat_ws(' ',(SELECT count(*) FROM repo_merge_train_steps WHERE kind='cleared'),(SELECT count(*) FROM repo_merge_train_steps WHERE kind='stopped'),
		(SELECT count(*) FROM audit_events WHERE action='merge_queue.resolve_lease'),(SELECT count(*) FROM repo_queue_events WHERE strpos(text,$1)>0),
		(SELECT count(*) FROM repo_land_leases WHERE released_at IS NOT NULL))`, lease); got != "1 1 1 1 1" {
		t.Errorf("cleared, stopped, audit, event and lease rows: %s", got)
	}
}

// A start after it neither counts the cleared release as passed nor takes its change up again.
func TestStartAfterClearingLeavesTheReleaseBe(t *testing.T) {
	t.Parallel()
	for _, branch := range []string{"has it", "lost it"} {
		t.Run(branch, func(t *testing.T) {
			t.Parallel()
			g, lease, ci := stoppedRelease(t)
			ci("pass")
			g.tick() // the run hears that its release failed
			if branch == "lost it" {
				g.git(g.a.host.Remote, "update-ref", "refs/heads/stable", g.base)
			}
			tip := g.tip()
			if err := g.engine().SetQueue(t.Context(), releaseOwner(), g.clear(lease, tip)); err != nil {
				t.Fatal(err)
			}
			const all = `SELECT concat_ws(E'\n',(SELECT string_agg(to_jsonb(t)::text,';') FROM repo_merge_trains t WHERE release_phase IS NOT NULL),(SELECT string_agg(to_jsonb(q)::text,';') FROM repo_land_requests q),
				(SELECT string_agg(to_jsonb(v)::text,';') FROM repo_deploy_verifications v),(SELECT string_agg(to_jsonb(e)::text,';' ORDER BY id) FROM workflow_run_events e),
				(SELECT string_agg(concat_ws(' ',status,step,finished_at),';') FROM workflow_runs),(SELECT count(*) FROM repo_merge_train_steps),(SELECT count(*) FROM repo_land_leases))`
			before := g.one(all)
			if err := g.engine().StopQueue(t.Context(), releaseOwner(), g.k.repo, false, ""); err != nil {
				t.Fatal(err)
			}
			if g.gate(g.engine()) != ReleasesLand {
				t.Fatal("the queue does not land")
			}
			for range 4 {
				g.now = g.now.Add(time.Minute)
				g.tick()
			}
			if after := g.one(all); after != before {
				t.Errorf("a start changed\n%s\nto\n%s", before, after)
			}
			if g.tip() != tip {
				t.Error("something was pushed")
			}
			if got := g.one(`SELECT concat_ws(' ',(SELECT string_agg(status,',') FROM repo_land_requests),(SELECT string_agg(status,',') FROM repo_deploy_verifications),
				(SELECT count(*) FROM workflow_run_events WHERE kind IN ('landed','deploy_verified')))`); got != "failed failed 0" {
				t.Errorf("it counts as %s", got)
			}
			e := g.engine()
			if err := pgx.BeginFunc(t.Context(), g.p, func(tx pgx.Tx) error {
				line, err := e.queueLine(t.Context(), tx, g.k)
				if err == nil && len(line) != 0 {
					t.Errorf("%d changes are in line again", len(line))
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A run of the release that finished well before the press keeps its status, live checks and events.
func TestClearingLeavesAFinishedRunAlone(t *testing.T) {
	t.Parallel()
	g, lease, ci := stoppedRelease(t)
	ci("pass")
	g.tick() // what its orchestrator is told, it is told before
	g.exec("UPDATE workflow_runs SET status='succeeded',finished_at=$1,updated_at=$1", g.now)
	g.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text) SELECT id,1,$1,'done',step,'finished' FROM workflow_runs", g.now)
	g.exec(`INSERT INTO workflow_run_live_checks(account_id,run_id,created_at,result,closed_at,closed_by) SELECT 1,id,$1::timestamptz,'it works',$1::timestamptz,'account:owner' FROM workflow_runs`, g.now)
	g.exec(`INSERT INTO workflow_run_live_checks(account_id,run_id,created_at,what,owner,due_at) SELECT 1,id,$1::timestamptz,'look again','helper',$1::timestamptz+interval '1 day' FROM workflow_runs`, g.now)
	for _, table := range []string{"workflow_runs", "workflow_run_live_checks", "workflow_run_events"} {
		if g.one("SELECT count(*)::text FROM "+table) == "0" {
			t.Fatalf("nothing in %s to keep", table)
		}
	}
	const rows = `SELECT concat_ws(E'\n',(SELECT string_agg(to_jsonb(r)::text,';') FROM workflow_runs r),(SELECT string_agg(to_jsonb(c)::text,';' ORDER BY id) FROM workflow_run_live_checks c),
		(SELECT string_agg(to_jsonb(e)::text,';' ORDER BY id) FROM workflow_run_events e),(SELECT count(*) FROM workflow_run_input_deliveries))`
	before := g.one(rows)
	if err := g.engine().SetQueue(t.Context(), releaseOwner(), g.clear(lease, g.tip())); err != nil {
		t.Fatal(err)
	}
	g.tick()
	if after := g.one(rows); after != before {
		t.Errorf("clearing the release changed\n%s\nto\n%s", before, after)
	}
}

// A release that stopped was sent, so the gate is draining while its lease is held, whatever the mode: the
// branch is read, and the owner can clear it. With the queue started again it is read, too.
func TestStoppedReleaseIsReadInEveryMode(t *testing.T) {
	t.Parallel()
	for name, gate := range map[string]ReleaseGate{"off": ReleasesDraining, "shadow": ReleasesDraining, "draining": ReleasesDraining, "no queue file": ReleasesDraining, "land": ReleasesLand} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g, lease, _ := stoppedRelease(t)
			switch name {
			case "off", "shadow":
				if err := g.turn(name); err != nil {
					t.Fatal(err)
				}
			case "no queue file":
				g.exec("UPDATE repo_queue_settings SET file_mode='none'")
			case "land":
				g.exec("UPDATE repo_queue_settings SET stopped=false,stopped_at=NULL")
			}
			if got := g.gate(g.engine()); got != gate {
				t.Fatalf("the gate is %s, want %s", got, gate)
			}
			g.tick()
			if got := g.one("SELECT concat_ws(' ',release_samples->'now:current'->>'Result',release_samples->'now:contains'->>'Result',release_samples->'now:ci:checks'->>'Result') FROM repo_merge_trains"); got != "pass pass fail" {
				t.Fatalf("read: %q", got)
			}
			if name == "land" {
				return // the owner stops it first
			}
			if err := g.engine().SetQueue(t.Context(), releaseOwner(), g.clear(lease, g.tip())); err != nil {
				t.Error(err)
			}
		})
	}
}

// What was read since the stop is never taken for what the watch saw: a release whose watch has not begun
// has no samples of its own, whatever else is in the column.
func TestReadingsSinceTheStopAreNotTheWatchs(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.hand(g.add("first", "one", "new"))
	g.until("deploying")
	tip := g.one("SELECT tip_sha FROM repo_merge_trains")
	g.exec(`UPDATE repo_merge_trains SET watch_since=$2,watch_last=$2,release_samples=(SELECT jsonb_object_agg('now:'||p,jsonb_build_object('Head',$1::text,'Result','pass','At',$2::timestamptz))
		FROM jsonb_array_elements_text(release_build->'Post') p)`, tip, g.now.Add(-time.Minute))
	g.tick()
	if got := g.one("SELECT concat_ws(' ',release_phase,watch_since>=$1) FROM repo_merge_trains", g.now.Add(-time.Second)); got != "watching t" {
		t.Errorf("the watch counts what it did not see: %s", got)
	}
}

// TestCIOnlyFailureDoesNotHaltQueue: a post-push failure on CI alone (health, bot, post all green)
// must NOT set repo_queue_settings.stopped = true and must NOT cancel queued handovers.
func TestCIOnlyFailureDoesNotHaltQueue(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	first := g.add("first", "one", "1")
	g.hand(first)
	g.until("deploying")
	second := g.add("second", "two", "2")
	g.hand(second)

	g.probe = func(sha, name string) (string, string) {
		if strings.HasPrefix(name, "ci:") {
			return sha, "fail"
		}
		return sha, "pass"
	}
	g.until("stopped")
	if got := g.one("SELECT stopped::text FROM repo_queue_settings"); got != "false" {
		t.Fatalf("CI-only failure halted queue: stopped=%s reason=%q", got, g.one("SELECT stopped_reason FROM repo_queue_settings"))
	}
	if got := g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", second); got != "landing" {
		t.Fatalf("CI-only failure canceled queued handover: status=%s", got)
	}
}

// TestCIOnlyAutoClearsWhenGreen: when retried CI turns green and branch + non-CI checks are healthy,
// lookAtStopped auto-clears the release and releases the lease without owner intervention, allowing
// queued handovers to proceed automatically.
func TestCIOnlyAutoClearsWhenGreen(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	first := g.add("first", "one", "1")
	g.hand(first)
	g.until("deploying")
	second := g.add("second", "two", "2")
	g.hand(second)

	ciResult := "fail"
	g.probe = func(sha, name string) (string, string) {
		if strings.HasPrefix(name, "ci:") {
			return sha, ciResult
		}
		return sha, "pass"
	}
	g.until("stopped")
	train1 := g.one("SELECT id::text FROM repo_merge_trains WHERE release_phase='stopped'")
	g.now = g.now.Add(5 * time.Minute)
	// First re-poll still sees CI red: release stays stopped, queue stays running.
	g.tick()
	if got := g.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1", train1); got != "stopped" {
		t.Fatalf("first red poll moved phase to %s", got)
	}
	if got := g.one("SELECT stopped::text FROM repo_queue_settings"); got != "false" {
		t.Fatal("queue halted during CI re-poll")
	}

	// Retried CI turns green; advance past stoppedLookEvery and tick.
	ciResult = "pass"
	g.now = g.now.Add(4 * time.Minute)
	g.tick()
	if got := g.one("SELECT concat_ws(' ',release_phase,state,(SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL)) FROM repo_merge_trains WHERE id=$1", train1); got != "closed superseded 0" {
		t.Fatalf("CI turning green did not auto-clear release and release lease: %s", got)
	}
	if got := g.one("SELECT stopped::text FROM repo_queue_settings"); got != "false" {
		t.Fatal("queue stopped after auto-clear")
	}
	if got := g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='cleared' AND ok"); got != "1" {
		t.Fatalf("missing cleared step: %s", got)
	}

	// Queued second change proceeds automatically with zero manual intervention.
	for range 15 {
		if g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", second) == landLanded {
			break
		}
		g.now = g.now.Add(time.Minute)
		g.tick()
	}
	if got := g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", second); got != landLanded {
		t.Fatalf("queued handover did not land after auto-clear: status=%s", got)
	}
}

// TestCIOnlyAutoBisectAndRevertSingleCulprit: when CI stays deterministically red across re-poll
// on a multi-item batch, bisect in O(log B) finds ONLY the single offending commit, pushes an
// ordinary revert commit via TakeBack (never force-push), returns that run with the failure reason,
// releases the lease, and lets the next queued change land automatically.
func TestCIOnlyAutoBisectAndRevertSingleCulprit(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g1 := g.add("first", "good1", "1")
	g2 := g.add("second", "good2", "2")
	bad3 := g.add("container", "bad3", "broken")
	g4 := g.add("first", "good4", "4")
	for _, id := range []string{g1, g2, bad3, g4} {
		g.hand(id)
	}
	g.until("deploying")
	tipBeforeRevert := g.tip()

	// Queue a follow-up change while train 1 is deploying.
	next5 := g.add("second", "next5", "5")
	g.hand(next5)

	var ciProbes atomic.Int32
	hasBad3 := func(sha string) bool {
		if sha == "" {
			return false
		}
		out := g.git(g.a.host.Remote, "ls-tree", "--name-only", sha, "--", "bad3")
		return strings.TrimSpace(out) == "bad3"
	}
	g.probe = func(sha, name string) (string, string) {
		if strings.HasPrefix(name, "ci:") {
			ciProbes.Add(1)
			if hasBad3(sha) {
				return sha, "fail"
			}
			return sha, "pass"
		}
		return sha, "pass"
	}
	g.until("stopped")
	if got := g.one("SELECT stopped::text FROM repo_queue_settings"); got != "false" {
		t.Fatal("CI-only failure halted queue")
	}

	// Poll 1: records initial red now:ci:checks, gives CI retry a chance.
	g.now = g.now.Add(5 * time.Minute)
	g.tick()
	if g.tip() != tipBeforeRevert {
		t.Fatal("reverted on very first poll without waiting for re-poll")
	}

	// Poll 2 (after stoppedLookEvery): deterministically red -> O(log B) bisect + TakeBack revert!
	probesBefore := ciProbes.Load()
	g.now = g.now.Add(4 * time.Minute)
	g.tick()
	probesUsed := ciProbes.Load() - probesBefore
	// Poll 2 reads ci:checks on tip (1) + base check (1) + ceil(log2(4))=2 bisect probes = 4.
	if probesUsed > 5 {
		t.Fatalf("expected O(log B) bisect probes (<=5), got %d", probesUsed)
	}

	revertTip := g.tip()
	if revertTip == tipBeforeRevert {
		t.Fatalf("did not push revert commit; trains=%s stopped=%s", g.one("SELECT string_agg(release_phase||':'||why,'; ') FROM repo_merge_trains"), g.one("SELECT stopped::text FROM repo_queue_settings"))
	}
	// Ordinary fast-forward revert commit (parent is tipBeforeRevert, never force-push).
	if parent := g.git(g.a.host.Remote, "rev-parse", revertTip+"^"); parent != tipBeforeRevert {
		t.Fatalf("revert commit parent=%s, want %s (ordinary revert commit, never force-push)", parent, tipBeforeRevert)
	}
	// Only bad3 was reverted; good1, good2, good4 remain intact!
	if files := g.git(g.a.host.Remote, "ls-tree", "--name-only", revertTip, "--", "good1", "good2", "bad3", "good4"); files != "good1\ngood2\ngood4" {
		t.Fatalf("after single-commit revert, files=%q, want good1+good2+good4 only", files)
	}
	// bad3's verification records revert_sha; innocent runs do not.
	if got := g.one("SELECT revert_sha FROM repo_deploy_verifications WHERE run_id=$1", bad3); got != revertTip {
		t.Fatalf("culprit revert_sha=%q, want %q", got, revertTip)
	}
	for _, id := range []string{g1, g2, g4} {
		if got := g.one("SELECT revert_sha FROM repo_deploy_verifications WHERE run_id=$1", id); got != "" {
			t.Errorf("innocent run %s unexpectedly marked reverted: %q", id, got)
		}
	}
	// Train 1 closed, lease released, queue NOT halted!
	if got := g.one("SELECT stopped::text FROM repo_queue_settings"); got != "false" {
		t.Fatal("queue halted after successful auto-revert")
	}
	if got := g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL"); got != "0" {
		t.Fatalf("lease remained held after auto-revert: %s", got)
	}
	// Next queued change lands automatically on top of revertTip!
	for range 15 {
		if g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", next5) == landLanded {
			break
		}
		g.now = g.now.Add(time.Minute)
		g.tick()
	}
	if got := g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", next5); got != landLanded {
		t.Fatalf("queued change next5 did not land after auto-revert: status=%s", got)
	}
}

// TestNonCIFailureStrictlyHalts: health, bot, post/smoke failures strictly halt the queue and
// cancel queued handovers, never auto-clearing.
func TestNonCIFailureStrictlyHalts(t *testing.T) {
	t.Parallel()
	for _, failing := range []string{"health:", "bot:", "post:"} {
		t.Run(failing, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			g.hand(g.add("first", "one", "1"))
			g.until("deploying")
			queued := g.add("second", "two", "2")
			g.hand(queued)
			g.probe = func(sha, name string) (string, string) {
				if strings.HasPrefix(name, failing) {
					return sha, "fail"
				}
				return sha, "pass"
			}
			g.until("stopped")
			train1 := g.one("SELECT id::text FROM repo_merge_trains WHERE release_phase='stopped'")
			if got := g.one("SELECT stopped::text FROM repo_queue_settings"); got != "true" {
				t.Fatalf("non-CI failure %s did not halt queue", failing)
			}
			if got := g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", queued); got != landCanceled {
				t.Fatalf("non-CI failure %s did not cancel queued handover: %s", failing, got)
			}
			// Even if checks later turn pass, a halted non-CI failure never auto-clears.
			g.probe = func(sha, _ string) (string, string) { return sha, "pass" }
			g.now = g.now.Add(5 * time.Minute)
			g.tick()
			if got := g.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1", train1); got != "stopped" {
				t.Fatalf("non-CI failure auto-cleared to %s", got)
			}
		})
	}
}

// TestCIOnlyStopWaitsForThePassBesideIt: a pass that prepares releases has the queue's settings and its
// releases for a moment, beside the look at a stopped one. What that look decided waits for it. A revert
// that is on the branch and in no record would next be read as a branch that moved, and halt the queue.
func TestCIOnlyStopWaitsForThePassBesideIt(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, base, want string }{
		{"halts", "fail", "stopped true"},
		{"reverts", "pass", "closed false"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			g.hand(g.add("first", "one", "1"))
			g.until("deploying")
			tip := g.tip()
			g.probe = func(sha, name string) (string, string) {
				if strings.HasPrefix(name, "ci:") && (sha == tip || c.base == "fail") {
					return sha, "fail"
				}
				return sha, "pass"
			}
			g.until("stopped")
			g.now = g.now.Add(5 * time.Minute)
			g.tick() // the first red poll, which only waits
			g.now = g.now.Add(4 * time.Minute)

			ctx := t.Context()
			pass, err := g.p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer pass.Rollback(ctx) //nolint:errcheck
			var pid int
			if err := pass.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if _, err := readQueueSettings(ctx, pass, g.k); err != nil {
				t.Fatal(err)
			}
			if _, err := pass.Exec(ctx, "SELECT 1 FROM repo_merge_trains WHERE release_phase='stopped' FOR UPDATE"); err != nil {
				t.Fatal(err)
			}
			looked := make(chan error, 1)
			id := g.one("SELECT id::text FROM repo_merge_trains WHERE release_phase='stopped'")
			go func() { looked <- g.engine().lookAtStopped(ctx, g.k, g.a, id) }()
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if len(looked) == 1 || g.one("SELECT (count(*)>0)::text FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))", pid) == "true" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the look neither ends nor waits for the pass")
				}
			}
			if err := pass.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-looked; err != nil {
				t.Fatal(err)
			}
			if got := g.one("SELECT release_phase||' '||(SELECT stopped::text FROM repo_queue_settings) FROM repo_merge_trains WHERE id=$1", id); got != c.want {
				t.Fatalf("the look left the release and the queue's stop as %s, want %s", got, c.want)
			}
			if moved := g.tip() != tip; moved != (c.base == "pass") {
				t.Fatalf("a revert on the branch: %v", moved)
			}
		})
	}
}

// TestCIOnlyUnsafeRevertHaltsForOwner: when CI stays deterministically red but safe revert is
// impossible (branch drifted, base is also red, or a non-CI check fails during re-poll), the
// queue strictly halts for owner recovery and never pushes blindly.
func TestCIOnlyUnsafeRevertHaltsForOwner(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"branch drifted", "base red", "health failed on repoll"} {
		t.Run(cause, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			g.hand(g.add("first", "one", "1"))
			g.until("deploying")
			g.probe = func(sha, name string) (string, string) {
				if strings.HasPrefix(name, "ci:") {
					return sha, "fail"
				}
				return sha, "pass"
			}
			g.until("stopped")
			if g.one("SELECT stopped::text FROM repo_queue_settings") != "false" {
				t.Fatal("halted before repoll")
			}
			// Poll 1: records initial red now:ci:checks.
			g.now = g.now.Add(5 * time.Minute)
			g.tick()
			if g.one("SELECT stopped::text FROM repo_queue_settings") != "false" {
				t.Fatal("halted on first red poll")
			}
			switch cause {
			case "branch drifted":
				g.pushLater()
			case "base red":
				// g.probe already returns "fail" for ci:* on every commit including base.
			case "health failed on repoll":
				g.probe = func(sha, name string) (string, string) {
					if strings.HasPrefix(name, "health:") || strings.HasPrefix(name, "ci:") {
						return sha, "fail"
					}
					return sha, "pass"
				}
			}
			tipBefore := g.tip()
			g.now = g.now.Add(4 * time.Minute)
			g.tick()
			if got := g.one("SELECT stopped::text FROM repo_queue_settings"); got != "true" {
				t.Fatalf("%s: expected queue halt, got stopped=%s", cause, got)
			}
			if got := g.one("SELECT release_phase FROM repo_merge_trains ORDER BY created_at LIMIT 1"); got != "stopped" {
				t.Fatalf("%s: expected stopped phase, got %s", cause, got)
			}
			if got := g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL"); got != "1" {
				t.Fatalf("%s: lease should remain held for owner, got %s", cause, got)
			}
			if g.tip() != tipBefore {
				t.Fatalf("%s: pushed unexpectedly", cause)
			}
		})
	}
}

// TestHaltStoppedTrainNoOpWhenAlreadyClosed: if another replica or the owner already cleared the
// stopped release while lookAtStopped was probing, haltStoppedTrain must be a no-op and must not
// halt the queue or cancel newly queued handovers.
func TestHaltStoppedTrainNoOpWhenAlreadyClosed(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.hand(g.add("first", "one", "1"))
	g.until("deploying")
	g.probe = func(sha, name string) (string, string) {
		if strings.HasPrefix(name, "ci:") {
			return sha, "fail"
		}
		return sha, "pass"
	}
	g.until("stopped")
	var tr releaseTrain
	if err := g.p.QueryRow(t.Context(), "SELECT "+releaseColumns+" FROM repo_merge_trains WHERE release_phase='stopped'").
		Scan(&tr.ID, &tr.Phase, &tr.Lease, &tr.Attempt, &tr.Build, &tr.Proof, &tr.Watch, &tr.Last, &tr.Samples, &tr.Command, &tr.Epoch, &tr.Inputs, &tr.Until); err != nil {
		t.Fatal(err)
	}
	// Simulate the release already being cleared/closed concurrently, and a new change queued.
	g.exec("UPDATE repo_merge_trains SET state='superseded',release_phase='closed',ended_at=now() WHERE id=$1", tr.ID)
	g.exec("UPDATE repo_land_leases SET released_at=now() WHERE id=$1", tr.Lease)
	nextRun := g.add("second", "two", "2")
	g.hand(nextRun)

	if err := g.engine().haltStoppedTrain(t.Context(), g.k, tr, tr.Lease, map[string]trainSample{}, "stale halt", g.now); err != nil {
		t.Fatal(err)
	}
	if got := g.one("SELECT stopped::text FROM repo_queue_settings"); got != "false" {
		t.Fatalf("stale haltStoppedTrain halted the queue: stopped=%s reason=%q", got, g.one("SELECT stopped_reason FROM repo_queue_settings"))
	}
	if got := g.one("SELECT status FROM repo_land_requests WHERE run_id=$1", nextRun); got != "landing" {
		t.Fatalf("stale haltStoppedTrain canceled newly queued handover: status=%s", got)
	}
	if got := g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='halt'"); got != "0" {
		t.Fatalf("stale haltStoppedTrain recorded %s halt steps", got)
	}
}

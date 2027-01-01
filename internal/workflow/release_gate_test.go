package workflow

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
)

func (g *releaseRig) gate(e *Engine) ReleaseGate {
	g.t.Helper()
	gate, err := e.ReleaseGate(g.t.Context(), g.k.account, g.k.repo)
	if err != nil {
		g.t.Fatal(err)
	}
	return gate
}

func releaseOwner() QueueActor {
	return QueueActor{Account: 1, Username: "owner", SessionID: "a session"}
}

// Only the owner's own confirmation, of this setup and of the last write of the settings, opens the gate.
func TestReleaseGateNeedsTheConfirmation(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		sql  string
		rig  func(*releaseRig)
		with func(*Engine)
	}{
		"setting off":               {sql: "UPDATE repo_queue_settings SET mode='off'"},
		"setting shadow":            {sql: "UPDATE repo_queue_settings SET mode='shadow'"},
		"file off":                  {sql: "UPDATE repo_queue_settings SET file_mode='off'"},
		"file shadow":               {sql: "UPDATE repo_queue_settings SET file_mode='shadow'"},
		"file not read":             {sql: "UPDATE repo_queue_settings SET file_mode=''"},
		"stopped":                   {sql: "UPDATE repo_queue_settings SET stopped=true,stopped_at=now()"},
		"land from before":          {sql: "UPDATE repo_queue_settings SET land_confirmed_at=NULL,land_confirmed_write=NULL,land_binding=NULL,land_policy=NULL,land_seal=NULL"},
		"an older server's write":   {sql: "UPDATE repo_queue_settings SET mode='land',updated_by='account:owner',updated_at=updated_at+interval '1 second'"},
		"a write that says it fits": {sql: "UPDATE repo_queue_settings SET updated_at=updated_at+interval '1 second',land_confirmed_write=updated_at+interval '1 second'"},
		"no seal":                   {sql: "UPDATE repo_queue_settings SET land_seal=NULL"},
		"a made-up seal":            {sql: "UPDATE repo_queue_settings SET land_seal=decode(repeat('ab',80),'hex')"},
		"another time":              {sql: "UPDATE repo_queue_settings SET land_confirmed_at=land_confirmed_at+interval '1 hour'"},
		"another binding":           {sql: "UPDATE repo_queue_settings SET land_binding='x'"},
		"another policy":            {sql: "UPDATE repo_queue_settings SET land_policy='x'"},
		"another repository's seal": {sql: "UPDATE repo_queue_settings SET repo='example.com/group/moved'", rig: func(g *releaseRig) { g.k.repo = "example.com/group/moved" }},
		"another setup":             {rig: func(g *releaseRig) { g.a.binding = "x" }},
		"other rules":               {rig: func(g *releaseRig) { g.a.policy = "x" }},
		"a setup with no name":      {rig: func(g *releaseRig) { g.a.binding = "" }},
		"no key":                    {with: func(e *Engine) { e.SecretBox = nil }},
		"no settings":               {sql: "DELETE FROM repo_queue_settings"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			if got := g.gate(g.engine()); got != ReleasesLand {
				t.Fatalf("confirmed, and %s", got)
			}
			if tc.sql != "" {
				g.exec(tc.sql)
			}
			if tc.rig != nil {
				tc.rig(g)
			}
			e := g.engine()
			if tc.with != nil {
				tc.with(e)
			}
			if got := g.gate(e); got != ReleasesOff {
				t.Fatalf("the gate is %s", got)
			}
		})
	}
	g := releaseFixture(t, "true")
	if _, err := NewEngine(g.p, nil).ReleaseGate(t.Context(), 1, g.k.repo); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a server with no setup: %v", err)
	}
}

func TestReleaseGateDrains(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.exec("INSERT INTO repo_merge_trains(account_id,repo,mode,state,release_phase,release_lane,created_at) VALUES(1,$1,'land','releasing','assembling','shared',now())", g.k.repo)
	g.exec("UPDATE repo_queue_settings SET mode='shadow'")
	for phase, want := range map[string]ReleaseGate{"assembling": ReleasesOff, "ready": ReleasesOff, "reserved": ReleasesOff, "pushing": ReleasesDraining,
		"uncertain": ReleasesDraining, "deploying": ReleasesDraining, "watching": ReleasesDraining, "stopped": ReleasesDraining} {
		g.exec("UPDATE repo_merge_trains SET release_phase=$1", phase)
		if got := g.gate(g.engine()); got != want {
			t.Errorf("%s: %s, want %s", phase, got, want)
		}
	}
}

// With releases off, a server that is set up for them treats every ordinary land as one that is not.
func TestReleasesOffIsAsNotSetUp(t *testing.T) {
	t.Parallel()
	runIDs, commits := regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`), regexp.MustCompile(`[0-9a-f]{7,40}`)
	type result struct{ v1, landed, none, leases, requests string }
	run := func(t *testing.T, bound bool, sql string) result {
		t.Helper()
		g := releaseFixture(t, "true")
		if sql != "" {
			g.exec(sql)
		}
		e := g.engine()
		if !bound {
			e = NewEngine(g.p, e.Now)
			e.Version = "current"
		}
		// A reservation from when releases were on holds nobody up.
		old := g.add("second", "older", "new")
		g.exec(`INSERT INTO repo_land_leases(account_id,repo,worker_run_id,worker_base,worker_head,release_lane,expires_at) VALUES(1,$1,$2,$3,$4,'shared',now()+interval '1 hour')`,
			g.k.repo, old, g.base, g.heads[old])
		ctx := WithCallerAgentID(t.Context(), "operator")
		var r result
		says := func(msg string, err error) string {
			if err != nil {
				msg = "error: " + err.Error()
			}
			return commits.ReplaceAllString(runIDs.ReplaceAllString(msg, "RUN"), "SHA")
		}
		one := g.add("first", "one", "new")
		check := &runner.LandCheck{Head: g.heads[one], Approved: g.heads[one], Base: g.base, From: g.base, Branch: "stable", Tested: true}
		r.v1 = says(e.MoveRun(ctx, "builder", one, Move{Move: "land", Check: check}))
		r.landed = says(e.MoveRun(ctx, "builder", one, Move{Move: "landed", Landed: &LandReport{Base: g.base, Landed: g.heads[one], Files: 1}}))
		bare := g.add("first", "bare", "new")
		g.exec("DELETE FROM signoff_changes WHERE run_id=$1", bare)
		r.none = says(e.MoveRun(ctx, "builder", bare, Move{Move: "land"}))
		box := g.add("container", "box", "new")
		if _, err := e.MoveRun(WithRunnerReport(ctx, RunnerReport{Head: g.heads[box], HasDelivery: true}), "builder", box, Move{Move: "land"}); err != nil {
			t.Fatal(err)
		}
		r.leases = g.one(`SELECT string_agg(CASE WHEN run_id IS NOT NULL THEN 'container' ELSE 'other' END||' '||coalesce(release_lane,'-'),',') FROM repo_land_leases WHERE released_at IS NULL`)
		r.requests = g.one("SELECT string_agg(status,',') FROM repo_land_requests")
		if n := g.one("SELECT count(*)::text FROM commands WHERE kind='merge_queue_release'"); n != "0" {
			t.Errorf("%s release commands", n)
		}
		if g.tip() != g.base {
			t.Error("pushed")
		}
		return r
	}
	want := run(t, false, "")
	if !strings.Contains(want.v1, "Push now") || want.leases != "container -" {
		t.Fatalf("not set up: %+v", want)
	}
	for _, sql := range []string{"UPDATE repo_queue_settings SET mode='shadow'", "UPDATE repo_queue_settings SET mode='off'", "UPDATE repo_queue_settings SET land_seal=NULL",
		"UPDATE repo_queue_settings SET file_mode='shadow'", "UPDATE repo_queue_settings SET stopped=true,stopped_at=now()"} {
		if got := run(t, true, sql); got != want {
			t.Errorf("%s:\n%+v\nwant\n%+v", sql, got, want)
		}
	}
}

// Nobody hands a change over, and no host is asked or given anything, while releases are off.
func TestReleasesOffStartNothing(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{"UPDATE repo_queue_settings SET mode='shadow'", "UPDATE repo_queue_settings SET land_seal=NULL"} {
		g := releaseFixture(t, "true")
		g.hand(g.add("first", "one", "new"))
		g.until("ready")
		g.exec(sql)
		if g.ask(g.add("second", "two", "new")) == nil {
			t.Error("took a handover")
		}
		for range 3 {
			g.tick()
		}
		if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_land_leases") != "0" || g.one("SELECT status FROM repo_land_requests") != landCanceled ||
			g.one("SELECT release_phase FROM repo_merge_trains WHERE release_phase IS NOT NULL") != "blocked" {
			t.Errorf("%s: a release went on", sql)
		}
	}
}

// silent has its host unable to read the branch, until the function it returns is called.
func (g *releaseRig) silent() func() {
	remote := g.a.host.Remote
	g.a.host.Remote += "-gone"
	return func() { g.a.host.Remote = remote }
}

func (g *releaseRig) landV1(id string) (string, error) {
	check := &runner.LandCheck{Head: g.heads[id], Approved: g.heads[id], Base: g.base, From: g.base, Branch: "stable", Tested: true}
	return g.engine().MoveRun(WithCallerAgentID(g.t.Context(), "operator"), "builder", id, Move{Move: "land", Check: check})
}

func TestOrdinaryLandWaitsOnlySoLong(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"no answer", "another worktree", "draining"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			id := g.add("first", "one", "new")
			switch kind {
			case "no answer":
				g.silent()
			case "another worktree":
				if _, err := g.landV1(g.add("second", "two", "new")); err != nil {
					t.Fatal(err)
				}
			case "draining":
				if _, err := g.landV1(g.add("second", "two", "new")); err != nil {
					t.Fatal(err)
				}
				g.exec("INSERT INTO repo_merge_trains(account_id,repo,mode,state,release_phase,release_lane,created_at) VALUES(1,$1,'land','releasing','stopped','shared',now())", g.k.repo)
				g.exec("UPDATE repo_queue_settings SET mode='shadow'")
			}
			for range 2 {
				if msg, err := g.landV1(id); err == nil || !strings.Contains(err.Error(), "Do not push") {
					t.Fatalf("%s %v", msg, err)
				}
			}
			if n := g.one("SELECT count(*)::text FROM workflow_run_events WHERE run_id=$1 AND kind='land_waiting'", id); n != "1" {
				t.Fatalf("%s notes of the wait", n)
			}
			g.now = g.now.Add(sharedLeaseWait - time.Second)
			if _, err := g.landV1(id); err == nil {
				t.Fatal("landed too early")
			}
			g.now = g.now.Add(time.Second)
			msg, err := g.landV1(id)
			if err != nil || !strings.Contains(msg, "Push now") || !strings.Contains(msg, "lands without the merge queue's reservation") {
				t.Fatalf("%s %v", msg, err)
			}
			if _, err := g.engine().MoveRun(WithCallerAgentID(t.Context(), "operator"), "builder", id, Move{Move: "landed", Landed: &LandReport{Base: g.base, Landed: g.heads[id], Files: 1}}); err != nil {
				t.Fatal("its report was refused", err)
			}
			if n := g.one("SELECT count(*)::text FROM repo_land_leases WHERE worker_run_id=$1 AND released_at IS NULL", id); n != "0" {
				t.Fatal("it holds a reservation")
			}
		})
	}
	// The limit is the setup's to change, and a push that nothing can confirm is not held for longer.
	g := releaseFixture(t, "true")
	g.a.wait = time.Minute
	id := g.add("first", "one", "new")
	if _, err := g.landV1(id); err != nil {
		t.Fatal(err)
	}
	g.silent()
	report := func() error {
		_, err := g.engine().MoveRun(WithCallerAgentID(t.Context(), "operator"), "builder", id, Move{Move: "landed", Landed: &LandReport{Base: g.base, Landed: g.heads[id], Files: 1}})
		return err
	}
	if report() == nil {
		t.Fatal("took a report at once that nothing confirms")
	}
	g.now = g.now.Add(time.Minute)
	if err := report(); err != nil || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "0" {
		t.Fatal("the reservation outlived the wait", err)
	}
}

// A release that goes on is waited for however long it takes: a push now would end its watch.
func TestOrdinaryLandWaitsForARunningRelease(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.hand(g.add("second", "two", "new"))
	g.until("ready")
	g.reserve()
	id := g.add("first", "one", "new")
	for range 3 {
		if _, err := g.landV1(id); err == nil {
			t.Fatal("landed over a release")
		}
		g.now = g.now.Add(sharedLeaseWait)
	}
}

// overdue has the release that is prepared pass the time for which it keeps ordinary landings waiting.
func (g *releaseRig) overdue() {
	g.t.Helper()
	g.exec("UPDATE repo_merge_trains SET created_at=$1 WHERE state='releasing'", g.now.Add(-releaseHoldLimit))
}

func (g *releaseRig) turn(mode string) error {
	return g.engine().SetQueue(g.t.Context(), releaseOwner(), QueueSettingsChange{Repo: g.k.repo, Mode: &mode})
}

func TestTurningReleasesOff(t *testing.T) {
	t.Parallel()
	const live = "SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL"
	for _, mode := range []string{runner.QueueOff, runner.QueueShadow} {
		g := releaseFixture(t, "true")
		g.hand(g.add("second", "two", "new"))
		g.until("ready")
		g.overdue()
		if _, err := g.landV1(g.add("first", "one", "new")); err != nil || g.one(live) != "1" {
			t.Fatal("no reservation", err)
		}
		if err := g.turn(mode); err != nil {
			t.Fatal(err)
		}
		if g.one(live) != "0" || g.gate(g.engine()) != ReleasesOff || g.one("SELECT release_phase FROM repo_merge_trains WHERE release_phase IS NOT NULL") != "blocked" ||
			g.one("SELECT status FROM repo_land_requests WHERE handover IS NOT NULL") != landCanceled ||
			g.one("SELECT (num_nonnulls(land_confirmed_at,land_confirmed_write,land_binding,land_policy,land_seal)=0)::text FROM repo_queue_settings") != "true" {
			t.Fatalf("%s left something on", mode)
		}
	}
	// A push that was allowed keeps its hold, and is followed to its end.
	g := releaseFixture(t, "true")
	g.hand(g.add("first", "one", "new"))
	g.until("ready")
	id := g.reserve()
	if _, err := g.engine().beginTrainPush(t.Context(), g.k, g.a, id); err != nil {
		t.Fatal(err)
	}
	if err := g.turn(runner.QueueOff); err != nil {
		t.Fatal(err)
	}
	if g.one(live) != "1" || g.gate(g.engine()) != ReleasesDraining || g.one("SELECT release_phase FROM repo_merge_trains WHERE release_phase IS NOT NULL") != "pushing" {
		t.Fatal("lost a push that may be under way")
	}
	// One that was only reserved is not sent any more.
	g = releaseFixture(t, "true")
	g.hand(g.add("first", "one", "new"))
	g.until("ready")
	id = g.reserve()
	if err := g.turn(runner.QueueOff); err != nil {
		t.Fatal(err)
	}
	if err := g.engine().dispatchTrain(t.Context(), g.k, g.a, id); err != nil || g.tip() != g.base || g.one(live) != "0" {
		t.Fatal("sent after it was turned off", err)
	}
	if g.one("SELECT (lease_id IS NULL)::text FROM repo_land_requests") != "true" {
		t.Fatal("the request still names the reservation")
	}
	g.tick()
	g.wantTold(g.one("SELECT run_id::text FROM repo_land_requests"), 0, "pushed nothing of it", "the owner turned landing off")
}

// A server that was set up for releases may start without its settings. Off cleans up all the same.
func TestTurningReleasesOffUnbound(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.hand(g.add("second", "two", "new"))
	g.until("ready")
	g.overdue()
	if _, err := g.landV1(g.add("first", "one", "new")); err != nil {
		t.Fatal(err)
	}
	e, off := NewEngine(g.p, func() time.Time { return g.now }), runner.QueueOff
	if err := e.SetQueue(t.Context(), releaseOwner(), QueueSettingsChange{Repo: g.k.repo, Mode: &off}); err != nil {
		t.Fatal(err)
	}
	if got := g.one(`SELECT (SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL)||' '||(SELECT status FROM repo_land_requests WHERE handover IS NOT NULL)||' '||
		(SELECT release_phase FROM repo_merge_trains WHERE release_phase IS NOT NULL)`); got != "0 "+landCanceled+" blocked" {
		t.Fatal("left behind: ", got)
	}
}

// Off and a land that is about to reserve the branch: whichever comes first, no reservation is left.
func TestTurningReleasesOffDuringALand(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id := g.add("first", "one", "new")
	hold, err := g.p.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(context.Background()) }()
	if err := lockLandRepo(t.Context(), hold, g.k); err != nil {
		t.Fatal(err)
	}
	land, off := make(chan error, 1), make(chan error, 1)
	waiting := func(n string) {
		t.Helper()
		for range 500 {
			if g.one("SELECT count(*)::text FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())") == n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("not %s waiting", n)
	}
	go func() { _, err := g.landV1(id); land <- err }()
	waiting("1") // it saw releases on
	go func() { off <- g.turn(runner.QueueOff) }()
	waiting("2")
	if err := hold.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-off; err != nil {
		t.Fatal(err)
	}
	if err := <-land; err != nil {
		t.Fatal(err)
	}
	if n := g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL"); n != "0" {
		t.Fatalf("%s reservations outlive it", n)
	}
}

// retriedAfterTimeout is a run that once was told to push without a reservation, was rejected, and has now
// reserved its next push, to dir's commit. old is the range of the first.
func retriedAfterTimeout(t *testing.T) (g *releaseRig, id, dir string, old LandReport) {
	t.Helper()
	g = releaseFixture(t, "true")
	id = g.add("first", "one", "new")
	old = LandReport{Base: g.base, Landed: g.heads[id], Files: 1}
	back := g.silent()
	if _, err := g.landV1(id); err == nil {
		t.Fatal("landed at once")
	}
	g.now = g.now.Add(sharedLeaseWait)
	if msg, err := g.landV1(id); err != nil || !strings.Contains(msg, "without the merge queue's reservation") {
		t.Fatal(msg, err)
	}
	back()
	// Someone else's push came first. It rebases, and lands with the host there again.
	g.commitToBase(map[string]string{"theirs": "x"})
	dir = t.TempDir()
	g.git(dir, "clone", "-q", g.a.host.Remote, ".")
	putReleaseFile(t, dir, "one", "new")
	g.git(dir, "add", ".")
	g.git(dir, "commit", "-qm", "rebased")
	g.heads[id] = g.git(dir, "rev-parse", "HEAD")
	g.exec("UPDATE signoff_changes SET sha=$2 WHERE run_id=$1", id, g.heads[id])
	if msg, err := g.landV1(id); err != nil || strings.Contains(msg, "without the merge queue's reservation") {
		t.Fatal(msg, err)
	}
	if g.one(liveLeases) != "1" {
		t.Fatal("no reservation")
	}
	return g, id, dir, old
}

const liveLeases = "SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL"

func (g *releaseRig) landed(id string, l LandReport) error {
	_, err := g.engine().MoveRun(WithCallerAgentID(g.t.Context(), "operator"), "builder", id, Move{Move: "landed", Landed: &l})
	return err
}

func TestAnOldTimeoutLeavesNoReservation(t *testing.T) {
	t.Parallel()
	g, id, dir, _ := retriedAfterTimeout(t)
	push := LandReport{Base: g.base, Landed: g.heads[id], Files: 1}
	g.git(dir, "push", "-q", "origin", "HEAD:stable")
	if err := g.landed(id, push); err != nil {
		t.Fatal(err)
	}
	if n := g.one(liveLeases); n != "0" {
		t.Fatalf("%s reservations are stranded", n)
	}
}

// The timeout before a reservation is not one of the report after it, and is for no other push.
func TestAnOldTimeoutSettlesNoNewReservation(t *testing.T) {
	t.Parallel()
	g, id, dir, old := retriedAfterTimeout(t)
	push := LandReport{Base: g.base, Landed: g.heads[id], Files: 1}
	g.git(dir, "push", "-q", "origin", "HEAD:stable")
	g.silent()
	refused := func(what string, l LandReport) {
		t.Helper()
		if g.landed(id, l) == nil || g.one(liveLeases) != "1" {
			t.Fatal(what)
		}
	}
	refused("the first report did not wait", push)
	refused("the old range settled it", old)
	g.now = g.now.Add(sharedLeaseWait - time.Second)
	refused("it did not wait its own time", push)
	g.now = g.now.Add(time.Second)
	refused("the old range settled it after the wait", old)
	if err := g.landed(id, push); err != nil || g.one(liveLeases) != "0" {
		t.Fatal("the report never ends", err)
	}
	// Once the reservation is gone some other way, the first push's exception does not count again.
	g, id, _, old = retriedAfterTimeout(t)
	g.exec("UPDATE repo_land_leases SET released_at=now()")
	g.silent()
	if g.landed(id, old) == nil {
		t.Fatal("an old exception came back")
	}
}

// A push that was allowed without a reservation is that one push, however long its host stays silent.
func TestAnUnsharedPushIsOneRange(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	id, other := g.add("first", "one", "new"), g.add("second", "two", "new")
	g.silent()
	if _, err := g.landV1(id); err == nil {
		t.Fatal("landed at once")
	}
	g.now = g.now.Add(sharedLeaseWait)
	if _, err := g.landV1(id); err != nil {
		t.Fatal(err)
	}
	const events = "SELECT string_agg(kind,',' ORDER BY id) FROM workflow_run_events WHERE run_id=$1"
	before := g.one(events, id)
	for _, wait := range []time.Duration{0, 2 * sharedLeaseWait} {
		g.now = g.now.Add(wait)
		if err := g.landed(id, LandReport{Base: g.base, Landed: g.heads[other], Files: 1}); err == nil || g.one(events, id) != before {
			t.Fatalf("took a report of another push: %v, %s", err, g.one(events, id))
		}
	}
	if err := g.landed(id, LandReport{Base: g.base, Landed: g.heads[id], Files: 1}); err != nil {
		t.Fatal("refused the push it was told to make", err)
	}
}

// Work that is not sent yet needs releases to be on as it goes out, also while an earlier release is watched.
func TestStoppedQueueSendsNoQueuedWork(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	s.built()
	c := s.sent("test")
	if err := s.sign(c); err != nil {
		t.Fatal(err)
	}
	s.exec("INSERT INTO repo_merge_trains(account_id,repo,mode,state,release_phase,release_lane,created_at) VALUES(1,$1,'land','releasing','watching','shared',now()-interval '1 hour')", s.k.repo)
	s.exec("UPDATE repo_queue_settings SET stopped=true,stopped_at=now()")
	if got := s.gate(s.e); got != ReleasesDraining {
		t.Fatalf("the gate is %s", got)
	}
	if s.sign(c) == nil {
		t.Fatal("the next test went out after the stop")
	}
}

// Nothing starts once the server ends, whichever kind of work would start it.
func TestWaitReleasesStartsNothingMore(t *testing.T) {
	t.Parallel()
	s := newSignedRig(t, 0)
	c := s.sent("assemble")
	a := s.a
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			_ = s.e.trainCommandDone(context.Background(), c)
		}
	}()
	if err := s.e.WaitReleases(s.ctx); err != nil {
		t.Fatal(err)
	}
	<-done
	if a.sampling.spawn(a.workers, func() { t.Error("a worker started") }) || a.sampling.spawn(&a.sampling.passes, func() { t.Error("a pass started") }) {
		t.Fatal("work starts after the end")
	}
}

func (g *releaseRig) checked(e *Engine, c secretbroker.ReleaseAppCheck) {
	g.t.Helper()
	c.Binding = g.a.binding
	if err := e.SaveReleaseCheck(g.t.Context(), releaseOwner(), g.k.repo, c); err != nil {
		g.t.Fatal(err)
	}
}

func TestTurningReleasesOn(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	ctx, land := t.Context(), runner.QueueLand
	if err := g.turn(runner.QueueShadow); err != nil {
		t.Fatal(err)
	}
	owner := releaseOwner()
	owner.Confirmed = true
	good := QueueSettingsChange{Repo: g.k.repo, Mode: &land, Password: "a-made-up-password", LandBinding: g.a.confirmationToken()}
	refused := func(what string, a QueueActor, c QueueSettingsChange, e *Engine, says string) {
		t.Helper()
		err := e.SetQueue(ctx, a, c)
		var no *Refusal
		if !errors.As(err, &no) || !strings.Contains(no.Msg, says) || g.gate(g.engine()) != ReleasesOff {
			t.Errorf("%s: %v", what, err)
		}
	}
	e := g.engine()
	refused("no check", owner, good, e, "Check the release login first.")
	g.checked(e, secretbroker.ReleaseAppCheck{Reason: "not right"})
	refused("a bad check", owner, good, e, "Check the release login first.")
	g.checked(e, secretbroker.ReleaseAppCheck{OK: true})
	g.now = g.now.Add(releaseCheckGood + time.Second)
	refused("an old check", owner, good, g.engine(), "Check the release login first.")
	e = g.engine()
	g.checked(e, secretbroker.ReleaseAppCheck{OK: true})
	stale := good
	stale.LandBinding = "x"
	refused("another setup", owner, stale, e, "The release setup changed. Reload the page.")
	refused("no password", releaseOwner(), good, e, "only the owner")
	noSession := owner
	noSession.SessionID = ""
	refused("no session", noSession, good, e, "only the owner")
	refused("a bot", QueueActor{Account: 1, BotID: "helper", SessionID: "x", Confirmed: true}, good, e, "only the owner")
	keyless := g.engine()
	keyless.SecretBox = nil
	refused("no key", owner, good, keyless, "no key")
	g.exec("UPDATE repo_queue_settings SET file_mode='shadow'")
	refused("the file", owner, good, e, "does not say mode land")
	g.exec("UPDATE repo_queue_settings SET file_mode='land'")
	unbound := NewEngine(g.p, e.Now)
	unbound.SecretBox = e.SecretBox
	refused("no setup", owner, good, unbound, "not set up")

	if err := e.SetQueue(ctx, owner, good); err != nil || g.gate(e) != ReleasesLand {
		t.Fatal(err)
	}
	if n := g.one(`SELECT ((SELECT count(*) FROM repo_queue_events WHERE strpos(text,'made-up')>0 OR strpos(text,'assword')>0)
		+(SELECT count(*) FROM audit WHERE strpos(data::text,'made-up')>0))::text`); n != "0" {
		t.Fatal("the password was kept")
	}
	// Saving the bots, with the mode as the form shows it or without, leaves landing on and its start as it was.
	since := g.one("SELECT land_confirmed_at::text FROM repo_queue_settings")
	none := []string{}
	for _, mode := range []*string{nil, &land} {
		g.now = g.now.Add(time.Minute)
		e = g.engine()
		if err := e.SetQueue(ctx, releaseOwner(), QueueSettingsChange{Repo: g.k.repo, Mode: mode, StopBotSlugs: &none}); err != nil {
			t.Fatal(err)
		}
		if g.gate(e) != ReleasesLand || g.one("SELECT land_confirmed_at::text FROM repo_queue_settings") != since ||
			g.one("SELECT (land_confirmed_write=updated_at)::text FROM repo_queue_settings") != "true" {
			t.Fatal("saving the bots turned landing off")
		}
	}
	// It does not bring back a confirmation that is over.
	g.exec("UPDATE repo_queue_settings SET updated_at=updated_at+interval '1 second'")
	over := g.one("SELECT updated_at::text FROM repo_queue_settings")
	if err := e.SetQueue(ctx, releaseOwner(), QueueSettingsChange{Repo: g.k.repo, StopBotSlugs: &none}); err != nil || g.gate(e) != ReleasesOff {
		t.Fatal("saving the bots turned landing on", err)
	}
	if got := g.one("SELECT num_nonnulls(land_confirmed_at,land_confirmed_write,land_binding,land_policy,land_seal)||' '||(updated_at>$1::timestamptz) FROM repo_queue_settings", over); got != "0 true" {
		t.Fatalf("what is over is kept, or the write is not the latest: %s", got)
	}
}

func TestReleaseStatus(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.a.walled = false
	ctx := t.Context()
	codes := func(e *Engine) (string, ReleaseStatus) {
		t.Helper()
		s, err := e.ReleaseStatus(ctx, 1, g.k.repo)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, n := range s.Needs {
			if n.Text == "" || n.Who != NeedOwner && n.Who != NeedSetup {
				t.Errorf("%+v", n)
			}
			out = append(out, n.Code)
		}
		return strings.Join(out, " "), s
	}
	// The stored mode says land all along; only the gate says whether it is so.
	bare := NewEngine(g.p, nil)
	bare.ReleaseSetup.Missing = []string{"RELEASE_HOSTS"}
	if got, s := codes(bare); got != "server_setup" || s.Gate != ReleasesOff || !strings.Contains(s.Needs[0].Text, "RELEASE_HOSTS") {
		t.Fatalf("not set up: %s %+v", got, s)
	}
	if got, s := codes(g.engine()); got != "" || s.Gate != ReleasesLand || s.Binding != g.a.confirmationToken() || !slices.Contains(s.Notices, NoticeNoWall) {
		t.Fatalf("on: %s %+v", got, s)
	}
	g.exec("UPDATE repo_queue_settings SET updated_at=updated_at+interval '1 second'")
	if got, s := codes(g.engine()); got != "check_login confirm" || s.Gate != ReleasesOff || !slices.Contains(s.Notices, noticeStale) {
		t.Fatalf("stale: %s %+v", got, s)
	}
	g.checked(g.engine(), secretbroker.ReleaseAppCheck{OK: true})
	if got, s := codes(g.engine()); got != "confirm" || !slices.Contains(s.Notices, noticeStale) {
		t.Fatalf("stale, and ready to confirm again: %s %+v", got, s)
	}
	g.exec("UPDATE repo_queue_settings SET land_check=NULL,land_checked_at=NULL")
	g.exec("UPDATE repo_queue_settings SET mode='shadow',file_mode='shadow'")
	g.exec("UPDATE hosts SET client_version='old'")
	e := g.engine()
	e.SecretBox, e.ReleaseSetup = nil, ReleaseSetup{Missing: []string{"X"}, RulesDiffer: func(context.Context, string) bool { return true }}
	if got, _ := codes(e); got != "server_setup no_sealing_key no_host file_mode rules_differ check_login confirm" {
		t.Fatalf("all: %s", got)
	}
	g.exec("UPDATE repo_queue_settings SET file_mode='land'")
	g.exec("UPDATE hosts SET client_version='current'")
	e = g.engine()
	g.checked(e, secretbroker.ReleaseAppCheck{Reason: "The release App's key is missing."})
	for _, signs := range []bool{false, true} {
		e.ReleaseSetup.Signs = func(context.Context, RowQuerier, string) (bool, error) { return signs, nil }
		if got, _ := codes(e); strings.Contains(got, "proxy") == signs || strings.Contains(got, "no_host") {
			t.Fatalf("commands are signed %v: %s", signs, got)
		}
	}
	e.ReleaseSetup.Signs = nil
	if got, s := codes(e); got != "login confirm" || s.Needs[0].Text != "The release App's key is missing." {
		t.Fatalf("a bad login: %s %+v", got, s)
	}
	g.exec("UPDATE repo_queue_settings SET land_checked_at=land_checked_at+interval '1 minute'")
	if got, _ := codes(e); got != "check_login confirm" {
		t.Fatalf("a check from the future: %s", got)
	}
	g.checked(e, secretbroker.ReleaseAppCheck{OK: true, Branch: &secretbroker.ReleaseBranch{OK: true, Bypass: secretbroker.ReleaseBypassUnknown}})
	if got, s := codes(e); got != "confirm" || !slices.Contains(s.Notices, noticeBypass) || slices.Contains(s.Notices, noticeStale) {
		t.Fatalf("ready: %s %+v", got, s)
	}
	g.exec("INSERT INTO repo_merge_trains(account_id,repo,mode,state,release_phase,release_lane,created_at) VALUES(1,$1,'land','releasing','pushing','shared',now())", g.k.repo)
	if _, s := codes(e); s.Gate != ReleasesDraining || !slices.Contains(s.Notices, noticeOneSent) {
		t.Fatalf("draining: %+v", s)
	}
	if _, err := e.ReleaseStatus(ctx, 1, "example.com/group/none"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if e.SaveReleaseCheck(ctx, QueueActor{Account: 1, BotID: "x"}, g.k.repo, secretbroker.ReleaseAppCheck{OK: true}) == nil {
		t.Fatal("a bot saved a check")
	}
}

func TestBindReleases(t *testing.T) {
	t.Parallel()
	rules := runner.ReleaseRules{Branch: "main", Lane: "shared"}
	host := func(name string, change func(*runner.TrainTarget)) ReleaseHost {
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		target := runner.TrainTarget{Account: 1, Repo: "github.com/acme/app", Host: name, Version: "v1", Branch: "main", Lane: "shared", GitHubRepoID: 7, Authority: "pin", PolicyDigest: runner.TrainDigest(rules)}
		if change != nil {
			change(&target)
		}
		return ReleaseHost{Name: name, Signer: &fleet.TrainSigner{Target: target, Key: key}}
	}
	good := ReleaseSettings{Account: 1, Repo: "github.com/acme/app", Branch: "main", AppID: "42", Rules: rules, Hosts: []ReleaseHost{host("builder", nil), host("second", nil)}}
	engine := func() *Engine {
		e := NewEngine(nil, nil)
		e.Version = "v1"
		return e
	}
	for name, change := range map[string]func(*ReleaseSettings){
		"no account":    func(s *ReleaseSettings) { s.Account = 0 },
		"no repository": func(s *ReleaseSettings) { s.Repo = "" },
		"no App":        func(s *ReleaseSettings) { s.AppID = "" },
		"other branch":  func(s *ReleaseSettings) { s.Branch = "next" },
		"no host":       func(s *ReleaseSettings) { s.Hosts = nil },
		"no signer":     func(s *ReleaseSettings) { s.Hosts = []ReleaseHost{{Name: "builder"}} },
		"twice":         func(s *ReleaseSettings) { s.Hosts = []ReleaseHost{good.Hosts[0], good.Hosts[0]} },
		"another version": func(s *ReleaseSettings) {
			s.Hosts = []ReleaseHost{host("builder", func(t *runner.TrainTarget) { t.Version = "v0" })}
		},
		"another's":   func(s *ReleaseSettings) { s.Hosts = []ReleaseHost{{Name: "builder", Signer: good.Hosts[1].Signer}} },
		"other rules": func(s *ReleaseSettings) { s.Rules.Watch = "1h" },
	} {
		s := good
		change(&s)
		if e := engine(); e.BindReleases(t.Context(), s) == nil || e.releasesBound() {
			t.Errorf("%s: accepted", name)
		}
	}
	e := engine()
	if err := e.BindReleases(t.Context(), good); err != nil {
		t.Fatal(err)
	}
	a, ok := e.binding(queueRepo{1, good.Repo})
	if !ok || !slices.Equal(a.hosts(), []string{"builder", "second"}) || a.binding != good.Binding() || a.policy != good.Policy() || a.binding == "" {
		t.Fatalf("%+v", a)
	}
	if e.BindReleases(t.Context(), good) == nil {
		t.Fatal("set up twice")
	}
	keys := map[string]ed25519.PublicKey{}
	for _, h := range good.Hosts {
		keys[h.Name] = h.Signer.Key.Public().(ed25519.PublicKey)
	}
	if good.Binding() != secretbroker.ReleaseBinding("42", 1, good.Repo, "main", keys) {
		t.Fatal("the server and the broker name the setup differently")
	}
	if err := e.WaitReleases(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestResolveStuckTrain(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"not there", "there, host back", "there, host gone", "there, unsigned", "there, range lost", "unknown, not there"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			g := releaseFixture(t, "true")
			ctx := t.Context()
			run := g.add("first", "one", "new")
			g.hand(run)
			g.until("ready")
			id := g.reserve()
			asked := 0
			var broken error
			engine := func() *Engine {
				e := g.engine()
				if kind == "there, unsigned" {
					e.ReleaseSetup.Signs = func(context.Context, RowQuerier, string) (bool, error) { return false, nil }
				}
				e.MainTip = func(_ context.Context, repo, branch, commit string) (bool, error) {
					asked++
					if repo != g.k.repo || branch != "stable" || commit != g.one("SELECT tip_sha FROM repo_merge_trains WHERE id=$1", id) {
						t.Errorf("asked of %s %s %s", repo, branch, commit)
					}
					return !strings.HasSuffix(kind, "not there"), broken
				}
				return e
			}
			refused := func(what string, a QueueActor, id, says string) {
				t.Helper()
				if err := engine().ResolveStuckTrain(ctx, a, id, ""); err == nil || !strings.Contains(err.Error(), says) {
					t.Errorf("%s: %v", what, err)
				}
			}
			refused("not sent", releaseOwner(), id, "no push with an unknown result")
			// The original host could sign. Only its returning stream lost signing.
			if sent, err := g.engine().beginTrainPush(ctx, g.k, g.a, id); err != nil || sent.ID != id {
				t.Fatalf("push was not authorized: %v", err)
			}
			refused("just sent", releaseOwner(), id, "may still be accepted")
			if kind == "unknown, not there" {
				// Its command ends after its permission does, and counts too.
				g.exec("UPDATE repo_merge_trains SET release_phase='uncertain' WHERE id=$1", id)
				g.exec(`WITH c AS (INSERT INTO commands(host,kind,args,created_at,expires_at) VALUES('builder','merge_queue_release','{}',now(),$2) RETURNING id)
					UPDATE repo_merge_trains SET command_id=(SELECT id FROM c) WHERE id=$1`, id, g.now.Add(5*time.Minute))
				g.now = g.now.Add(time.Minute + stuckAfter)
				refused("before the command ends", releaseOwner(), id, "may still be accepted")
				g.now = g.now.Add(2 * time.Minute)
			}
			phase := g.one("SELECT release_phase FROM repo_merge_trains WHERE id=$1", id)
			g.now = g.now.Add(time.Minute + stuckAfter - time.Second)
			refused("a moment too early", releaseOwner(), id, "may still be accepted")
			if asked != 0 {
				t.Fatal("looked at the branch while the push could be accepted")
			}
			g.now = g.now.Add(time.Second)
			refused("a bot", QueueActor{Account: 1, BotID: "helper", SessionID: "x", Username: "owner"}, id, "only the owner")
			refused("no session", QueueActor{Account: 1, Username: "owner"}, id, "only the owner")
			refused("another account", QueueActor{Account: 2, Username: "other", SessionID: "x"}, id, "not found")
			refused("no release", releaseOwner(), "00000000-0000-4000-8000-000000000001", "not found")
			if err := g.engine().ResolveStuckTrain(ctx, releaseOwner(), id, ""); err == nil {
				t.Error("settled with nothing to read the branch")
			}
			broken = errors.New("no answer")
			refused("a branch that cannot be read", releaseOwner(), id, "could not be read")
			broken = nil
			if g.one("SELECT release_phase FROM repo_merge_trains WHERE release_phase IS NOT NULL") != phase || g.one("SELECT count(*)::text FROM repo_land_leases WHERE released_at IS NULL") != "1" {
				t.Fatal("a refusal changed something")
			}
			if kind == "there, host gone" {
				g.exec("UPDATE hosts SET connected=false,last_seen=now()-interval '1 day'")
			}
			if kind == "there, range lost" {
				g.a.host.Dir = t.TempDir()
			}
			if err := engine().ResolveStuckTrain(ctx, releaseOwner(), id, "the machine burned down"); err != nil {
				t.Fatal(err)
			}
			if mode := g.one("SELECT effective_mode FROM merge_queue_release_status WHERE repository=$1", g.k.repo); mode != string(g.gate(engine())) {
				t.Errorf("resolution left status at %s", mode)
			}
			got := g.one(`SELECT t.release_phase||' '||q.status||' '||(q.lease_id IS NOT NULL)||' '||(coalesce(q.landed_sha,'')=t.tip_sha)||' '
				||(SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL)||' '||(SELECT stopped FROM repo_queue_settings) FROM repo_merge_trains t, repo_land_requests q WHERE t.id=$1`, id)
			unwatched := strings.HasPrefix(kind, "there,") && kind != "there, host back"
			want := "blocked canceled false false 0 false"
			if unwatched {
				want = "closed failed true true 0 true"
			} else if kind == "there, host back" {
				want = "deploying landing true true 1 false"
			}
			if got != want {
				t.Fatalf("%s, want %s", got, want)
			}
			if g.one("SELECT (SELECT count(*) FROM audit WHERE action='merge_queue.resolve_stuck' AND result='done' AND strpos(data::text,'burned down')=0)||' '||(SELECT count(*) FROM repo_queue_events WHERE kind='settings' AND strpos(text,'burned down')>0)") != "1 1" {
				t.Fatal("not audited, or the owner's words are in audit and not in the queue's event")
			}
			if n := g.one("SELECT count(*)::text FROM audit WHERE action='merge_queue.resolve_stuck' AND strpos(data::text,'Nobody watched')>0"); (n == "1") != unwatched {
				t.Fatal("the record does not say whether the deployment was watched")
			}
			if g.tip() != g.base || g.one("SELECT count(*)::text FROM repo_merge_train_steps WHERE kind='push'") != "0" {
				t.Fatal("settling it pushed")
			}
			refused("a second time", releaseOwner(), id, "release")
			if strings.HasSuffix(kind, "not there") {
				// Its change can be handed over again, and is pushed once.
				g.hand(run)
				g.until("watching")
				if g.git(g.a.host.Remote, "rev-list", "--count", g.base+"..stable") != "1" {
					t.Fatal("not pushed exactly once")
				}
			}
		})
	}
}

// The seal opens only for the row it was made for.
func TestReleaseSealIsOfItsRow(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	var seal []byte
	if err := g.p.QueryRow(t.Context(), "SELECT land_seal FROM repo_queue_settings").Scan(&seal); err != nil {
		t.Fatal(err)
	}
	plain, err := releaseBox(t).Open(seal, "repo_queue_settings:land:1:"+g.k.repo)
	var c landConfirmation
	if err != nil || json.Unmarshal(plain, &c) != nil || c.SessionID == "" || c.Repo != g.k.repo {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := releaseBox(t).Open(seal, "repo_queue_settings:land:2:"+g.k.repo); err == nil {
		t.Fatal("opens for another account")
	}
	if err := pgx.BeginFunc(t.Context(), g.p, func(tx pgx.Tx) error {
		e := g.engine()
		e.SecretBox = nil
		return e.saveConfirmation(t.Context(), tx, g.k, c)
	}); err == nil {
		t.Fatal("saved a confirmation without a key")
	}
}

// Land by itself asks for landing anew, with all that this takes, also while it is on. It ends no handover.
func TestLandWhileItIsOnTakesThePassword(t *testing.T) {
	t.Parallel()
	g := releaseFixture(t, "true")
	g.hand(g.add("first", "one", "new"))
	land, e := runner.QueueLand, g.engine()
	const events = "SELECT count(*)::text FROM repo_queue_events"
	before := g.one(events)
	for _, binding := range []string{"", "x", g.a.binding} {
		var no *Refusal
		err := e.SetQueue(t.Context(), releaseOwner(), QueueSettingsChange{Repo: g.k.repo, Mode: &land, LandBinding: binding})
		if !errors.As(err, &no) || !no.Forbidden || g.gate(e) != ReleasesLand || g.one(events) != before || g.one("SELECT status FROM repo_land_requests") != "landing" {
			t.Errorf("binding %q: %v", binding, err)
		}
	}
}

func TestBindReleasesMultipleRepos(t *testing.T) {
	t.Parallel()
	makeSettings := func(account int64, repo, branch, lane, hostName string, repoID int64) ReleaseSettings {
		rules := runner.ReleaseRules{Branch: branch, Lane: lane}
		_, key, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		target := runner.TrainTarget{
			Account: account, Repo: repo, Host: hostName, Version: "v1",
			Branch: branch, Lane: lane, GitHubRepoID: repoID, Authority: "pin",
			PolicyDigest: runner.TrainDigest(rules),
		}
		return ReleaseSettings{
			Account: account, Repo: repo, Branch: branch, AppID: "42", Rules: rules,
			Hosts: []ReleaseHost{{Name: hostName, Signer: &fleet.TrainSigner{Target: target, Key: key}}},
		}
	}
	e := NewEngine(nil, nil)
	e.Version = "v1"

	repoA := makeSettings(1, "github.com/acme/alpha", "main", "lane-a", "builder-a", 10)
	repoB := makeSettings(1, "github.com/acme/beta", "main", "lane-b", "builder-b", 20)
	repoC := makeSettings(1, "github.com/acme/gamma", "main", "lane-a", "builder-a", 30)

	if err := e.BindReleases(t.Context(), repoA); err != nil {
		t.Fatalf("bind alpha: %v", err)
	}
	if err := e.BindReleases(t.Context(), repoB); err != nil {
		t.Fatalf("bind beta: %v", err)
	}
	if err := e.BindReleases(t.Context(), repoC); err != nil {
		t.Fatalf("bind gamma: %v", err)
	}
	// Duplicate (account, repo) must still be rejected.
	if err := e.BindReleases(t.Context(), repoA); err == nil {
		t.Fatal("duplicate repo binding was accepted")
	}

	if a, ok := e.binding(queueRepo{1, repoA.Repo}); !ok || a.host.Rules.Lane != "lane-a" || a.binding != repoA.Binding() {
		t.Fatalf("alpha binding mismatch: %v %+v", ok, a)
	}
	if b, ok := e.binding(queueRepo{1, repoB.Repo}); !ok || b.host.Rules.Lane != "lane-b" || b.binding != repoB.Binding() {
		t.Fatalf("beta binding mismatch: %v %+v", ok, b)
	}
	laneA := e.laneRepos(queueRepo{1, repoA.Repo}, "lane-a")
	if len(laneA) != 2 || laneA[0] != repoA.Repo || !slices.Contains(laneA, repoC.Repo) {
		t.Fatalf("lane-a repos = %v", laneA)
	}
	laneB := e.laneRepos(queueRepo{1, repoB.Repo}, "lane-b")
	if !slices.Equal(laneB, []string{repoB.Repo}) {
		t.Fatalf("lane-b repos = %v", laneB)
	}
	if err := e.WaitReleases(t.Context()); err != nil {
		t.Fatal(err)
	}
}

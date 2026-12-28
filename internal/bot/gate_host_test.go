package bot

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// A routine's gate stays on its good host while that is up and allowed. It runs elsewhere while that is down, and moves
// for good only once it has passed on a host set by hand, or when its good one may no longer run bots.

var (
	quietGate  = hostclient.BotGateResult{ValidJSON: true, Summary: "nothing new"}
	wakingGate = hostclient.BotGateResult{ValidJSON: true, WakeAgent: true, Summary: "1 new"}
	failedGate = hostclient.BotGateResult{ExitCode: 1, Error: "gate exited 1"}
)

// sent has r come due now, fails unless its gate goes to host, and returns the gate's command, not answered yet.
func (f *engineFixture) sent(r Routine, host string) string {
	f.t.Helper()
	f.clock.Add(2 * time.Minute)
	for _, h := range []string{"host-1", "host-2"} { // as busy as in its last minute
		f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min, psi_mem_some)
			SELECT host, date_trunc('minute', $2::timestamptz), samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min, psi_mem_some
			FROM host_minutes WHERE host = $1 ORDER BY minute DESC LIMIT 1 ON CONFLICT DO NOTHING`, h, f.clock.Now())
	}
	f.exec(`UPDATE bot_routines SET next_at = $2 WHERE id = $1`, r.ID, f.clock.Now())
	before := len(f.commands(hostclient.BotGateRunKind))
	f.pass()
	all := f.commands(hostclient.BotGateRunKind)
	if len(all) != before+1 {
		f.t.Fatalf("%d gates were queued, want 1", len(all)-before)
	}
	last := all[len(all)-1]
	if last.Host != host {
		f.t.Fatalf("the gate went to %s, want %s", last.Host, host)
	}
	return last.ID
}

func (f *engineFixture) answers(gate string, g hostclient.BotGateResult) {
	f.t.Helper()
	f.finish(gate, hostclient.CommandSucceeded, hostclient.CommandResult{Gate: &g}, "")
}

// slot is one slot of r: its gate goes to host, which answers g.
func (f *engineFixture) slot(r Routine, host string, g hostclient.BotGateResult) {
	f.t.Helper()
	f.answers(f.sent(r, host), g)
}

func (f *engineFixture) wantGood(r Routine, host string) {
	f.t.Helper()
	if got := f.str(`SELECT gate_good_host FROM bot_routines WHERE id = $1`, r.ID); got != host {
		f.t.Fatalf("the gate's good host is %q, want %q", got, host)
	}
}

var full = load{95, 95} // short of room

func TestAGatePrefersItsGoodHostAndSpillsWhenShortOfRoom(t *testing.T) {
	t.Parallel()
	t.Run("spills when keep_host is false", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		r := f.dueNow("true")
		f.slot(r, "host-1", quietGate)
		// While host-1 still has room (even if host-2 is quieter), the gate stays on its good host.
		f.loads(load{70, 60}, load{5, 5})
		f.slot(r, "host-1", quietGate)
		f.slot(r, "host-1", failedGate) // a failure is reported, and moves nothing
		// Once host-1 is short of room, both the gate and its waking turn spill to host-2.
		f.loads(full, calm)
		f.slot(r, "host-2", quietGate)
		f.slot(r, "host-2", wakingGate)
		firstTurn := f.firing(r)
		f.wantOn(firstTurn, "host-2")
		if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "rover", firstTurn); err != nil {
			t.Fatal(err)
		}
		// Good host is preserved, so once host-1 has room again the gate returns to it.
		f.loads(calm, busier)
		f.slot(r, "host-1", quietGate)
		// If the gate ran on host-1 with room, then host-1 became short before the waking turn started, the turn spills.
		gate := f.sent(r, "host-1")
		f.loads(full, calm)
		f.answers(gate, wakingGate)
		f.pass()
		secondTurn := f.text(`SELECT id::text FROM bot_turns WHERE routine_id = $1 ORDER BY created_at DESC LIMIT 1`, r.ID)
		if secondTurn == firstTurn {
			t.Fatal("second waking turn was not queued")
		}
		f.wantOn(secondTurn, "host-2")
	})
	t.Run("stays when keep_host is true", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		f.exec(`UPDATE bots SET keep_host = true`)
		r := f.dueNow("true")
		f.slot(r, "host-1", quietGate)
		f.loads(full, calm)
		f.slot(r, "host-1", quietGate)
		f.slot(r, "host-1", failedGate)
		f.slot(r, "host-1", wakingGate)
		f.wantOn(f.firing(r), "host-1")
	})
}

func TestAGateMovesWhenItsGoodHostIsLost(t *testing.T) {
	t.Parallel()
	noisy := quietGate
	noisy.Stderr = "ssh: connect to host weir: Connection refused"
	timedOut := hostclient.BotGateResult{ExitCode: -1, Error: "gate command timed out after 30s"}
	for name, c := range map[string]struct {
		disallowed bool // host-1 may no longer run bots; else it is down
		there      hostclient.BotGateResult
		then       string // where the gate goes once host-1 is back
	}{
		// A quiet verdict may follow a failed read: an outage moves no gate for good.
		"down, quiet there":            {false, quietGate, "host-1"},
		"down, woke there":             {false, wakingGate, "host-1"},
		"down, failed there":           {false, failedGate, "host-1"},
		"down, timed out there":        {false, timedOut, "host-1"},
		"not allowed, passed there":    {true, quietGate, "host-2"},
		"not allowed, woke there":      {true, wakingGate, "host-2"},
		"not allowed, failed there":    {true, failedGate, "host-1"},
		"not allowed, noisy but quiet": {true, noisy, "host-1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			r := f.dueNow("true")
			f.exec(`UPDATE bot_routines SET overlap_policy = 'queue'`)
			f.slot(r, "host-1", quietGate)
			if c.disallowed {
				f.mayRunBots("host-1", false)
			} else {
				f.die("host-1")
			}
			f.slot(r, "host-2", c.there) // the watch does not go silent
			f.mayRunBots("host-1", true)
			f.comeBack("host-1")
			f.slot(r, c.then, quietGate)
		})
	}
}

// The owner moves a gate by setting its bot's host: it stays there only once it has passed there.
func TestAGateMovesOnceItPassedOnAHostSetByHand(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		there hostclient.BotGateResult
		then  string
	}{"passed": {quietGate, "host-2"}, "failed": {failedGate, "host-1"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			r := f.dueNow("true")
			f.slot(r, "host-1", quietGate)
			f.exec(`UPDATE bots SET host = 'host-2'`)
			f.slot(r, "host-2", c.there)
			f.exec(`UPDATE bots SET host = ''`)
			f.loads(calm, calm)
			f.slot(r, c.then, quietGate)
		})
	}
}

// The bot's chat moves for room; the gate, which has not passed there, does not go along.
func TestAGateDoesNotFollowItsBotsTurnToAnotherHost(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	r := f.dueNow("true")
	f.slot(r, "host-1", quietGate)
	f.ranOn("host-2")
	f.slot(r, "host-1", quietGate)
	if g, err := f.testedOn(r); err != nil || g != "host-1" {
		t.Fatalf("a test of the gate went to %q (%v)", g, err)
	}
}

// ranOn has rover's newest succeeded turn be a chat on host.
func (f *engineFixture) ranOn(host string) {
	f.t.Helper()
	f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, created_by, status, host, runtime, finished_at)
		SELECT account_id, id, (SELECT id FROM bot_threads WHERE bot_id = bots.id ORDER BY created_at LIMIT 1), 'message', 'account:ann', 'succeeded', $1, 'paseo', $2 FROM bots WHERE slug = 'rover'`, host, f.clock.Now())
}

// testedOn is the host a test of r's gate is sent to.
func (f *engineFixture) testedOn(r Routine) (string, error) {
	f.e.GateTestWait = time.Millisecond
	g, err := f.e.TestGate(f.ctx, f.ann, owner, "rover", r.ID, "")
	return g.Host, err
}

// So it is for a bot that keeps its host, or has a checkout there.
func TestTheGateOfABotThatKeepsItsHostComesBack(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]string{"keep_host": `keep_host = true`, "a checkout": `repo = '/srv/weir'`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			f.exec(`UPDATE bots SET owner_main = false, ` + set)
			r := f.dueNow("true")
			f.slot(r, "host-1", quietGate)
			f.die("host-1")
			f.slot(r, "host-2", quietGate)
			f.ranOn("host-2")
			f.comeBack("host-1")
			f.slot(r, "host-1", quietGate)
		})
	}
}

// A host set by hand wins, and clearing it gives the routine back to its bot's host.
func TestAHostSetByHandWinsOverTheGatesGoodHost(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.ranOn("host-1")
	r := f.dueNow("true")
	f.slot(r, "host-1", quietGate)
	set := func(host string) {
		t.Helper()
		if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "rover", r.ID, RoutineSpec{Host: &host}); err != nil {
			t.Fatal(err)
		}
	}
	set("host-2")
	f.wantGood(r, "") // else the gate would go back to host-1 once host-2 is cleared, wherever the bot is by then
	f.slot(r, "host-2", quietGate)
	set("")
	f.slot(r, "host-1", quietGate)
}

// Whether a pass counts is settled when the gate is sent, not when it answers.

func TestAGateThatAnswersAfterALaterSlotWasSkippedStillCounts(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	r := f.dueNow("true")
	gate := f.sent(r, "host-1")
	f.clock.Add(2 * time.Minute)
	f.exec(`UPDATE bot_routines SET next_at = $2 WHERE id = $1`, r.ID, f.clock.Now())
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_routine_firings WHERE routine_id = $1 AND status = 'skipped'`, r.ID); n != 1 {
		t.Fatalf("%d slots were skipped, want the later one", n)
	}
	f.answers(gate, quietGate)
	f.wantGood(r, "host-1")
}

func TestAStandInDoesNotBecomeTheGoodHostByAPinBeforeItsAnswer(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	r := f.dueNow("true")
	f.slot(r, "host-1", quietGate)
	f.die("host-1")
	gate := f.sent(r, "host-2")
	f.exec(`UPDATE bots SET host = 'host-2'`)
	f.answers(gate, quietGate)
	f.wantGood(r, "host-1")
	f.slot(r, "host-2", quietGate) // sent there because of the pin
	f.wantGood(r, "host-2")
}

// The owner clears the pin while the gate that it sent there runs.
func TestAPassOnThePinnedHostCountsThoughThePinIsClearedBeforeIt(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	r := f.dueNow("true")
	f.slot(r, "host-1", quietGate)
	f.exec(`UPDATE bots SET host = 'host-2'`)
	gate := f.sent(r, "host-2")
	f.exec(`UPDATE bots SET host = ''`)
	f.answers(gate, quietGate)
	f.wantGood(r, "host-2")
}

// Two gates are out, the later one on a stand-in, before the first has given the routine a good host.
func TestAStandInDoesNotReplaceTheHostThatPassedMeanwhile(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	r := f.dueNow("true")
	f.exec(`UPDATE bot_routines SET overlap_policy = 'queue'`)
	first := f.sent(r, "host-1")
	f.die("host-1")
	second := f.sent(r, "host-2")
	f.answers(first, quietGate)
	f.answers(second, quietGate)
	f.wantGood(r, "host-1")
}

// An answer from before the routine's own host or its gate was changed says nothing of where it belongs, though it be changed back.
func TestAnAnswerFromBeforeAChangeIsNoGoodHost(t *testing.T) {
	t.Parallel()
	host := func(h string) RoutineSpec { return RoutineSpec{Host: &h} }
	gate := func(g string) RoutineSpec { return RoutineSpec{GateCommand: &g} }
	for name, c := range map[string]struct {
		own     string // the routine's own host when its gate is sent
		changes []RoutineSpec
	}{
		"its host is set":                  {"", []RoutineSpec{host("host-2")}},
		"its host is set and cleared":      {"", []RoutineSpec{host("host-2"), host("")}},
		"its host is cleared":              {"host-2", []RoutineSpec{host("")}},
		"its gate is changed":              {"", []RoutineSpec{gate("false")}},
		"its gate is changed and put back": {"", []RoutineSpec{gate("false"), gate("true")}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			r := f.dueNow("true")
			update := func(spec RoutineSpec) {
				t.Helper()
				f.clock.Add(time.Second)
				if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "rover", r.ID, spec); err != nil {
					t.Fatal(err)
				}
			}
			on := "host-1"
			if c.own != "" {
				update(host(c.own))
				on = c.own
			}
			out := f.sent(r, on)
			for _, spec := range c.changes {
				update(spec)
			}
			f.answers(out, quietGate)
			f.wantGood(r, "")
		})
	}
}

// Any other change to the routine leaves the pass of a gate that is out as good as it was.
func TestAnAnswerFromBeforeAnotherChangeStillCounts(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	r := f.dueNow("true")
	out := f.sent(r, "host-1")
	f.clock.Add(time.Second)
	if _, err := f.s.UpdateRoutine(f.ctx, f.ann, owner, "rover", r.ID, RoutineSpec{Instructions: str("Look at the heron.")}); err != nil {
		t.Fatal(err)
	}
	f.answers(out, quietGate)
	f.wantGood(r, "host-1")
}

// An edit of the routine and the answer of its gate, at the same time, take their locks in one order: neither fails, and the edit wins.
func TestAnEditAndAnAnswerDoNotWaitForEachOther(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	r := f.dueNow("true")
	gate := f.sent(r, "host-1")
	result, err := json.Marshal(hostclient.CommandResult{Gate: &quietGate})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE commands SET status = 'succeeded', result = $2, finished_at = $3 WHERE id = $1`, gate, result, f.clock.Now())
	edit, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer edit.Rollback(f.ctx) //nolint:errcheck // after the commit it does nothing
	if _, err := edit.Exec(f.ctx, `SELECT 1 FROM bot_routines WHERE id = $1 FOR UPDATE`, r.ID); err != nil {
		t.Fatal(err)
	}
	answered := make(chan error, 1)
	go func() { answered <- f.e.CommandUpdated(f.ctx, gate) }()
	for until := time.Now().Add(20 * time.Second); f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the answer does not wait for the edit")
		}
	}
	if _, err := edit.Exec(f.ctx, `UPDATE bot_routine_firings SET gate_settles_over = NULL WHERE routine_id = $1 AND status = 'gating'`, r.ID); err != nil {
		t.Fatalf("the edit: %v", err)
	}
	if err := edit.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-answered; err != nil {
		t.Fatalf("the answer: %v", err)
	}
	f.wantGood(r, "")
}

package bot

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Which of the always-on hosts a bot's turn goes to: only one that may run bots, and of those the one
// with the most room, but for a warm agent's, which keeps its next turn until it is short of memory itself.

// load is how busy a host is in its newest minute.
type load struct{ mem, cpu float64 } // percent used

var (
	calm   = load{30, 20}
	busier = load{60, 20}
)

// roomy is a fixture with the real scoring and three always-on hosts: host-1 and host-2 may run bots, and host-3,
// which has by far the most room, may not. Bot "rover" may move.
func roomy(t *testing.T) *engineFixture {
	t.Helper()
	f := newEngineFixture(t)
	f.host(f.ann, "host-2")
	f.host(f.ann, "host-3")
	f.mayRunBots("host-3", false)
	f.laneHosts()
	f.e.Paseo = PaseoLauncher{Room: workflow.NewEngine(f.d.Owner, f.clock.Now)}
	f.botOff(f.ann, "rover")
	f.loads(calm, busier)
	return f
}

func (f *engineFixture) mayRunBots(host string, may bool) {
	f.t.Helper()
	f.exec(`UPDATE hosts SET bot_turns_allowed = $2 WHERE name = $1`, host, may)
}

// loads has host-1 and host-2 report a minute as busy as one and two, and host-3 one with nothing to do.
func (f *engineFixture) loads(one, two load) {
	f.t.Helper()
	for host, l := range map[string]load{"host-1": one, "host-2": two, "host-3": {2, 1}} {
		f.minute(host, l, 0)
	}
}

// minute has host report its newest minute, with programs waiting for memory psi percent of it.
func (f *engineFixture) minute(host string, l load, psi float64) {
	f.t.Helper()
	const total = 32 << 30
	f.exec(`INSERT INTO host_minutes (host, minute, samples, cpus, cpu_avg_pct, load1, mem_total, mem_available_min, psi_mem_some)
		VALUES ($1, date_trunc('minute', $2::timestamptz), 6, 16, $3, $4, $5, $6, $7)
		ON CONFLICT (host, minute) DO UPDATE SET cpu_avg_pct = excluded.cpu_avg_pct, load1 = excluded.load1,
			mem_available_min = excluded.mem_available_min, psi_mem_some = excluded.psi_mem_some`,
		host, f.clock.Now(), l.cpu, 16*l.cpu/100, int64(total), int64(total*(100-l.mem)/100), psi)
}

func (f *engineFixture) wantOn(turn, host string) hostclient.BotTurnStartArgs {
	f.t.Helper()
	c, a, ok := f.started(turn) // its newest start
	if !ok {
		got, _ := f.turn(turn)
		f.t.Fatalf("turn did not start: %+v", got)
	}
	if got := c.Host; got != host {
		f.t.Fatalf("started on %s, want %s", got, host)
	}
	return a
}

// waitsFor fails unless turn is queued, as no failed start, and says each of why.
func (f *engineFixture) waitsFor(turn string, why ...string) {
	f.t.Helper()
	got, _ := f.turn(turn)
	if got.Status != TurnQueued || got.StartFailures != 0 {
		f.t.Fatalf("turn = %+v, want it queued with no failure", got)
	}
	for _, w := range why {
		if !strings.Contains(got.Error, w) {
			f.t.Fatalf("error %q lacks %q", got.Error, w)
		}
	}
}

func (f *engineFixture) nothingOn(host string) {
	f.t.Helper()
	if n := f.count(`SELECT count(*) FROM commands WHERE host = $1`, host); n != 0 {
		f.t.Fatalf("%s got %d commands", host, n)
	}
}

// warmed has rover's main chat answer once on host-1, where agent-1 stays warm.
func (f *engineFixture) warmed() {
	f.t.Helper()
	turn := f.say("rover", "", "Hi")
	f.pass()
	f.wantOn(turn, "host-1")
	f.run(turn, "agent-1")
	f.agent("agent-1", "idle", 1, "The heron nests by the weir.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collect(turn, map[string]string{"MEMORY.md": "Herons nest by the weir."})
}

func TestATurnGoesToTheAllowedHostWithTheMostRoom(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		one, two load
		host     string
	}{
		"more memory":              {busier, calm, "host-2"},
		"more memory, first":       {calm, busier, "host-1"},
		"the tighter one counts":   {load{20, 60}, load{40, 30}, "host-2"},
		"as much goes by name":     {calm, calm, "host-1"},
		"one is short of memory":   {load{85, 5}, load{70, 60}, "host-2"},
		"one is short of CPU":      {load{5, 90}, load{70, 60}, "host-2"},
		"both short, still starts": {load{95, 5}, load{88, 5}, "host-2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			f.loads(c.one, c.two)
			turn := f.say("rover", "", "Hi")
			f.pass()
			f.wantOn(turn, c.host)
			f.nothingOn("host-3")
		})
	}
}

// Turns that start together are not all sent where the last minute showed the most room.
func TestTurnsThatStartTogetherSpread(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.loads(calm, calm)
	for i := range 4 {
		slug := fmt.Sprintf("rover-%d", i)
		f.botOff(f.ann, slug)
		f.say(slug, "", "Hi")
	}
	f.pass()
	for _, host := range []string{"host-1", "host-2"} {
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE host = $1`, host); n != 2 {
			t.Errorf("%s got %d of 4 turns, want 2", host, n)
		}
	}
}

// turnsStart has n turns of other bots start on host, which its newest minute does not show yet.
func (f *engineFixture) turnsStart(host string, n int) {
	f.t.Helper()
	for i := range n {
		slug := fmt.Sprintf("wren-%d", i)
		f.botOff(f.ann, slug)
		f.exec(`UPDATE bot_turns SET status = 'running', host = $2, runtime = 'paseo', started_at = $3 WHERE id = $1`, f.say(slug, "", "Hi"), host, f.clock.Now().Add(time.Second))
	}
}

func TestAWarmAgentKeepsItsBotUntilItsHostIsShortOfMemory(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(f *engineFixture)
		host   string
	}{
		"the other has more room": {func(f *engineFixture) { f.loads(load{70, 60}, load{5, 5}) }, "host-1"},
		"short of memory":         {func(f *engineFixture) { f.loads(load{90, 10}, busier) }, "host-2"},
		"no memory for one more":  {func(f *engineFixture) { f.loads(load{78, 10}, busier); f.turnsStart("host-1", 1) }, "host-1"},
		"nor processors":          {func(f *engineFixture) { f.loads(load{78, 95}, busier); f.turnsStart("host-1", 1) }, "host-1"},
		"many others start there": {func(f *engineFixture) { f.loads(load{60, 10}, busier); f.turnsStart("host-1", 9) }, "host-1"},
		"over its limit for a minute": {func(f *engineFixture) {
			f.clock.Add(time.Minute)
			f.loads(load{90, 10}, busier)
		}, "host-1"},
		"over its limit for minutes": {func(f *engineFixture) {
			for range 3 {
				f.clock.Add(time.Minute)
				f.loads(load{90, 10}, busier)
			}
		}, "host-2"},
		"no memory for one more, and its agent is closed": {func(f *engineFixture) {
			f.agent("agent-1", "closed", 0, "")
			f.loads(load{78, 10}, busier)
			f.turnsStart("host-1", 1)
		}, "host-2"},
		"short of CPU":  {func(f *engineFixture) { f.loads(load{20, 95}, busier) }, "host-1"},
		"short of both": {func(f *engineFixture) { f.loads(load{90, 95}, busier) }, "host-2"},
		"programs wait for memory": {func(f *engineFixture) {
			for range 2 {
				f.clock.Add(time.Minute)
				f.loads(load{76, 20}, busier)
				f.minute("host-1", load{76, 20}, 40)
			}
		}, "host-2"},
		"it measures itself no more": {func(f *engineFixture) {
			f.clock.Add(5 * time.Minute)
			f.minute("host-2", busier, 0)
		}, "host-2"},
		"it is not connected":   {func(f *engineFixture) { f.die("host-1"); f.clock.Add(2 * time.Minute) }, "host-2"},
		"it may not run bots":   {func(f *engineFixture) { f.mayRunBots("host-1", false) }, "host-2"},
		"it is being drained":   {func(f *engineFixture) { f.exec(`UPDATE hosts SET draining = true WHERE name = 'host-1'`) }, "host-2"},
		"its agent still works": {func(f *engineFixture) { f.agent("agent-1", "running", 0, ""); f.loads(load{90, 95}, calm) }, "host-1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			f.warmed()
			c.change(f)
			turn := f.say("rover", "", "And the kingfisher?")
			f.pass()
			a := f.wantOn(turn, c.host)
			if warm := c.host == "host-1"; (a.ReuseAgentID == "agent-1") != warm {
				t.Fatalf("reuses %q on %s", a.ReuseAgentID, c.host)
			}
			f.nothingOn("host-3")
		})
	}
}

// Bots that keep their host (every bot from before hosts were chosen by room) go where they went: to the host of their last turn, else the
// first by name, however full it is.
func TestABotThatKeepsItsHostIsNotMovedForRoom(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.exec(`UPDATE bots SET keep_host = true`)
	f.loads(load{95, 95}, calm)
	f.warmed()
	turn := f.say("rover", "", "And the kingfisher?")
	f.pass()
	if a := f.wantOn(turn, "host-1"); a.ReuseAgentID != "agent-1" {
		t.Fatalf("reuses %q", a.ReuseAgentID)
	}
}

// So does one whose repository is a checkout on its host.
func TestABotWithACheckoutIsNotMovedForRoom(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.exec(`UPDATE bots SET repo = '/w/app'`)
	f.loads(load{95, 95}, calm)
	turn := f.say("rover", "", "Hi")
	f.pass()
	f.wantOn(turn, "host-1")
}

func TestAPinnedBotStaysOnItsHostHoweverFull(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.exec(`UPDATE bots SET host = 'host-1'`)
	f.loads(load{95, 95}, calm)
	turn := f.say("rover", "", "Hi")
	f.pass()
	f.wantOn(turn, "host-1")
}

// However a turn comes to need a host, one that may not run bots is not it, also when no other is up:
// the turn waits, says why, and starts once one may.
func TestNoTurnGoesToAHostThatMayNotRunBots(t *testing.T) {
	t.Parallel()
	const notAllowed = "is not allowed to run bot turns"
	message := func(f *engineFixture) string { return f.say("rover", "", "Hi") }
	triedAgain := func(f *engineFixture) string {
		turn := message(f)
		f.pass()
		f.wantOn(turn, "host-1")
		f.mayRunBots("host-1", false)
		c, _, _ := f.started(turn)
		f.finish(c.ID, hostclient.CommandFailed, hostclient.CommandResult{NotStarted: true}, "disk trouble")
		if got, _ := f.turn(turn); got.Status != TurnQueued || got.StartFailures != 1 || got.Error != couldNotStart+"disk trouble" {
			f.t.Fatalf("after the failed start, turn = %+v", got)
		}
		return turn
	}
	for name, c := range map[string]struct {
		setup func(f *engineFixture)
		turn  func(f *engineFixture) string
		why   []string
	}{
		"a first turn":              {func(*engineFixture) {}, message, []string{ErrNoHost.Msg, "none of this account's computers is allowed to run bot turns"}},
		"a warm agent":              {func(f *engineFixture) { f.mayRunBots("host-1", true); f.warmed() }, message, []string{ErrNoHost.Msg}},
		"a pinned bot":              {func(f *engineFixture) { f.exec(`UPDATE bots SET host = 'host-3'`) }, message, []string{"its computer host-3 " + notAllowed}},
		"a bot that keeps its host": {func(f *engineFixture) { f.exec(`UPDATE bots SET keep_host = true`) }, message, []string{ErrNoHost.Msg}},
		"a lost host": {func(f *engineFixture) {
			f.mayRunBots("host-1", true)
			f.warmed()
			f.die("host-1")
			f.clock.Add(2 * time.Minute)
		}, message, []string{ErrNoHost.Msg, "its computer host-1 is not connected (last seen "}},
		"a start tried again": {func(f *engineFixture) { f.mayRunBots("host-1", true) }, triedAgain,
			[]string{ErrNoHost.Msg, "none of this account's computers is allowed to run bot turns"}},
		"a start tried again, pinned": {func(f *engineFixture) {
			f.mayRunBots("host-1", true)
			f.exec(`UPDATE bots SET host = 'host-1'`)
		}, triedAgain, []string{"its computer host-1 " + notAllowed}},
		"a start that its host never got": {func(f *engineFixture) { f.mayRunBots("host-1", true) }, func(f *engineFixture) string {
			turn := message(f)
			f.pass()
			f.wantOn(turn, "host-1")
			f.mayRunBots("host-1", false)
			f.clock.Add(startTTL + time.Minute)
			f.exec(`UPDATE commands SET status = 'expired', finished_at = $1 WHERE status = 'queued'`, f.clock.Now())
			return turn
		}, []string{ErrNoHost.Msg}},
		"a routine": {func(*engineFixture) {}, func(f *engineFixture) string {
			r := f.dueNow("")
			return f.firing(r)
		}, []string{ErrNoHost.Msg}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			f.mayRunBots("host-1", false)
			f.mayRunBots("host-2", false)
			c.setup(f)
			f.mayRunBots("host-2", false)
			turn := c.turn(f)
			if name == "a warm agent" {
				f.mayRunBots("host-1", false)
			}
			starts := f.starts()
			f.pass() // which hears of a start that expired
			before, _ := f.turn(turn)
			since := f.text(`SELECT coalesce(start_delayed_since::text, '') FROM bot_turns WHERE id = $1`, turn)
			for range 3 {
				f.clock.Add(time.Hour / 4) // past the gap between tries
				f.loads(calm, calm)
				f.pass()
			}
			after, _ := f.turn(turn)
			if after.Status != TurnQueued || after.StartFailures != before.StartFailures || !strings.HasPrefix(after.Error, couldNotStart) {
				t.Fatalf("turn = %+v, want it queued with no more than %d failures", after, before.StartFailures)
			}
			for _, w := range append(c.why, "allowed to run bot turns") {
				if !strings.Contains(after.Error, w) {
					t.Fatalf("error %q lacks %q", after.Error, w)
				}
			}
			for _, old := range []string{"disk trouble", "expired before"} {
				if strings.Contains(after.Error, old) {
					t.Fatalf("error %q is of the start before", after.Error)
				}
			}
			if got := f.text(`SELECT start_delayed_since::text FROM bot_turns WHERE id = $1`, turn); since == "" || got != since {
				t.Fatalf("it waits since %q, want %q", got, since)
			}
			if f.starts() != starts {
				t.Fatal("it started")
			}
			f.nothingOn("host-3")

			f.dead = nil
			for _, h := range []string{"host-1", "host-3"} {
				f.mayRunBots(h, true)
			}
			f.pass()
			f.wantOn(turn, map[bool]string{true: "host-3", false: "host-1"}[name != "a warm agent" && name != "a start tried again, pinned" && name != "a bot that keeps its host" && name != "a lost host"])
		})
	}
}

// dueNow is a routine of rover's that has just come due, with gate as its gate command.
func (f *engineFixture) dueNow(gate string) Routine {
	f.t.Helper()
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "rover", RoutineSpec{Name: str("Look"), Instructions: str("Look at the weir."), Every: str("24h"), GateCommand: &gate})
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE bot_routines SET next_at = $2 WHERE id = $1`, r.ID, f.clock.Now())
	return r
}

// firing has r's slot fire and returns the turn it queued.
func (f *engineFixture) firing(r Routine) (turn string) {
	f.t.Helper()
	f.pass()
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE routine_id = $1`, r.ID).Scan(&turn); err != nil {
		f.t.Fatal(err)
	}
	return turn
}

// A gate runs no model, but it runs the bot's own command in its folder.
func TestAGateGoesOnlyToAHostThatMayRunBots(t *testing.T) {
	t.Parallel()
	gates := func(f *engineFixture) (hosts []string) {
		for _, c := range f.commands(hostclient.BotGateRunKind) {
			hosts = append(hosts, c.Host)
		}
		return hosts
	}
	t.Run("the one with the most room", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		f.loads(busier, calm)
		f.dueNow("true")
		f.pass()
		if got := gates(f); len(got) != 1 || got[0] != "host-2" {
			t.Fatalf("gates on %v", got)
		}
	})
	t.Run("none", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		f.mayRunBots("host-1", false)
		f.mayRunBots("host-2", false)
		r := f.dueNow("true")
		f.pass()
		if got := gates(f); len(got) != 0 {
			t.Fatalf("gates on %v", got)
		}
		if why := f.text(`SELECT reason FROM bot_routine_firings WHERE routine_id = $1 ORDER BY id DESC LIMIT 1`, r.ID); !strings.Contains(why, "allowed to run bot turns") {
			t.Fatalf("the firing says %q", why)
		}
		if _, err := f.e.TestGate(f.ctx, f.ann, owner, "rover", r.ID, ""); err == nil || !strings.Contains(err.Error(), "allowed to run bot turns") {
			t.Fatalf("testing the gate = %v", err)
		}
	})
	t.Run("its turn goes where it ran while that host has room and spills when short", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		r := f.dueNow("true")
		f.pass()
		if got := gates(f); len(got) != 1 || got[0] != "host-1" {
			t.Fatalf("gates on %v", got)
		}
		// While host-1 has room (even if host-2 has more), the waking turn prefers where its gate ran.
		f.loads(load{70, 60}, load{5, 5})
		f.finish(f.commands(hostclient.BotGateRunKind)[0].ID, hostclient.CommandSucceeded,
			hostclient.CommandResult{Gate: &hostclient.BotGateResult{WakeAgent: true, ValidJSON: true, Summary: "look"}}, "")
		f.wantOn(f.firing(r), "host-1")
	})
	t.Run("its turn spills when the gate host becomes short of room", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		r := f.dueNow("true")
		f.pass()
		if got := gates(f); len(got) != 1 || got[0] != "host-1" {
			t.Fatalf("gates on %v", got)
		}
		f.loads(load{90, 90}, calm)
		f.finish(f.commands(hostclient.BotGateRunKind)[0].ID, hostclient.CommandSucceeded,
			hostclient.CommandResult{Gate: &hostclient.BotGateResult{WakeAgent: true, ValidJSON: true, Summary: "look"}}, "")
		f.wantOn(f.firing(r), "host-2")
	})
}

// A routine with a computer of its own waits for that one, and is refused one that may not run bots.
func TestARoutinesOwnHostMustBeAllowed(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	spec := RoutineSpec{Name: str("Look"), Instructions: str("Look at the weir."), Every: str("24h"), Host: str("host-3")}
	if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "rover", spec); err == nil || !strings.Contains(err.Error(), "allowed to run bot turns") {
		t.Fatalf("a routine on host-3 = %v", err)
	}
	spec.Host = str("host-2")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "rover", spec)
	if err != nil {
		t.Fatal(err)
	}
	f.mayRunBots("host-2", false)
	f.exec(`UPDATE bot_routines SET next_at = $1`, f.clock.Now())
	turn := f.firing(r)
	f.pass()
	f.waitsFor(turn, "its computer host-2 is not allowed to run bot turns")
	f.mayRunBots("host-2", true)
	f.pass()
	f.wantOn(turn, "host-2")
}

// A routine's gate, and so its turn, goes where the routine's own last turn ran, not where the bot last chatted.
func TestAGateGoesWhereItsRoutineLastRan(t *testing.T) {
	t.Parallel()
	for name, ran := range map[string]bool{"it has run": true, "it has not": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			r := f.dueNow("true")
			f.exec(`UPDATE bot_routines SET isolated_session = false`)
			gate := func(host string) {
				t.Helper()
				f.pass()
				all := f.commands(hostclient.BotGateRunKind)
				if len(all) == 0 || all[len(all)-1].Host != host {
					t.Fatalf("gates %+v, want the last on %s", all, host)
				}
				f.finish(all[len(all)-1].ID, hostclient.CommandSucceeded,
					hostclient.CommandResult{Gate: &hostclient.BotGateResult{WakeAgent: true, ValidJSON: true, Summary: "look"}}, "")
				f.pass()
			}
			answer := func(turn, agent, host string) {
				t.Helper()
				f.wantOn(turn, host)
				f.run(turn, agent)
				f.moveAgent(agent, host)
				f.clock.Add(2 * time.Second)
				if _, err := f.s.Done(f.ctx, f.ann, host, turn, "done"); err != nil {
					t.Fatal(err)
				}
				f.exec(`UPDATE agents SET status = 'idle', updated_at = $2 WHERE id = $1`, agent, f.clock.Now())
				f.clock.Add(3 * time.Minute)
				f.pass()
				f.collect(turn, nil)
			}
			if ran {
				gate("host-1")
				answer(f.text(`SELECT id::text FROM bot_turns WHERE routine_id = $1`, r.ID), "agent-1", "host-1")
			} else {
				f.exec(`UPDATE bot_routines SET next_at = $1`, f.clock.Now().Add(time.Hour))
			}
			f.loads(busier, calm)
			chat := f.say("rover", "", "Hi")
			f.exec(`UPDATE bots SET host = 'host-2'`) // the chat is on host-2, however it came there
			f.pass()
			f.exec(`UPDATE bots SET host = ''`)
			answer(chat, "agent-2", "host-2")

			f.clock.Add(time.Minute)
			f.loads(calm, calm) // both have room
			f.exec(`UPDATE bot_routines SET next_at = $1`, f.clock.Now())
			want := map[bool]string{true: "host-1", false: "host-2"}[ran]
			gate(want)
			next := f.text(`SELECT id::text FROM bot_turns WHERE routine_id = $1 ORDER BY created_at DESC LIMIT 1`, r.ID)
			a := f.wantOn(next, want)
			if reused := map[bool]string{true: "agent-1", false: ""}[ran]; a.ReuseAgentID != reused {
				t.Errorf("it reuses %q, want %q", a.ReuseAgentID, reused)
			}
		})
	}
}

func TestAContainerTurnGoesOnlyToAHostThatMayRunBots(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.e.Container = ContainerLauncher{}
	f.publishImage()
	f.containerHost(f.ann, "box-1")
	f.mayRunBots("box-1", false)
	f.bot(f.ann, "boxed")
	f.exec(`UPDATE bots SET runtime = 'container'`)
	turn := f.say("boxed", "", "Hi")
	f.pass()
	f.waitsFor(turn, "allowed to run bot turns")
	f.mayRunBots("box-1", true)
	f.pass()
	f.wantOn(turn, "box-1")
}

// A bot that moves takes its files, as its last turn left them, and what it was doing with it.
func TestAMovedBotKeepsItsFilesAndItsTrainOfThought(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	f.warmed()
	if _, err := f.s.PutFile(f.ctx, f.ann, owner, "rover", hostclient.BotSkillPath("count"), "Count the nests.", ""); err != nil {
		t.Fatal(err)
	}
	f.loads(load{92, 20}, calm)
	turn := f.say("rover", "", "And the kingfisher?")
	f.pass()
	a := f.wantOn(turn, "host-2")
	files := map[string]string{}
	for _, fl := range a.Files {
		files[fl.Path] = fl.Content
	}
	for path, want := range map[string]string{"MEMORY.md": "Herons nest by the weir.", hostclient.BotSkillPath("count"): "Count the nests.", "SOUL.md": f.file("rover", "SOUL.md")} {
		if files[path] != want {
			t.Errorf("%s went as %q, want %q", path, files[path], want)
		}
	}
	for _, want := range []string{"## Handoff from previous session", "The heron nests by the weir.", "## Recent conversation history", "And the kingfisher?"} {
		if !strings.Contains(a.Prompt, want) {
			t.Errorf("the new session's prompt lacks %q", want)
		}
	}
	if a.ReuseAgentID != "" {
		t.Errorf("it reuses %q, which is on host-1", a.ReuseAgentID)
	}
	if got := f.text(`SELECT session_break_reason || ' ' || handoff_included FROM bot_turns WHERE id = $1`, turn); got != "host_moved true" {
		t.Errorf("the turn says %q", got)
	}

	// What it does there comes back too, and its next turn goes on there.
	f.run(turn, "agent-2")
	f.moveAgent("agent-2", "host-2")
	f.clock.Add(2 * time.Second)
	if _, err := f.s.Done(f.ctx, f.ann, "host-2", turn, "done"); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE agents SET status = 'closed', updated_at = $1 WHERE id = 'agent-2'`, f.clock.Now())
	f.clock.Add(3 * time.Minute)
	f.loads(calm, busier)
	f.pass()
	f.collect(turn, map[string]string{"MEMORY.md": "Herons by the weir, kingfishers by the bridge."})
	next := f.say("rover", "", "Thanks")
	f.pass()
	if a := f.wantOn(next, "host-2"); a.ReuseAgentID != "agent-2" {
		t.Errorf("its next turn reuses %q", a.ReuseAgentID)
	}
	if got := f.file("rover", "MEMORY.md"); got != "Herons by the weir, kingfishers by the bridge." {
		t.Errorf("MEMORY.md = %q", got)
	}
}

// A routine that keeps a session goes on with what it was doing wherever its next turn lands, also for a bot that keeps its
// host, or whose host was changed. One that stays gets the prompt it always had.
func TestARoutinesSessionMovesWithIt(t *testing.T) {
	t.Parallel()
	lost := func(f *engineFixture) { f.die("host-1"); f.clock.Add(2 * time.Minute); f.loads(calm, calm) }
	stays := func(*engineFixture) {}
	for name, c := range map[string]struct {
		bot  string // SQL on bots, before its first turn
		then func(f *engineFixture)
		host string
	}{
		"it may move":                  {`keep_host = false`, lost, "host-2"},
		"it keeps its host":            {`keep_host = true`, lost, "host-2"},
		"its host is changed":          {`host = 'host-1'`, func(f *engineFixture) { f.exec(`UPDATE bots SET host = 'host-2'`) }, "host-2"},
		"it may move, and stays":       {`keep_host = false`, stays, "host-1"},
		"it keeps its host, and stays": {`keep_host = true`, stays, "host-1"},
		"pinned, and stays":            {`host = 'host-1'`, stays, "host-1"},
		"stays, its agent closed": {`keep_host = true`, func(f *engineFixture) {
			f.exec(`UPDATE agents SET status = 'closed', updated_at = $1 WHERE id = 'agent-1'`, f.clock.Now())
		}, "host-1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			f.exec(`UPDATE bots SET ` + c.bot)
			r := f.dueNow("")
			f.exec(`UPDATE bot_routines SET isolated_session = false`)
			first := f.firing(r)
			f.pass()
			f.wantOn(first, "host-1")
			f.run(first, "agent-1")
			f.agent("agent-1", "idle", 1, "The heron nests by the weir.")
			for range 2 {
				f.clock.Add(2 * time.Second)
				f.pass()
			}
			f.collect(first, nil)
			c.then(f)
			f.clock.Add(time.Second)
			f.exec(`UPDATE bot_routines SET next_at = $2 WHERE id = $1`, r.ID, f.clock.Now())
			f.pass()
			f.pass()
			next := f.text(`SELECT id::text FROM bot_turns WHERE routine_id = $1 ORDER BY created_at DESC LIMIT 1`, r.ID)
			if next == first {
				t.Fatal("no second turn")
			}
			a := f.wantOn(next, c.host)
			moved := c.host != "host-1"
			for _, part := range []string{"## Handoff from previous session", "The heron nests by the weir."} {
				if strings.Contains(a.Prompt, part) != moved {
					t.Errorf("the prompt has %q: %v, want %v", part, !moved, moved)
				}
			}
			if got := f.text(`SELECT handoff_included::text FROM bot_turns WHERE id = $1`, next); got != fmt.Sprint(moved) {
				t.Errorf("handoff_included = %s, want %v", got, moved)
			}
			if reason := f.text(`SELECT session_break_reason FROM bot_turns WHERE id = $1`, next); (reason == "host_moved") != moved {
				t.Errorf("session_break_reason = %q", reason)
			}
		})
	}
}

// A container routine whose host may no longer run bots goes on, on the one that may: with a handoff of what it was doing if it keeps a session, and
// without one if each run is its own. While its own host still may, it stays there, and while none may it waits.
func TestAContainerRoutineChangesHosts(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		isolated bool
		allowed  string // once the first run is over; "" for none
		handoff  bool
	}{
		"keeps a session, and moves": {false, "host-2", true},
		"keeps a session, and stays": {false, "host-1", false},
		"isolated, and moves":        {true, "host-2", false},
		"waits":                      {false, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.e.Container = ContainerLauncher{}
			f.publishImage()
			f.exec(`UPDATE hosts SET runtime = 'container', stream_id = gen_random_uuid() WHERE name = 'host-1'`)
			f.containerHost(f.ann, "host-2")
			f.mayRunBots("host-2", false)
			f.botOff(f.ann, "rover")
			f.exec(`UPDATE bots SET runtime = 'container'`)
			r := f.dueNow("")
			f.exec(`UPDATE bot_routines SET isolated_session = $1`, c.isolated)
			first := f.firing(r)
			f.pass()
			if a := f.wantOn(first, "host-1"); a.Container == nil {
				t.Fatal("it does not run in a container")
			}
			f.run(first, "agent-1")
			f.agent("agent-1", "idle", 1, "The heron nests by the weir.")
			if _, err := f.s.Done(f.ctx, f.ann, "host-1", first, "done"); err != nil {
				t.Fatal(err)
			}
			f.clock.Add(doneWaitMax + time.Second)
			f.pass()
			f.collect(first, nil)

			f.mayRunBots("host-1", c.allowed == "host-1")
			f.mayRunBots("host-2", c.allowed == "host-2")
			f.exec(`UPDATE bot_routines SET next_at = $2 WHERE id = $1`, r.ID, f.clock.Now())
			f.pass()
			f.pass()
			next := f.text(`SELECT id::text FROM bot_turns WHERE routine_id = $1 ORDER BY created_at DESC, id = $2 LIMIT 1`, r.ID, first)
			if next == first {
				t.Fatal("no second turn")
			}
			host := c.allowed
			if host == "" {
				f.waitsFor(next, ErrNoHost.Msg, "none of this account's computers is allowed to run bot turns")
				host = "host-2"
				f.mayRunBots(host, true)
				f.pass()
			}
			a := f.wantOn(next, host)
			if a.Container == nil || a.ReuseAgentID != "" {
				t.Errorf("container %+v, reuses %q: want a new container with a new agent", a.Container, a.ReuseAgentID)
			}
			for _, part := range []string{"## Handoff from previous session", "The heron nests by the weir."} {
				if strings.Contains(a.Prompt, part) != c.handoff {
					t.Errorf("the prompt has %q: %v, want %v", part, !c.handoff, c.handoff)
				}
			}
			if got := f.text(`SELECT handoff_included::text FROM bot_turns WHERE id = $1`, next); got != fmt.Sprint(c.handoff) {
				t.Errorf("handoff_included = %s, want %v", got, c.handoff)
			}
		})
	}
}

// moveAgent files agent, which the fixture has host-1 report, under host.
func (f *engineFixture) moveAgent(agent, host string) {
	f.t.Helper()
	f.exec(`INSERT INTO workspaces (host, id, name, kind, status, directory) VALUES ($1, 'wks-bot', 'Bot', 'directory', 'done', '/b') ON CONFLICT DO NOTHING`, host)
	f.exec(`UPDATE agents SET host = $1 WHERE id = $2`, host, agent)
}

// A lane's next turn does not start on another host before the last one's files are back from its own.
func TestABotDoesNotMoveBeforeItsFilesAreBack(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	first := f.say("rover", "", "Hi")
	f.pass()
	f.run(first, "agent-1")
	f.agent("agent-1", "idle", 1, "Hello.")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass() // it ended, and its files are asked for
	f.loads(load{95, 95}, calm)
	again := f.say("rover", "", "More")
	for range 3 {
		f.pass()
	}
	if _, _, ok := f.started(again); ok {
		t.Fatal("it started on another host with its files still on host-1")
	}
	f.collect(first, map[string]string{"MEMORY.md": "Kept."})
	f.pass()
	f.wantOn(again, "host-2")
}

// laneTurns is how many turns of lane are starting or running.
func (f *engineFixture) laneTurns(lane string) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM bot_turns WHERE lane_id = $1::uuid AND status IN ('starting', 'running')`, lane)
}

// Two servers that look at once, while each host in turn has the most room, start one turn of a lane.
func TestOneLaneNeverStartsOnTwoHostsAtOnce(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	other := NewEngine(f.s)
	other.Logf = t.Logf
	other.Paseo = f.e.Paseo
	b, err := f.s.Get(f.ctx, f.ann, "rover")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		f.say("rover", "", fmt.Sprintf("Message %d", i))
		if i%2 == 0 {
			f.loads(calm, busier)
		} else {
			f.loads(busier, calm)
		}
		var wg sync.WaitGroup
		for _, e := range []*Engine{f.e, other, f.e, other} {
			wg.Go(func() {
				if err := e.dispatch(f.ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if n := f.laneTurns(b.DefaultThreadID); n != 1 {
			t.Fatalf("%d turns of the lane at work", n)
		}
	}
	if n := f.starts(); n != 1 {
		t.Fatalf("%d starts, want 1", n)
	}
}

// An agent of the lane that is still at work on another host is stopped first: the next turn waits, saying so.
func TestALaneWaitsForItsAgentOnAnotherHostToStop(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	first := f.say("rover", "", "Hi")
	f.pass()
	f.run(first, "agent-1")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", first, "gave up"); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collect(first, nil)
	f.agent("agent-1", "running", 0, "") // it goes on all the same
	f.mayRunBots("host-1", false)
	turn := f.say("rover", "", "Again")
	for range 3 {
		f.pass()
	}
	f.waitsFor(turn, "agent is still at work on host-1")
	// No host may take it any more: it says that, and no longer what it waited for before.
	f.mayRunBots("host-2", false)
	f.pass()
	f.waitsFor(turn, ErrNoHost.Msg, "none of this account's computers is allowed to run bot turns")
	if got, _ := f.turn(turn); strings.Contains(got.Error, "still at work") {
		t.Fatalf("error %q is of the wait before", got.Error)
	}
	f.mayRunBots("host-2", true)
	f.pass()
	f.waitsFor(turn, "agent is still at work on host-1")
	if n := f.count(`SELECT count(*) FROM commands WHERE kind = 'cancel_agent' AND host = 'host-1' AND args->>'agentId' = 'agent-1'`); n != 1 {
		t.Fatalf("%d stops sent, want 1", n)
	}
	f.agent("agent-1", "idle", 2, "Stopped.")
	f.pass()
	f.wantOn(turn, "host-2")
}

// waitsForItsAgent has rover's main chat fail on host-1 while its agent goes on there, and the next message wait for that, as host-2 has room and host-1 none.
func (f *engineFixture) waitsForItsAgent() (turn string) {
	f.t.Helper()
	first := f.say("rover", "", "Hi")
	f.pass()
	f.wantOn(first, "host-1")
	f.run(first, "agent-1")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", first, "gave up"); err != nil {
		f.t.Fatal(err)
	}
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collect(first, nil)
	f.agent("agent-1", "running", 0, "")
	f.loads(load{95, 95}, calm)
	turn = f.say("rover", "", "Again")
	f.pass()
	f.waitsFor(turn, "agent is still at work on host-1")
	return turn
}

// stops are how many stops agent-1 was sent.
func (f *engineFixture) stops() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM commands WHERE kind = 'cancel_agent' AND args->>'agentId' = 'agent-1'`)
}

// waits15 has d go by with a pass every 15 seconds, as the engine's tick makes them, while the hosts report what they did and answer each stop with status.
func (f *engineFixture) waits15(d time.Duration, status string) {
	f.t.Helper()
	for range int(d / (15 * time.Second)) {
		for _, c := range f.commands(hostclient.CancelAgentKind) {
			f.exec(`UPDATE commands SET status = $2, finished_at = $3 WHERE id = $1 AND status = 'queued'`, c.ID, status, f.clock.Now())
		}
		f.clock.Add(15 * time.Second)
		f.exec(`UPDATE agents SET updated_at = $1 WHERE status = 'running'`, f.clock.Now())
		f.loads(load{95, 95}, calm)
		f.pass()
	}
}

// A turn waits 10 minutes for its lane's agent on another host to stop, whatever becomes of the stops, which are sent a minute
// apart. The owner is told at 10 minutes. Then it starts where that agent is, if it may, and else fails, saying why: never on a
// second host while the first one still reports the agent at work.
func TestTheWaitForAnAgentOnAnotherHostEnds(t *testing.T) {
	t.Parallel()
	other := func(f *engineFixture) { // agent-2 of the same lane, at work on host-3
		f.exec(`INSERT INTO workspaces (host, id, name, kind, status, directory) VALUES ('host-3', 'wks-bot', 'Bot', 'directory', 'done', '/b')`)
		f.exec(`INSERT INTO agents SELECT (jsonb_populate_record(a, '{"host": "host-3", "id": "agent-2"}')).* FROM agents a WHERE id = 'agent-1'`)
		f.exec(`INSERT INTO bot_turns SELECT (jsonb_populate_record(t, jsonb_build_object('id', gen_random_uuid(), 'host', 'host-3', 'agent_id', 'agent-2', 'start_command_id', null, 'collect_command_id', null, 'trigger_message_id', null))).*
			FROM bot_turns t WHERE agent_id = 'agent-1'`)
	}
	for name, c := range map[string]struct {
		stop string // what comes of each stop
		then func(f *engineFixture)
		host string // where it starts; "" when it fails
		why  []string
	}{
		"the stops succeed":                      {hostclient.CommandSucceeded, nil, "host-1", nil},
		"the stops fail":                         {hostclient.CommandFailed, nil, "host-1", nil},
		"its host is allowed no more":            {hostclient.CommandSucceeded, func(f *engineFixture) { f.mayRunBots("host-1", false) }, "", []string{"its computer host-1 is not allowed to run bot turns"}},
		"nor allowed, and the stops fail":        {hostclient.CommandFailed, func(f *engineFixture) { f.mayRunBots("host-1", false) }, "", []string{"its computer host-1 is not allowed to run bot turns"}},
		"its host is being put away":             {hostclient.CommandSucceeded, func(f *engineFixture) { f.exec(`UPDATE hosts SET draining = true WHERE name = 'host-1'`) }, "", []string{"host-1 is being put away"}},
		"its host comes and goes":                {hostclient.CommandSucceeded, func(f *engineFixture) { f.exec(`UPDATE hosts SET intermittent = true WHERE name = 'host-1'`) }, "", []string{"host-1 is not one that is always on"}},
		"its host cannot run the model any more": {hostclient.CommandSucceeded, func(f *engineFixture) { f.exec(`UPDATE hosts SET providers = '[]' WHERE name = 'host-1'`) }, "", []string{"The turn cannot go to host-1 either: "}},
		"the bot is pinned elsewhere":            {hostclient.CommandSucceeded, func(f *engineFixture) { f.exec(`UPDATE bots SET host = 'host-2'`) }, "", []string{"it runs only on host-2"}},
		"agents on two hosts":                    {hostclient.CommandSucceeded, other, "", []string{"still at work on host-1 and host-3"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			turn := f.waitsForItsAgent()
			if c.then != nil {
				c.then(f)
			}
			f.waits15(10*time.Minute-15*time.Second, c.stop)
			f.waitsFor(turn, "agent is still at work on host-1")
			f.alerts(1, "before 10 minutes") // of the turn that failed
			f.waits15(15*time.Second, c.stop)
			f.alerts(2, "at 10 minutes")
			if body := f.text(`SELECT title FROM notification_events WHERE kind = 'bot_alert' ORDER BY id DESC LIMIT 1`); !strings.Contains(body, "cannot start") {
				t.Errorf("the alert says %q", body)
			}
			f.waits15(15*time.Second, c.stop)
			if n := f.stops(); n < 5 || n > 11 {
				t.Errorf("%d stops in 10 minutes, want one a minute at most, and more than a few", n)
			}
			if c.host != "" {
				f.wantOn(turn, c.host)
			} else {
				got, _ := f.turn(turn)
				if got.Status != TurnFailed || !got.StartFailed {
					t.Fatalf("turn = %+v, want it failed", got)
				}
				for _, w := range append(c.why, "still at work on host-1", "told to stop for 10 minutes", "then retry") {
					if !strings.Contains(got.Error, w) {
						t.Errorf("error %q lacks %q", got.Error, w)
					}
				}
			}
			f.waits15(time.Minute, c.stop)
			f.alerts(2, "after it")
			if n := f.count(`SELECT count(*) FROM commands WHERE kind = 'bot_turn_start' AND host <> 'host-1'`); n != 0 {
				t.Fatalf("%d starts on a second host while the first one's agent is at work", n)
			}
		})
	}
}

// A turn that was given up on waits anew when the owner has it retried, and starts elsewhere once the agent has stopped.
func TestARetryWaitsAnewForTheAgentOnAnotherHost(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	turn := f.waitsForItsAgent()
	f.mayRunBots("host-1", false)
	f.waits15(11*time.Minute, hostclient.CommandSucceeded)
	if got, _ := f.turn(turn); got.Status != TurnFailed {
		t.Fatalf("turn = %+v, want it failed", got)
	}
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "rover", turn); err != nil {
		t.Fatal(err)
	}
	f.waits15(5*time.Minute, hostclient.CommandSucceeded)
	if got, _ := f.turn(turn); got.Status != TurnQueued {
		t.Fatalf("turn = %+v, want it to wait anew", got)
	}
	f.agent("agent-1", "idle", 2, "Stopped.")
	f.pass()
	f.wantOn(turn, "host-2")
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE agent_wait_since IS NOT NULL`); n != 0 {
		t.Errorf("%d turns still say that they wait for an agent", n)
	}
}

// A wait before, for any host at all, is no wait for the agent.
func TestTheWaitForAnAgentCountsFromItsOwnStart(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	turn := f.waitsForItsAgent()
	f.waits15(5*time.Minute, hostclient.CommandSucceeded)
	f.mayRunBots("host-1", false)
	f.mayRunBots("host-2", false)
	f.waits15(10*time.Minute, hostclient.CommandSucceeded)
	f.waitsFor(turn, ErrNoHost.Msg)
	f.mayRunBots("host-2", true)
	f.waits15(9*time.Minute, hostclient.CommandSucceeded)
	f.waitsFor(turn, "agent is still at work on host-1")
	f.waits15(2*time.Minute, hostclient.CommandSucceeded)
	if got, _ := f.turn(turn); got.Status != TurnFailed {
		t.Fatalf("turn = %+v, want it failed", got)
	}
}

// The main chat's old agent goes on in the background once the main chat is the owner's alone. At work there it is no
// leftover of the main chat's, which starts on another host without waiting for it, and it is not stopped.
func TestTheMainChatDoesNotWaitForItsOldAgentAtWorkInTheBackground(t *testing.T) {
	t.Parallel()
	for name, recorded := range map[string]bool{"its turn runs": true, "its turn is starting": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			f.warmed()
			b := f.ownerMain("rover", true)
			round := f.post1("rover", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "Count the nests."}).TurnID
			if lane := f.text(`SELECT lane_id::text FROM bot_turns WHERE id = $1`, round); lane != b.BackgroundThreadID {
				t.Fatalf("an agent's message is in lane %s, want the background", lane)
			}
			f.pass()
			if a := f.wantOn(round, "host-1"); a.ReuseAgentID != "agent-1" {
				t.Fatalf("the background reuses %q, want the main chat's old agent", a.ReuseAgentID)
			}
			if recorded {
				f.run(round, "agent-1")
			} else {
				f.agent("agent-1", "running", 0, "") // the host says so before the start's result is in
			}

			f.loads(load{90, 20}, calm)
			turn := f.say("rover", "", "And the kingfisher?")
			f.pass()
			f.wantOn(turn, "host-2")
			f.pass() // with the main chat at work on host-2
			if n := f.count(`SELECT count(*) FROM commands WHERE kind = 'cancel_agent'`); n != 0 {
				t.Fatalf("%d stops sent, want none", n)
			}
			if got, _ := f.turn(round); got.Status != map[bool]string{true: TurnRunning, false: TurnStarting}[recorded] {
				t.Fatalf("the background's turn = %+v", got)
			}
		})
	}
}

// A host that comes back from the dead with a lane's old agent at work, while the lane runs elsewhere, has it stopped.
func TestAnAgentThatComesBackWhileItsLaneRunsElsewhereIsStopped(t *testing.T) {
	t.Parallel()
	f := roomy(t)
	first := f.say("rover", "", "Hi")
	f.pass()
	f.run(first, "agent-1")
	f.die("host-1")
	f.clock.Add(3 * time.Hour) // the turn is given up on
	f.loads(calm, calm)
	f.pass()
	if got, _ := f.turn(first); got.Status != TurnFailed {
		t.Fatalf("the lost turn = %+v", got)
	}
	f.clock.Add(time.Hour) // and so are its files, and the stop sent to its host
	f.exec(`UPDATE commands SET status = 'expired', finished_at = $1 WHERE host = 'host-1' AND status = 'queued'`, f.clock.Now())
	f.exec(`UPDATE bot_turns SET collected_at = $2 WHERE id = $1`, first, f.clock.Now())
	f.loads(calm, calm)
	turn := f.say("rover", "", "Again")
	f.pass()
	f.wantOn(turn, "host-2")
	stops := func() int {
		return f.count(`SELECT count(*) FROM commands WHERE kind = 'cancel_agent' AND host = 'host-1' AND status = 'queued'`)
	}
	if stops() != 0 {
		t.Fatal("a host that is away was sent a stop")
	}
	f.comeBack("host-1")
	f.pass()
	f.pass()
	if n := stops(); n != 1 {
		t.Fatalf("%d stops for the agent that came back, want 1", n)
	}
	if got, _ := f.turn(turn); got.Status != TurnStarting {
		t.Fatalf("the lane's turn = %+v", got)
	}
}

// A host reloads a warm agent that is idle ahead of its next turn (hostclient's early reloads), and it shows as initializing meanwhile, for
// up to a minute. That is no work: the lane starts on another host at once, and the agent is sent no stop. One that was given something since it
// was last idle, or that its host never called idle, is at work.
func TestAnAgentThatIsOnlyReloadedIsNotAtWork(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		since func(f *engineFixture)
		waits bool
	}{
		"only reloaded":                      {func(*engineFixture) {}, false},
		"its message is newer than its idle": {func(f *engineFixture) { f.exec(`UPDATE agents SET last_user_message_at = $1`, f.clock.Now()) }, true},
		"its last message is not known":      {func(f *engineFixture) { f.exec(`UPDATE agents SET last_user_message_at = NULL`) }, true},
		"its host never called it idle":      {func(f *engineFixture) { f.exec(`UPDATE transcripts SET whole_at = NULL`) }, true},
		"it is being sent a message": {func(f *engineFixture) {
			f.exec(`INSERT INTO commands (host, kind, args, status, created_at, expires_at) VALUES ('host-1', 'send_message', '{"agentId": "agent-1"}', 'running', $1, $1::timestamptz + interval '10 minutes')`, f.clock.Now())
		}, true},
		"it is being given a turn": {func(f *engineFixture) {
			f.exec(`INSERT INTO commands (host, kind, args, status, created_at, expires_at) VALUES ('host-1', 'bot_turn_start', '{"reuseAgentId": "agent-1"}', 'succeeded', $1, $1::timestamptz + interval '10 minutes')`, f.clock.Now())
		}, true},
		"a turn could not be given to it": {func(f *engineFixture) {
			f.exec(`INSERT INTO commands (host, kind, args, status, created_at, expires_at) VALUES ('host-1', 'bot_turn_start', '{"reuseAgentId": "agent-1"}', 'expired', $1, $1::timestamptz + interval '10 minutes')`, f.clock.Now())
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := roomy(t)
			f.exec(`UPDATE bots SET keep_host = false`)
			asked := f.clock.Now()
			f.warmed()
			f.exec(`UPDATE agents SET last_user_message_at = $1`, asked)
			f.clock.Add(time.Minute)
			f.mayRunBots("host-1", false)
			f.loads(calm, calm)
			now := f.clock.Now()
			f.report("agent-1", "initializing", &now)
			c.since(f)
			turn := f.say("rover", "", "And the kingfisher?")
			f.pass()
			if c.waits {
				f.waitsFor(turn, "agent is still at work on host-1")
				if n := f.stops(); n != 1 {
					t.Fatalf("%d stops, want 1", n)
				}
				return
			}
			if a := f.wantOn(turn, "host-2"); !strings.Contains(a.Prompt, "## Handoff from previous session") {
				t.Error("the new session gets no handoff")
			}
			f.pass() // with the lane at work on host-2, and the reload on host-1 still under way
			if n := f.stops(); n != 0 {
				t.Fatalf("%d stops for an agent that is only reloaded", n)
			}
			// Then it does something after all: it is stopped.
			f.exec(`UPDATE agents SET status = 'running' WHERE id = 'agent-1'`)
			f.pass()
			if n := f.stops(); n != 1 {
				t.Fatalf("%d stops for an agent at work beside its lane, want 1", n)
			}
		})
	}
}

// keepHost is set by the owner, or a token that may edit the bot, and by no proposal.
func TestKeepHostIsASetting(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	if b := f.bot(f.ann, "rover"); b.KeepHost {
		t.Fatal("a new bot keeps its host")
	}
	on := true
	b, err := f.s.Update(f.ctx, f.ann, owner, "rover", Patch{KeepHost: &on})
	if err != nil || !b.KeepHost {
		t.Fatalf("update = %+v, %v", b, err)
	}
	if b, err = f.s.Update(f.ctx, f.ann, owner, "rover", Patch{Role: str("Counts herons")}); err != nil || !b.KeepHost {
		t.Fatalf("another update = %+v, %v", b, err)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE action = 'bot.update' AND summary->'after'->>'keep_host' = 'true' AND summary->'before'->>'keep_host' = 'false'`); n != 1 {
		t.Fatalf("%d audit records of the change", n)
	}
}

func TestAProposalCannotChangeKeepHost(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "rover")
	err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
		_, _, _, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", "rover", "", json.RawMessage(`{"keepHost":false}`))
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "cannot change keepHost") {
		t.Fatalf("a proposal of keepHost = %v", err)
	}
}

// Unpinning a bot that has both host and keep_host set clears both so BotRoomsTx balances its turns
// across allowed hosts (while keeping warm stickiness when the warm host still has room).
func TestUnpinningBotRelaxesHostAndKeepHost(t *testing.T) {
	t.Parallel()
	pinBoth := func(f *engineFixture) {
		f.t.Helper()
		f.exec(`UPDATE bots SET host = 'host-1', keep_host = true WHERE slug = 'rover'`)
	}
	t.Run("toggling keepHost false clears host pin", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		pinBoth(f)
		off := false
		b, err := f.s.Update(f.ctx, f.ann, owner, "rover", Patch{KeepHost: &off})
		if err != nil || b.Host != "" || b.KeepHost {
			t.Fatalf("update keepHost=false = host:%q keepHost:%v (%v)", b.Host, b.KeepHost, err)
		}
		f.loads(load{95, 95}, calm)
		turn := f.say("rover", "", "Hi")
		f.pass()
		f.wantOn(turn, "host-2")
	})
	t.Run("clearing host via Update clears keep_host", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		pinBoth(f)
		empty := ""
		b, err := f.s.Update(f.ctx, f.ann, owner, "rover", Patch{Host: &empty})
		if err != nil || b.Host != "" || b.KeepHost {
			t.Fatalf("update host='' = host:%q keepHost:%v (%v)", b.Host, b.KeepHost, err)
		}
		f.loads(load{95, 95}, calm)
		turn := f.say("rover", "", "Hi")
		f.pass()
		f.wantOn(turn, "host-2")
	})
	t.Run("clearing host via bot_update proposal clears keep_host", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		pinBoth(f)
		var botID string
		var beforeJSON, proposedJSON []byte
		err := pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
			var err error
			botID, beforeJSON, proposedJSON, err = f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", "rover", "", json.RawMessage(`{"host":""}`))
			return err
		})
		if err != nil {
			t.Fatalf("prepare proposal: %v", err)
		}
		err = pgx.BeginFunc(f.ctx, f.d.Owner, func(tx pgx.Tx) error {
			_, _, stale, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, owner.Name, "bot_update", botID, beforeJSON, proposedJSON)
			if stale {
				t.Fatal("proposal was stale")
			}
			return err
		})
		if err != nil {
			t.Fatalf("apply proposal: %v", err)
		}
		b, err := f.s.Get(f.ctx, f.ann, "rover")
		if err != nil || b.Host != "" || b.KeepHost {
			t.Fatalf("after proposal = host:%q keepHost:%v (%v)", b.Host, b.KeepHost, err)
		}
		f.loads(load{95, 95}, calm)
		turn := f.say("rover", "", "Hi")
		f.pass()
		f.wantOn(turn, "host-2")
	})
	t.Run("explicit host empty with keepHost true preserves keepHost", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		pinBoth(f)
		empty, on := "", true
		b, err := f.s.Update(f.ctx, f.ann, owner, "rover", Patch{Host: &empty, KeepHost: &on})
		if err != nil || b.Host != "" || !b.KeepHost {
			t.Fatalf("update host='' keepHost=true = host:%q keepHost:%v (%v)", b.Host, b.KeepHost, err)
		}
	})
	t.Run("updating host='' when already empty preserves keepHost", func(t *testing.T) {
		t.Parallel()
		f := roomy(t)
		f.exec(`UPDATE bots SET host = '', keep_host = true WHERE slug = 'rover'`)
		empty := ""
		b, err := f.s.Update(f.ctx, f.ann, owner, "rover", Patch{Host: &empty, Role: str("Counts herons")})
		if err != nil || b.Host != "" || !b.KeepHost {
			t.Fatalf("update with host already empty = host:%q keepHost:%v (%v)", b.Host, b.KeepHost, err)
		}
	})
}

// A host is judged for a turn by the check that decides for its runs: the static one where someone set a cap
// on its runs by hand, else the dynamic one. The cap itself holds no turn.
func TestATurnsHostIsJudgedByTheCheckThatDecidesForItsRuns(t *testing.T) {
	t.Parallel()
	const pressure = "CPU pressure 60% now"
	for name, c := range map[string]struct {
		runCap *int // set by hand on host-1, which has two runs going
		load   load
		short  string // in why host-1 is short of room; "" when it is not
	}{
		"no cap, under pressure":           {nil, calm, pressure},
		"a cap of 0 is none":               {new(0), calm, pressure},
		"at its cap, under pressure":       {new(2), calm, ""},
		"over its cap, under pressure":     {new(1), calm, ""},
		"under its cap, under pressure":    {new(5), calm, ""},
		"capped, at a limit of the static": {new(5), load{30, 95}, "CPU 95% now"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRunsFixture(t, false)
			f.minute("host-1", c.load, 0)
			f.exec(`UPDATE host_minutes SET psi_cpu_some = 60`)
			f.owned("Fix the page")
			f.owned("Fix the form")
			f.exec(`INSERT INTO host_admission_overrides (host, max_concurrent_runs) VALUES ('host-1', $1)`, c.runCap)
			e := workflow.NewEngine(f.d.Owner, f.clock.Now)
			e.Limits.DynamicAdmission = true
			tx, err := f.d.Owner.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(f.ctx) }()
			rooms, err := e.BotRoomsTx(f.ctx, tx, []string{"host-1"})
			if err != nil || len(rooms) != 1 {
				t.Fatalf("rooms = %+v, %v", rooms, err)
			}
			if got := rooms[0].Short; (got == "") != (c.short == "") || !strings.Contains(got, c.short) || strings.Contains(got, "concurrency") {
				t.Errorf("short = %q, want %q", got, c.short)
			}
			if got := rooms[0].OnlyCPU; got != (c.short != "") {
				t.Errorf("short only of CPU = %v with %q", got, rooms[0].Short)
			}
		})
	}
}

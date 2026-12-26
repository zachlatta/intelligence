package bot

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// oneTimeFixture is a bot with a routine that runs hourly, each time in a session of its own.
func oneTimeFixture(t *testing.T) *engineFixture {
	t.Helper()
	f := newEngineFixture(t)
	f.bot(f.ann, "watch")
	if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "watch", RoutineSpec{Name: str("Hourly look"), Instructions: str("Look."), Every: str("1h")}); err != nil {
		t.Fatal(err)
	}
	return f
}

// fire runs the routine's next slot on agent and returns its turn, at work.
func (f *engineFixture) fire(agent string) string {
	f.t.Helper()
	f.clock.Add(time.Hour + time.Minute)
	f.pass()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE kind = 'routine' ORDER BY created_at DESC LIMIT 1`).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.run(id, agent)
	return id
}

// answer has agent say text and rest, and its turn end.
func (f *engineFixture) answer(agent, text string) {
	f.t.Helper()
	f.agent(agent, "idle", 1, text)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
}

// archives are the commands to archive agent, oldest first.
func (f *engineFixture) archives(agent string) []cmd {
	f.t.Helper()
	var out []cmd
	for _, c := range f.commands(hostclient.ParkAgentsKind) {
		var a hostclient.ParkAgentsArgs
		if err := json.Unmarshal(c.Args, &a); err != nil {
			f.t.Fatal(err)
		}
		if a.AgentID == agent {
			out = append(out, c)
		}
	}
	return out
}

// later has the engine pass every 15 seconds for d.
func (f *engineFixture) later(d time.Duration) {
	f.t.Helper()
	for range int(d / Tick) {
		f.clock.Add(Tick)
		f.pass()
	}
}

func (f *engineFixture) wantArchives(when, agent string, n int) {
	f.t.Helper()
	if got := f.archives(agent); len(got) != n {
		f.t.Fatalf("%s: %d commands to archive %s, want %d", when, len(got), agent, n)
	}
}

func TestAOneTimeSessionIsArchivedOnceItsTurnIsCollected(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(f *engineFixture, turn string){
		TurnSucceeded: func(f *engineFixture, _ string) { f.answer("agent-r", "All clear.") },
		TurnFailed: func(f *engineFixture, turn string) {
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "could not look"); err != nil {
				f.t.Fatal(err)
			}
			f.answer("agent-r", "I could not look.")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := oneTimeFixture(t)
			turn := f.fire("agent-r")
			f.later(time.Minute)
			f.wantArchives("at work", "agent-r", 0)
			end(f, turn)
			f.later(2 * time.Minute)
			if got, _ := f.turn(turn); got.Status != name {
				t.Fatalf("the turn is %s", got.Status)
			}
			f.wantArchives("before its files are back", "agent-r", 0)
			f.collect(turn, nil)
			f.later(time.Minute)
			f.wantArchives("a minute after they are", "agent-r", 1)
			if got, want := string(f.archives("agent-r")[0].Args), `{"doneAt": {"seq": 1, "epoch": "e1"}, "agentId": "agent-r"}`; got != want {
				t.Fatalf("args = %s, want %s", got, want)
			}
		})
	}
}

func TestACanceledOneTimeSessionIsArchivedOnceItStops(t *testing.T) {
	t.Parallel()
	f := oneTimeFixture(t)
	turn := f.fire("agent-r")
	if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "watch", turn); err != nil {
		t.Fatal(err)
	}
	f.later(time.Minute)
	f.wantArchives("still at work", "agent-r", 0)
	f.agent("agent-r", "idle", 1, "Stopped.")
	f.later(time.Minute)
	f.wantArchives("with its stop on the way", "agent-r", 0)
	f.finish(f.commands(hostclient.CancelAgentKind)[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-r"}, "")
	f.later(time.Minute)
	f.wantArchives("once stopped", "agent-r", 1)
}

// The transcript of an archived session is read as before: the page's own read of it.
func TestAnArchivedOneTimeSessionsTranscriptStillOpens(t *testing.T) {
	t.Parallel()
	f := oneTimeFixture(t)
	turn := f.fire("agent-r")
	f.answer("agent-r", "All clear.")
	f.collect(turn, nil)
	f.later(time.Minute)
	f.wantArchives("collected", "agent-r", 1)
	f.finish(f.archives("agent-r")[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-r", ArchivedAgents: 1}, "")

	r := fleet.New(f.d.Owner)
	for range 2 { // the host's own reports, without it
		f.clock.Add(time.Minute)
		if err := r.Record(f.ctx, hostclient.Report{Name: "host-1", Paseo: hostclient.PaseoStatus{Connected: true}}, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	a, _, _, err := r.AgentWorkspace(f.ctx, "host-1", "agent-r")
	if err != nil || a == nil || !a.Archived || a.Status != "closed" || a.TranscriptEntries != 2 {
		t.Fatalf("its page has %+v (%v)", a, err)
	}
	if n := f.count(`SELECT count(*) FROM transcript_entries WHERE agent_id = 'agent-r' AND text = 'All clear.'`); n != 1 {
		t.Fatalf("its last words are there %d times", n)
	}
	f.later(30 * time.Minute)
	f.wantArchives("archived", "agent-r", 1)
}

func TestSessionsThatGoOnAreNotArchived(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	chat := f.say("alpha-bot", "", "Good morning.")
	f.pass()
	f.run(chat, "agent-chat")
	f.answer("agent-chat", "Good morning!")

	_, round := f.goalRound("beta-bot", "Plan the picnic", "agent-goal")
	f.answer("agent-goal", "Halfway.")

	topic := f.asks("Ferry", "@gamma-bot which one?").Wakes[0].TurnID
	f.pass()
	f.run(topic, "agent-topic")
	f.answer("agent-topic", "The early one.")

	f.bot(f.ann, "delta-bot")
	shared := false
	if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "delta-bot", RoutineSpec{Name: str("Log"), Instructions: str("Log."), Every: str("1h"), IsolatedSession: &shared}); err != nil {
		t.Fatal(err)
	}
	routine := f.fire("agent-shared")
	f.answer("agent-shared", "Logged.")

	f.landCollects()
	f.later(5 * time.Minute)
	for _, id := range []string{chat, round, topic, routine} {
		if got, extra := f.turn(id); got.Status != TurnSucceeded || extra["collected_at"] == nil {
			t.Fatalf("%s turn is %s, collected at %v", got.Kind, got.Status, extra["collected_at"])
		}
	}
	if got := f.commands(hostclient.ParkAgentsKind); len(got) != 0 {
		t.Fatalf("archives %s", got[0].Args)
	}
}

// What the server knows is in use it does not even ask the host to archive.
func TestAOneTimeSessionInUseIsNotArchived(t *testing.T) {
	t.Parallel()
	another := func(status string, isolated bool) func(f *engineFixture) {
		return func(f *engineFixture) {
			f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, runtime, agent_id, isolated_session, created_by, created_at, finished_at)
				SELECT account_id, id, (SELECT id FROM bot_threads th WHERE th.bot_id = b.id AND th.is_default), 'message', $1, 'host-1', 'paseo', 'agent-r', $2, 'test', $3,
					CASE WHEN $1 = 'succeeded' THEN $3::timestamptz END FROM bots b`, status, isolated, f.clock.Now())
		}
	}
	command := func(kind, args string) func(f *engineFixture) {
		return func(f *engineFixture) {
			f.exec(`INSERT INTO commands (host, kind, args, created_at, expires_at) VALUES ('host-1', $1, $2, $3, $3::timestamptz + interval '1 hour')`,
				kind, json.RawMessage(args), f.clock.Now())
		}
	}
	for name, use := range map[string]func(f *engineFixture){
		"busy":                       func(f *engineFixture) { f.agent("agent-r", "running", 0, "") },
		"closed":                     func(f *engineFixture) { f.agent("agent-r", "closed", 0, "") },
		"another turn is queued":     another(TurnQueued, true),
		"another turn is starting":   another(TurnStarting, true),
		"another turn runs":          another(TurnRunning, true),
		"a turn that goes on had it": another(TurnSucceeded, false),
		"a start continues it":       command(hostclient.BotTurnStartKind, `{"reuseAgentId":"agent-r"}`),
		"someone wrote to it":        command(hostclient.SendMessageKind, `{"agentId":"agent-r","text":"And tomorrow?"}`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := oneTimeFixture(t)
			turn := f.fire("agent-r")
			f.answer("agent-r", "All clear.")
			use(f)
			f.collect(turn, nil)
			// not pass: the rows made above are of no turn the engine could run
			for range 8 {
				f.clock.Add(Tick)
				f.exec(`UPDATE hosts SET last_seen = $1`, f.clock.Now())
				if err := f.e.archiveOneTimeSessions(f.ctx); err != nil {
					t.Fatal(err)
				}
			}
			f.wantArchives(name, "agent-r", 0)
		})
	}
}

// The first try's session goes, and the retry has one of its own.
func TestAFailedOneTimeTurnIsRetriedWhileItsSessionIsArchived(t *testing.T) {
	t.Parallel()
	f := oneTimeFixture(t)
	first := f.fire("agent-r")
	f.exec(`UPDATE bot_turns SET provider = 'claude' WHERE id = $1`, first)
	f.answer("agent-r", "API Error: 529 Overloaded")
	if got, _ := f.turn(first); got.Status != TurnFailed {
		t.Fatalf("the first try is %s", got.Status)
	}
	f.collect(first, nil)
	f.later(time.Minute)
	f.wantArchives("the first try", "agent-r", 1)
	var retry string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1`, first).Scan(&retry); err != nil {
		t.Fatal(err)
	}
	if a := f.run(retry, "agent-again"); a.ReuseAgentID != "" {
		t.Fatalf("the retry continues %s", a.ReuseAgentID)
	}
	f.finish(f.archives("agent-r")[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-r", ArchivedAgents: 1}, "")
	f.answer("agent-again", "All clear.")
	if got, _ := f.turn(retry); got.Status != TurnSucceeded || !got.Replied {
		t.Fatalf("the retry is %+v", got)
	}
	f.collect(retry, nil)
	f.later(time.Minute)
	f.wantArchives("the retry", "agent-again", 1)
}

// However the archive goes wrong, the turn stays as it ended, the next one runs, and the tries end.
func TestAnArchiveThatFailsIsTriedAFewTimes(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		answer func(f *engineFixture, id string)
		tries  int
	}{
		"failed": {func(f *engineFixture, id string) {
			f.finish(id, hostclient.CommandFailed, nil, "not connected to the Paseo daemon")
		}, 5},
		"in use": {func(f *engineFixture, id string) {
			f.finish(id, hostclient.CommandSucceeded, map[string]any{"agentId": "agent-r", "notArchived": "it has background work"}, "")
		}, 5},
		"lost": {func(f *engineFixture, id string) { f.exec(`UPDATE commands SET status = 'sent' WHERE id = $1`, id) }, 5},
		"an older host": {func(f *engineFixture, id string) {
			f.finish(id, hostclient.CommandFailed, nil, `park_agents args: json: unknown field "doneAt"`)
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := oneTimeFixture(t)
			turn := f.fire("agent-r")
			f.answer("agent-r", "All clear.")
			f.collect(turn, nil)
			_, before := f.turn(turn)
			answered := map[string]bool{}
			step := func() {
				f.later(Tick)
				for _, a := range f.archives("agent-r") {
					if !answered[a.ID] {
						answered[a.ID] = true
						c.answer(f, a.ID)
					}
				}
			}
			for range 50 * 4 { // 50 minutes, within the hour Paseo closes it after
				step()
			}
			f.wantArchives("in the end", "agent-r", c.tries)
			_, after := f.turn(turn)
			for _, k := range []string{"status", "outcome", "error", "finished_at", "collected_at", "settled_at", "replied"} {
				if before[k] != after[k] {
					t.Errorf("%s was %v, and is %v", k, before[k], after[k])
				}
			}
			next := f.fire("agent-next")
			f.answer("agent-next", "Still clear.")
			if got, _ := f.turn(next); got.Status != TurnSucceeded {
				t.Fatalf("the next turn is %s", got.Status)
			}
		})
	}
}

// The next turn starts while the archive is still on its way.
func TestAnArchiveOnItsWayHoldsUpNoTurn(t *testing.T) {
	t.Parallel()
	f := oneTimeFixture(t)
	turn := f.fire("agent-r")
	f.answer("agent-r", "All clear.")
	f.collect(turn, nil)
	f.later(30 * time.Second)
	f.wantArchives("collected", "agent-r", 1)
	var r string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_routines`).Scan(&r); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RunRoutine(f.ctx, f.ann, owner, "watch", r); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status = 'starting'`); n != 1 {
		t.Fatalf("%d turns start, want the next", n)
	}
	if n := f.count(`SELECT count(*) FROM commands WHERE kind = 'park_agents' AND status = 'queued'`); n != 1 {
		t.Fatalf("%d archives wait, want the one", n)
	}
}

// A host that is away is not asked, so its tries are there once it is back.
func TestAOneTimeSessionOnAHostThatIsAwayWaitsForIt(t *testing.T) {
	t.Parallel()
	f := oneTimeFixture(t)
	turn := f.fire("agent-r")
	f.answer("agent-r", "All clear.")
	f.collect(turn, nil)
	f.dead = []string{"host-1"}
	f.clock.Add(2 * time.Minute)
	f.later(10 * time.Minute)
	f.wantArchives("away", "agent-r", 0)
	if got, _ := f.turn(turn); got.Status != TurnSucceeded {
		t.Fatalf("the turn is %s", got.Status)
	}
	f.dead = nil
	f.later(30 * time.Second)
	f.wantArchives("back", "agent-r", 1)
}

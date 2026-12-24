package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// removals are the two ways a routine goes: its bot's own command, from its chat's turn, and the owner's page.
// Each returns the name its turns are canceled by.
var removals = map[string]func(f *engineFixture, chat string, r Routine) (string, error){
	"by its bot": func(f *engineFixture, chat string, r Routine) (string, error) {
		return "turn:" + chat, f.s.HostDeleteRoutine(f.ctx, f.ann, "host-1", chat, r.ID)
	},
	"by the owner": func(f *engineFixture, _ string, r Routine) (string, error) {
		return owner.Name, f.s.DeleteRoutine(f.ctx, f.ann, owner, "chief", r.ID)
	},
}

func forEachRemoval(t *testing.T, test func(t *testing.T, f *engineFixture, remove func(chat string, r Routine) string)) {
	t.Helper()
	for name, how := range removals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			test(t, f, func(chat string, r Routine) string {
				t.Helper()
				by, err := how(f, chat, r)
				if err != nil {
					t.Fatal(err)
				}
				return by
			})
		})
	}
}

// chatting has the bot's chat at work, and returns its turn.
func (f *engineFixture) chatting() string {
	f.t.Helper()
	m := f.post("chief", "Drop the reminders.")
	f.pass()
	f.run(m.TurnID, "agent-chat")
	return m.TurnID
}

func (f *engineFixture) wantRemoved(when, id, by string) {
	f.t.Helper()
	turn, extra := f.turn(id)
	if turn.Status != TurnCanceled || turn.Error != routineRemoved || extra["canceled_by"] != by || turn.FinishedAt == nil {
		f.t.Fatalf("%s: the turn is %s (%q) by %v, want it canceled (%q) by %s", when, turn.Status, turn.Error, extra["canceled_by"], routineRemoved, by)
	}
}

// noHeartbeat: no turn was ever sent to a host as a heartbeat in place of its routine's instructions.
func (f *engineFixture) noHeartbeat() {
	f.t.Helper()
	for _, c := range f.commands(hostclient.BotTurnStartKind) {
		if p := startArgs(f.t, c).TurnPrompt; strings.Contains(p, "This is a heartbeat") {
			f.t.Fatalf("a routine's turn ran without its instructions: %s", p)
		}
	}
}

// Two one-time routines are due while the chat works, so their turns wait; the chat's turn then removes them.
func TestRemovingARoutineCancelsItsQueuedTurn(t *testing.T) {
	t.Parallel()
	forEachRemoval(t, func(t *testing.T, f *engineFixture, remove func(string, Routine) string) {
		one, two := f.oneTime("chief"), f.oneTime("chief")
		f.clock.Add(time.Hour - time.Second)
		chat := f.chatting()
		f.clock.Add(time.Second)
		f.agent("agent-chat", "running", 0, "")
		f.pass()
		first, second := f.routineTurn(one.ID), f.routineTurn(two.ID)
		for _, id := range []string{first, second} {
			if turn, _ := f.turn(id); turn.Status != TurnQueued {
				t.Fatalf("a routine's turn is %s, want it queued behind the chat", turn.Status)
			}
		}
		f.wantRemoved("the first", first, remove(chat, one))
		if turn, _ := f.turn(second); turn.Status != TurnQueued {
			t.Fatalf("the other routine's turn is %s", turn.Status)
		}
		f.wantRemoved("the second", second, remove(chat, two))
		f.end(chat, nil)
		f.clock.Add(time.Minute)
		f.pass()
		f.noHeartbeat()
		if n := f.starts(); n != 1 {
			t.Fatalf("%d starts, want only the chat's", n)
		}
	})
}

// Its turn waits to try its start again, the host having refused it.
func TestRemovingARoutineCancelsItsTurnThatWaitsToRetry(t *testing.T) {
	t.Parallel()
	forEachRemoval(t, func(t *testing.T, f *engineFixture, remove func(string, Routine) string) {
		r := f.oneTime("chief")
		f.clock.Add(time.Hour)
		f.pass()
		id := f.routineTurn(r.ID)
		f.refuse(noEnv)
		chat := f.chatting()
		f.wantRemoved("waiting", id, remove(chat, r))
		f.end(chat, nil)
		f.clock.Add(10 * time.Minute)
		f.pass()
		f.noHeartbeat()
	})
}

// A turn on its way to a host has its instructions, so it goes on. When that start fails, there are none to
// start it with again.
func TestRemovingARoutineWhoseTurnIsStarting(t *testing.T) {
	t.Parallel()
	for name, starts := range map[string]bool{"it starts": true, "its start fails": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			r := f.oneTime("chief")
			f.clock.Add(time.Hour)
			f.pass()
			id := f.routineTurn(r.ID)
			if err := f.s.DeleteRoutine(f.ctx, f.ann, owner, "chief", r.ID); err != nil {
				t.Fatal(err)
			}
			if turn, _ := f.turn(id); turn.Status != TurnStarting {
				t.Fatalf("the turn is %s, want it to go on starting", turn.Status)
			}
			if starts {
				f.run(id, "agent-1")
				if turn, _ := f.turn(id); turn.Status != TurnRunning {
					t.Fatalf("the turn is %s", turn.Status)
				}
				return
			}
			f.refuse(noEnv)
			f.clock.Add(time.Minute)
			f.pass()
			f.noHeartbeat()
			f.wantRemoved("at its next try", id, routineGone)
			if n := f.starts(); n != 1 {
				t.Fatalf("%d starts, want no second", n)
			}
		})
	}
}

// Its running turn goes on to its end, with its own answer.
func TestRemovingARoutineLeavesItsRunningTurn(t *testing.T) {
	t.Parallel()
	for name := range removals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			r := f.oneTime("chief")
			f.clock.Add(time.Hour)
			f.pass()
			id := f.routineTurn(r.ID)
			if a := f.run(id, "agent-1"); !strings.Contains(a.TurnPrompt, "Remind me.") {
				t.Fatalf("prompt = %s", a.TurnPrompt)
			}
			if _, err := removals[name](f, id, r); err != nil { // the bot does it in that very turn
				t.Fatal(err)
			}
			f.pass()
			if turn, _ := f.turn(id); turn.Status != TurnRunning || turn.Error != "" {
				t.Fatalf("the turn is %s (%s)", turn.Status, turn.Error)
			}
			f.agent("agent-1", "idle", 1, "Here is your reminder.")
			f.pass()
			f.clock.Add(time.Second)
			f.pass()
			if turn, _ := f.turn(id); turn.Status != TurnSucceeded || turn.Outcome != "replied" {
				t.Fatalf("the turn is %s, %s (%s)", turn.Status, turn.Outcome, turn.Error)
			}
			f.noHeartbeat()
		})
	}
}

// Nor is one that failed at its provider tried again without them.
func TestARemovedRoutinesFailedTurnIsNotTriedAgain(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	r := f.oneTime("chief")
	f.clock.Add(time.Hour)
	f.pass()
	id := f.routineTurn(r.ID)
	f.run(id, "agent-1")
	if err := f.s.DeleteRoutine(f.ctx, f.ann, owner, "chief", r.ID); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
	f.pass()
	f.clock.Add(time.Second)
	f.pass()
	f.landCollects()
	f.clock.Add(time.Minute)
	f.pass()
	var retry string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1`, id).Scan(&retry); err != nil {
		t.Fatal(err)
	}
	f.noHeartbeat()
	f.wantRemoved("the retry", retry, routineGone)
}

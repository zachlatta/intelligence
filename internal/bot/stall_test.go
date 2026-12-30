package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestOrdinaryTurnBoundsReads(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		kind  string
		limit int
		want  bool
	}{
		{"message", 0, true}, {"routine", 0, true}, {"message", 45, false}, {"goal", 0, false}, {KindReflect, 0, false},
	} {
		_, turn := BuildPrompt(PromptInput{Turn: Turn{Kind: c.kind, LimitMinutes: c.limit}})
		if strings.Contains(turn, "Bound each read") != c.want {
			t.Errorf("limit guidance for %s, %d", c.kind, c.limit)
		}
	}
}

func TestStalledTurnCheckpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		entry   map[string]any
		change  string
		recover bool
	}{
		{"silent", thought(), "", true},
		{"open action", used("shell", "running"), "", false},
		{"action already taken", used("shell", "completed"), "", false},
		{"background", background(), "", false},
		{"answer coming", said("Here is the result."), "", false},
		{"held", thought(), "held_reply='pending',reply_held_at=running_at", false},
		{"question", thought(), "asked_owner=true", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newStuck(t, false, asked("first"), tc.entry)
			if tc.change != "" {
				f.exec("UPDATE bot_turns SET "+tc.change+" WHERE id=$1", f.turnID)
			}
			f.clock.Add(8 * time.Minute)
			f.pass()
			_, ids := f.steers(stuckAgent)
			if len(ids) != 1 {
				t.Fatalf("steers %v", ids)
			}
			f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
			f.entry(stuckAgent, 3, f.clock.Now(), asked(ids[0]))
			f.report(stuckAgent, "running", new(f.clock.Now()))
			f.pass()
			if n := f.count("SELECT count(*) FROM bot_turns WHERE id=$1 AND handoff_at IS NOT NULL", f.turnID); n != 1 {
				t.Fatal("missing durable handoff")
			}
			f.e = NewEngine(f.s)
			f.quiet(90 * time.Second)
			f.pass()
			if tc.recover {
				stops := f.commands(hostclient.CancelAgentKind)
				if len(stops) != 1 || !strings.Contains(string(stops[0].Args), "ifStalled") {
					t.Fatalf("guarded stops %v", stops)
				}
				if f.status() != TurnRunning {
					t.Fatal("retried before confirmation")
				}
				f.finish(stops[0].ID, hostclient.CommandSucceeded, map[string]any{"stallStopped": true}, "")
				f.e = NewEngine(f.s)
				f.report(stuckAgent, "idle", new(f.clock.Now()))
				f.pass()
				if f.status() != TurnRunning {
					t.Fatal("retried before the transcript was complete")
				}
				f.agent(stuckAgent, "idle", 4, "")
				f.pass()
			}
			turn, _ := f.turn(f.turnID)
			if !tc.recover {
				if turn.Status != TurnRunning || len(f.commands(hostclient.CancelAgentKind)) != 0 {
					t.Fatalf("interrupted %s", turn.Status)
				}
				return
			}
			if turn.Status != TurnFailed || len(f.commands(hostclient.CancelAgentKind)) != 1 || f.count("select count(*) from bot_turns where retry_of_turn_id=$1", f.turnID) != 1 {
				t.Fatalf("no single recovery: %+v", turn)
			}
			if f.count("select count(*) from bot_messages m join bot_turns t on t.id=m.turn_id where t.retry_of_turn_id=$1 and role='user'", f.turnID) != 1 {
				t.Fatal("input lost")
			}
			if len(f.commands(hostclient.BotTurnStartKind)) != 1 {
				t.Fatal("started before collect")
			}
		})
	}
}

func TestFinishedAfterFirmSteerSettlesBeforeTen(t *testing.T) {
	t.Parallel()
	f := newStuck(t, false, asked("first"), thought())
	f.clock.Add(8 * time.Minute)
	f.pass()
	_, ids := f.steers(stuckAgent)
	f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.entry(stuckAgent, 3, f.clock.Now(), asked(ids[0]))
	f.entry(stuckAgent, 4, f.clock.Now(), said("The work is complete."))
	f.report(stuckAgent, "running", new(f.clock.Now()))
	f.exec("UPDATE bot_turns SET outcome='notified' WHERE id=$1", f.turnID)
	f.quiet(90 * time.Second)
	if f.status() != TurnSucceeded || f.count("SELECT count(*) FROM bot_messages WHERE turn_id=$1 AND role='bot' AND body='The work is complete.'", f.turnID) != 1 {
		t.Fatal("finished turn still holds its lane or lost its answer")
	}
}

func TestStalledTurnRace(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"new work", "extended", "finished", "disconnected"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			f := newStuck(t, false, asked("first"), thought())
			f.clock.Add(8 * time.Minute)
			f.pass()
			_, ids := f.steers(stuckAgent)
			f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
			f.entry(stuckAgent, 3, f.clock.Now(), asked(ids[0]))
			f.report(stuckAgent, "running", new(f.clock.Now()))
			f.quiet(60*time.Second - time.Second)
			f.clock.Add(30 * time.Second)
			list, err := runningTurns(f.ctx, f.d.Owner, f.turnID)
			if err != nil || len(list) != 1 {
				t.Fatalf("running: %v %v", list, err)
			}
			switch change {
			case "new work":
				f.entry(stuckAgent, 4, f.clock.Now(), used("shell", "running"))
			case "extended":
				f.exec("UPDATE bots SET turn_limit_minutes=15")
			case "finished":
				f.agent(stuckAgent, "idle", 4, "All done.")
			case "disconnected":
				f.exec("UPDATE hosts SET disconnected_since=$1", f.clock.Now())
			}
			if err := f.e.reconcileOne(f.ctx, list[0], f.clock.Now()); err != nil {
				t.Fatal(err)
			}
			if len(f.commands(hostclient.CancelAgentKind)) != 0 || f.count("select count(*) from bot_turns where retry_of_turn_id=$1", f.turnID) != 0 {
				t.Fatal("raced an update")
			}
			if change == "finished" {
				f.quiet(45 * time.Second)
				if f.status() != TurnSucceeded {
					t.Fatal("lost answer")
				}
			}
		})
	}
}

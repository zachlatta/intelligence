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
		{"open remote action", used("remote", "running"), "", false},
		{"action with a question", used("shell", "completed"), "asked_owner=true", false},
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

func TestStalledToolHandoff(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"completed", "open shell", "answer during stop", "busy", "new input", "extended", "not confirmed"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			status := "completed"
			if what == "open shell" {
				status = "running"
			}
			f := newStuck(t, false, asked("first"), said("Checking the list."), used("edit_file", "completed"), used("Bash", status))
			f.ack(f.turnID, "I am checking the list.")
			f.clock.Add(8 * time.Minute)
			f.pass()
			_, ids := f.steers(stuckAgent)
			if len(ids) != 1 {
				t.Fatalf("steers %v", ids)
			}
			f.finish(ids[0], hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
			f.entry(stuckAgent, 5, f.clock.Now(), asked(ids[0]))
			f.report(stuckAgent, "running", new(f.clock.Now()))
			f.pass()
			switch what {
			case "busy":
				f.entry(stuckAgent, 6, f.clock.Now(), used("edit_file", "completed"))
			case "new input":
				f.entry(stuckAgent, 6, f.clock.Now(), asked("followup"))
			case "extended":
				f.exec("UPDATE bots SET turn_limit_minutes=30")
			}
			f.quiet(90 * time.Second)
			stops := f.commands(hostclient.CancelAgentKind)
			if what == "busy" || what == "extended" || what == "new input" {
				if len(stops) != 0 || f.status() != TurnRunning {
					t.Fatal("interrupted live work")
				}
				return
			}
			if len(stops) != 1 || f.status() != TurnRunning {
				t.Fatalf("expected one conditional stop, got %d", len(stops))
			}
			f.e = NewEngine(f.s)
			f.pass()
			if f.status() != TurnRunning || len(f.commands(hostclient.CancelAgentKind)) != 1 {
				t.Fatal("deploy lost pending stop")
			}
			f.finish(stops[0].ID, hostclient.CommandSucceeded, map[string]any{"stallStopped": what != "not confirmed"}, "")
			if what == "not confirmed" {
				f.pass()
				if f.status() != TurnRunning {
					t.Fatal("unconfirmed stop")
				}
				return
			}
			if what == "open shell" {
				f.entry(stuckAgent, 4, f.clock.Now(), used("Bash", "canceled"))
				f.exec("UPDATE transcript_entries SET seq_end=6 WHERE agent_id=$1 AND seq_start=4", stuckAgent)
			}
			answer := ""
			if what == "answer during stop" {
				answer = "The list is ready."
			}
			f.e = NewEngine(f.s)
			f.agent(stuckAgent, "idle", 6, answer)
			f.pass()
			f.quiet(5 * time.Second)
			if what == "answer during stop" {
				if f.status() != TurnSucceeded || f.count("SELECT count(*) FROM bot_messages WHERE turn_id=$1 AND body=$2", f.turnID, answer) != 1 {
					t.Fatal("lost concurrent answer")
				}
				return
			}
			if f.status() != TurnFailed || f.count(`SELECT count(*) FROM bot_turns t JOIN commands c ON c.id=t.stall_command_id WHERE t.id=$1 AND t.finished_at<t.running_at+interval '10 minutes' AND NOT t.timed_out AND t.handoff_at<t.finished_at AND t.handoff_seq=4 AND c.args->'ifStalled'->'actions'->0->>'name'='edit_file' AND c.args->'ifStalled'->'actions'->1->>'status'=$2`, f.turnID, status) != 1 {
				t.Fatalf("missing handoff: %s", f.status())
			}
			f.reportLeft(f.turnID, map[string]string{"MEMORY.md": "The list was updated."})
			if f.count("SELECT count(*) FROM bot_files WHERE path='MEMORY.md' AND content='The list was updated.'") != 1 {
				t.Fatal("edit lost")
			}
			f.quiet(10 * time.Minute)
			if f.count("SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1", f.turnID) != 0 || f.count("SELECT count(*) FROM bot_messages m JOIN bot_requests q ON q.asked_message_id=m.id WHERE m.turn_id=$1 AND q.state='open'", f.turnID) != 1 || f.count("SELECT count(*) FROM bot_messages WHERE turn_id=$1 AND ack", f.turnID) != 1 || len(f.commands(hostclient.BotWorkspaceCollectKind)) == 0 {
				t.Fatal("request, acknowledgement or edits lost, or tools replayed")
			}
		})
	}
}

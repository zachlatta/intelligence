package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func startingChat(t *testing.T) (*engineFixture, Message, string) {
	t.Helper()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	first := f.followUp("First")
	f.pass()
	return f, first, f.commands(hostclient.BotTurnStartKind)[0].ID
}

func (f *engineFixture) followUp(body string) Message {
	f.t.Helper()
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", body)
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

func TestStartingSteer(t *testing.T) {
	t.Parallel()
	f, first, start := startingChat(t)
	a, b := f.followUp("Second"), f.followUp("Third")
	if a.TurnID != first.TurnID || b.TurnID != first.TurnID || len(f.commands(hostclient.SendMessageKind)) != 0 {
		t.Fatal("follow-ups must wait on the same start")
	}
	// Two listeners see the same completion before the first agent report.
	f.exec(`UPDATE commands SET status='succeeded', result='{"agentId":"agent-1"}' WHERE id=$1`, start)
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- f.e.CommandUpdated(f.ctx, start) }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	texts, ids := f.steers("agent-1")
	if len(ids) != 1 || !strings.Contains(texts[0], "Second") || !strings.Contains(texts[0], "Third") {
		t.Fatalf("steers = %q", texts)
	}
	for _, id := range ids {
		f.finish(id, hostclient.CommandSucceeded, nil, "")
	}
	if f.count(`SELECT count(*) FROM bot_turns`) != 1 || f.count(`SELECT count(*) FROM bot_messages WHERE steered_at IS NOT NULL`) != 2 {
		t.Fatal("expected both delivered and only one turn")
	}
}

func TestStartingSteerRecovery(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"failed", "retry", "early reply", "canceled", "late reply", "send failed", "expired", "restart", "missing start", "refused", "held"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			m := f.followUp("Second")
			if m.TurnID != first.TurnID {
				t.Fatal("did not bind to starting turn")
			}
			reply := func() {
				if _, err := f.s.Reply(f.ctx, f.ann, "host-1", first.TurnID, "Answer"); err != nil {
					t.Fatal(err)
				}
			}
			switch scenario {
			case "failed", "retry":
				f.finish(start, hostclient.CommandFailed, hostclient.CommandResult{NotStarted: scenario == "retry"}, "unavailable")
			case "canceled":
				if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", first.TurnID); err != nil {
					t.Fatal(err)
				}
			case "missing start":
				f.exec(`DELETE FROM commands WHERE id=$1`, start)
			case "restart":
				f.exec(`UPDATE commands SET status='failed' WHERE id=$1`, start)
			default:
				switch scenario {
				case "early reply":
					reply()
				case "held":
					f.exec(`UPDATE bot_turns SET reply_held_at=now() WHERE id=$1`, first.TurnID)
				case "refused":
					f.exec(`ALTER TABLE commands ADD CONSTRAINT test_refuses CHECK (kind <> 'send_message') NOT VALID`)
				}
				f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
				_, ids := f.steers("agent-1")
				if scenario == "early reply" || scenario == "held" || scenario == "refused" {
					if len(ids) != 0 {
						t.Fatal("steered after reply")
					}
				} else {
					if len(ids) != 1 {
						t.Fatalf("steers=%v", ids)
					}
					switch scenario {
					case "late reply":
						reply()
						f.finish(ids[0], hostclient.CommandSucceeded, nil, "")
					case "send failed":
						f.finish(ids[0], hostclient.CommandFailed, nil, "gone")
					case "expired":
						f.clock.Add(steerTTL + time.Second)
					}
				}
			}
			for range 2 {
				if err := NewEngine(f.s).sweep(f.ctx); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "missing start" && f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND status='starting'`, first.TurnID) != 0 {
				t.Fatal("missing start blocks the queue")
			}
			f.expectFallback(m)
		})
	}
}

func TestStartingSteerMissedResults(t *testing.T) {
	t.Parallel()
	f, _, start := startingChat(t)
	m := f.followUp("Second")
	f.exec(`UPDATE commands SET status='succeeded', result='{"agentId":"agent-1"}' WHERE id=$1`, start)
	for range 2 {
		if err := NewEngine(f.s).sweep(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	_, ids := f.steers("agent-1")
	if len(ids) != 1 {
		t.Fatalf("steers after restart=%v", ids)
	}
	f.exec(`UPDATE commands SET status='failed' WHERE id=$1`, ids[0])
	if err := NewEngine(f.s).sweep(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.expectFallback(m)
}

func TestStartingSteerIsolatedTurns(t *testing.T) {
	t.Parallel()
	for _, author := range []string{ownerCancelAuthor, requestRetryAuthor} {
		t.Run(author, func(t *testing.T) {
			t.Parallel()
			f, first, _ := startingChat(t)
			f.exec(`UPDATE bot_turns SET created_by=$2 WHERE id=$1`, first.TurnID, author)
			m := f.followUp("New request")
			if m.TurnID == first.TurnID || f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND status='queued'`, m.TurnID) != 1 {
				t.Fatal("isolated turn took new input")
			}
		})
	}
}

func TestStartingSteerWithdraw(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"before start", "before claim"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			drop, keep := f.followUp("Withdraw this"), f.followUp("Keep this")
			started := func() {
				f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
			}
			if when == "before claim" {
				started()
			}
			if err := f.s.DismissRequest(f.ctx, f.ann, "chief", drop.ID); err != nil {
				t.Fatal(err)
			}
			if when == "before start" {
				if f.str(`SELECT status FROM commands WHERE id=$1`, start) != "queued" {
					t.Fatal("withdrawal retired the shared start")
				}
				started()
				texts, _ := f.steers("agent-1")
				if len(texts) != 1 || strings.Contains(texts[0], drop.Body) || !strings.Contains(texts[0], keep.Body) {
					t.Fatalf("steers = %q", texts)
				}
			} else {
				if len(f.claimSteers(false)) != 0 {
					t.Fatal("claimed a send containing a withdrawn message")
				}
				if err := f.e.sweep(f.ctx); err != nil {
					t.Fatal(err)
				}
				f.expectFallback(keep)
			}
			if f.count(`SELECT count(*) FROM bot_messages WHERE id=$1 AND turn_id=$2 AND steer_command_id IS NULL AND steered_at IS NULL`, drop.ID, first.TurnID) != 1 {
				t.Fatal("withdrawn message moved or still bound")
			}
		})
	}
}

func TestStartingSteerClosedInput(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"start", "send failure", "missing send", "all closed"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			drop, keep, last := f.followUp("Closed first"), f.followUp("Still wanted"), f.followUp("Closed last")
			started := func() {
				f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
			}
			if when != "start" {
				started()
			}
			// Simulate a closed request whose pending binding survived the closure.
			f.exec(`UPDATE bot_requests SET state='done',ended_by_kind='bot',ended_by_id=$1,ended_at=now(),why='finished'
				WHERE asked_message_id IN ($2,$3) OR ($4 AND asked_message_id=$5)`, first.TurnID, drop.ID, last.ID, when == "all closed", keep.ID)
			if when == "start" {
				started()
			}
			texts, ids := f.steers("agent-1")
			if len(ids) != 1 {
				t.Fatalf("steers = %q", texts)
			}
			if when == "start" && (strings.Contains(texts[0], "Closed") || !strings.Contains(texts[0], keep.Body)) {
				t.Errorf("steers = %q", texts)
			}
			if when == "missing send" {
				f.exec(`DELETE FROM commands WHERE id=$1`, ids[0])
			} else {
				f.finish(ids[0], hostclient.CommandFailed, nil, "gone")
			}
			if err := f.e.sweep(f.ctx); err != nil {
				t.Fatal(err)
			}
			if f.count(`SELECT count(*) FROM bot_messages WHERE id IN ($1,$2) AND turn_id=$3 AND steer_command_id IS NULL AND steered_at IS NULL`, drop.ID, last.ID, first.TurnID) != 2 {
				t.Error("closed messages moved or still bound")
			}
			if when == "all closed" {
				if f.count(`SELECT count(*) FROM bot_turns`) != 1 || f.count(`SELECT count(*) FROM bot_messages WHERE steer_command_id IS NOT NULL`) != 0 {
					t.Fatal("empty fallback or stale binding")
				}
			} else {
				f.expectFallback(keep)
				if f.count(`SELECT count(*) FROM bot_turns WHERE status='queued' AND trigger_message_id=$1`, keep.ID) != 1 {
					t.Fatal("fallback trigger is not the first remaining input")
				}
			}
		})
	}
}

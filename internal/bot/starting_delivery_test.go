package bot

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Hold the first transaction until its peer is actually waiting for it.
func (f *engineFixture) waitForPostLock(tx pgx.Tx) error {
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var blocked bool
		if err := tx.QueryRow(f.ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked); err != nil {
			return err
		}
		if blocked {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("concurrent request never reached the lock")
}

func TestStartingSteerConcurrentPostReply(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"starting", "running", "ack", "post first"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			if mode == "running" {
				f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
				f.agent("agent-1", "running", 0, "")
			}
			other := make(chan error, 1)
			var err error
			if mode == "post first" {
				err = pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
					b, err := loadBot(f.ctx, tx, f.ann, "chief", true)
					if err != nil {
						return err
					}
					if _, err := postUserMessage(f.ctx, tx, f.ann, b, Message{ThreadID: first.ThreadID, Body: "Second", Author: owner.Name, Origin: OriginOwner}, "", false, nil, f.s.now()); err != nil {
						return err
					}
					go func() { _, err := f.s.Reply(f.ctx, f.ann, "host-1", first.TurnID, "Answer"); other <- err }()
					return f.waitForPostLock(tx)
				})
			} else {
				_, err = f.s.outwardTurn(f.ctx, f.ann, "host-1", first.TurnID, func(tx pgx.Tx, turn *Turn, now time.Time) error {
					go func() { _, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Second"); other <- err }()
					if err := f.waitForPostLock(tx); err != nil {
						return err
					}
					_, err := postReplyTx(f.ctx, tx, *turn, "Answer", mode == "ack", now)
					return err
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := <-other; err != nil {
				t.Fatal(err)
			}
			if mode != "running" {
				f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
			}
			if err := f.e.sweep(f.ctx); err != nil {
				t.Fatal(err)
			}
			if f.count(`SELECT count(*) FROM bot_messages WHERE body='Answer'`) != 1 || f.count(`SELECT count(*) FROM bot_messages m JOIN bot_turns t ON t.id=m.turn_id WHERE m.body='Second' AND (t.status='queued' OR m.steer_command_id IS NOT NULL AND NOT t.replied)`) != 1 {
				t.Fatal("missing reply or follow-up")
			}
		})
	}
}

func (f *engineFixture) claimSteers(replay bool) []fleet.Command {
	f.t.Helper()
	cmds, err := fleet.New(f.d.Owner).Claim(f.ctx, "host-1", fleet.ClaimOptions{Replay: replay}, f.clock.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	var sends []fleet.Command
	for _, c := range cmds {
		if c.Kind == hostclient.SendMessageKind {
			sends = append(sends, c)
		}
	}
	return sends
}

func (f *engineFixture) expectFallback(m Message) {
	f.t.Helper()
	if f.count(`SELECT count(*) FROM bot_messages m JOIN bot_turns t ON t.id=m.turn_id WHERE m.id=$1 AND t.id<>$2 AND t.status='queued' AND t.kind='message' AND m.steer_command_id IS NULL AND m.steered_at IS NULL`, m.ID, m.TurnID) != 1 {
		f.t.Fatal("no queued fallback")
	}
}

func TestStartingSteerDeliveryBoundary(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"delayed", "restart", "same instant", "answered then ended", "late", "late same instant", "held", "late held", "failed"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			m := f.followUp("Second")
			f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
			sends := f.claimSteers(false)
			if len(sends) != 1 {
				t.Fatalf("claimed %d", len(sends))
			}
			id := sends[0].ID
			reply := func() {
				if strings.HasSuffix(mode, "held") {
					f.s.ReplyWords = 1
					if _, err := f.s.Reply(f.ctx, f.ann, "host-1", first.TurnID, "Long answer"); err == nil {
						t.Fatal("expected a held reply")
					}
				}
				if _, err := f.s.Reply(f.ctx, f.ann, "host-1", first.TurnID, "Answer"); err != nil {
					t.Fatal(err)
				}
			}
			late := strings.HasPrefix(mode, "late")
			if late {
				reply()
				if err := NewEngine(f.s).sweep(f.ctx); err != nil {
					t.Fatal(err)
				}
				if f.count(`SELECT count(*) FROM bot_messages WHERE id=$1 AND steer_command_id=$2`, m.ID, id) != 1 {
					t.Fatal("retired a claimed send before its result")
				}
				if len(f.claimSteers(true)) != 0 {
					t.Error("replayed a claimed send after reply")
				}
				if mode == "late" {
					f.clock.Add(time.Second)
				}
			}
			status := hostclient.CommandSucceeded
			if mode == "failed" {
				status = hostclient.CommandFailed
			}
			if err := fleet.New(f.d.Owner).UpdateCommand(f.ctx, "host-1", hostclient.CommandUpdate{ID: id, Status: status}, f.clock.Now()); err != nil {
				t.Fatal(err)
			}
			if mode == "restart" {
				f.agent("agent-1", "running", 0, "")
			}
			if !late {
				if mode != "same instant" {
					f.clock.Add(time.Second)
				}
				reply()
				if mode == "answered then ended" {
					if _, err := f.s.Done(f.ctx, f.ann, "host-1", first.TurnID, "Done"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "delayed" {
				if err := f.e.CommandUpdated(f.ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := NewEngine(f.s).sweep(f.ctx); err != nil {
					t.Fatal(err)
				}
			}
			if late || mode == "failed" {
				f.expectFallback(m)
				return
			}
			if f.count(`SELECT count(*) FROM bot_messages WHERE id=$1 AND turn_id=$2 AND steered_at IS NOT NULL`, m.ID, first.TurnID) != 1 || f.count(`SELECT count(*) FROM bot_turns`) != 1 {
				t.Fatal("delivered and answered message queued again")
			}
		})
	}
}

// Even an ordinary steer to the same agent can depend on the same start.
func TestStartingSteerOrdinaryDependency(t *testing.T) {
	t.Parallel()
	for _, behavior := range []string{hostclient.Queue, hostclient.Steer} {
		t.Run(behavior, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			m := f.followUp("Second")
			args, err := json.Marshal(hostclient.AgentArgs{AgentID: "agent-1", AfterCommand: &start, Behavior: behavior, Text: "Independent message"})
			if err != nil {
				t.Fatal(err)
			}
			send, err := fleet.New(f.d.Owner).Enqueue(f.ctx, "host-1", hostclient.SendMessageKind, args, time.Minute, f.clock.Now())
			if err != nil {
				t.Fatal(err)
			}
			if len(f.claimSteers(false)) != 0 {
				t.Fatal("sent before prerequisite succeeded")
			}
			f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
			if _, err := f.s.Reply(f.ctx, f.ann, "host-1", first.TurnID, "Answer"); err != nil {
				t.Fatal(err)
			}
			for _, replay := range []bool{false, true} {
				got := f.claimSteers(replay)
				if len(got) != 1 || got[0].ID != send.ID {
					t.Errorf("replay=%t: expected only the independent send, got %d sends", replay, len(got))
				}
				if err := NewEngine(f.s).sweep(f.ctx); err != nil {
					t.Fatal(err)
				}
				f.expectFallback(m)
			}
		})
	}
}

func TestStartingSteerBeforeClaim(t *testing.T) {
	t.Parallel()
	testStartingSteerEligibility(t, false)
}

func TestStartingSteerBeforeReplay(t *testing.T) {
	t.Parallel()
	testStartingSteerEligibility(t, true)
}

func testStartingSteerEligibility(t *testing.T, replay bool) {
	t.Helper()
	for _, mode := range []string{"reply", "cancel", "held", "done", "failed", "ack"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			m := f.followUp("Second")
			f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
			if replay && len(f.claimSteers(false)) != 1 {
				t.Fatal("missing initial claim")
			}
			var err error
			switch mode {
			case "reply":
				_, err = f.s.Reply(f.ctx, f.ann, "host-1", first.TurnID, "Answer")
			case "cancel":
				_, err = f.s.CancelTurn(f.ctx, f.ann, owner, "chief", first.TurnID)
			case "held":
				f.exec(`UPDATE bot_turns SET reply_held_at=$2 WHERE id=$1`, first.TurnID, f.clock.Now())
			case "done":
				_, err = f.s.Done(f.ctx, f.ann, "host-1", first.TurnID, "Done")
			case "failed":
				_, err = f.s.Fail(f.ctx, f.ann, "host-1", first.TurnID, "Stopped")
			case "ack":
				_, err = f.s.AckReply(f.ctx, f.ann, "host-1", first.TurnID, "Checking")
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "ack" {
				if len(f.claimSteers(replay)) != 1 {
					t.Fatal("ack prevented claim or replay")
				}
				return
			}
			if len(f.claimSteers(replay)) != 0 {
				t.Error("claimed after turn became ineligible")
			}
			if err := NewEngine(f.s).sweep(f.ctx); err != nil {
				t.Fatal(err)
			}
			if replay {
				if len(f.claimSteers(true)) != 0 {
					t.Fatal("replayed ineligible send after sweep")
				}
				// A reconnect can sample its clock before expiry and reach
				// Claim only after recovery has cleared the binding.
				at := f.clock.Now()
				f.clock.Add(steerTTL + time.Second)
				if err := NewEngine(f.s).sweep(f.ctx); err != nil {
					t.Fatal(err)
				}
				got, err := fleet.New(f.d.Owner).Claim(f.ctx, "host-1", fleet.ClaimOptions{Replay: true}, at)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range got {
					if c.Kind == hostclient.SendMessageKind {
						t.Fatal("replayed retired steer as an ordinary send")
					}
				}
			}
			if len(f.claimSteers(true)) != 0 || f.count(`SELECT count(*) FROM commands WHERE kind='send_message' AND status='expired'`) != 1 {
				t.Error("send still deliverable after recovery")
			}
			f.expectFallback(m)
		})
	}
}

func TestStartingSteerClaimedRecovery(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"expired", "failed", "missing turn", "missing command"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			m := f.followUp("Second")
			f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
			sends := f.claimSteers(false)
			if len(sends) != 1 {
				t.Fatalf("claimed %d sends", len(sends))
			}
			if _, err := f.s.Reply(f.ctx, f.ann, "host-1", first.TurnID, "Answer"); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "failed":
				f.exec(`UPDATE commands SET status='failed' WHERE id=$1`, sends[0].ID)
			case "missing command":
				f.exec(`DELETE FROM commands WHERE id=$1`, sends[0].ID)
			case "missing turn":
				f.exec(`DELETE FROM bot_turns WHERE id=$1`, first.TurnID)
				fallthrough
			case "expired":
				f.clock.Add(steerTTL + time.Second)
			}
			if err := NewEngine(f.s).sweep(f.ctx); err != nil {
				t.Fatal(err)
			}
			f.expectFallback(m)
		})
	}
}

func TestStartingSteerClaimDuringReply(t *testing.T) {
	t.Parallel()
	f, first, start := startingChat(t)
	m := f.followUp("Second")
	f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
	claimed := make(chan error, 1)
	_, err := f.s.outwardTurn(f.ctx, f.ann, "host-1", first.TurnID, func(tx pgx.Tx, turn *Turn, now time.Time) error {
		go func() {
			cmds, err := fleet.New(f.d.Owner).Claim(f.ctx, "host-1", fleet.ClaimOptions{}, now)
			if len(cmds) != 0 {
				err = fmt.Errorf("host claimed %d commands during reply", len(cmds))
			}
			claimed <- err
		}()
		if err := f.waitForPostLock(tx); err != nil {
			return err
		}
		_, err := postReplyTx(f.ctx, tx, *turn, "Answer", false, now)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-claimed; err != nil {
		t.Fatal(err)
	}
	if err := NewEngine(f.s).sweep(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.expectFallback(m)
}

func TestStartingSteerOrderedDelivery(t *testing.T) {
	t.Parallel()
	for _, status := range []string{hostclient.CommandSucceeded, hostclient.CommandFailed, hostclient.CommandExpired} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			f, first, start := startingChat(t)
			var messages []Message
			for i := range 6 {
				messages = append(messages, f.followUp(fmt.Sprintf("Item [%d]", i)))
			}
			f.finish(start, hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "agent-1"}, "")
			sends := f.claimSteers(false)
			if len(sends) != 1 {
				t.Fatalf("host can execute %d sends concurrently", len(sends))
			}
			var args hostclient.AgentArgs
			if err := json.Unmarshal(sends[0].Args, &args); err != nil {
				t.Fatal(err)
			}
			check := func(text string) {
				t.Helper()
				remaining := text
				for _, m := range messages {
					var ok bool
					if strings.Count(text, m.Body) != 1 {
						t.Fatalf("missing or repeated %q", m.Body)
					}
					_, remaining, ok = strings.Cut(remaining, m.Body)
					if !ok {
						t.Fatal("out of order")
					}
				}
			}
			check(args.Text)
			f.finish(sends[0].ID, status, nil, "")
			if err := NewEngine(f.s).sweep(f.ctx); err != nil {
				t.Fatal(err)
			}
			if status == hostclient.CommandSucceeded {
				if f.count(`SELECT count(*) FROM bot_messages WHERE turn_id=$1 AND steered_at IS NOT NULL`, first.TurnID) != len(messages) {
					t.Fatal("partial delivery")
				}
				return
			}
			for _, m := range messages {
				f.expectFallback(m)
			}
			if _, err := f.s.Reply(f.ctx, f.ann, "host-1", first.TurnID, "Answer"); err != nil {
				t.Fatal(err)
			}
			f.agent("agent-1", "idle", 1, "Answer")
			f.pass()
			f.clock.Add(15 * time.Second)
			f.pass()
			f.landCollects()
			f.pass()
			starts := f.commands(hostclient.BotTurnStartKind)
			if len(starts) != 2 {
				t.Fatalf("starts=%d", len(starts))
			}
			check(startArgs(t, starts[1]).TurnPrompt)
		})
	}
}

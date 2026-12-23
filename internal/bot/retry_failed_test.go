package bot

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestTheOwnerRetriesATurnThatFailed: a turn that started and failed is answered again, once, on a
// turn of its own that has its messages; a second tap, a turn that replied and a routine's are refused.
func TestTheOwnerRetriesATurnThatFailed(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Which day is the picnic?", "agent-1")
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
		t.Fatalf("retry of a running turn: %v", err)
	}
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "timed out after 1h0m0s"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 1, "")
	f.exec(`UPDATE bot_turns SET notify_count = 1 WHERE id = $1`, m.TurnID) // it had sent a notice before it failed
	turn, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID)
	if err != nil || turn.ID == m.TurnID || turn.Status != TurnQueued || turn.Kind != "message" || turn.RetryOfTurnID == nil || *turn.RetryOfTurnID != m.TurnID || turn.ExcludeModel != "" {
		t.Fatalf("retry = %+v (%v)", turn, err)
	}
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
		t.Fatalf("a second retry: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id = $1`, m.TurnID); n != 1 {
		t.Fatalf("retries = %d, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'user'`, turn.ID); n != 1 {
		t.Fatalf("the retry has %d messages, want the one", n)
	}
	f.pass()
	f.landCollects()
	f.pass()
	starts := f.commands(hostclient.BotTurnStartKind) // both at the fixture's one time, in any order
	last := slices.IndexFunc(starts, func(c cmd) bool { return startArgs(t, c).TurnID == turn.ID })
	if last < 0 {
		t.Fatalf("the retry did not start: %d starts", len(starts))
	}
	a := startArgs(t, starts[last])
	// it is told the old error, and to look first at what the failed try may have done outside
	for _, want := range []string{"is a retry of earlier turn " + m.TurnID + ", which failed with: timed out after 1h0m0s",
		"The earlier try may have already taken actions before it failed. Check your thread history, files, and external state"} {
		if !strings.Contains(a.Prompt, want) || !strings.Contains(a.TurnPrompt, want) {
			t.Fatalf("the retry is not told %q: %s", want, a.TurnPrompt)
		}
	}
	if strings.Count(a.Prompt, "Which day is the picnic?") != 1 || !strings.Contains(a.Prompt, "is a retry of earlier turn") {
		t.Fatalf("the retry's start = %s %s", a.TurnID, a.Prompt)
	}

	// It fails in its turn: that one can be tried again, not the first.
	f.finish(starts[last].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-2"}, "")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turn.ID, "API Error: 529 Overloaded"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
		t.Fatalf("a retry of the first after its retry failed: %v", err)
	}
	third, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", turn.ID)
	if err != nil || third.RetryOfTurnID == nil || *third.RetryOfTurnID != turn.ID {
		t.Fatalf("retry of the retry = %+v (%v)", third, err)
	}
	// the model whose provider failed is passed over
	if want := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND $2 = provider || '/' || model`, turn.ID, third.ExcludeModel); want != 1 {
		t.Fatalf("exclude = %q", third.ExcludeModel)
	}
}

func TestATurnThatRepliedOrIsARoutinesIsNotRetried(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Which day is the picnic?", "agent-1")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Saturday."); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'its agent is gone', finished_at = $2 WHERE id = $1`, m.TurnID, f.clock.Now())
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
		t.Fatalf("retry of a turn that replied: %v", err)
	}
	f.exec(`UPDATE bot_turns SET kind = 'heartbeat', replied = false WHERE id = $1`, m.TurnID)
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
		t.Fatalf("retry of a heartbeat: %v", err)
	}
	f.exec(`UPDATE bot_turns SET kind = 'message' WHERE id = $1`, m.TurnID)
	f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'chief'`)
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 || !strings.Contains(err.Error(), "resume it first") {
		t.Fatalf("retry for a paused bot: %v", err)
	}
	f.clock.Add(time.Second)
	if n := f.count(`SELECT count(*) FROM bot_turns`); n != 1 {
		t.Fatalf("turns = %d, want 1", n)
	}
	// RetryTurnWithResume atomically resumes the paused bot and queues the retry turn.
	resumed, err := f.s.RetryTurnWithResume(f.ctx, f.ann, owner, "chief", m.TurnID, true)
	if err != nil || resumed.Status != TurnQueued {
		t.Fatalf("RetryTurnWithResume = %+v (%v)", resumed, err)
	}
	if b, err := f.s.Get(f.ctx, f.ann, "chief"); err != nil || b.Status != StatusActive {
		t.Fatalf("bot status after resume+retry = %+v (%v)", b, err)
	}
}

// TestARetriedFailureIsNotAlertedLater: a failure whose alert quiet hours held back is not told of
// once the owner has had it tried again.
func TestARetriedFailureIsNotAlertedLater(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	f.exec(`UPDATE bots SET quiet_hours = '{"start":"11:00","end":"13:00","tz":"UTC"}'::jsonb WHERE id = $1`, b.ID)
	m, _ := f.startChat("chief", "Which day is the picnic?", "agent-1")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "timed out after 1h0m0s"); err != nil {
		t.Fatal(err)
	}
	second, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	// the retry fails as well, and is tried again
	f.exec(`UPDATE bot_turns SET status = 'failed', outcome = 'failed', error = 'timed out after 1h0m0s', host = 'host-1', started_at = $2, finished_at = $2, settled_at = $2 WHERE id = $1`, second.ID, f.clock.Now())
	third, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", second.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'replied', replied = true, host = 'host-1', started_at = $2, finished_at = $2, settled_at = $2 WHERE id = $1`, third.ID, f.clock.Now())
	f.clock.Add(65 * time.Minute) // quiet hours are over
	f.pass()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 0 {
		t.Fatalf("alerts = %d for failures that were retried, want 0", n)
	}
}

package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestRequestDeliverySharedPromise(t *testing.T) {
	t.Parallel()
	for _, closing := range []bool{false, true} {
		f := chief(t, false)
		a := f.post("chief", "Check the crossing")
		b := f.post("chief", "Check the trail")
		if a.TurnID != b.TurnID {
			t.Fatal("expected a shared turn")
		}
		f.pass()
		f.run(a.TurnID, "agent-first")
		f.agent("agent-first", "running", 0, "")
		f.replyLater(a.TurnID, "1h")
		f.end(a.TurnID, nil)
		if closing {
			f.exec(`INSERT INTO bot_messages(account_id,bot_id,thread_id,turn_id,role,origin_class,body,created_at)
 SELECT account_id,bot_id,thread_id,id,'bot','bot','Until then.',finished_at FROM bot_turns WHERE id=$1`, a.TurnID)
		}
		f.pass()
		f.requestState(a.ID, "open")
		f.requestState(b.ID, "open")
		f.clock.Add(time.Hour)
		f.pass()
		turn := f.count1(`SELECT turn_id::text FROM bot_messages WHERE body LIKE 'You promised the owner%'`)
		f.requestPost(a.ID, turn)
		f.does(turn, "agent-second", "The trail is open.")
		f.pass()
		f.requestState(a.ID, "done/answer")
		f.requestState(b.ID, "done/answer")
	}
}

func TestRequestDeliveryProgressBeforeSilentReport(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			f := newRunsFixture(t, true)
			// The grouping window in the facts uses database time.
			f.useScheduleClock()
			m, _ := f.startChat("helper", "Check the crossing", "agent-1")
			run := f.launched(m, 1)
			f.clock.Add(time.Second)
			f.ends(run, status, "Interrupted")
			f.clock.Add(time.Second)
			f.says(m.TurnID, "Started.")
			f.settled()
			report := f.str(`SELECT m.turn_id::text FROM bot_run_outcomes o JOIN bot_messages m ON m.id=o.message_id WHERE o.run_id=$1`, run)
			f.run(report, "agent-report")
			if status == "canceled" {
				f.clock.Add(time.Second)
				f.requestPost(m.ID, m.TurnID)
			}
			f.clock.Add(time.Second)
			f.says(report, "")
			f.passesAfter(silentAfter + time.Minute)
			f.pass()
			f.requestState(m.ID, "open")
			if got := f.toldAlerts(); strings.Count(got, " | ") != 1 {
				t.Fatalf("want one notice, got %q", got)
			}
			f.requestPost(m.ID, report)
			f.pass()
			f.requestState(m.ID, "done/run")
			if f.str(`SELECT ended_by_id FROM bot_requests WHERE asked_message_id=$1`, m.ID) != run {
				t.Fatal("the final answer must cover the stopped run")
			}
		})
	}
}

func TestRequestDeliveryRetryOwnsSteer(t *testing.T) {
	t.Parallel()
	for _, status := range []string{hostclient.CommandFailed, hostclient.CommandSucceeded} {
		for _, when := range []string{"before", "after"} {
			t.Run(status+" "+when, func(t *testing.T) {
				f := chief(t, true)
				m, _ := f.startChat("chief", "Check the trail", "agent-first")
				f.agent("agent-first", "running", 0, "")
				second := f.post("chief", "Check the crossing")
				cmd := f.str(`SELECT steer_command_id::text FROM bot_messages WHERE id=$1`, second.ID)
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Interrupted"); err != nil {
					t.Fatal(err)
				}
				retry, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID)
				if err != nil {
					t.Fatal(err)
				}
				if f.str(`SELECT status FROM commands WHERE id=$1`, cmd) != "expired" {
					t.Error("old send still available")
				}
				late := func() { f.finish(cmd, status, hostclient.CommandResult{}, "") }
				if when == "before" {
					late()
				}
				f.agent("agent-first", "idle", 1, "")
				f.clock.Add(2 * time.Second)
				f.pass()
				f.landCollects()
				f.pass()
				args := f.run(retry.ID, "agent-second")
				has(t, "retry", args.TurnPrompt, second.Body)
				if when == "after" {
					late()
				}
				f.says(retry.ID, "Both open.")
				f.pass()
				if f.count(`SELECT count(*) FROM bot_messages WHERE id=$1 AND turn_id=$2 AND steer_command_id IS NULL`, second.ID, retry.ID) != 1 ||
					f.count(`SELECT count(*) FROM bot_turns WHERE thread_id=$1`, m.ThreadID) != 2 {
					t.Fatal("a late callback took the message from its retry")
				}
				f.requestState(second.ID, "done/answer")
			})
		}
	}
}

func TestRequestDeliveryWithdrawReminder(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"queued", "provider retry"} {
		t.Run(when, func(t *testing.T) {
			f := chief(t, true)
			m := promises(t, f, "1h")
			f.clock.Add(time.Hour)
			if err := f.e.tendFollowups(f.ctx); err != nil {
				t.Fatal(err)
			}
			wake := f.count1(`SELECT turn_id::text FROM bot_messages WHERE asked_message_id=$1 AND origin_class='system'`, m.ID)
			if when == "provider retry" {
				f.pass()
				f.run(wake, "agent-wake")
			}
			if err := f.s.DismissRequest(f.ctx, f.ann, "chief", m.ID); err != nil {
				t.Fatal(err)
			}
			if when == "provider retry" {
				f.agent("agent-wake", "idle", 1, "API Error: 503 Service Unavailable")
			}
			f.pass()
			f.passesAfter(15 * time.Second)
			if f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1 OR id=$1 AND status IN ('queued','starting','running')`, wake) != 0 {
				t.Fatal("withdrawn reminder was dispatched or retried")
			}
		})
	}
}

func TestRequestDeliveryWithdrawOutcome(t *testing.T) {
	t.Parallel()
	f := newRunsFixture(t, true)
	run := f.startedFor("Paint the wall")[0]
	f.ends(run, "failed", "Blocked")
	f.clock.Add(runWakeQuiet)
	if err := f.e.tellRunOutcomes(f.ctx, nil); err != nil {
		t.Fatal(err)
	}
	wake := f.str(`SELECT m.turn_id::text FROM bot_run_outcomes o JOIN bot_messages m ON m.id=o.message_id WHERE o.run_id=$1`, run)
	asked := int64(f.count(`SELECT asked_message_id FROM bot_turns WHERE id=$1`, wake))
	if err := f.s.DismissRequest(f.ctx, f.ann, "helper", asked); err != nil {
		t.Fatal(err)
	}
	a := f.does(wake, "agent-report", "")
	has(t, "plain result", a.TurnPrompt, run, "failed")
	hasNot(t, "closed request", a.Prompt, "Paint the house", "is still open", "before you try again")
	f.pass()
	if f.deliveries(run) != 1 {
		t.Fatal("expected one delivery")
	}
	tx := f.requestWriter()
	history, err := threadHistory(f.ctx, tx, f.b, Turn{ThreadID: f.b.workThread(), ID: f.str(`SELECT gen_random_uuid()::text`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range history {
		hasNot(t, "history", item.Body, "Paint the house", "is still open", "before you try again")
	}
}

func TestRequestDeliveryWithdrawSteer(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m, _ := f.startChat("chief", "Check the trail", "agent-first")
	f.agent("agent-first", "running", 0, "")
	next := f.post("chief", "Check the crossing")
	cmd := f.str(`SELECT steer_command_id::text FROM bot_messages WHERE id=$1`, next.ID)
	if err := f.s.DismissRequest(f.ctx, f.ann, "chief", next.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if f.str(`SELECT status FROM commands WHERE id=$1`, cmd) != "expired" ||
		f.count(`SELECT count(*) FROM bot_messages WHERE id=$1 AND steer_command_id IS NULL`, next.ID) != 1 {
		t.Fatal("withdrawn follow-up still available to the host")
	}
	f.requestState(m.ID, "open")
}

func TestRequestDeliveryWithdrawFailureCard(t *testing.T) {
	t.Parallel()
	f, m := requestDueForRetry(t)
	if err := f.s.DismissRequest(f.ctx, f.ann, "chief", m.ID); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT count(*) FROM needs_you WHERE kind='failed' AND id=$1`, m.TurnID) != 0 {
		t.Fatal("failure card has no input left")
	}
}

func TestRequestLaterMessageHidesFailureCard(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"answered", "withdrawn", "stopped and sent again", "bot done", "bot drop"} {
		t.Run(how, func(t *testing.T) {
			f, first := requestDueForRetry(t)
			card := func(when string, want int) {
				t.Helper()
				if n := f.count(`SELECT count(*) FROM needs_you WHERE kind='failed' AND id=$1`, first.TurnID); n != want {
					t.Errorf("%s: got %d failure cards, want %d", when, n, want)
				}
			}
			card("after failure", 1)
			next := f.post("chief", "Check the crossing")
			card("after writing again", 0)
			switch how {
			case "withdrawn":
				if err := f.s.DismissRequest(f.ctx, f.ann, "chief", next.ID); err != nil {
					t.Fatal(err)
				}
				card("after Never mind", 1)
				return
			case "stopped and sent again":
				if _, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", next.TurnID); err != nil {
					t.Fatal(err)
				}
				f.clock.Add(time.Second)
				repeat := f.post("chief", next.Body)
				f.pass()
				f.requestState(next.ID, "replaced/replaced")
				card("after repeat", 0)
				next = repeat
			case "bot done", "bot drop":
				f.pass()
				f.run(next.TurnID, "agent-next")
				if err := f.s.DecideRequest(f.ctx, f.ann, "host-1", next.TurnID, next.ID, strings.TrimPrefix(how, "bot "), "Already checked"); err != nil {
					t.Fatal(err)
				}
				card("after bot decision", 0)
				return
			}
			f.does(next.TurnID, "agent-next", "The crossing is open.")
			f.pass()
			f.requestState(next.ID, "done/answer")
			card("after answer", 0)
			f.passesAfter(time.Hour)
			card("an hour later", 0)
		})
	}
}

func TestRequestDeliveryNewMessageAfterAutomaticRetry(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"queued", "running", "withdrawn"} {
		t.Run(when, func(t *testing.T) {
			f, m := requestDueForRetry(t)
			f.pass()
			retry := f.str(`SELECT id::text FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID)
			if when == "running" {
				f.pass()
				f.run(retry, "agent-retry")
				f.agent("agent-retry", "running", 0, "")
			}
			if when == "withdrawn" {
				if err := f.s.DismissRequest(f.ctx, f.ann, "chief", m.ID); err != nil {
					t.Fatal(err)
				}
			}
			next := f.post("chief", "Look at the crossing")
			if next.TurnID == retry || f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND retry_of_turn_id IS NULL AND status='queued'`, next.TurnID) != 1 {
				t.Fatal("new message inherited the old retry")
			}
			if when == "withdrawn" {
				f.pass()
				f.pass()
				f.run(next.TurnID, "agent-new")
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", next.TurnID, "Interrupted"); err != nil {
					t.Fatal(err)
				}
				f.agent("agent-new", "idle", 1, "")
				f.passesAfter(2 * time.Second)
				f.landCollects()
				f.passesAfter(silentAfter + time.Minute)
				if len(f.alerted()) != 2 || f.count(`SELECT count(*) FROM bot_turns WHERE retry_of_turn_id=$1`, next.TurnID) != 1 {
					t.Fatal("new failure lost its notice or retry")
				}
			}
		})
	}
}

func TestRequestDeliveryRetryWithNoNormalNotices(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	f.exec(`UPDATE bots SET notify_policy='urgent_only'`)
	m, _ := f.startChat("chief", "Check the trail", "agent-first")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "Lost connection"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-first", "idle", 1, "")
	f.passesAfter(2 * time.Second)
	f.landCollects()
	f.passesAfter(silentAfter)
	retry := f.str(`SELECT id::text FROM bot_turns WHERE retry_of_turn_id=$1`, m.TurnID)
	if len(f.alerted()) != 0 || f.post("chief", "Check the crossing").TurnID == retry {
		t.Fatal("a silent automatic retry must still have its own turn")
	}
}

func TestRequestDeliveryDismissAllOrNone(t *testing.T) {
	t.Parallel()
	for _, start := range []bool{false, true} {
		f, m := requestDueForRetry(t)
		f.traceRequestReads()
		if start {
			f.exec(`UPDATE bot_turns SET start_failed=true,start_command_id=NULL WHERE id=$1`, m.TurnID)
		}
		writer := f.requestWriter()
		f.requestSQL(writer, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, m.ID)
		if _, err := f.s.DismissTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
			t.Errorf("busy request must roll back dismissal, got %v", err)
		}
		if f.count(`SELECT count(*) FROM bot_turns WHERE id=$1 AND dismissed_at IS NOT NULL`, m.TurnID) != 0 {
			t.Error("partial dismissal committed")
		}
		if err := writer.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.DismissTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
			t.Fatal(err)
		}
		f.requestState(m.ID, "dropped/owner")
		if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); Status(err) != 409 {
			t.Fatalf("dismissed failure retried: %v", err)
		}
		f.pass()
		f.requestState(m.ID, "dropped/owner")
	}
}

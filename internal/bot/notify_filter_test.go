package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestNonOwnerTurnDoesNotNotifyOrCountUnread: a message turn with no message from the owner
// (delegated from another bot, or sent by an agent token) sends no bot_reply notice and does not
// count as unread, unless the bot explicitly asks the owner with Notify.
func TestNonOwnerTurnDoesNotNotifyOrCountUnread(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	chief := f.bot(f.ann, "chief")
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bots SET is_primary = true WHERE id = $1`, chief.ID); err != nil {
		t.Fatal(err)
	}
	helper := f.bot(f.ann, "helper")

	// Start a chief turn so chief can delegate to helper (origin_class = 'bot').
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Ask helper to check status.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-chief"); err != nil {
		t.Fatal(err)
	}
	delegated, err := f.s.Delegate(f.ctx, f.ann, "host-1", m.TurnID, "helper", "Check nightly build.")
	if err != nil {
		t.Fatal(err)
	}
	// Run helper's delegated turn to completion with a reply, without calling Notify.
	if _, err := f.s.StartTurn(f.ctx, f.ann, delegated.TurnID, "host-1", "ag-helper-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", delegated.TurnID, "**All green** on nightly."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", delegated.TurnID, "checked"); err != nil {
		t.Fatal(err)
	}
	f.pass()

	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND conversation_id = $2`, f.ann, "bot-"+helper.ID); n != 0 {
		t.Fatalf("bot-delegated message turn sent %d notices, want 0", n)
	}
	if got := f.unread(helper.ID); got != 0 {
		t.Fatalf("bot-delegated message turn unread_count = %d, want 0", got)
	}

	// Second delegated turn: helper replies AND calls Notify -> sends 1 bot_alert (not 2) and counts as unread.
	delegated2, err := f.s.Delegate(f.ctx, f.ann, "host-1", m.TurnID, "helper", "Check billing quota.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, delegated2.TurnID, "host-1", "ag-helper-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", delegated2.TurnID, "Quota is **95%**, need your approval."); err != nil {
		t.Fatal(err)
	}
	notified, err := f.s.Notify(f.ctx, f.ann, "host-1", delegated2.TurnID, Notice{
		Title:   "Billing approval needed",
		Body:    "Quota hit **95%** at https://billing.example.com/accounts/123456789/usage/details",
		Urgency: UrgencyUrgent,
	})
	if err != nil || !notified.Notified {
		t.Fatalf("Notify: %+v (%v)", notified, err)
	}
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", delegated2.TurnID, "escalated"); err != nil {
		t.Fatal(err)
	}
	f.pass()

	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND conversation_id = $2`, f.ann, "bot-"+helper.ID); n != 1 {
		t.Fatalf("notified delegated turn sent %d notices, want 1", n)
	}
	if got := f.unread(helper.ID); got != 1 {
		t.Fatalf("notified delegated turn unread_count = %d, want 1", got)
	}

	var kind, title, body, urgency string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind, title, body, urgency FROM notification_events WHERE id = $1`, notified.EventID).
		Scan(&kind, &title, &body, &urgency); err != nil {
		t.Fatal(err)
	}
	if kind != "bot_alert" || urgency != UrgencyUrgent {
		t.Fatalf("event kind=%q urgency=%q, want bot_alert / urgent", kind, urgency)
	}
	if !strings.HasPrefix(title, helper.Name) {
		t.Fatalf("title = %q, want bot name %q first", title, helper.Name)
	}
	if strings.Contains(body, "**") || strings.Contains(body, "https://") {
		t.Fatalf("body = %q, want plain text without Markdown or bare long links", body)
	}
}

// TestOneTurnSendsAtMostOneNotice: a routine turn that calls Notify and also replies sends only
// one notice (not two), and a second ordinary Notify call in the same turn is rejected with 429.
func TestOneTurnSendsAtMostOneNotice(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
		Name:         str("Morning check"),
		Instructions: str("Check systems."),
		Cron:         str("0 9 * * *"),
		TZ:           str("UTC"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var turnID string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at)
		VALUES ($1, $2, $3, 'routine', 'background', $4, 'routine', $5) RETURNING id::text`,
		f.ann, b.ID, b.DefaultThreadID, r.ID, f.clock.Now()).Scan(&turnID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, turnID, "host-1", "ag-routine"); err != nil {
		t.Fatal(err)
	}
	n1, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "Need decision", Body: "Approve **deploy**?"})
	if err != nil || !n1.Notified {
		t.Fatalf("first Notify: %+v (%v)", n1, err)
	}
	// A second ordinary Notify in the same turn is refused (at most 1 ordinary notice per turn).
	wantStatus(t, func() error {
		_, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "Second ping", Body: "Again"})
		return err
	}(), 429)

	// Routine also posts a reply and finishes; settleTurn must NOT emit a second notice.
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turnID, "Full report posted here."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", turnID, "done"); err != nil {
		t.Fatal(err)
	}
	f.pass()

	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
		t.Fatalf("routine turn sent %d notices, want 1", n)
	}
}

// TestOwnerReplyNoticeIsPlainTextWithBotNameFirst: an owner-triggered chat reply sends bot_reply
// with plain-text body (no Markdown, no bare long links) and the bot's name first in the title.
func TestOwnerReplyNoticeIsPlainTextWithBotNameFirst(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Give me the summary.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID,
		"## Summary\n\n- **Done**: shipped `v2`\n- See [notes](https://example.com/org/repo/pull/42) and https://docs.example.com/a/very/long/path/report.html."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
		t.Fatal(err)
	}
	f.pass()

	var kind, title, body, urgency string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind, title, body, urgency FROM notification_events WHERE account_id = $1`, f.ann).
		Scan(&kind, &title, &body, &urgency); err != nil {
		t.Fatal(err)
	}
	if kind != "bot_reply" || urgency != UrgencyNormal {
		t.Fatalf("kind=%q urgency=%q, want bot_reply / normal", kind, urgency)
	}
	if !strings.HasPrefix(title, b.Name) {
		t.Fatalf("title=%q, want prefix %q", title, b.Name)
	}
	for _, bad := range []string{"##", "**", "`", "](http", "https://"} {
		if strings.Contains(body, bad) {
			t.Fatalf("body=%q still contains %q", body, bad)
		}
	}
	if got := f.unread(b.ID); got != 1 {
		t.Fatalf("owner reply unread_count = %d, want 1", got)
	}
}

// TestNotifyThenFailRoutinePauseSendsAtMostOneNotice (M2): a routine turn that already called
// Notify and then fails (via Store.Fail or failTurnTx) pausing the routine sends only 1 notice.
func TestNotifyThenFailRoutinePauseSendsAtMostOneNotice(t *testing.T) {
	t.Parallel()
	for _, viaFailTurnTx := range []bool{false, true} {
		name := "Store.Fail"
		if viaFailTurnTx {
			name = "failTurnTx"
		}
		t.Run(name, func(t *testing.T) {
			f := newEngineFixture(t)
			b := f.bot(f.ann, "chief")
			r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
				Name:                   str("Health check"),
				Instructions:           str("Check."),
				Cron:                   str("0 9 * * *"),
				TZ:                     str("UTC"),
				MaxConsecutiveFailures: new(1),
			})
			if err != nil {
				t.Fatal(err)
			}
			var turnID string
			if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at)
				VALUES ($1, $2, $3, 'routine', 'background', $4, 'routine', $5) RETURNING id::text`,
				f.ann, b.ID, b.DefaultThreadID, r.ID, f.clock.Now()).Scan(&turnID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.StartTurn(f.ctx, f.ann, turnID, "host-1", "ag-r"); err != nil {
				t.Fatal(err)
			}
			if n, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "Need decision"}); err != nil || !n.Notified {
				t.Fatalf("Notify: %+v (%v)", n, err)
			}
			if viaFailTurnTx {
				if err := f.e.inTx(f.ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
					p, err := failTurnTx(f.ctx, tx, f.ann, turnID, "timed out", now)
					return addPending(nil, p), err
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", turnID, "blocked"); err != nil {
					t.Fatal(err)
				}
			}
			f.pass()
			if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
				t.Fatalf("%s: one turn sent %d notices, want 1", name, n)
			}
		})
	}
}

// TestRoutineReplyUnreadWithoutPhoneAlertAndGoalNeedsInput (S1, M3): a routine's posted reply
// without bot notify sends 0 phone notices but counts as unread (unread_count = 1); a goal needing
// owner input notifies and counts as unread.
func TestRoutineReplyUnreadWithoutPhoneAlertAndGoalNeedsInput(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
		Name:         str("Morning check"),
		Instructions: str("Check."),
		Cron:         str("0 9 * * *"),
		TZ:           str("UTC"),
	})
	if err != nil {
		t.Fatal(err)
	}
	var turnID string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at)
		VALUES ($1, $2, $3, 'routine', 'background', $4, 'routine', $5) RETURNING id::text`,
		f.ann, b.ID, b.DefaultThreadID, r.ID, f.clock.Now()).Scan(&turnID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, turnID, "host-1", "ag-r"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turnID, "All systems nominal."); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", turnID, ""); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
		t.Fatalf("routine reply without notify sent %d notices, want 0", n)
	}
	if got := f.unread(b.ID); got != 1 {
		t.Fatalf("routine reply without notify unread_count = %d, want 1", got)
	}

	// Goal round that checkpoints needs_input notifies the owner and counts as unread.
	gb := f.bot(f.ann, "goalbot")
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "goalbot", CreateGoalInput{Objective: "Ship release"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MarkRead(f.ctx, f.ann, "goalbot"); err != nil {
		t.Fatal(err)
	}
	f.runGoalTurnToEnd(gb.ID, func(gt string) {
		if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", gt, CheckpointInput{
			GoalID:   g.ID,
			Decision: GoalDecisionNeedsInput,
			Reason:   "Which region should go first?",
			Progress: "Ready to roll out",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", gt, "Which region should go first?"); err != nil {
			t.Fatal(err)
		}
	}, "")
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_alert'`, f.ann); n != 1 {
		t.Fatalf("goal needs_input sent %d bot_alert notices, want 1", n)
	}
	if got := f.unread(gb.ID); got < 1 {
		t.Fatalf("goal needs_input unread_count = %d, want >= 1", got)
	}
}

// TestHeldBackNotifyStillCountsAsUnread (M4): when Notify is held back by notify_policy or
// quiet_hours, the turn's reply still counts as unread so the ask is not lost.
func TestHeldBackNotifyStillCountsAsUnread(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(f *engineFixture, slug string)
	}{
		{
			name: "urgent_only policy",
			setup: func(f *engineFixture, slug string) {
				pol := NotifyUrgentOnly
				if _, err := f.s.Update(f.ctx, f.ann, owner, slug, Patch{NotifyPolicy: &pol}); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		{
			name: "quiet hours",
			setup: func(f *engineFixture, slug string) {
				qh := &QuietHours{Start: "11:00", End: "13:00", TZ: "UTC"}
				if _, err := f.s.Update(f.ctx, f.ann, owner, slug, Patch{QuietHours: qh}); err != nil {
					f.t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newEngineFixture(t)
			chief := f.botOff(f.ann, "chief")
			f.exec(`UPDATE bots SET is_primary = true WHERE id = $1`, chief.ID)
			helper := f.botOff(f.ann, "helper")
			tc.setup(f, "helper")

			m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Ask helper.")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-c"); err != nil {
				t.Fatal(err)
			}
			d, err := f.s.Delegate(f.ctx, f.ann, "host-1", m.TurnID, "helper", "Check quota.")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.StartTurn(f.ctx, f.ann, d.TurnID, "host-1", "ag-h"); err != nil {
				t.Fatal(err)
			}
			n, err := f.s.Notify(f.ctx, f.ann, "host-1", d.TurnID, Notice{Title: "Approve?", Body: "Need decision."})
			if err != nil || n.Notified {
				t.Fatalf("expected Notify held back, got %+v (%v)", n, err)
			}
			if _, err := f.s.Reply(f.ctx, f.ann, "host-1", d.TurnID, "Need your approval."); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.Done(f.ctx, f.ann, "host-1", d.TurnID, ""); err != nil {
				t.Fatal(err)
			}
			f.pass()
			if cnt := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND conversation_id = $2`, f.ann, "bot-"+helper.ID); cnt != 0 {
				t.Fatalf("held-back Notify sent %d notices, want 0", cnt)
			}
			if got := f.unread(helper.ID); got != 1 {
				t.Fatalf("held-back Notify (%s) unread_count = %d, want 1", tc.name, got)
			}
		})
	}
}

// failThenRetry runs an uncertain start failure (sending 1 start-failed notice), then retries the
// turn via RetryTurn and kicks the engine.
func (f *engineFixture) failThenRetry() string {
	f.t.Helper()
	f.bot(f.ann, "chief")
	m := f.post("chief", "Pay the invoice.")
	f.pass()
	id := f.commands(hostclient.BotTurnStartKind)[0].ID
	f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, id, f.clock.Now())
	f.finish(id, hostclient.CommandFailed, nil, "deadline exceeded")
	if n := f.count(`SELECT count(*) FROM notification_events`); n != 1 {
		f.t.Fatalf("start failure notices = %d, want 1", n)
	}
	f.clock.Add(time.Minute)
	if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
		f.t.Fatal(err)
	}
	f.pass()
	return m.TurnID
}

// TestRetriedAndLateStartTurnsKeepNoticesAndRetries (N1): start-failure notices do not consume
// notify_count, and RetryTurn resets start_alerted so retried and late-start-revived turns still
// send bot_reply, allow bot notify, retry temporary start refusals, and alert if a retry fails.
func TestRetriedAndLateStartTurnsKeepNoticesAndRetries(t *testing.T) {
	t.Parallel()

	t.Run("retried turn reply sends bot_reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		id := f.failThenRetry()
		c := f.commands(hostclient.BotTurnStartKind)
		f.finish(c[len(c)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", id, "Paid."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", id, ""); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(2 * time.Second)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_reply'`); n != 1 {
			t.Fatalf("bot_reply notices after Retry = %d, want 1", n)
		}
	})

	t.Run("retried turn may call bot notify", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		id := f.failThenRetry()
		c := f.commands(hostclient.BotTurnStartKind)
		f.finish(c[len(c)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
		n, err := f.s.Notify(f.ctx, f.ann, "host-1", id, Notice{Title: "Approve?"})
		if err != nil || !n.Notified {
			t.Fatalf("bot notify after Retry = %+v (%v), want notified", n, err)
		}
	})

	t.Run("retried turn still retries temporary start refusal", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		id := f.failThenRetry()
		f.refuse(noEnv)
		turn, _ := f.turn(id)
		if turn.Status != TurnQueued || turn.StartRetryAt == nil {
			t.Fatalf("after temporary refusal on Retry: status=%s uncertain=%v retryAt=%v, want queued for retry",
				turn.Status, turn.StartUncertain, turn.StartRetryAt)
		}
	})

	t.Run("failure after Retry of 10-minute-alerted turn notifies again", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m := f.post("chief", "Book it.")
		f.pass()
		f.nearlyUp(m.TurnID)
		f.retryUntilFailed(m.TurnID)
		before := f.count(`SELECT count(*) FROM notification_events`)
		if before != 1 {
			t.Fatalf("expected 1 start-alert notice before Retry, got %d", before)
		}
		f.clock.Add(time.Hour)
		if _, err := f.s.RetryTurn(f.ctx, f.ann, owner, "chief", m.TurnID); err != nil {
			t.Fatal(err)
		}
		f.pass()
		c := f.commands(hostclient.BotTurnStartKind)
		cmdID := c[len(c)-1].ID
		f.exec(`UPDATE commands SET sent_at = $2, attempts = 1 WHERE id = $1`, cmdID, f.clock.Now())
		f.finish(cmdID, hostclient.CommandFailed, nil, "deadline exceeded")
		if after := f.count(`SELECT count(*) FROM notification_events`); after != before+1 {
			t.Fatalf("notices after Retry failure = %d (before %d), want %d", after, before, before+1)
		}
	})

	t.Run("late-start revival still sends bot_reply and allows bot notify", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m := f.post("chief", "Pay the invoice.")
		f.pass()
		cmdID := f.commands(hostclient.BotTurnStartKind)[0].ID
		f.exec(`UPDATE commands SET status = 'sent', sent_at = $2, attempts = 1 WHERE id = $1`, cmdID, f.clock.Now())
		f.clock.Add(startTTL + time.Second)
		f.pass()
		// Start failed with notice; now the host reports late that the agent started after all.
		f.finish(cmdID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "agent-1"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Paid."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", m.TurnID, ""); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(2 * time.Second)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_reply'`); n != 1 {
			t.Fatalf("bot_reply notices after late-start revival = %d, want 1", n)
		}
	})
}

// TestNotifyPerTurnOrdinaryAndUrgentSlots (S2): a turn allows at most one ordinary notice and one
// urgent notice, never refusing urgent because an ordinary notice was already sent.
func TestNotifyPerTurnOrdinaryAndUrgentSlots(t *testing.T) {
	t.Parallel()

	startTurn := func(t *testing.T) (*engineFixture, string) {
		t.Helper()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Check status.")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-1"); err != nil {
			t.Fatal(err)
		}
		return f, m.TurnID
	}

	t.Run("ordinary then urgent both sent and reply notice skipped", func(t *testing.T) {
		t.Parallel()
		f, turnID := startTurn(t)
		n1, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "Heads up", Body: "Checking.", Urgency: UrgencyNormal})
		if err != nil || !n1.Notified {
			t.Fatalf("first ordinary Notify: %+v (%v)", n1, err)
		}
		n2, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "Outage", Body: "Down now.", Urgency: UrgencyUrgent})
		if err != nil || !n2.Notified {
			t.Fatalf("urgent Notify after ordinary: %+v (%v)", n2, err)
		}
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turnID, "Summary posted."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", turnID, ""); err != nil {
			t.Fatal(err)
		}
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 2 {
			t.Fatalf("total notices = %d, want 2 (1 ordinary + 1 urgent, no generic reply)", n)
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann); n != 0 {
			t.Fatalf("bot_reply notices = %d, want 0", n)
		}
	})

	t.Run("urgent then urgent refused 429 without claiming urgent allowed", func(t *testing.T) {
		t.Parallel()
		f, turnID := startTurn(t)
		if n, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "First urgent", Urgency: UrgencyUrgent}); err != nil || !n.Notified {
			t.Fatalf("first urgent: %+v (%v)", n, err)
		}
		_, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "Second urgent", Urgency: UrgencyUrgent})
		wantStatus(t, err, 429)
		if strings.Contains(strings.ToLower(err.Error()), "still allowed") {
			t.Fatalf("urgent->urgent error %q should not claim urgent is still allowed", err.Error())
		}
	})

	t.Run("ordinary then ordinary refused 429 noting urgent still allowed", func(t *testing.T) {
		t.Parallel()
		f, turnID := startTurn(t)
		if n, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "First normal", Urgency: UrgencyNormal}); err != nil || !n.Notified {
			t.Fatalf("first normal: %+v (%v)", n, err)
		}
		_, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "Second normal", Urgency: UrgencyLow})
		wantStatus(t, err, 429)
		if !strings.Contains(strings.ToLower(err.Error()), "urgent") || !strings.Contains(strings.ToLower(err.Error()), "still allowed") {
			t.Fatalf("ordinary->ordinary error %q should state an urgent notice is still allowed", err.Error())
		}
	})

	t.Run("urgent then ordinary refused 429 without claiming urgent allowed", func(t *testing.T) {
		t.Parallel()
		f, turnID := startTurn(t)
		if n, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "First urgent", Urgency: UrgencyUrgent}); err != nil || !n.Notified {
			t.Fatalf("first urgent: %+v (%v)", n, err)
		}
		_, err := f.s.Notify(f.ctx, f.ann, "host-1", turnID, Notice{Title: "Follow-up normal", Urgency: UrgencyNormal})
		wantStatus(t, err, 429)
		if strings.Contains(strings.ToLower(err.Error()), "still allowed") {
			t.Fatalf("urgent->ordinary error %q should not claim urgent is still allowed", err.Error())
		}
	})
}

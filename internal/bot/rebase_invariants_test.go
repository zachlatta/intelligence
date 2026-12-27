package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestR1OwnerUnansweredRetryFailureAlertsEvenAfterOrdinaryNotify (R1): an owner's message that
// fails after retrying with no answer always alerts the phone, even if the bot already sent an
// ordinary notice in that turn.
func TestR1OwnerUnansweredRetryFailureAlertsEvenAfterOrdinaryNotify(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Please ship the release.")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1 := f.commands(hostclient.BotTurnStartKind)
	f.finish(c1[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
	// First try hits a provider error with no reply -> spawns retry turn.
	f.agent("ag-1", "idle", 1, "API Error: 503 Service Unavailable")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()

	var retryID string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1::uuid`, m.TurnID).Scan(&retryID); err != nil {
		t.Fatalf("expected retry turn: %v", err)
	}
	// Collect first try's workspace so retry can start.
	for _, cc := range f.commands(hostclient.BotWorkspaceCollectKind) {
		f.finish(cc.ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	}
	f.pass()
	c2 := f.commands(hostclient.BotTurnStartKind)
	f.finish(c2[len(c2)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-2"}, "")

	// Retry turn sends an ordinary bot notify, then fails with no answer.
	if n, err := f.s.Notify(f.ctx, f.ann, "host-1", retryID, Notice{Title: "Checking", Body: "Working on it.", Urgency: UrgencyNormal}); err != nil || !n.Notified {
		t.Fatalf("ordinary Notify on retry turn: %+v (%v)", n, err)
	}
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retryID, "API Error: 503 Service Unavailable"); err != nil {
		t.Fatal(err)
	}
	f.pass()

	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 2 {
		t.Fatalf("notices = %d, want 2 (1 ordinary notify + 1 unanswered failure alert)", n)
	}
	var body string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM notification_events WHERE account_id = $1 ORDER BY id DESC LIMIT 1`, f.ann).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "not answered after retrying") {
		t.Fatalf("failure alert body = %q, want unanswered retry failure notice", body)
	}
}

// TestR2FirstTryReplyThenProviderErrorAndRetry (R2): if a first try replies to the owner and then
// hits a provider error, a retry that ends without its own reply notifies once for the first try's
// reply (and counts as unread); a retry that replies too still notifies once, not twice.
func TestR2FirstTryReplyThenProviderErrorAndRetry(t *testing.T) {
	t.Parallel()

	runFirstTryWithReplyAndError := func(t *testing.T) (*engineFixture, Bot, string, string) {
		t.Helper()
		f := newEngineFixture(t)
		b := f.bot(f.ann, "chief")
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "What is the status?")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		c1 := f.commands(hostclient.BotTurnStartKind)
		f.finish(c1[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "All **checks** passed."); err != nil {
			t.Fatal(err)
		}
		// Trailing provider error after reply -> fails first try and queues retry.
		f.agent("ag-1", "idle", 1, "API Error: 503 Service Unavailable")
		f.clock.Add(2 * time.Second)
		f.pass()
		f.clock.Add(2 * time.Second)
		f.pass()

		var retryID string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1::uuid`, m.TurnID).Scan(&retryID); err != nil {
			t.Fatalf("expected retry turn: %v", err)
		}
		for _, cc := range f.commands(hostclient.BotWorkspaceCollectKind) {
			f.finish(cc.ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
		}
		f.pass()
		c2 := f.commands(hostclient.BotTurnStartKind)
		f.finish(c2[len(c2)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-2"}, "")
		return f, b, m.TurnID, retryID
	}

	t.Run("retry ends without reply of its own", func(t *testing.T) {
		t.Parallel()
		f, b, _, retryID := runFirstTryWithReplyAndError(t)
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", retryID, "first try already answered"); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(2 * time.Second)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann); n != 1 {
			t.Fatalf("bot_reply notices = %d, want 1", n)
		}
		if got := f.unread(b.ID); got != 1 {
			t.Fatalf("unread_count = %d, want 1", got)
		}
	})

	t.Run("retry replies too sends one notice not two", func(t *testing.T) {
		t.Parallel()
		f, b, _, retryID := runFirstTryWithReplyAndError(t)
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", retryID, "Confirmed: all checks passed."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", retryID, ""); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(2 * time.Second)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1 AND kind = 'bot_reply'`, f.ann); n != 1 {
			t.Fatalf("bot_reply notices = %d, want 1", n)
		}
		if got := f.unread(b.ID); got < 1 {
			t.Fatalf("unread_count = %d, want >= 1", got)
		}
	})
}

// TestR3AlertPendingFailuresDedupVsQuietHours (R3): alerts skipped because a turn already sent a
// notice are stamped so alertPendingFailures never sends a second notice; alerts held back by
// quiet hours stay unstamped and are delivered once quiet hours end.
func TestR3AlertPendingFailuresDedupVsQuietHours(t *testing.T) {
	t.Parallel()

	t.Run("skipped routine retry and pause alerts are stamped and not re-sent", func(t *testing.T) {
		f := newEngineFixture(t)
		b := f.bot(f.ann, "chief")
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
			Name:                   str("Daily sync"),
			Instructions:           str("Sync."),
			Cron:                   str("0 9 * * *"),
			TZ:                     str("UTC"),
			MaxConsecutiveFailures: new(5),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Seed a failed first try and its retry turn for the routine.
		var t1, t2 string
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, status, outcome, created_by, created_at, finished_at)
			VALUES ($1, $2, $3, 'routine', 'background', $4, 'failed', 'failed', 'routine', $5, $5) RETURNING id::text`,
			f.ann, b.ID, b.DefaultThreadID, r.ID, f.clock.Now()).Scan(&t1); err != nil {
			t.Fatal(err)
		}
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, retry_of_turn_id, created_by, created_at)
			VALUES ($1, $2, $3, 'routine', 'background', $4, $5::uuid, 'routine', $6) RETURNING id::text`,
			f.ann, b.ID, b.DefaultThreadID, r.ID, t1, f.clock.Now()).Scan(&t2); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.StartTurn(f.ctx, f.ann, t2, "host-1", "ag-r2"); err != nil {
			t.Fatal(err)
		}
		// Routine retry calls Notify, then fails.
		if n, err := f.s.Notify(f.ctx, f.ann, "host-1", t2, Notice{Title: "Sync blocked"}); err != nil || !n.Notified {
			t.Fatalf("Notify: %+v (%v)", n, err)
		}
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", t2, "upstream down"); err != nil {
			t.Fatal(err)
		}
		var retryAlerted *time.Time
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT retry_alerted_at FROM bot_turns WHERE id = $1::uuid`, t2).Scan(&retryAlerted); err != nil || retryAlerted == nil {
			t.Fatalf("retry_alerted_at = %v (%v), want stamped", retryAlerted, err)
		}
		// Running alertPendingFailures via Pass must NOT emit a second notice.
		f.clock.Add(time.Minute)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
			t.Fatalf("notices after alertPendingFailures = %d, want 1", n)
		}
	})

	t.Run("skipped goal pause alert is stamped and not re-sent", func(t *testing.T) {
		f := newEngineFixture(t)
		b := f.botOff(f.ann, "goalbot")
		g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "goalbot", CreateGoalInput{Objective: "Migrate"})
		if err != nil {
			t.Fatal(err)
		}
		f.exec(`UPDATE bot_goals SET stall_limit = 1 WHERE id = $1::uuid`, g.ID)
		f.runGoalTurnToEnd(b.ID, func(gt string) {
			if n, err := f.s.Notify(f.ctx, f.ann, "host-1", gt, Notice{Title: "Stuck"}); err != nil || !n.Notified {
				t.Fatalf("Notify: %+v (%v)", n, err)
			}
			// End without checkpoint -> stalls and pauses goal.
		}, "")
		var pauseAlerted *time.Time
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT pause_alerted_at FROM bot_goals WHERE id = $1::uuid`, g.ID).Scan(&pauseAlerted); err != nil || pauseAlerted == nil {
			t.Fatalf("bot_goals.pause_alerted_at = %v (%v), want stamped", pauseAlerted, err)
		}
		f.clock.Add(time.Minute)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
			t.Fatalf("notices after goal pause + alertPendingFailures = %d, want 1", n)
		}
	})

	t.Run("quiet hours holdback stays unstamped and delivers after quiet hours end", func(t *testing.T) {
		f := newEngineFixture(t)
		b := f.bot(f.ann, "quietbot")
		qh := &QuietHours{Start: "11:00", End: "13:00", TZ: "UTC"}
		if _, err := f.s.Update(f.ctx, f.ann, owner, "quietbot", Patch{QuietHours: qh}); err != nil {
			t.Fatal(err)
		}
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "quietbot", RoutineSpec{
			Name:                   str("Night sync"),
			Instructions:           str("Sync."),
			Cron:                   str("0 9 * * *"),
			TZ:                     str("UTC"),
			MaxConsecutiveFailures: new(5),
		})
		if err != nil {
			t.Fatal(err)
		}
		var t1, t2 string
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, status, outcome, created_by, created_at, finished_at)
			VALUES ($1, $2, $3, 'routine', 'background', $4, 'failed', 'failed', 'routine', $5, $5) RETURNING id::text`,
			f.ann, b.ID, b.DefaultThreadID, r.ID, f.clock.Now()).Scan(&t1); err != nil {
			t.Fatal(err)
		}
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, retry_of_turn_id, created_by, created_at)
			VALUES ($1, $2, $3, 'routine', 'background', $4, $5::uuid, 'routine', $6) RETURNING id::text`,
			f.ann, b.ID, b.DefaultThreadID, r.ID, t1, f.clock.Now()).Scan(&t2); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.StartTurn(f.ctx, f.ann, t2, "host-1", "ag-q"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", t2, "provider timeout"); err != nil {
			t.Fatal(err)
		}
		var retryAlerted *time.Time
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT retry_alerted_at FROM bot_turns WHERE id = $1::uuid`, t2).Scan(&retryAlerted); err != nil || retryAlerted != nil {
			t.Fatalf("retry_alerted_at during quiet hours = %v (%v), want NULL", retryAlerted, err)
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
			t.Fatalf("notices during quiet hours = %d, want 0", n)
		}
		// Advance past quiet hours (12:00 -> 13:05 UTC): alertPendingFailures delivers the notice.
		f.clock.Add(65 * time.Minute)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
			t.Fatalf("notices after quiet hours = %d, want 1", n)
		}
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT retry_alerted_at FROM bot_turns WHERE id = $1::uuid`, t2).Scan(&retryAlerted); err != nil || retryAlerted == nil {
			t.Fatalf("retry_alerted_at after quiet hours = %v (%v), want stamped", retryAlerted, err)
		}
	})
}

// TestR4ProviderErrorAndGateAlertsArePlainTextBotNameFirstWithUrgency (R4): failed retry, failing
// gate, paused routine, and paused goal alerts all flow through noticeTx (plain text, bot name
// first, urgency recorded).
func TestR4ProviderErrorAndGateAlertsArePlainTextBotNameFirstWithUrgency(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
		Name:         str("Check **deploy**"),
		Instructions: str("Check."),
		Cron:         str("0 9 * * *"),
		TZ:           str("UTC"),
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "chief", CreateGoalInput{Objective: "Ship `v2`"})
	if err != nil {
		t.Fatal(err)
	}
	var retryTurn Turn
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at)
		VALUES ($1, $2, $3, 'routine', 'background', $4, 'routine', $5) RETURNING `+turnColumns,
		f.ann, b.ID, b.DefaultThreadID, r.ID, f.clock.Now()).Scan(
		&retryTurn.ID, &retryTurn.Account, &retryTurn.BotID, &retryTurn.ThreadID, &retryTurn.Kind, &retryTurn.ModelClass,
		&retryTurn.RoutineID, &retryTurn.GoalID, &retryTurn.GoalRound, &retryTurn.GoalPhase, &retryTurn.Status, &retryTurn.Outcome,
		&retryTurn.Replied, &retryTurn.NotifyCount, &retryTurn.Host, &retryTurn.Provider, &retryTurn.Model, &retryTurn.AgentID,
		&retryTurn.Summary, &retryTurn.Error, &retryTurn.CreatedAt, &retryTurn.StartedAt, &retryTurn.FinishedAt,
		&retryTurn.StartFailures, &retryTurn.StartRetryAt, &retryTurn.StartFailed, &retryTurn.StartUncertain,
		&retryTurn.RetryOfTurnID, &retryTurn.ExcludeModel, &retryTurn.FromOwner, &retryTurn.AskedMessageID, &retryTurn.Reports, &retryTurn.TopicID, &retryTurn.Held); err != nil {
		t.Fatal(err)
	}

	mdErr := "**503** on `gateway` at https://status.example.com/incidents/2026/12/long-incident-id"
	if err := f.e.inTx(f.ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
		var out []pending
		p1, err := tryRetryFailedAlertTx(f.ctx, tx, f.ann, retryTurn, mdErr, true, UrgencyNormal, now)
		if err != nil {
			return nil, err
		}
		p2, err := tryGateErrorAlertTx(f.ctx, tx, f.ann, r.ID, b.ID, r.Name, 3, mdErr, UrgencyUrgent, now)
		if err != nil {
			return nil, err
		}
		p3, err := tryRoutinePausedAlertTx(f.ctx, tx, f.ann, r.ID, b.ID, r.Name, 3, UrgencyNormal, now)
		if err != nil {
			return nil, err
		}
		p4, err := tryGoalPausedAlertTx(f.ctx, tx, f.ann, g.ID, b.ID, g.ThreadID,
			"Paused goal `12345678` (**Ship**) see https://example.com/org/repo/issues/999", UrgencyUrgent, now)
		if err != nil {
			return nil, err
		}
		return append(out, *p1, *p2, *p3, *p4), nil
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := f.d.Owner.Query(f.ctx, `SELECT title, body, urgency FROM notification_events WHERE account_id = $1 ORDER BY id`, f.ann)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	wantUrgencies := []string{UrgencyNormal, UrgencyUrgent, UrgencyNormal, UrgencyUrgent}
	i := 0
	for rows.Next() {
		var title, body, urgency string
		if err := rows.Scan(&title, &body, &urgency); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(title, b.Name) {
			t.Errorf("alert %d title=%q missing bot name %q first", i, title, b.Name)
		}
		for _, bad := range []string{"**", "`", "https://"} {
			if strings.Contains(title, bad) || strings.Contains(body, bad) {
				t.Errorf("alert %d not plain text (contains %q): title=%q body=%q", i, bad, title, body)
			}
		}
		if i < len(wantUrgencies) && urgency != wantUrgencies[i] {
			t.Errorf("alert %d urgency=%q, want %q", i, urgency, wantUrgencies[i])
		}
		i++
	}
	if i != 4 {
		t.Fatalf("got %d alerts, want 4", i)
	}
}

// TestR5RetryTurnTakeoverPreservesOwnerCheckAndUnreadForBothTurns (R5): when a retry turn takes
// over the first turn's user messages (bot_messages.turn_id moves to retry), both turns still pass
// turnHasOwnerMessageTx and bot_status.unread_count counts the first turn's reply — even when the
// owner message was a steered follow-up on a bot-delegated turn.
func TestR5RetryTurnTakeoverPreservesOwnerCheckAndUnreadForBothTurns(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	chief := f.botOff(f.ann, "chief")
	f.exec(`UPDATE bots SET is_primary = true WHERE id = $1`, chief.ID)
	helper := f.botOff(f.ann, "helper")

	// Chief delegates to helper (origin_class = 'bot').
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Delegate to helper.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-chief"); err != nil {
		t.Fatal(err)
	}
	d, err := f.s.Delegate(f.ctx, f.ann, "host-1", m.TurnID, "helper", "Run check.")
	if err != nil {
		t.Fatal(err)
	}
	// Owner steers helper's queued/running delegated turn with an owner message.
	if _, err := f.s.PostMessage(f.ctx, f.ann, owner, "helper", "", "Also check latency."); err != nil {
		t.Fatal(err)
	}
	f.pass()
	c1 := f.commands(hostclient.BotTurnStartKind)
	f.finish(c1[len(c1)-1].ID, hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-h1"}, "")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", d.TurnID, "Latency is 42ms."); err != nil {
		t.Fatal(err)
	}
	// First try hits provider error -> retry turn takes over user messages (bot_messages.turn_id).
	f.agent("ag-h1", "idle", 1, "API Error: 503 Service Unavailable")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()

	var retryID string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1::uuid`, d.TurnID).Scan(&retryID); err != nil {
		t.Fatalf("expected retry turn: %v", err)
	}
	// Both the original turn (whose user messages moved) and the retry turn must report hasOwner=true.
	if err := f.e.inTx(f.ctx, func(tx pgx.Tx, _ time.Time) ([]pending, error) {
		h1, err := turnHasOwnerMessageTx(f.ctx, tx, d.TurnID)
		if err != nil {
			return nil, err
		}
		h2, err := turnHasOwnerMessageTx(f.ctx, tx, retryID)
		if err != nil {
			return nil, err
		}
		if !h1 || !h2 {
			t.Errorf("turnHasOwnerMessageTx: first=%v retry=%v, want true and true", h1, h2)
		}
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	// First turn's reply must still count in bot_status.unread_count after its user messages moved!
	if got := f.unread(helper.ID); got != 1 {
		t.Fatalf("unread_count after retry took over user messages = %d, want 1", got)
	}
}

// runProviderRetry fails a running first try with a provider error, collects its workspace, and
// returns its queued retry turn ID after Pass dispatches it.
func (f *engineFixture) runProviderRetry(turn, agent string) string {
	f.t.Helper()
	f.agent(agent, "idle", 1, "API Error: 503 Service Unavailable")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1::uuid`, turn).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	}
	f.pass()
	return id
}

// TestRB1RetryCannotStartAlertsOnce (RB1): when a provider-error retry cannot start (either
// uncertain immediate failure or 10-minute alert then giving up), retry_alerted_at is stamped so
// alertPendingFailures never sends a second notice on subsequent passes.
func TestRB1RetryCannotStartAlertsOnce(t *testing.T) {
	t.Parallel()

	t.Run("uncertain start failure on retry alerts once", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m := f.post("chief", "Ship it")
		f.pass()
		f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
		_ = f.runProviderRetry(m.TurnID, "ag-1")
		f.finish(f.liveStart(), hostclient.CommandFailed, hostclient.CommandResult{WorkspaceID: "wks-bot"}, "agent died")
		for range 4 {
			f.clock.Add(20 * time.Second)
			f.pass()
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
			t.Fatalf("notices = %d, want 1", n)
		}
	})

	t.Run("10-minute start alert then giving up on retry alerts once", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m := f.post("chief", "Ship it")
		f.pass()
		f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
		retry := f.runProviderRetry(m.TurnID, "ag-1")
		f.nearlyUp(retry)
		f.retryUntilFailed(retry)
		for range 4 {
			f.clock.Add(20 * time.Second)
			f.pass()
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
			t.Fatalf("notices = %d, want 1", n)
		}
	})
}

// TestRB2GoalOwnerMessageUnansweredAlerts (RB2): when an owner answers a goal waiting for input
// and both tries fail, the owner gets an alert both below the stall limit and at the stall limit
// (even after an ordinary bot notify), with one failure/pause alert (no duplicate).
func TestRB2GoalOwnerMessageUnansweredAlerts(t *testing.T) {
	t.Parallel()
	for _, limit := range []int{3, 1} {
		for _, withNotify := range []bool{false, true} {
			name := "below_limit"
			if limit == 1 {
				name = "at_stall_limit"
			}
			if withNotify {
				name += "_after_ordinary_notify"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newEngineFixture(t)
				f.botOff(f.ann, "chief")
				g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "chief", CreateGoalInput{Title: "Ship", Objective: "Ship it."})
				if err != nil {
					t.Fatal(err)
				}
				f.exec(`UPDATE bot_goals SET status = 'needs_input', stall_limit = $2 WHERE id = $1`, g.ID, limit)
				f.exec(`DELETE FROM bot_turns WHERE goal_id = $1`, g.ID)
				m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", g.ThreadID, "Use the blue one.")
				if err != nil {
					t.Fatal(err)
				}
				f.pass()
				f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
				retry := f.runProviderRetry(m.TurnID, "ag-1")
				f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-2"}, "")
				if withNotify {
					if n, err := f.s.Notify(f.ctx, f.ann, "host-1", retry, Notice{Title: "Working"}); err != nil || !n.Notified {
						t.Fatalf("Notify: %+v (%v)", n, err)
					}
				}
				if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retry, "API Error: 503 Service Unavailable"); err != nil {
					t.Fatal(err)
				}
				for range 3 {
					f.clock.Add(20 * time.Second)
					f.pass()
				}
				want := 1
				if withNotify {
					want = 2 // 1 ordinary notify + 1 failure/pause alert
				}
				if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != want {
					t.Fatalf("%s: notices = %d, want %d", name, n, want)
				}
			})
		}
	}
}

// TestRB3NewOwnerMessageJoiningRetryAlertsAfterOrdinaryNotify (RB3): if a first try replied and
// hit a provider error, and a NEW owner message joined the queued retry, that new message is
// unanswered and MUST alert if the retry fails even after an ordinary bot notify.
func TestRB3NewOwnerMessageJoiningRetryAlertsAfterOrdinaryNotify(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Status?")
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "All good."); err != nil {
		t.Fatal(err)
	}
	f.agent("ag-1", "idle", 1, "API Error: 503 Service Unavailable")
	f.clock.Add(2 * time.Second)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	m2 := f.post("chief", "And the latency?")
	var retry string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1::uuid`, m.TurnID).Scan(&retry); err != nil {
		t.Fatal(err)
	}
	if m2.TurnID != retry {
		t.Fatalf("second owner message turn = %s, want retry %s", m2.TurnID, retry)
	}
	for _, c := range f.commands(hostclient.BotWorkspaceCollectKind) {
		f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	}
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-2"}, "")
	if n, err := f.s.Notify(f.ctx, f.ann, "host-1", retry, Notice{Title: "Checking"}); err != nil || !n.Notified {
		t.Fatalf("Notify: %+v (%v)", n, err)
	}
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retry, "API Error: 503 Service Unavailable"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.clock.Add(20 * time.Second)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 2 {
		t.Fatalf("notices = %d, want 2 (1 ordinary notify + 1 unanswered failure alert)", n)
	}
}

// TestRB4FirstTryRepliedAndRetryFailsShowsReplyNotUnanswered (RB4): when the first try already
// posted a reply to the owner and the retry fails (with no newer owner message), the owner gets
// one bot_reply notice with the first try's reply instead of "not answered after retrying".
func TestRB4FirstTryRepliedAndRetryFailsShowsReplyNotUnanswered(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	m := f.post("chief", "Status?")
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "All checks passed."); err != nil {
		t.Fatal(err)
	}
	retry := f.runProviderRetry(m.TurnID, "ag-1")
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-2"}, "")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retry, "API Error: 503 Service Unavailable"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		f.clock.Add(20 * time.Second)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
		t.Fatalf("notices = %d, want 1", n)
	}
	var kind, body string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind, body FROM notification_events WHERE account_id = $1`, f.ann).Scan(&kind, &body); err != nil {
		t.Fatal(err)
	}
	if kind != "bot_reply" || !strings.Contains(body, "All checks passed.") {
		t.Fatalf("notice = (%q, %q), want bot_reply with first try's reply", kind, body)
	}
	if got := f.unread(b.ID); got != 1 {
		t.Fatalf("unread = %d, want 1", got)
	}
}

// TestRB5RoutinePauseInQuietHoursAlertsOnceAfterwards (RB5): when a routine retry fails and
// auto-pauses the routine during quiet hours, alertPendingFailures sends only the 1 pause alert
// once quiet hours end (not both retry-failed and routine-paused).
func TestRB5RoutinePauseInQuietHoursAlertsOnceAfterwards(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	b := f.bot(f.ann, "chief")
	f.exec(`UPDATE bots SET quiet_hours = '{"start":"11:00","end":"13:00","tz":"UTC"}'::jsonb WHERE id = $1`, b.ID)
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
		Name:                   str("Sync"),
		Instructions:           str("Sync."),
		Cron:                   str("0 9 * * *"),
		TZ:                     str("UTC"),
		MaxConsecutiveFailures: new(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	var t1, t2 string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, status, outcome, created_by, created_at, finished_at)
		VALUES ($1, $2, $3, 'routine', 'background', $4, 'failed', 'failed', 'routine', $5, $5) RETURNING id::text`,
		f.ann, b.ID, b.DefaultThreadID, r.ID, f.clock.Now()).Scan(&t1); err != nil {
		t.Fatal(err)
	}
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, retry_of_turn_id, created_by, created_at)
		VALUES ($1, $2, $3, 'routine', 'background', $4, $5::uuid, 'routine', $6) RETURNING id::text`,
		f.ann, b.ID, b.DefaultThreadID, r.ID, t1, f.clock.Now()).Scan(&t2); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, t2, "host-1", "ag-q"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", t2, "provider timeout"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
		t.Fatalf("notices during quiet hours = %d, want 0", n)
	}
	f.clock.Add(65 * time.Minute)
	f.pass()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
		t.Fatalf("notices after quiet hours = %d, want 1", n)
	}
	var kind string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind FROM notification_events WHERE account_id = $1`, f.ann).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "bot_routine_paused" {
		t.Fatalf("kind = %q, want bot_routine_paused", kind)
	}
}

// TestRG1ManualRunOfAlreadyAutoPausedRoutineAlerts (RG1): a manual RunRoutine on an already
// auto_paused routine that fails on both tries still alerts the owner (because this failure did
// not transition the routine to auto_paused).
func TestRG1ManualRunOfAlreadyAutoPausedRoutineAlerts(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
		Name:                   str("Sync"),
		Instructions:           str("Sync."),
		Cron:                   str("0 9 * * *"),
		TZ:                     str("UTC"),
		MaxConsecutiveFailures: new(1),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_routines SET status = 'auto_paused', consecutive_failures = 1, next_at = NULL, pause_alerted_at = $2 WHERE id = $1`,
		r.ID, f.clock.Now().Add(-72*time.Hour))
	turn, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
	retry := f.runProviderRetry(turn, "ag-1")
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-2"}, "")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retry, "API Error: 503 Service Unavailable"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.clock.Add(20 * time.Second)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
		t.Fatalf("notices for manual run of already auto_paused routine = %d, want 1", n)
	}
}

// TestT1RetryRepliesThenTrailingProviderErrorShowsReply (T1): when the first try fails with no
// reply and the retry posts a reply to the owner before hitting a trailing provider error, the
// owner gets 1 bot_reply notice with that reply and 0 failure notices (including after later passes).
func TestT1RetryRepliesThenTrailingProviderErrorShowsReply(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	m := f.post("chief", "Status?")
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
	// First try fails with no reply -> queues retry.
	retry := f.runProviderRetry(m.TurnID, "ag-1")
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-2"}, "")
	// Retry replies to the owner, then hits a trailing provider error.
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", retry, "Retry succeeded: all healthy."); err != nil {
		t.Fatal(err)
	}
	f.agent("ag-2", "idle", 1, "API Error: 503 Service Unavailable")
	for range 4 {
		f.clock.Add(20 * time.Second)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
		t.Fatalf("notices = %d, want 1", n)
	}
	var kind, body string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT kind, body FROM notification_events WHERE account_id = $1`, f.ann).Scan(&kind, &body); err != nil {
		t.Fatal(err)
	}
	if kind != "bot_reply" || !strings.Contains(body, "Retry succeeded: all healthy.") {
		t.Fatalf("notice = (%q, %q), want bot_reply with retry's reply", kind, body)
	}
}

// TestT2NonRetryUnansweredOwnerFailureAlerts (T2): an unanswered owner message that fails without
// a provider retry alerts with "Your message was not answered: ..." (no "after retrying"); goal
// failures alert once (or pause alert only at stall limit); routine and bot-to-bot failures stay silent.
func TestT2NonRetryUnansweredOwnerFailureAlerts(t *testing.T) {
	t.Parallel()

	t.Run("message turn failing without retry", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m := f.post("chief", "Deploy now.")
		f.pass()
		f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "timed out"); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			f.clock.Add(20 * time.Second)
			f.pass()
		}
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
			t.Fatalf("notices = %d, want 1", n)
		}
		var body string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM notification_events WHERE account_id = $1`, f.ann).Scan(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body, "Your message was not answered:") || strings.Contains(body, "after retrying") {
			t.Fatalf("body = %q, want 'Your message was not answered:' without 'after retrying'", body)
		}
	})

	t.Run("goal turn failing without retry below and at stall limit", func(t *testing.T) {
		t.Parallel()
		for _, limit := range []int{3, 1} {
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "chief", CreateGoalInput{Title: "Ship", Objective: "Ship it."})
			if err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE bot_goals SET status = 'needs_input', stall_limit = $2 WHERE id = $1`, g.ID, limit)
			f.exec(`DELETE FROM bot_turns WHERE goal_id = $1`, g.ID)
			m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", g.ThreadID, "Go with option A.")
			if err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "tool crashed"); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				f.clock.Add(20 * time.Second)
				f.pass()
			}
			if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
				t.Fatalf("limit=%d notices = %d, want 1", limit, n)
			}
		}
	})

	t.Run("routine and bot-to-bot message failing without retry stay silent", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		chief := f.bot(f.ann, "chief")
		f.exec(`UPDATE bots SET is_primary = true WHERE id = $1`, chief.ID)
		helper := f.bot(f.ann, "helper")
		// Bot-to-bot delegated message fails without retry.
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Ask helper.")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-c"); err != nil {
			t.Fatal(err)
		}
		d, err := f.s.Delegate(f.ctx, f.ann, "host-1", m.TurnID, "helper", "Check.")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.StartTurn(f.ctx, f.ann, d.TurnID, "host-1", "ag-h"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", d.TurnID, "crashed"); err != nil {
			t.Fatal(err)
		}
		// Routine turn fails without retry (below max_consecutive_failures).
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "helper", RoutineSpec{
			Name: str("Check"), Instructions: str("Check."), Cron: str("0 9 * * *"), TZ: str("UTC"), MaxConsecutiveFailures: new(5),
		})
		if err != nil {
			t.Fatal(err)
		}
		var rt string
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, model_class, routine_id, created_by, created_at)
			VALUES ($1, $2, $3, 'routine', 'background', $4, 'routine', $5) RETURNING id::text`,
			f.ann, helper.ID, helper.DefaultThreadID, r.ID, f.clock.Now()).Scan(&rt); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.StartTurn(f.ctx, f.ann, rt, "host-1", "ag-r"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", rt, "crashed"); err != nil {
			t.Fatal(err)
		}
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
			t.Fatalf("routine + bot-to-bot non-retry failures sent %d notices, want 0", n)
		}
	})
}

// TestRB2T3GoalAndNonRetryFailuresDeliverAfterQuietHours (RB2/T3): a failed goal retry below stall
// limit and a non-retry message failure with unanswered owner messages stay silent during quiet
// hours and deliver once via alertPendingFailures when quiet hours end.
func TestRB2T3GoalAndNonRetryFailuresDeliverAfterQuietHours(t *testing.T) {
	t.Parallel()

	t.Run("goal below stall limit failing during quiet hours delivers after", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		b := f.bot(f.ann, "chief")
		f.exec(`UPDATE bots SET quiet_hours = '{"start":"11:00","end":"13:00","tz":"UTC"}'::jsonb WHERE id = $1`, b.ID)
		g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "chief", CreateGoalInput{Title: "Ship", Objective: "Ship it."})
		if err != nil {
			t.Fatal(err)
		}
		f.exec(`UPDATE bot_goals SET status = 'needs_input', stall_limit = 3 WHERE id = $1`, g.ID)
		f.exec(`DELETE FROM bot_turns WHERE goal_id = $1`, g.ID)
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", g.ThreadID, "Use the blue one.")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
		retry := f.runProviderRetry(m.TurnID, "ag-1")
		f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-2"}, "")
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", retry, "API Error: 503 Service Unavailable"); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(2 * time.Second)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
			t.Fatalf("notices during quiet hours = %d, want 0", n)
		}
		f.clock.Add(65 * time.Minute)
		f.pass()
		f.clock.Add(20 * time.Second)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
			t.Fatalf("notices after quiet hours = %d, want 1", n)
		}
	})

	t.Run("non-retry message failure during quiet hours delivers after", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		b := f.bot(f.ann, "chief")
		f.exec(`UPDATE bots SET quiet_hours = '{"start":"11:00","end":"13:00","tz":"UTC"}'::jsonb WHERE id = $1`, b.ID)
		m := f.post("chief", "Run migration.")
		f.pass()
		f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "timed out"); err != nil {
			t.Fatal(err)
		}
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
			t.Fatalf("notices during quiet hours = %d, want 0", n)
		}
		f.clock.Add(65 * time.Minute)
		f.pass()
		f.clock.Add(20 * time.Second)
		f.pass()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
			t.Fatalf("notices after quiet hours = %d, want 1", n)
		}
		var body string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT body FROM notification_events WHERE account_id = $1`, f.ann).Scan(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body, "Your message was not answered:") || strings.Contains(body, "after retrying") {
			t.Fatalf("body = %q, want non-retry wording", body)
		}
	})
}

// TestGoalFailureWaitsForSettlingBeforePendingAlert: a goal turn that fails between a pass's
// settling and its pending alerts is left for settleGoalTurnTx, so the owner hears of it once (the
// pause), not twice.
func TestGoalFailureWaitsForSettlingBeforePendingAlert(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "chief", CreateGoalInput{Title: "Ship", Objective: "Ship it."})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_goals SET status = 'needs_input', stall_limit = 1 WHERE id = $1`, g.ID)
	f.exec(`DELETE FROM bot_turns WHERE goal_id = $1`, g.ID)
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", g.ThreadID, "Go with option A.")
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.finish(f.liveStart(), hostclient.CommandSucceeded, hostclient.CommandResult{WorkspaceID: "wks-bot", AgentID: "ag-1"}, "")
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "tool crashed"); err != nil {
		t.Fatal(err)
	}
	if err := f.e.alertPendingFailures(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
		t.Fatalf("notices before the turn settled = %d, want 0", n)
	}
	for range 3 {
		f.clock.Add(20 * time.Second)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 1 {
		t.Fatalf("notices = %d, want 1 (the goal's pause)", n)
	}
}

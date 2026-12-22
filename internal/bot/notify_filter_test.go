package bot

import (
	"strings"
	"testing"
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
// one notice (not two), and a second Notify call in the same turn is rejected with 429.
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
	// Second Notify in the same turn is refused (at most 1 notice per turn).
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

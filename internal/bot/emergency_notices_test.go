package bot

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/webpush"
)

// TestEmergencyNoticePermissionAndHoldingBack verifies proof item (a):
//   - off by default for every bot
//   - bot without permission gets a clear error saying to use urgent, nothing sent or lowered
//   - agent token cannot grant it on Create or Update (even with create + bot_edit)
//   - owner can grant it via Update or an owner-approved proposal (and undo reverts it)
//   - with permission, emergency is never held back by notify_policy=none, quiet hours,
//     an ordinary + urgent notice already sent in the same turn, or an open decision under owner_main
//   - at most one emergency notice per turn
//   - recorded event keeps urgency="urgent" and sets alert_level="emergency" (v3 compatibility)
//   - platform's own alerts never use emergency even on a bot that has the permission
//   - prompt guidance for emergency appears only for bots with the permission
func TestEmergencyNoticePermissionAndHoldingBack(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC) // 3:00 AM UTC
	f.clock.t = now

	// 1. Default off for every new bot.
	b := f.bot(f.ann, "caretaker")
	if b.AllowEmergencyNotices {
		t.Fatal("new bot should have AllowEmergencyNotices = false by default")
	}

	// 2. Without permission: Notify(emergency) fails with 403 telling the bot to use urgent;
	// nothing is sent, nothing is posted, and it is never silently lowered.
	m1, err := f.s.PostMessage(f.ctx, f.ann, owner, "caretaker", "", "Watch the front door.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m1.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.Notify(f.ctx, f.ann, "host-1", m1.TurnID, Notice{
		Title:   "Guest locked out",
		Body:    "Keypad failed at the front door.",
		Urgency: UrgencyEmergency,
	})
	if Status(err) != 403 || !strings.Contains(strings.ToLower(err.Error()), "urgent") {
		t.Fatalf("Notify(emergency) without permission = %v (status %d), want 403 mentioning urgent", err, Status(err))
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE account_id = $1`, f.ann); n != 0 {
		t.Fatalf("notification_events = %d after refused emergency, want 0", n)
	}
	if len(f.push.msgs) != 0 {
		t.Fatalf("web pushes = %d after refused emergency, want 0", len(f.push.msgs))
	}
	var emergNotified bool
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT emergency_notified FROM bot_turns WHERE id = $1`, m1.TurnID).Scan(&emergNotified); err != nil || emergNotified {
		t.Fatalf("emergency_notified = %v (%v), want false", emergNotified, err)
	}

	// 3. Agent approval token (even with create + bot_edit) cannot grant AllowEmergencyNotices.
	var tokID string
	if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO agent_approval_tokens
		(account_id, status, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, created_at,
		 request_expires_at, scope, scope_value, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash)
		VALUES ($1, 'approved', 'host-1', 'all', ARRAY['create', 'bot_edit'], 3600, gen_random_uuid()::text, $2, $3, 'all', '', ARRAY['create', 'bot_edit'], 3600,
		        $2, $3, $2, gen_random_uuid()::text) RETURNING id::text`,
		f.ann, now.Add(-time.Minute), now.Add(time.Hour)).Scan(&tokID); err != nil {
		t.Fatal(err)
	}
	agentActor := Token(tokID, "agent-x")
	if _, err := f.s.Create(f.ctx, f.ann, agentActor, Spec{
		Slug: "rogue", Name: "Rogue", Provider: "claude", Model: "sonnet", AllowEmergencyNotices: true,
	}); Status(err) != 403 {
		t.Fatalf("agent Create with AllowEmergencyNotices = %v (status %d), want 403", err, Status(err))
	}
	allowTrue := true
	if _, err := f.s.Update(f.ctx, f.ann, agentActor, "caretaker", Patch{AllowEmergencyNotices: &allowTrue}); Status(err) != 403 {
		t.Fatalf("agent Update with AllowEmergencyNotices = %v (status %d), want 403", err, Status(err))
	}

	// 4. Owner grants AllowEmergencyNotices + sets notify_policy=none, active quiet hours, and owner_main=true.
	policyNone := NotifyNone
	ownerMainOn := true
	b, err = f.s.Update(f.ctx, f.ann, owner, "caretaker", Patch{
		AllowEmergencyNotices: &allowTrue,
		NotifyPolicy:          &policyNone,
		OwnerMain:             &ownerMainOn,
		QuietHours:            &QuietHours{Start: "22:00", End: "09:00", TZ: "UTC"},
	})
	if err != nil {
		t.Fatalf("owner Update: %v", err)
	}
	if !b.AllowEmergencyNotices || b.NotifyPolicy != NotifyNone || !b.OwnerMain {
		t.Fatalf("updated bot = %+v", b)
	}

	// 5. Open a decision in the main chat (from a background turn) so another decision would wait.
	bgMsg, err := f.s.PostMessage(f.ctx, f.ann, Actor{Name: "bot:helper", Origin: OriginBot}, "caretaker", "", "Background check.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, bgMsg.TurnID, "host-1", "ag-bg"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", bgMsg.TurnID, "Checking."); err != nil {
		t.Fatal(err)
	}
	// First decision posts (even though notify_policy=none holds back its notification).
	d1, err := f.s.Notify(f.ctx, f.ann, "host-1", bgMsg.TurnID, Notice{
		Title:   "First decision",
		Body:    "Should we paint the fence blue or green?",
		Reason:  ReasonDecision,
		Kind:    "money",
		Urgency: UrgencyNormal,
	})
	if err != nil || d1.Post != PostPosted || d1.Notified {
		t.Fatalf("first decision = %+v (%v), want posted & held back by policy none", d1, err)
	}
	// Also send an urgent notice in this same turn (held back by policy none, so let's test on a second
	// turn with policy=all too, AND test right here with policy=none + quiet hours + open decision!).
	em1, err := f.s.Notify(f.ctx, f.ann, "host-1", bgMsg.TurnID, Notice{
		Title:   "Guest locked out at 3 AM",
		Body:    "Smart lock battery dead while guest is outside.",
		Reason:  ReasonDecision,
		Urgency: UrgencyEmergency,
	})
	if err != nil || !em1.Notified || em1.Post != PostPosted {
		t.Fatalf("emergency behind open decision + policy none + quiet hours = %+v (%v), want notified & posted", em1, err)
	}

	// Verify the recorded notification_events row keeps urgency='urgent' and alert_level='emergency'
	// (so older app v3 reads urgency='urgent' instead of treating it as normal).
	var evUrgency, evAlertLevel string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT urgency, alert_level FROM notification_events WHERE id = $1`, em1.EventID).
		Scan(&evUrgency, &evAlertLevel); err != nil {
		t.Fatal(err)
	}
	if evUrgency != UrgencyUrgent || evAlertLevel != webpush.AlertLevelEmergency {
		t.Fatalf("event urgency=%q alert_level=%q, want urgent / emergency", evUrgency, evAlertLevel)
	}

	// Second emergency in the same turn is refused (429: at most one per turn).
	if _, err := f.s.Notify(f.ctx, f.ann, "host-1", bgMsg.TurnID, Notice{
		Title:   "Second emergency",
		Body:    "Too many.",
		Urgency: UrgencyEmergency,
	}); Status(err) != 429 {
		t.Fatalf("second emergency in same turn = %v (status %d), want 429", err, Status(err))
	}

	// 6. Test emergency NOT blocked by an ordinary AND an urgent notice already sent in the same turn.
	if _, err := f.s.Done(f.ctx, f.ann, "host-1", m1.TurnID, "done"); err != nil {
		t.Fatal(err)
	}
	policyAll := NotifyAll
	if _, err := f.s.Update(f.ctx, f.ann, owner, "caretaker", Patch{NotifyPolicy: &policyAll, QuietHours: &QuietHours{}}); err != nil {
		t.Fatal(err)
	}
	m2, err := f.s.PostMessage(f.ctx, f.ann, owner, "caretaker", "", "Status?")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m2.TurnID, "host-1", "ag-2"); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.Notify(f.ctx, f.ann, "host-1", m2.TurnID, Notice{Title: "Ordinary", Urgency: UrgencyNormal}); err != nil || !n.Notified {
		t.Fatalf("ordinary notify = %+v (%v)", n, err)
	}
	if n, err := f.s.Notify(f.ctx, f.ann, "host-1", m2.TurnID, Notice{Title: "Urgent", Urgency: UrgencyUrgent}); err != nil || !n.Notified {
		t.Fatalf("urgent notify = %+v (%v)", n, err)
	}
	if n, err := f.s.Notify(f.ctx, f.ann, "host-1", m2.TurnID, Notice{Title: "Pipe burst", Urgency: UrgencyEmergency}); err != nil || !n.Notified {
		t.Fatalf("emergency after ordinary+urgent = %+v (%v), want notified", n, err)
	}

	// 7. Proposal round-trip: prepare, apply, and undo allowEmergencyNotices.
	b2 := f.bot(f.ann, "watcher")
	rawPatch, _ := json.Marshal(ProposalPatch{Patch: Patch{AllowEmergencyNotices: &allowTrue}})
	tx, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	targetID, beforeJSON, proposedJSON, err := f.s.PrepareProposalTx(f.ctx, tx, f.ann, "bot_update", "watcher", "", rawPatch)
	if err != nil {
		t.Fatalf("PrepareProposalTx: %v", err)
	}
	appliedID, afterJSON, stale, err := f.s.ApplyProposalTx(f.ctx, tx, f.ann, "ann", "bot_update", targetID, beforeJSON, proposedJSON)
	if err != nil || stale || appliedID != b2.ID {
		t.Fatalf("ApplyProposalTx: id=%s stale=%v err=%v", appliedID, stale, err)
	}
	var allowed bool
	if err := tx.QueryRow(f.ctx, `SELECT allow_emergency_notices FROM bots WHERE id = $1`, b2.ID).Scan(&allowed); err != nil || !allowed {
		t.Fatalf("after proposal apply: allow_emergency_notices=%v (%v), want true", allowed, err)
	}
	if _, err := f.s.UndoProposalTx(f.ctx, tx, f.ann, "ann", "bot_update", b2.ID, beforeJSON, afterJSON); err != nil {
		t.Fatalf("UndoProposalTx: %v", err)
	}
	if err := tx.QueryRow(f.ctx, `SELECT allow_emergency_notices FROM bots WHERE id = $1`, b2.ID).Scan(&allowed); err != nil || allowed {
		t.Fatalf("after proposal undo: allow_emergency_notices=%v (%v), want false", allowed, err)
	}
	_ = tx.Rollback(f.ctx)
}

// TestPlatformAlertsNeverUseEmergency proves that platform-generated alerts (such as a bot unable
// to start for 10+ minutes) never emit alert_level = 'emergency', even on a bot that has
// allow_emergency_notices = true.
func TestPlatformAlertsNeverUseEmergency(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
	f.clock.t = now

	b := f.bot(f.ann, "caretaker")
	allowTrue := true
	if _, err := f.s.Update(f.ctx, f.ann, owner, "caretaker", Patch{AllowEmergencyNotices: &allowTrue}); err != nil {
		t.Fatal(err)
	}
	// Make a turn delayed for > 10 minutes with no host.
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "caretaker", "", "Check sensors.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.Owner.Exec(f.ctx, `UPDATE bot_turns SET start_delayed_since = $2 WHERE id = $1`, m.TurnID, now.Add(-15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := f.e.alertDelayed(f.ctx); err != nil {
		t.Fatalf("alertDelayed: %v", err)
	}
	var urgency, alertLevel string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT urgency, alert_level FROM notification_events WHERE account_id = $1 AND conversation_id = $2 ORDER BY id DESC LIMIT 1`,
		f.ann, "bot-"+b.ID).Scan(&urgency, &alertLevel); err != nil {
		t.Fatal(err)
	}
	if urgency != UrgencyUrgent || alertLevel != "" {
		t.Fatalf("platform start alert urgency=%q alert_level=%q, want urgent / ''", urgency, alertLevel)
	}
}

// TestEmergencyGuidanceOnlyInPermittedBotPrompt verifies that the emergency guidance appears in the
// system prompt ONLY for bots with AllowEmergencyNotices = true, and never for bots without it, in
// the legacy prompt layout as in the new one.
func TestEmergencyGuidanceOnlyInPermittedBotPrompt(t *testing.T) {
	t.Parallel()
	turn := Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"}
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			t.Parallel()
			bot := Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "scout", Name: "Scout", Runtime: RuntimePaseo, LegacyPrompt: legacy}
			without, _ := BuildPrompt(PromptInput{Bot: bot, Turn: turn})
			if strings.Contains(without, "emergency") || strings.Contains(without, "guest cannot get in") {
				t.Fatalf("bot without emergency permission should not get emergency guidance in prompt:\n%s", without)
			}

			bot.AllowEmergencyNotices = true
			with, _ := BuildPrompt(PromptInput{Bot: bot, Turn: turn})
			for _, want := range []string{
				"--urgency low|normal|urgent|emergency",
				"guest cannot get in",
				"heat failing with guests or a pet inside",
				"pipes about to freeze",
				"fire, flood, a break-in or someone in danger",
				"Never for a failed bot, a login or a deploy",
			} {
				if !strings.Contains(with, want) {
					t.Errorf("permitted bot prompt missing %q", want)
				}
			}
		})
	}
}

// A notice knows the message to read for it: the post in the main chat that shows it, or whatever its
// turn posts after it.
func TestANoticeIsLinkedToItsMessage(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "caretaker")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "caretaker", "", "Watch the front door.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}
	n, err := f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "Door open", Urgency: UrgencyUrgent})
	if err != nil || !n.Notified {
		t.Fatalf("notice = %+v (%v)", n, err)
	}
	read := func() bool {
		t.Helper()
		return f.count(`SELECT count(*) FROM notification_event_reads WHERE event_id = $1`, n.EventID) == 1
	}
	if got := f.count(`SELECT count(*) FROM notification_events WHERE id = $1 AND turn_id = $2::uuid AND message_id = 0`, n.EventID, m.TurnID); got != 1 {
		t.Fatal("the notice does not know its turn")
	}
	f.clock.t = f.clock.t.Add(time.Minute)
	if _, err := f.s.MarkRead(f.ctx, f.ann, "caretaker"); err != nil {
		t.Fatal(err)
	}
	if read() {
		t.Error("read before the turn said anything")
	}
	f.clock.t = f.clock.t.Add(time.Minute)
	f.says(m.TurnID, "The front door is open.")
	if read() {
		t.Error("read with its message unread")
	}
	if _, err := f.s.MarkRead(f.ctx, f.ann, "caretaker"); err != nil {
		t.Fatal(err)
	}
	if !read() {
		t.Error("unread with its message read")
	}
}

// An emergency takes nothing from the turn's other notices: its one ordinary notice still goes.
func TestAnEmergencyLeavesTheTurnItsOrdinaryNotice(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "caretaker")
	allow, all := true, NotifyAll
	if _, err := f.s.Update(f.ctx, f.ann, owner, "caretaker", Patch{AllowEmergencyNotices: &allow, NotifyPolicy: &all}); err != nil {
		t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "caretaker", "", "Watch the front door.")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.StartTurn(f.ctx, f.ann, m.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []Notice{{Title: "Guest locked out", Urgency: UrgencyEmergency}, {Title: "The spare key is back"}} {
		if out := f.notify(m.TurnID, n); !out.Notified {
			t.Fatalf("%s: %+v", n.Title, out)
		}
	}
	_, err = f.s.Notify(f.ctx, f.ann, "host-1", m.TurnID, Notice{Title: "And another"})
	wantStatus(t, err, 429)
}

// An emergency decision goes past an open one, so two can be open: the main chat's turn is told of
// both, the emergency first, or the owner's answer to it would go to the other.
func TestTheMainChatIsToldOfAnEmergencyDecisionBesideTheOpenOne(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.onBot("helper", "Helper")
	allow := true
	if _, err := f.s.Update(f.ctx, f.ann, owner, "helper", Patch{AllowEmergencyNotices: &allow}); err != nil {
		t.Fatal(err)
	}
	first := f.asksOwner("helper", "Which place for the picnic?")
	w := f.post1("helper", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "The pipes"}).TurnID
	f.pass()
	f.run(w, "agent-pipes")
	n := f.notify(w, Notice{Title: "Shut off the water?", Body: "A pipe burst.", Reason: ReasonDecision, Urgency: UrgencyEmergency})
	if n.Post != PostPosted {
		t.Fatalf("the emergency = %+v", n)
	}
	f.says(w, "Asked.")

	q := f.post1("helper", owner, NewMessage{Text: "Yes, shut it off"})
	prompt := f.does(q.TurnID, "agent-main", "Passed on.").Prompt
	has(t, "the prompt", prompt, "--pass-on "+first, "--pass-on "+n.PostID)
	if strings.Index(prompt, n.PostID) > strings.Index(prompt, first) {
		t.Error("the emergency is not first")
	}
}

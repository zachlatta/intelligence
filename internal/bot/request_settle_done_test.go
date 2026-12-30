package bot

import (
	"testing"
)

func TestRequestDoneSettlesOldRequest(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	turn := f.reader()
	old := f.oldRequest("chief", "Nice weather today")
	in := RequestDecision{ID: old.ID, Op: "done", Why: " It asked for nothing "}
	f.settlesRequest(turn, in, false)
	f.requestState(old.ID, "done/bot")
	if n := f.count(`SELECT count(*) FROM bot_requests WHERE asked_message_id=$1 AND ended_by_id=$2 AND why='It asked for nothing'
 AND settled_by_turn_id=$2::uuid AND settled_why=why AND settled_at=ended_at`, old.ID, turn); n != 1 {
		t.Fatal("the row does not say which turn settled it, and why")
	}
	// The same decision again changes nothing. Another one is refused.
	before := f.str(`SELECT r::text FROM bot_requests r WHERE asked_message_id=$1`, old.ID)
	in.Why = "Said again"
	f.settlesRequest(turn, in, true)
	if after := f.str(`SELECT r::text FROM bot_requests r WHERE asked_message_id=$1`, old.ID); after != before {
		t.Fatalf("a repeat changed %s to %s", before, after)
	}
	f.refusesRequest(turn, RequestDecision{ID: old.ID, Op: "drop", Why: "Changed my mind"}, 404, "not found")
	f.says(turn, "")
	f.passesAfter(3 * silentAfter)
	f.requestState(old.ID, "done/bot")
	f.noNews(old.ID)
}

// Everything but an old unknown row keeps the carrier's rule.
func TestRequestDoneKeepsCarrierRule(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	turn := f.reader()
	live := f.post("chief", "Find the ferry times")
	done := RequestDecision{ID: live.ID, Op: "done", Why: "Handled"}
	f.refusesRequest(turn, done, 404, "not found")
	// Backfilled, but with an end or with work that the links did show.
	f.exec(`UPDATE bot_requests SET historical=true WHERE asked_message_id=$1`, live.ID)
	f.refusesRequest(turn, done, 404, "not found")
	f.exec(`UPDATE bot_requests SET state='done',ended_at=now(),ended_by_kind='answer',ended_by_id='1' WHERE asked_message_id=$1`, live.ID)
	f.refusesRequest(turn, done, 404, "not found")
	old := f.oldRequest("chief", "Water the plants")
	f.refusesRequest(turn, RequestDecision{ID: old.ID, Op: "drop", Why: "Too old"}, 404, "not found")
	f.exec(`UPDATE bot_requests SET carrier_bot_id=(SELECT id FROM bots WHERE slug='reader') WHERE asked_message_id=$1`, old.ID)
	f.refusesRequest(turn, RequestDecision{ID: old.ID, Op: "drop", Why: "Too old"}, 409, "is unknown")
}

func TestRequestSettleSeesOnlyItsAccount(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	turn := f.reader()
	f.bot(f.bob, "other")
	theirs, err := f.s.PostMessage(f.ctx, f.bob, Owner("bob"), "other", "", "Plan a trip")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_requests SET state='unknown',historical=true WHERE asked_message_id=$1`, theirs.ID)
	in := RequestDecision{ID: theirs.ID, Op: "done", Why: "Handled"}
	f.refusesRequest(turn, in, 404, "not found")
	_, hidden := f.settle(turn, in)
	in.ID = 1 << 40
	if _, missing := f.settle(turn, in); missing == nil || hidden.Error() != missing.Error() {
		t.Fatalf("%q tells another account's request from none: %q", hidden, missing)
	}
}

// A list marks what it sends as old. Refused as busy, it is sent again later, when the request can be another
// bot's live work: then its done closes nothing, though a carrier's own done would.
func TestRequestOldDoneNeverClosesLiveWork(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	reader := f.reader()
	old, other := f.oldRequest("chief", "Which boat?"), f.oldRequest("chief", "Nice boat")
	in := RequestDecision{ID: old.ID, Op: "done", Why: "Small talk", Old: true}
	writer := f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, old.ID)
	f.refusesRequest(reader, in, 409, "try again")
	if err := writer.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.opensAgain(old.ID, "reader") // the turn's own bot carries it now
	f.refusesRequest(reader, in, 409, "is open")
	in.Old = false
	f.settlesRequest(reader, in, false)
	in.Old = true
	f.refusesRequest(reader, in, 409, "is done")

	in.ID = other.ID
	f.settlesRequest(reader, in, false)
	f.settlesRequest(reader, in, true)
	f.requestState(other.ID, "done/bot")
}

package bot

import (
	"strings"
	"testing"
	"time"
)

func TestRequestOpen(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	f.onBot("keeper", "Keeper")
	old := f.oldRequest("chief", "Fix the gate")
	reader := f.reader()
	in := RequestDecision{ID: old.ID, Op: "open", Carrier: "keeper", Why: "It still sticks", Old: true}
	f.settlesRequest(reader, in, false)
	f.settlesRequest(reader, in, true)
	if n := f.count(`SELECT count(*) FROM bot_requests WHERE asked_message_id=$1 AND settled_by_turn_id=$2 AND settled_at=$3
 AND settled_why='It still sticks' AND why='' AND ended_at IS NULL`, old.ID, reader, f.clock.Now()); n != 1 {
		t.Fatal("the row does not say which turn opened it, and why")
	}
	// The same bot by its id, in any case, is the same decision. Another one is not.
	keeper := f.str(`SELECT id::text FROM bots WHERE slug='keeper'`)
	for _, ref := range []string{keeper, strings.ToUpper(keeper), " keeper "} {
		again := in
		again.Carrier = ref
		f.settlesRequest(reader, again, true)
	}
	for _, ref := range []string{"chief", f.str(`SELECT id::text FROM bots WHERE slug='chief'`), "keepe"} {
		other := in
		other.Carrier = ref
		f.refusesRequest(reader, other, 409, "is open")
	}
	f.says(reader, "")
	f.passesAfter(3 * silentAfter)
	f.wantCarried("after several passes", old.ID, "keeper")
	f.noNews(old.ID)
	// Sent again once it has ended, it is no reason to open it again.
	m, _ := f.startChat("keeper", "How is the gate?", "agent-k")
	if err := f.decide(m.TurnID, old.ID, "done", "Oiled"); err != nil {
		t.Fatal(err)
	}
	f.settlesRequest(m.TurnID, in, true)
	f.requestState(old.ID, "done/bot")
}

// The list is as good once its carrier is archived, by its id or its old name, until another bot has that name.
func TestRequestOpenRepeatedAfterArchive(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	keeper := f.onBot("keeper", "Keeper")
	reader := f.reader()
	byID, bySlug := f.oldRequest("chief", "Fix the gate"), f.oldRequest("chief", "Paint the gate")
	one := RequestDecision{ID: byID.ID, Op: "open", Carrier: strings.ToUpper(keeper.ID), Why: "It sticks", Old: true}
	two := RequestDecision{ID: bySlug.ID, Op: "open", Carrier: "keeper", Why: "It peels", Old: true}
	f.settlesRequest(reader, one, false)
	f.settlesRequest(reader, two, false)
	if err := f.s.Delete(f.ctx, f.ann, owner, "keeper"); err != nil {
		t.Fatal(err)
	}
	f.settlesRequest(reader, one, true)
	f.settlesRequest(reader, two, true)
	f.onBot("keeper", "Another")
	f.settlesRequest(reader, one, true)
	f.refusesRequest(reader, two, 409, "is open")
}

func TestRequestOpenRefusals(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	for _, slug := range []string{"keeper", "helper", "gone"} {
		f.onBot(slug, slug)
	}
	if err := f.s.Delete(f.ctx, f.ann, owner, "gone"); err != nil {
		t.Fatal(err)
	}
	f.bot(f.bob, "stranger")
	turn := f.reader()
	old := f.oldRequest("chief", "Fix the gate")
	open := func(carrier string) RequestDecision {
		return RequestDecision{ID: old.ID, Op: "open", Carrier: carrier, Why: "It still sticks"}
	}
	f.refusesRequest(turn, open(""), 400, "--carrier")
	f.refusesRequest(turn, RequestDecision{ID: old.ID, Op: "open", Carrier: "keeper"}, 400, "reason")
	f.refusesRequest(turn, open("gone"), 404, "no live bot")
	f.refusesRequest(turn, open("stranger"), 404, "no live bot")
	f.refusesRequest(turn, open("nobody"), 404, "no live bot")
	live := f.post("chief", "Oil the hinge")
	f.refusesRequest(turn, RequestDecision{ID: live.ID, Op: "open", Carrier: "keeper", Why: "x"}, 409, "is open")
	f.exec(`UPDATE bot_requests SET account_id=$2,state='unknown',historical=true WHERE asked_message_id=$1`, live.ID, f.bob)
	f.refusesRequest(turn, RequestDecision{ID: live.ID, Op: "open", Carrier: "keeper", Why: "x"}, 404, "not found")

	// Work that goes on somewhere else would take it from the bot named.
	f.exec(`INSERT INTO bot_goals(account_id,bot_id,thread_id,title,objective,status,created_by,asked_message_id,created_at,updated_at)
 SELECT account_id,id,default_thread_id,'Gate','Fix it','paused','bot',$1,$2,$2 FROM (SELECT b.*,h.id AS default_thread_id FROM bots b JOIN bot_threads h ON h.bot_id=b.id AND h.is_default WHERE b.slug='helper') b`, old.ID, f.clock.Now())
	f.refusesRequest(turn, open("keeper"), 409, "--carrier helper")
	f.settlesRequest(turn, open("helper"), false)
	f.settlesRequest(turn, open("helper"), true)
	f.refusesRequest(turn, open("keeper"), 409, "is open")
	f.refusesRequest(turn, RequestDecision{ID: old.ID, Op: "done", Why: "Not the carrier"}, 404, "not found")
}

func TestRequestTwoBotsSettleAtOnce(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	f.onBot("keeper", "Keeper")
	one := f.reader()
	f.clock.Add(time.Second)
	m, _ := f.startChat("keeper", "Read the old notes too", "agent-k")
	two := m.TurnID
	for range 8 {
		old := f.oldRequest("chief", "Fix the gate")
		f.clock.Add(time.Second)
		won := make(chan string, 2)
		try := func(turn string, in RequestDecision) func() error {
			return func() error {
				switch _, err := f.settle(turn, in); {
				case err == nil:
					won <- in.Carrier
				case Status(err) != 409:
					return err
				}
				return nil
			}
		}
		atOnce(t, try(one, RequestDecision{ID: old.ID, Op: "open", Carrier: "chief", Why: "It sticks"}),
			try(two, RequestDecision{ID: old.ID, Op: "open", Carrier: "keeper", Why: "It still sticks"}),
			func() error { return f.e.reconcileRequest(f.ctx, old.ID) })
		if len(won) != 1 {
			t.Fatalf("%d decisions took effect", len(won))
		}
		f.wantCarried("the winner's decision was lost", old.ID, <-won)
	}

	// A row in another's hands is a conflict to try again, never a wait.
	old := f.oldRequest("chief", "Paint the gate")
	writer := f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, old.ID)
	f.refusesRequest(one, RequestDecision{ID: old.ID, Op: "open", Carrier: "keeper", Why: "x"}, 409, "try again")
	if err := writer.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	// Nor does an archive that holds the carrier make it wait.
	writer = f.requestWriter()
	f.requestSQL(writer, `SELECT 1 FROM bots WHERE slug='keeper' FOR UPDATE`)
	f.settlesRequest(one, RequestDecision{ID: old.ID, Op: "open", Carrier: "keeper", Why: "x"}, false)
}

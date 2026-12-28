package bot

import (
	"testing"

	"github.com/jackc/pgx/v5"
)

func (f *engineFixture) requestState(id int64, want string) {
	f.t.Helper()
	if got := f.count1(`SELECT state || coalesce('/' || ended_by_kind, '') FROM bot_requests WHERE asked_message_id=$1`, id); got != want {
		f.t.Errorf("message %d: got %s, want %s", id, got, want)
	}
}

func TestRequestCreatedByTheMessageTransaction(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m := f.post("chief", "Which trail?")
	f.requestState(m.ID, "open")
	// An old writer does not mention the request. Neither row may survive rollback.
	tx, err := f.s.DB.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	var id int64
	if err = tx.QueryRow(f.ctx, `INSERT INTO bot_messages(account_id,bot_id,thread_id,role,origin_class,author,body)
 SELECT account_id,bot_id,thread_id,role,origin_class,author,'Another question' FROM bot_messages WHERE id=$1 RETURNING id`, m.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	var state string
	if err = tx.QueryRow(f.ctx, `SELECT state FROM bot_requests WHERE asked_message_id=$1`, id).Scan(&state); err != nil || state != "open" {
		t.Fatalf("inside transaction: %s %v", state, err)
	}
	if err = tx.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err = f.s.DB.QueryRow(f.ctx, `SELECT state FROM bot_requests WHERE asked_message_id=$1`, id).Scan(&state); err != pgx.ErrNoRows {
		t.Fatalf("after rollback: %v", err)
	}
}

func TestRequestMovesWithTheQuestionAndReturns(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	turn := f.hand(DelegateOptions{})
	carrier := func(want string) {
		t.Helper()
		if got := f.count1(`SELECT string_agg(carrier_bot_id::text,',') FROM bot_requests`); got != want {
			t.Fatalf("carriers = %s, want %s", got, want)
		}
	}
	carrier(f.scout.ID)
	f.requestState(f.asked.ID, "open")
	f.does(turn, "agent-b", "Platform four.")
	carrier(f.chief.ID)
	f.requestState(f.asked.ID, "open")
	f.does(f.heard(), "agent-a-bg", "The ferry leaves from platform four.")
	f.pass()
	f.requestState(f.asked.ID, "done/answer")
}

func TestRequestDropByCarrierWithoutAnotherReply(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	turn := f.hand(DelegateOptions{})
	f.pass()
	f.run(turn, "agent-b")
	before := f.toldAlerts()
	if err := f.s.DecideRequest(f.ctx, f.ann, "host-1", turn, f.asked.ID, "drop", "Ferry service ended"); err != nil {
		t.Fatal(err)
	}
	f.says(turn, "")
	f.pass()
	f.requestState(f.asked.ID, "dropped/bot")
	if got := f.count1(`SELECT why FROM bot_unseen_request_drops WHERE bot_id=$1 AND carrier_bot_id=$2`, f.chief.ID, f.scout.ID); got != "Ferry service ended" {
		t.Fatal(got)
	}
	if f.count(`SELECT count(*) FROM bot_open_requests`) != 0 {
		t.Fatal("a drop is not open work")
	}
	if got := f.toldAlerts(); got != before {
		t.Fatalf("drop sent an alert: %q", got)
	}
}

func TestRequestArchiveWithLiveCarrier(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.hand(DelegateOptions{})
	if err := f.s.Delete(f.ctx, f.ann, owner, "chief"); err != nil {
		t.Fatal(err)
	}
	f.requestState(f.asked.ID, "open")
	f.pass()
	if f.count(`SELECT count(*) FROM bot_open_requests WHERE asked_message_id=$1
 AND carrier_bot_id=$2 AND waiting_on='turn'`, f.asked.ID, f.scout.ID) != 1 {
		t.Fatal("archiving the origin lost the live carrier")
	}
	if f.count(`SELECT count(*) FROM bot_unseen_request_drops`) != 0 {
		t.Fatal("handed-on work was reported as dropped")
	}
	if err := f.s.DismissRequest(f.ctx, f.ann, f.chief.ID, f.asked.ID); err != nil {
		t.Fatal(err)
	}
	f.requestState(f.asked.ID, "dropped/owner")
}

func TestRequestArchiveOfCarrier(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.hand(DelegateOptions{})
	if err := f.s.Delete(f.ctx, f.ann, owner, "scout"); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.requestState(f.asked.ID, "open")
	if got := f.count1(`SELECT carrier_bot_id::text FROM bot_requests WHERE asked_message_id=$1`, f.asked.ID); got != f.chief.ID {
		t.Fatalf("archived carrier: %s", got)
	}
}

// A hand-on holds the target bot before it needs the request. A carrier
// update with a foreign key would now wait on that same bot for KEY SHARE.
func TestRequestCarrierUpdateDoesNotLockTheBot(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	m := f.post("chief", "Which platform?")
	begin := func() pgx.Tx {
		t.Helper()
		tx, err := f.s.DB.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(f.ctx) })
		return tx
	}
	writer, pass := begin(), begin()
	if _, err := writer.Exec(f.ctx, `SELECT id FROM bots WHERE id=$1 FOR UPDATE`, f.scout.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pass.Exec(f.ctx, `SET LOCAL lock_timeout='1s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pass.Exec(f.ctx, `SELECT asked_message_id FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE`, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pass.Exec(f.ctx, `UPDATE bot_requests SET carrier_bot_id=$1 WHERE asked_message_id=$2`, f.scout.ID, m.ID); err != nil {
		t.Fatalf("carrier update waited for writer: %v", err)
	}
	if err := pass.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	var carrier string
	if err := writer.QueryRow(f.ctx, `SELECT carrier_bot_id::text FROM bot_requests WHERE asked_message_id=$1 FOR UPDATE NOWAIT`, m.ID).Scan(&carrier); err != nil || carrier != f.scout.ID {
		t.Fatalf("post cannot take request: %s %v", carrier, err)
	}
}

func TestRequestGoalHasOneOriginal(t *testing.T) {
	t.Parallel()
	f := chief(t, true)
	m := f.post("chief", "/goal Locate the map")
	if n := f.count(`SELECT count(*) FROM bot_requests`); n != 1 {
		t.Fatalf("slash goal made %d requests", n)
	}
	f.requestState(m.ID, "open")
	g, err := f.s.CreateGoal(f.ctx, f.ann, owner, "chief", CreateGoalInput{Objective: "Read the map"})
	if err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_goals g JOIN bot_requests r ON r.asked_message_id=g.asked_message_id WHERE g.id=$1`, g.ID); n != 1 {
		t.Fatal("direct goal lost its opening request")
	}
}

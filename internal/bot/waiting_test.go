package bot

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// waitingFixture is chief answering a first message, with two more of the owner's that wait: they came
// when its agent took none.
func waitingFixture(t *testing.T) (f *engineFixture, running, first, second Message) {
	t.Helper()
	f = newEngineFixture(t)
	f.bot(f.ann, "chief")
	running, _ = f.startChat("chief", "Ping", "agent-1")
	f.agent("agent-1", "idle", 0, "")
	post := func(text string) Message {
		m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", text)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first, second = post("Water the ferns"), post("Order the seeds")
	if first.TurnID == running.TurnID || first.TurnID != second.TurnID {
		t.Fatalf("they do not wait together: %s, %s, %s", running.TurnID, first.TurnID, second.TurnID)
	}
	f.agent("agent-1", "running", 0, "")
	return f, running, first, second
}

func waitingReason(t *testing.T, err error) string {
	t.Helper()
	var w *WaitingError
	if !errors.As(err, &w) || Status(err) != 409 {
		t.Fatalf("err = %v, want a refusal (409)", err)
	}
	return w.Reason
}

func (f *engineFixture) text(sql string, args ...any) string {
	f.t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(f.ctx, sql, args...).Scan(&s); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func TestAWaitingMessageIsEditedAndRemoved(t *testing.T) {
	t.Parallel()
	f, _, first, second := waitingFixture(t)
	if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "chief", first.ID, "Water the ferns", "Water the mosses"); err != nil {
		t.Fatal(err)
	}
	// the same again, as after a lost answer, is done; from words it no longer has, it is refused with what it says now
	if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "chief", first.ID, "Water the ferns", "Water the mosses"); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.EditWaiting(f.ctx, f.ann, owner, "chief", first.ID, "Water the ferns", "Water the cacti")
	if r := waitingReason(t, err); r != WaitingChanged {
		t.Fatalf("reason %s", r)
	}
	var w *WaitingError
	if errors.As(err, &w); w.Current.Body != "Water the mosses" {
		t.Fatalf("current = %+v", w.Current)
	}
	for name, text := range map[string]string{"empty": "  ", "a command": "/goal Tidy up", "a file": "See [attachment:7d1f0a52-93c4-4e0b-8a77-0f6f0c6f7f11]"} {
		if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "chief", first.ID, "Water the mosses", text); Status(err) != 400 {
			t.Errorf("%s: %v", name, err)
		}
	}

	// one goes, the other keeps the turn; then none is left, and the turn goes with it
	if err := f.s.RemoveWaiting(f.ctx, f.ann, owner, "chief", first.ID); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND status = 'queued' AND trigger_message_id = $2 AND asked_message_id = $2 AND from_owner`, second.TurnID, second.ID); n != 1 {
		t.Fatal("the turn is not the second message's")
	}
	if err := f.s.RemoveWaiting(f.ctx, f.ann, owner, "chief", first.ID); Status(err) != 404 {
		t.Fatalf("removed twice: %v", err)
	}
	if err := f.s.RemoveWaiting(f.ctx, f.ann, owner, "chief", second.ID); err != nil {
		t.Fatal(err)
	}
	if by := f.text(`SELECT status || ' ' || canceled_by FROM bot_turns WHERE id = $1`, second.TurnID); by != "canceled "+waitingRemovedBy {
		t.Fatalf("its turn is %s", by)
	}
	if n := f.count(`SELECT count(*) FROM audit_events WHERE object_type = 'bot_message' AND summary::text LIKE '%Water%'`); n != 0 {
		t.Fatal("the audit log has the message's words")
	}
}

// A message removed on one device does not come back when another, which never heard that it was posted, sends
// it again; and one edited is not posted twice.
func TestAMessageSentAgainAfterItWasChanged(t *testing.T) {
	t.Parallel()
	f, _, _, _ := waitingFixture(t)
	send := func(id, text string) (Message, bool, error) {
		return f.s.Post(f.ctx, f.ann, owner, "chief", NewMessage{Text: text, ClientID: id})
	}
	f.agent("agent-1", "idle", 0, "")
	edited, _, err := send("c-1", "Paint the shed")
	if err != nil {
		t.Fatal(err)
	}
	removed, _, err := send("c-2", "Paint the gate")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "chief", edited.ID, edited.Body, "Paint the shed green"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.RemoveWaiting(f.ctx, f.ann, owner, "chief", removed.ID); err != nil {
		t.Fatal(err)
	}
	if again, created, err := send("c-1", "Paint the shed"); err != nil || created || again.ID != edited.ID || again.Body != "Paint the shed green" {
		t.Errorf("the edited one again = %+v %v %v", again, created, err)
	}
	if _, _, err := send("c-2", "Paint the gate"); Status(err) != 409 {
		t.Errorf("the removed one again: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE body LIKE 'Paint%'`); n != 1 {
		t.Errorf("%d messages", n)
	}
}

func TestAWaitingMessageIsSentNow(t *testing.T) {
	t.Parallel()
	f, running, first, second := waitingFixture(t)
	m, err := f.s.SendWaitingNow(f.ctx, f.ann, owner, "chief", second.ID)
	if err != nil || m.TurnID != running.TurnID {
		t.Fatalf("sent now = %+v %v", m, err)
	}
	sends := f.commands(hostclient.SendMessageKind)
	var args hostclient.AgentArgs
	if len(sends) != 1 || json.Unmarshal(sends[0].Args, &args) != nil || args.AgentID != "agent-1" || args.Behavior != hostclient.Steer || !strings.Contains(args.Text, "Order the seeds") {
		t.Fatalf("sends = %+v", sends)
	}
	// twice, as from two devices, and any change now: the bot has it
	_, err = f.s.SendWaitingNow(f.ctx, f.ann, owner, "chief", second.ID)
	if r := waitingReason(t, err); r != WaitingTaken {
		t.Errorf("reason %s", r)
	}
	if r := waitingReason(t, f.s.RemoveWaiting(f.ctx, f.ann, owner, "chief", second.ID)); r != WaitingTaken {
		t.Errorf("reason %s", r)
	}
	// not delivered, it waits again with the other
	f.finish(sends[0].ID, hostclient.CommandFailed, nil, "gone")
	if turn := f.text(`SELECT turn_id::text FROM bot_messages WHERE id = $1`, second.ID); turn != first.TurnID {
		t.Errorf("undelivered, it is on turn %s, want %s", turn, first.TurnID)
	}
	// the last one leaves no turn to start for nothing
	for _, id := range []int64{first.ID, second.ID} {
		if _, err := f.s.SendWaitingNow(f.ctx, f.ann, owner, "chief", id); err != nil {
			t.Fatal(err)
		}
	}
	if by := f.text(`SELECT status || ' ' || canceled_by FROM bot_turns WHERE id = $1`, first.TurnID); by != "canceled "+waitingMovedBy {
		t.Errorf("the turn they left is %s", by)
	}
}

// When the reply under way takes nothing more, the message goes on waiting and the owner is told why.
func TestSendNowSaysWhyNot(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ sql, want string }{
		"container": {`UPDATE bot_turns SET runtime = 'container', idle_since = now() WHERE id = $1`, "at this moment"},
		"replied":   {`UPDATE bot_turns SET replied = true WHERE id = $1`, "finishing up"},
		"starting":  {`UPDATE bot_turns SET status = 'starting' WHERE id = $1`, "getting started"},
		"ended":     {`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1`, "between replies"},
		"idle":      {`UPDATE agents SET status = 'idle' WHERE id = 'agent-1' AND $1 <> ''`, "at this moment"},
		"file":      {`UPDATE bot_messages SET body = 'See [attachment:7d1f0a52-93c4-4e0b-8a77-0f6f0c6f7f11]' WHERE body = 'Water the ferns' AND $1 <> ''`, "files"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, running, first, _ := waitingFixture(t)
			f.exec(c.sql, running.TurnID)
			_, err := f.s.SendWaitingNow(f.ctx, f.ann, owner, "chief", first.ID)
			if r := waitingReason(t, err); r != WaitingNotNow || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: %v", r, err)
			}
			if turn := f.text(`SELECT turn_id::text FROM bot_messages WHERE id = $1`, first.ID); turn != first.TurnID {
				t.Errorf("it left its turn")
			}
		})
	}
}

// The turn starts while the owner changes the message: whichever is first, the bot gets one version, the one
// that stays.
func TestAChangeRacesTheTurnsStart(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(f *engineFixture, m Message) error{
		"edit": func(f *engineFixture, m Message) error {
			_, err := f.s.EditWaiting(f.ctx, f.ann, owner, "chief", m.ID, m.Body, "Water the mosses")
			return err
		},
		"remove": func(f *engineFixture, m Message) error { return f.s.RemoveWaiting(f.ctx, f.ann, owner, "chief", m.ID) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.bot(f.ann, "chief")
			for range 6 {
				f.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = now(), collected_at = now(), settled_at = now(), host = 'host-1' WHERE status IN ('starting', 'running')`)
				m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Water the ferns")
				if err != nil {
					t.Fatal(err)
				}
				var wg sync.WaitGroup
				var changed, started error
				wg.Go(func() { started = f.e.startTurn(f.ctx, f.ann, m.TurnID) })
				wg.Go(func() { changed = change(f, m) })
				wg.Wait()
				if started != nil {
					t.Fatal(started)
				}
				prompt := "" // what the bot was told, "" when its turn did not start
				for _, c := range f.commands(hostclient.BotTurnStartKind) {
					if a := startArgs(t, c); a.TurnID == m.TurnID {
						prompt = a.Prompt
					}
				}
				if changed != nil && waitingReason(t, changed) != WaitingTaken {
					t.Fatal(changed)
				}
				switch {
				case changed != nil && !strings.Contains(prompt, "Water the ferns"):
					t.Fatal("refused, but the bot does not have the message as it was")
				case changed == nil && name == "remove" && prompt != "":
					t.Fatal("removed, and a turn started for it")
				case changed == nil && name == "edit" && !strings.Contains(prompt, "Water the mosses"):
					t.Fatal("edited, and the bot has the old words")
				}
				f.exec(`UPDATE bot_messages SET body = 'Before' WHERE body LIKE 'Water%'`)
			}
		})
	}
}

func TestOnlyTheOwnerChangesAWaitingMessage(t *testing.T) {
	t.Parallel()
	f, running, first, _ := waitingFixture(t)
	change := map[string]func(account int64, a Actor, id int64) error{
		"edit": func(account int64, a Actor, id int64) error {
			_, err := f.s.EditWaiting(f.ctx, account, a, "chief", id, first.Body, "x")
			return err
		},
		"remove": func(account int64, a Actor, id int64) error { return f.s.RemoveWaiting(f.ctx, account, a, "chief", id) },
		"send now": func(account int64, a Actor, id int64) error {
			_, err := f.s.SendWaitingNow(f.ctx, account, a, "chief", id)
			return err
		},
	}
	for name, fn := range change {
		if err := fn(f.bob, Owner("bob"), first.ID); Status(err) != 404 {
			t.Errorf("%s by another account: %v", name, err)
		}
		if err := fn(f.ann, Token("t", "agent"), first.ID); Status(err) != 403 {
			t.Errorf("%s with a token: %v", name, err)
		}
		if r := waitingReason(t, fn(f.ann, owner, running.ID)); r != WaitingTaken {
			t.Errorf("%s of the running one: %s", name, r)
		}
	}
}

// What the owner says in the main chat is told to the bot's work beside it while it waits for its own turn. Then it
// cannot be taken back quietly: those turns may act on it. New words reach them, as any do.
func TestAWaitingMessageThatBackgroundWorkHasHeard(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.onBot("helper", "Helper")
	first := f.post1("helper", owner, NewMessage{Text: "Hello"})
	f.pass()
	f.run(first.TurnID, "agent-main")
	f.agent("agent-main", "idle", 0, "") // takes no follow-up now
	bg := f.post1("helper", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "Order the flowers"}).TurnID
	f.pass()
	f.run(bg, "agent-bg")
	m := f.post1("helper", owner, NewMessage{Text: "Cancel the flowers"})
	if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "helper", m.ID, m.Body, "Cancel all the flowers"); err != nil {
		t.Fatalf("before anyone heard it: %v", err)
	}
	f.pass()
	told := f.commands(hostclient.SendMessageKind)
	if len(told) != 1 || !strings.Contains(string(told[0].Args), "Cancel all the flowers") {
		t.Fatalf("the background was told %+v", told)
	}
	refused := func(when string) {
		t.Helper()
		_, err := f.s.EditWaiting(f.ctx, f.ann, owner, "helper", m.ID, "Cancel all the flowers", "Keep the flowers")
		if r := waitingReason(t, err); r != "heard" {
			t.Errorf("%s: edit: %s", when, r)
		}
		if r := waitingReason(t, f.s.RemoveWaiting(f.ctx, f.ann, owner, "helper", m.ID)); r != "heard" {
			t.Errorf("%s: remove: %s", when, r)
		}
		if body := f.text(`SELECT body FROM bot_messages WHERE id = $1`, m.ID); body != "Cancel all the flowers" {
			t.Errorf("%s: it says %q", when, body)
		}
	}
	refused("on its way there")
	// not delivered, nobody has heard it
	f.finish(told[0].ID, hostclient.CommandFailed, nil, "gone")
	if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "helper", m.ID, "Cancel all the flowers", "Cancel all the flowers"); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bot_messages SET body = 'Cancel all the flowers ' WHERE id = $1`, m.ID)
	if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "helper", m.ID, "Cancel all the flowers ", "Cancel all the flowers"); err != nil {
		t.Fatalf("undelivered: %v", err)
	}
	f.pass()
	told = f.commands(hostclient.SendMessageKind)
	if len(told) != 2 {
		t.Fatalf("%d notes", len(told))
	}
	for _, c := range told {
		f.finish(c.ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	}
	refused("delivered")
	f.end(bg, nil)
	refused("that work done")

	// sent now, the reply gets the words the background has, and says nothing twice to it
	f.agent("agent-main", "running", 0, "")
	if sent, err := f.s.SendWaitingNow(f.ctx, f.ann, owner, "helper", m.ID); err != nil || sent.TurnID != first.TurnID || sent.Body != "Cancel all the flowers" {
		t.Errorf("send now = %+v %v", sent, err)
	}
}

// A reply has its turn's lock, and then needs its bot's (its message names the bot). So telling background work, and
// changing or sending now a message that waits, which have the bot's, do not wait for a turn at work: the two would
// wait for each other. The turn that is busy is told in the next pass.
func TestAReplyMeetsWhatLocksItsBot(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		turn func(main, bg string) string // the one that replies
		meet func(f *engineFixture, main, waits Message) error
	}{
		"the background is told": {func(_, bg string) string { return bg }, func(f *engineFixture, _, _ Message) error { return f.e.tellRunning(f.ctx) }},
		"its message is removed": {func(main, _ string) string { return main }, func(f *engineFixture, main, _ Message) error {
			if err := f.s.RemoveWaiting(f.ctx, f.ann, owner, "helper", main.ID); Status(err) != 409 {
				return fmt.Errorf("removed from under its reply: %w", err)
			}
			return nil
		}},
		"another is sent now": {func(main, _ string) string { return main }, func(f *engineFixture, _, waits Message) error {
			f.agent("agent-main", "running", 0, "")
			if _, err := f.s.SendWaitingNow(f.ctx, f.ann, owner, "helper", waits.ID); Status(err) != 409 || !strings.Contains(err.Error(), "Try again") {
				return fmt.Errorf("sent into a reply being posted: %w", err)
			}
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.onBot("helper", "Helper")
			first := f.post1("helper", owner, NewMessage{Text: "Hello"})
			f.pass()
			f.run(first.TurnID, "agent-main")
			f.agent("agent-main", "idle", 0, "") // takes no follow-up now
			bg := f.post1("helper", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "Order the flowers"}).TurnID
			f.pass()
			f.run(bg, "agent-bg")
			m := f.post1("helper", owner, NewMessage{Text: "Cancel the flowers"})
			met := make(chan error, 1)
			err := pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error {
				turn, err := lockTurn(f.ctx, tx, f.ann, c.turn(first.TurnID, bg))
				if err != nil {
					return err
				}
				go func() { met <- c.meet(f, first, m) }()
				for len(met) == 0 && f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
					time.Sleep(time.Millisecond) // until it is through, or waits
				}
				_, err = postReplyTx(f.ctx, tx, turn, "One moment.", true, f.s.now()) // an ack: the turn works on
				return err
			})
			if other := <-met; err != nil || other != nil {
				t.Fatalf("reply: %v; the other: %v", err, other)
			}
			if name != "the background is told" {
				return
			}
			// nobody has heard the owner yet, so an edit holds, and the next pass tells the new words
			if n := len(f.commands(hostclient.SendMessageKind)); n != 0 {
				t.Fatalf("%d notes to a busy turn", n)
			}
			if _, err := f.s.EditWaiting(f.ctx, f.ann, owner, "helper", m.ID, m.Body, "Keep the flowers"); err != nil {
				t.Fatal(err)
			}
			if _, soon := f.e.nextWake(); !soon {
				t.Error("no pass is due soon")
			}
			f.pass()
			told := f.commands(hostclient.SendMessageKind)
			if len(told) != 1 || !strings.Contains(string(told[0].Args), "Keep the flowers") || strings.Contains(string(told[0].Args), "Cancel the flowers") {
				t.Fatalf("the next pass told %+v", told)
			}
			_, err = f.s.EditWaiting(f.ctx, f.ann, owner, "helper", m.ID, "Keep the flowers", "Sell the flowers")
			if r := waitingReason(t, err); r != WaitingHeard {
				t.Errorf("told, and then: %s", r)
			}
		})
	}
}

// A message whose delivery into a reply failed is queued again (Engine.steered): that has the message's lock, and then
// needs the bot. A change to the message, from a page that is behind, has the bot's, and does not wait for the message.
func TestAFailedDeliveryMeetsAChange(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.bot(f.ann, "chief")
	running, _ := f.startChat("chief", "Ping", "agent-1")
	f.agent("agent-1", "running", 0, "")
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "Water the ferns")
	if err != nil || m.TurnID != running.TurnID {
		t.Fatalf("it was not sent into the reply: %+v %v", m, err)
	}
	met := make(chan error, 1)
	err = pgx.BeginFunc(f.ctx, f.s.DB, func(tx pgx.Tx) error { // the steps of Engine.steered
		if _, err := tx.Exec(f.ctx, `SELECT 1 FROM bot_messages WHERE id = $1 AND steered_at IS NULL FOR UPDATE`, m.ID); err != nil {
			return err
		}
		go func() { met <- f.s.RemoveWaiting(f.ctx, f.ann, owner, "chief", m.ID) }()
		for len(met) == 0 && f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0 {
			time.Sleep(time.Millisecond) // until it is through, or waits
		}
		turn, err := queueMessageTurn(f.ctx, tx, f.ann, m.BotID, m.ThreadID, m.ID, m.Author, nil, false, false, f.s.now())
		if err != nil {
			return err
		}
		_, err = tx.Exec(f.ctx, `UPDATE bot_messages SET turn_id = $2, steer_command_id = NULL WHERE id = $1`, m.ID, turn)
		return err
	})
	if other := <-met; err != nil || waitingReason(t, other) != WaitingTaken {
		t.Fatalf("queued again: %v; removed: %v", err, other)
	}
	if err := f.s.RemoveWaiting(f.ctx, f.ann, owner, "chief", m.ID); err != nil {
		t.Errorf("once it waits again: %v", err)
	}
}

// Only a busy turn is said to be worth another try: what its computer's queue refuses, it refuses again.
func TestSendNowThatIsRefusedIsNotSaidToBeBusy(t *testing.T) {
	t.Parallel()
	f, _, first, _ := waitingFixture(t)
	f.exec(`ALTER TABLE commands ADD CONSTRAINT test_refuses CHECK (kind <> 'send_message') NOT VALID`)
	_, err := f.s.SendWaitingNow(f.ctx, f.ann, owner, "chief", first.ID)
	if r := waitingReason(t, err); r != WaitingNotNow || strings.Contains(err.Error(), "Try again") || !strings.Contains(err.Error(), "goes next") {
		t.Errorf("%s: %v", r, err)
	}
}

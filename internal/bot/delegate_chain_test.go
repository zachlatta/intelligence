package bot

import (
	"fmt"
	"testing"
	"time"
)

// hears ends the wait for what comes back to b's background: the turn that has it, at work on agent.
func (f *engineFixture) hears(b Bot, agent string) string {
	f.t.Helper()
	id := f.queued(b.BackgroundThreadID)
	if _, _, ok := f.started(id); !ok {
		f.pass()
	}
	f.run(id, agent)
	return id
}

// The owner asks A, A asks B, and with B's answer A asks C, from the turn that heard it. C's answer
// comes back to A too, and the owner gets one post of it all, though A said a word in between.
func TestAnAnswerIsNoRequestSoTheNextStepCanBeHandedOn(t *testing.T) {
	t.Parallel()
	for _, between := range []string{"", "The boathouse is free. Moss is asked for the price."} {
		t.Run("between "+between, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			a, b, c := f.onBot("chief", "Chief"), f.onBot("scout", "Scout"), f.onBot("moss", "Moss")
			f.primary(a)
			asked := f.post1("chief", owner, NewMessage{Text: "What would the boathouse cost on Friday?"})
			f.pass()
			f.run(asked.TurnID, "agent-a")
			toB, err := f.s.Delegate(f.ctx, f.ann, "host-1", asked.TurnID, "scout", "Is the boathouse free on Friday?")
			if err != nil {
				t.Fatal(err)
			}
			f.says(asked.TurnID, "Scout is looking.")
			f.does(toB.TurnID, "agent-b", "It is free.")

			heard := f.hears(a, "agent-a-bg")
			toC, err := f.s.Delegate(f.ctx, f.ann, "host-1", heard, "moss", "What does the boathouse cost for a day?")
			if err != nil {
				t.Fatalf("A cannot take the next step with the answer to its own request: %v", err)
			}
			if n := f.count(`SELECT count(*) FROM bot_messages WHERE id = $1 AND bot_id = $2 AND asked_message_id = $3`, toC.ID, c.ID, asked.ID); n != 1 {
				t.Error("the next request does not carry what the owner asked for")
			}
			f.says(heard, between)
			f.does(toC.TurnID, "agent-c", "120 a day.")
			f.says(f.hears(a, "agent-a-bg"), "Free on Friday, for 120.")
			for range 3 {
				f.clock.Add(time.Minute)
				f.pass()
			}
			f.wantChat("A's main chat", a.DefaultThreadID, "user owner: What would the boathouse cost on Friday?", "bot bot: Scout is looking.", "bot bot: **Free on Friday, for 120.**")
			if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE asked_message_id = $1`, asked.ID); n != 1 {
				t.Errorf("the owner got %d posts, want one", n)
			}
			for _, x := range []Bot{b, c} {
				f.wantChat(x.Name+"'s main chat", x.DefaultThreadID)
			}
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('queued', 'starting', 'running')`); n != 0 {
				t.Errorf("%d turns go on", n)
			}
		})
	}
}

// What the owner should know before the outcome A tells them itself, as it asks C. C's answer then changes
// nothing for them, so A keeps quiet: one post in all. The prompt of the turn that hears an answer says how.
func TestTheOwnerIsToldOnceBetweenTwoSteps(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a, c := f.onBot("chief", "Chief"), f.onBot("moss", "Moss")
	f.onBot("scout", "Scout")
	f.primary(a)
	asked := f.post1("chief", owner, NewMessage{Text: "Is the boathouse free on Friday?"})
	f.pass()
	f.run(asked.TurnID, "agent-a")
	toB, err := f.s.Delegate(f.ctx, f.ann, "host-1", asked.TurnID, "scout", "Is the boathouse free on Friday?")
	if err != nil {
		t.Fatal(err)
	}
	f.says(asked.TurnID, "Scout is looking.")
	f.does(toB.TurnID, "agent-b", "It is free.")

	heard := f.hears(a, "agent-a-bg")
	has(t, "the prompt with an answer", f.promptOf(heard), "the owner is told nothing until then: what you say here is not posted",
		"`intelligence bot notify --reason asked`, in a sentence or two", "another post only if it changes something for them")
	if n := f.notify(heard, Notice{Title: "The boathouse is free", Body: "Moss will hold it for Friday.", Reason: ReasonAsked}); n.Post != PostPosted {
		t.Fatalf("A's word to the owner = %+v", n)
	}
	toC, err := f.s.Delegate(f.ctx, f.ann, "host-1", heard, "moss", "Hold the boathouse for Friday.")
	if err != nil {
		t.Fatalf("A told the owner, and cannot take the next step: %v", err)
	}
	f.says(heard, "Told them, and Moss is asked.")
	f.does(toC.TurnID, "agent-c", "It is held.")
	f.says(f.hears(a, "agent-a-bg"), "")
	for range 3 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	f.wantChat("A's main chat", a.DefaultThreadID, "user owner: Is the boathouse free on Friday?", "bot bot: Scout is looking.",
		"bot bot: **The boathouse is free**\n\nMoss will hold it for Friday.")
	f.wantChat("C's main chat", c.DefaultThreadID)
	if n := f.count(`SELECT count(*) FROM bot_owner_posts`); n != 1 {
		t.Errorf("the owner got %d posts, want one", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status IN ('queued', 'starting', 'running')`); n != 0 {
		t.Errorf("%d turns go on", n)
	}
}

// A and B that answer each other stop: a chain has five requests, whoever began it, and the sixth is
// refused in words that say what to do instead. A turn begun by something else begins a chain anew.
func TestAChainOfRequestsAndAnswersStops(t *testing.T) {
	t.Parallel()
	for _, byOwner := range []bool{true, false} {
		t.Run(fmt.Sprintf("begun by the owner %v", byOwner), func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			a := f.onBot("chief", "Chief")
			f.onBot("scout", "Scout")
			f.primary(a)
			begin := func() string {
				if byOwner {
					id := f.post1("chief", owner, NewMessage{Text: "Settle it with Scout"}).TurnID
					f.pass()
					f.run(id, "agent-a")
					return id
				}
				id := f.post1("chief", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "Settle it with Scout"}).TurnID
				f.pass()
				f.run(id, "agent-a-bg")
				return id
			}
			turn := begin()
			for i := range 5 {
				m, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn, "scout", fmt.Sprintf("And now? (%d)", i+1))
				if err != nil {
					t.Fatalf("request %d of the chain: %v", i+1, err)
				}
				f.says(turn, "Asked.")
				f.does(m.TurnID, "agent-b", "Your turn.")
				turn = f.hears(a, "agent-a-bg")
			}
			for _, opts := range []DelegateOptions{{}, {AsGoal: true}, {NoAnswer: true}} {
				_, err := f.s.DelegateWithOptions(f.ctx, f.ann, "host-1", turn, "scout", "And now? (6)", opts)
				wantStatus(t, err, 403)
				has(t, "the refusal", err.Error(), "5 requests", "tell the owner", "stop")
			}
			if n := f.count(`SELECT count(*) FROM bot_messages m JOIN bots b ON b.id = m.bot_id WHERE b.slug = 'scout' AND m.role = 'user'`); n != 5 {
				t.Errorf("Scout was asked %d times", n)
			}
			f.says(turn, "We go round in circles.")
			if _, err := f.s.Delegate(f.ctx, f.ann, "host-1", begin(), "scout", "Something else"); err != nil {
				t.Errorf("a new chain: %v", err)
			}
		})
	}
}

// A turn that failed and is tried again is one step of its chain, not a new one, and an answer that joins
// the second try does not count itself.
func TestATurnTriedAgainIsOneStepOfItsChain(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a, b := f.onBot("chief", "Chief"), f.onBot("scout", "Scout")
	f.primary(a)
	turn := func(b Bot, retry string) string {
		var id string
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, host, retry_of_turn_id, created_at)
			VALUES ($1, $2, $3, $3, 'message', 'running', 'host-1', nullif($4, '')::uuid, now()) RETURNING id::text`, f.ann, b.ID, b.BackgroundThreadID, retry).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	message := func(to Bot, from, in string, answers int64) int64 {
		var id int64
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, from_turn_id, turn_id, answer_to_message_id)
			VALUES ($1, $2, $3, 'user', 'bot', 'x', 'x', now(), $4, $5, nullif($6, 0)) RETURNING id`, f.ann, to.ID, to.BackgroundThreadID, from, in, answers).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	over := func(ids ...string) {
		f.exec(`UPDATE bot_turns SET status = 'failed', finished_at = now() WHERE id = ANY($1::uuid[])`, ids)
	}

	first := turn(a, "")
	over(first)
	again := turn(a, first) // it has the answer to what the first try asked
	over(again)
	theirs := turn(b, "")
	over(theirs)
	message(a, theirs, again, message(b, first, theirs, 0))
	last := again
	for range 3 { // three more requests, the asking turn failing each time once it had asked
		q := message(b, last, theirs, 0)
		failed := turn(a, "")
		over(failed)
		last = turn(a, failed) // the messages went to its second try
		over(last)
		message(a, theirs, last, q)
		last = failed
	}
	var now string
	if err := f.d.Owner.QueryRow(f.ctx, `UPDATE bot_turns SET status = 'running', finished_at = NULL WHERE retry_of_turn_id = $1 RETURNING id::text`, last).Scan(&now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Delegate(f.ctx, f.ann, "host-1", now, "scout", "The fifth"); err != nil {
		t.Fatalf("after four requests: %v", err)
	}
	q := message(b, now, theirs, 0)
	over(now)
	next := turn(a, "")
	message(a, theirs, next, q)
	_, err := f.s.Delegate(f.ctx, f.ann, "host-1", next, "scout", "The sixth")
	wantStatus(t, err, 403)
}

// A bot that another asked still cannot hand that on, not even with an answer to a request of its own in
// the same turn, nor may one with an answer that is not to a request of its own.
func TestWhatAnotherBotAskedIsNotHandedOn(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	a, b := f.onBot("chief", "Chief"), f.onBot("scout", "Scout")
	f.onBot("moss", "Moss")
	f.primary(a)
	refused := func(what, turn string) {
		t.Helper()
		_, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn, "moss", "You do it")
		wantStatus(t, err, 403)
		has(t, what, err.Error(), "delegation depth limit reached")
	}
	first := f.post1("chief", owner, NewMessage{Text: "Ask Scout"}).TurnID
	f.pass()
	f.run(first, "agent-a")
	m, err := f.s.Delegate(f.ctx, f.ann, "host-1", first, "scout", "Look at the roof")
	if err != nil {
		t.Fatal(err)
	}
	f.says(first, "Asked.")
	f.pass()
	f.run(m.TurnID, "agent-b")
	f.exec(`UPDATE bots SET is_primary = false`)
	f.primary(b)
	refused("asked by another", m.TurnID)
	f.exec(`UPDATE bots SET is_primary = false`)
	f.primary(a)
	f.says(m.TurnID, "Three tiles are loose.")
	heard := f.hears(a, "agent-a-bg")
	f.exec(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at, turn_id, from_turn_id)
		VALUES ($1, $2, $3, 'user', 'bot', 'bot:scout', 'And would you look at the gutter?', now(), $4, $5)`, f.ann, a.ID, a.BackgroundThreadID, heard, m.TurnID)
	refused("with a request beside the answer", heard)
	f.exec(`UPDATE bot_messages SET answer_to_message_id = (SELECT min(id) FROM bot_messages WHERE turn_id = $1) WHERE turn_id = $1 AND body LIKE 'And would%'`, first)
	refused("with an answer to what it did not ask", heard)
}

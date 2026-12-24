package bot

import (
	"testing"
	"time"
)

// Part C: A queued message turn carrying the owner's answer to a post (copy_of_message_id) may
// use the last free place beside background work, just like a from_owner turn, while a bot's
// urgent message still waits, a second answer waits when both places are taken, the main chat
// keeps its own place, and the start-outage alert's waitsForWork agrees with hasPlace / mustWait.
func TestOwnerAnswerToPostGetsLastFreePlace(t *testing.T) {
	t.Parallel()

	newTwoTurnBot := func(t *testing.T) (*engineFixture, Bot, string) {
		t.Helper()
		f := newEngineFixture(t)
		f.laneHosts()
		b := f.onBot("chief", "Chief")
		f.maxTurns("chief", 2)
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
			Name: str("Sweep"), Instructions: str("Check."), Every: str("1h"),
		})
		if err != nil {
			t.Fatal(err)
		}
		routineTurn, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.run(routineTurn, "ag-routine")
		return f, b, routineTurn
	}

	// openPost creates an open decision post from a background thread (sideThread) so the owner's
	// answer to that post is copied into sideThread as an origin=system, urgent=true message with
	// copy_of_message_id set.
	openPost := func(f *engineFixture, b Bot, sideThread, title string) string {
		t.Helper()
		var postID string
		if err := f.d.Owner.QueryRow(f.ctx, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, urgency, thread_id, created_at, posted_at)
			VALUES ($1, $2, 'decision', 'posted', $3, 'Choose one.', 'normal', $4, $5, $5) RETURNING id::text`,
			f.ann, b.ID, title, sideThread, f.clock.Now()).Scan(&postID); err != nil {
			t.Fatal(err)
		}
		return postID
	}

	answerTurn := func(f *engineFixture, b Bot, sideThread string) string {
		t.Helper()
		var tid string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT turn_id::text FROM bot_messages
			WHERE bot_id = $1 AND thread_id = $2 AND copy_of_message_id IS NOT NULL ORDER BY id DESC LIMIT 1`,
			b.ID, sideThread).Scan(&tid); err != nil {
			t.Fatal(err)
		}
		return tid
	}

	t.Run("2 turns at once, routine running, answer to post starts at once", func(t *testing.T) {
		t.Parallel()
		f, b, _ := newTwoTurnBot(t)
		side := f.thread("chief", "Side A")
		postID := openPost(f, b, side, "Approve change A?")

		f.post1("chief", owner, NewMessage{
			Text:   "Yes, go ahead with A.",
			PostID: postID,
		})
		ansTurn := answerTurn(f, b, side)
		f.pass()
		if _, _, ok := f.started(ansTurn); !ok {
			turn, _ := f.turn(ansTurn)
			t.Fatalf("answer to post stayed queued instead of using the last free place: %+v", turn)
		}
	})

	t.Run("bot urgent message still waits when routine holds background slot", func(t *testing.T) {
		t.Parallel()
		f, _, _ := newTwoTurnBot(t)
		f.onBot("scout", "Scout")
		// Another bot sends an urgent message to chief's background (not from_owner, no copy_of_message_id).
		m := f.post1("chief", Actor{Origin: OriginBot, Name: "bot:scout"}, NewMessage{
			Text:   "Urgent heads-up from scout.",
			Urgent: true,
		})
		f.pass()
		if _, _, ok := f.started(m.TurnID); ok {
			t.Fatal("bot's urgent message should wait behind the running routine, not take the owner's last place")
		}
		if turn, _ := f.turn(m.TurnID); turn.Status != TurnQueued {
			t.Fatalf("bot urgent turn = %+v, want queued", turn)
		}
	})

	t.Run("second answer waits when both places taken, and main chat still starts beside them", func(t *testing.T) {
		t.Parallel()
		f, b, _ := newTwoTurnBot(t)
		sideA := f.thread("chief", "Side A")
		sideB := f.thread("chief", "Side B")
		postA := openPost(f, b, sideA, "Question A?")

		// First answer takes the 2nd place beside the running routine.
		f.post1("chief", owner, NewMessage{
			Text:   "Answer A",
			PostID: postA,
		})
		ansA := answerTurn(f, b, sideA)
		f.pass()
		f.run(ansA, "ag-ans-a")

		// Now both places (2/2) are taken: a second answer in Side B must wait.
		postB := openPost(f, b, sideB, "Question B?")
		f.post1("chief", owner, NewMessage{
			Text:   "Answer B",
			PostID: postB,
		})
		ansB := answerTurn(f, b, sideB)
		f.pass()
		if _, _, ok := f.started(ansB); ok {
			t.Fatal("second answer started when both places were already taken")
		}

		// Main chat STILL starts beside the running routine and running answer A.
		mainMsg := f.post1("chief", owner, NewMessage{Text: "Quick question in main chat."})
		f.pass()
		if _, _, ok := f.started(mainMsg.TurnID); !ok {
			turn, _ := f.turn(mainMsg.TurnID)
			t.Fatalf("main chat did not start beside routine + answer: %+v", turn)
		}
	})

	t.Run("start-outage alert does not count an owner answer as blocked by work", func(t *testing.T) {
		t.Parallel()
		f, b, _ := newTwoTurnBot(t)
		side := f.thread("chief", "Side A")
		postID := openPost(f, b, side, "Approve change A?")

		f.post1("chief", owner, NewMessage{
			Text:   "Yes, do it.",
			PostID: postID,
		})
		ansTurn := answerTurn(f, b, side)

		// Take the host offline (call f.e.Pass directly so f.pass does not bump hosts.last_seen) so
		// the answer cannot start (no host), even though it HAS a place beside the running routine.
		// waitTheirTurn must NOT wipe start_delayed_since (it is NOT blocked by the running routine),
		// whereas a bot's urgent message IS blocked by the running routine and has its delay cleared.
		botUrgent := f.post1("chief", Actor{Origin: OriginBot, Name: "bot:scout"}, NewMessage{
			Text:   "Urgent from scout",
			Urgent: true,
		})
		f.exec(`UPDATE hosts SET last_seen = $1 WHERE name = 'host-1'`, f.clock.Now().Add(-time.Hour))
		if err := f.e.Pass(f.ctx); err != nil {
			t.Fatal(err)
		}
		if err := waitTheirTurn(f.ctx, f.d.Owner, b.ID, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND start_delayed_since IS NOT NULL`, ansTurn); n != 1 {
			t.Fatalf("answer turn's start_delayed_since was cleared as if blocked by work (n=%d, want 1)", n)
		}
		if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND start_delayed_since IS NOT NULL`, botUrgent.TurnID); n != 0 {
			t.Fatalf("bot urgent turn should be treated as waiting for a place, not delayed (n=%d, want 0)", n)
		}
	})

	t.Run("1 turn at once stays unchanged", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.laneHosts()
		b := f.onBot("chief", "Chief")
		f.maxTurns("chief", 1)
		r, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{
			Name: str("Sweep"), Instructions: str("Check."), Every: str("1h"),
		})
		if err != nil {
			t.Fatal(err)
		}
		rt, err := f.s.RunRoutine(f.ctx, f.ann, owner, "chief", r.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.run(rt, "ag-routine")

		side := f.thread("chief", "Side A")
		postID := openPost(f, b, side, "Question?")
		f.post1("chief", owner, NewMessage{
			Text:   "Answer",
			PostID: postID,
		})
		ansTurn := answerTurn(f, b, side)
		f.pass()
		if _, _, ok := f.started(ansTurn); ok {
			t.Fatal("1-turn bot should not start a second background turn beside its running routine")
		}
	})
}

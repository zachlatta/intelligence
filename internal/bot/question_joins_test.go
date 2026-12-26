package bot

import (
	"strings"
	"testing"
	"time"
)

// Join, do not repeat (question_joins.go).

// background is a turn of slug's beside its main chat, at work.
func (f *engineFixture) background(slug string) string {
	f.t.Helper()
	id := f.post1(slug, Token(f.token(f.ann, "input"), ""), NewMessage{Text: "Work on it"}).TurnID
	f.atWork(id, "agent-"+id[:8])
	return id
}

func (f *engineFixture) tryNotify(turn string, n Notice) (Notified, error) {
	return f.s.Notify(f.ctx, f.ann, "host-1", turn, n)
}

func (f *engineFixture) joins(turn, post string) Notified {
	f.t.Helper()
	n, err := f.s.JoinQuestion(f.ctx, f.ann, "host-1", turn, post)
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// joinFixture has gamma-bot's open question, whose post is the string.
func joinFixture(t *testing.T) (*engineFixture, string) {
	t.Helper()
	f, _, _ := ownerFixture(t)
	f.ownerMain("gamma-bot", true)
	turn := f.background("gamma-bot")
	n := f.notify(turn, Notice{Title: "Which park?", Body: "Maple Park or the boathouse.", Reason: ReasonDecision, Kind: "money"})
	f.says(turn, "Asked.")
	return f, n.PostID
}

// A decision is sent back once with what is open or was answered within a day. The second goes through, and so does
// one that says it is new.
func TestADecisionIsSentBackOnceWithTheQuestionsThereAre(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	ask := Notice{Title: "Which boat?", Body: "The red one or the blue one.", Reason: ReasonDecision, Kind: "money"}
	turn := f.background("alpha-bot")
	_, err := f.tryNotify(turn, ask)
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), park, "@gamma-bot", "Which park?", "open", "--join", "--new")
	f.wantPosts("sent back", "posted Which park?")
	if n, err := f.tryNotify(turn, ask); err != nil || n.Post != PostPosted {
		t.Fatalf("the second try = %+v, %v", n, err)
	}
	f.says(turn, "Asked.")

	f.post1("gamma-bot", owner, NewMessage{Text: "Maple Park.", PostID: park})
	turn = f.background("beta-bot")
	_, err = f.tryNotify(turn, Notice{Title: "Which bridge?", Body: "Old or new.", Reason: ReasonDecision, Kind: "money"})
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), "Which park?", "answered", "Maple Park.", "Which boat?")
	if n, err := f.tryNotify(turn, Notice{Title: "Which bridge?", Body: "Old or new.", Reason: ReasonDecision, New: true, Kind: "money"}); err != nil || n.Post != PostPosted {
		t.Fatalf("a new one = %+v, %v", n, err)
	}
	f.says(turn, "Asked.")

	// one that says so at once is asked at once; and after a day an answer is not shown any more
	f.exec(`UPDATE bot_owner_posts SET status = 'answered', closed_at = $1`, f.clock.Now().Add(-25*time.Hour))
	if n, err := f.tryNotify(f.background("beta-bot"), Notice{Title: "Which road?", Body: "Long or short.", Reason: ReasonDecision, Kind: "money"}); err != nil || n.Post != PostPosted {
		t.Fatalf("with nothing to join = %+v, %v", n, err)
	}
}

// The same holds of @owner in a topic, before anything of the post is written.
func TestAQuestionInATopicIsSentBackOnce(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	turn := f.working("alpha-bot")
	post := func(isNew bool) error {
		_, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", turn, CommsPost{Channel: "general", Topic: "Boats", Text: "@owner red or blue?", New: isNew, Kind: "money"})
		return err
	}
	err := post(false)
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), park, "--join", "--new")
	if n := f.count(`SELECT count(*) FROM comms_topics`) + f.count(`SELECT count(*) FROM comms_messages`); n != 0 {
		t.Errorf("%d topics and messages of a question that was sent back", n)
	}
	if err := post(false); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Minute)
	turn = f.working("beta-bot")
	if _, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", turn, CommsPost{Channel: "general", Topic: "Oars", Text: "@owner long or short?", New: true, Kind: "money"}); err != nil {
		t.Fatal(err)
	}
	f.wantPosts("asked", "posted Which park?; posted Boats; posted Oars")
}

// What cannot wait is not sent back, whoever asks, nor is anything of a bot that was never told of this.
func TestUrgentQuestionsAndOldPromptsAreNeverSentBack(t *testing.T) {
	t.Parallel()
	f, _ := joinFixture(t)
	f.exec(`UPDATE bots SET allow_emergency_notices = true WHERE slug = 'alpha-bot'`)
	turn := f.background("alpha-bot")
	for _, urgency := range []string{UrgencyUrgent, UrgencyEmergency} {
		if n, err := f.tryNotify(turn, Notice{Title: "The pipes?", Body: "Shut the water off.", Reason: ReasonDecision, Urgency: urgency}); err != nil || !n.Notified {
			t.Errorf("%s = %+v, %v", urgency, n, err)
		}
	}
	f.says(turn, "Asked.")
	// again from another turn: it may be all that wakes the owner
	if _, err := f.tryNotify(f.background("alpha-bot"), Notice{Title: "The pipes?", Body: "Shut the water off.", Reason: ReasonDecision, Urgency: UrgencyUrgent}); err != nil {
		t.Errorf("urgent again: %v", err)
	}
	f.exec(`UPDATE bots SET legacy_prompt = true WHERE slug = 'beta-bot'`)
	if _, err := f.tryNotify(f.background("beta-bot"), Notice{Title: "Which boat?", Body: "Red or blue.", Reason: ReasonDecision}); err != nil {
		t.Errorf("a bot with its old prompt: %v", err)
	}
}

// Two bots join one question, from a thread and from a topic: the owner's answer wakes each where it asked, once.
func TestTheBotsThatJoinedAQuestionGetItsAnswer(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	alpha := f.background("alpha-bot")
	thread := f.count1(`SELECT thread_id::text FROM bot_turns WHERE id = '` + alpha + `'`)
	if n := f.joins(alpha, park); n.PostID != park || n.Post != PostPosted || n.Answer != "" {
		t.Errorf("joined = %+v", n)
	}
	f.joins(alpha, park) // the same again
	f.says(alpha, "I wait for the park.")
	p := f.asks("Picnic", "@beta-bot plan it")
	beta := p.Wakes[0].TurnID
	f.atWork(beta, "agent-b")
	f.joins(beta, park)
	f.says(beta, "I wait for the park.")
	if n := f.count(`SELECT count(*) FROM bot_owner_post_joins WHERE told_at IS NULL`); n != 2 {
		t.Fatalf("%d joins, want 2", n)
	}
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_owner_post_joins WHERE told_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d were told before there was an answer", n)
	}
	f.wantOwed("joined", "decision Which park?")

	f.post1("gamma-bot", owner, NewMessage{Text: "Maple Park, by the lake.", PostID: park})
	other := NewEngine(f.s)
	other.Logf = t.Logf
	atOnce(t, func() error { return f.e.tellQuestionJoins(f.ctx) }, func() error { return other.tellQuestionJoins(f.ctx) })
	a := f.atWork(f.queued(thread), "agent-a2")
	has(t, "alpha's prompt", asks(a.Prompt), "Which park?", "@gamma-bot", "> Maple Park, by the lake.")
	b := f.atWork(f.topicTurn("beta-bot", p.Topic.ID), "agent-b2")
	has(t, "beta's prompt", asks(b.Prompt), "Which park?", "VERIFIED, the owner's real words", "> Maple Park, by the lake.")
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_owner_post_joins WHERE told_at IS NOT NULL`); n != 2 {
		t.Errorf("%d were told, want 2", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE origin_class = 'system' AND body LIKE '%Maple Park, by the lake.%' AND thread_id = $1::uuid`, thread); n != 1 {
		t.Errorf("alpha was told %d times", n)
	}
}

// Work that waits for a question it joined has not ended in silence.
func TestWorkThatJoinedAQuestionIsNotTakenForASilentEnd(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	asked := f.post1("alpha-bot", owner, NewMessage{Text: "Plan the picnic"})
	f.atWork(asked.TurnID, "agent-main")
	p := f.tells(asked.TurnID, "Picnic", "@beta-bot plan it")
	f.says(asked.TurnID, "On it.")
	beta := p.Wakes[0].TurnID
	f.atWork(beta, "agent-b")
	f.joins(beta, park)
	f.says(beta, "I wait for the park.")
	for range 2 {
		f.clock.Add(silentAfter + time.Minute)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE untold`); n != 0 {
		t.Error("the bot they asked was woken for work that waits for an answer")
	}
}

// One that was answered within the day gives its answer at once, and wakes nobody.
func TestAnAnsweredQuestionGivesItsAnswerAtOnce(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	f.post1("gamma-bot", owner, NewMessage{Text: "Maple Park.", PostID: park})
	turn := f.background("alpha-bot")
	if n := f.joins(turn, park); n.Post != PostAnswered || n.Answer != "Maple Park." {
		t.Errorf("joined = %+v", n)
	}
	turns := f.count(`SELECT count(*) FROM bot_turns WHERE bot_id = (SELECT id FROM bots WHERE slug = 'alpha-bot')`)
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE bot_id = (SELECT id FROM bots WHERE slug = 'alpha-bot')`); n != turns {
		t.Error("it was woken for an answer that it has")
	}
	f.exec(`UPDATE bot_owner_posts SET closed_at = $1`, f.clock.Now().Add(-25*time.Hour))
	_, err := f.s.JoinQuestion(f.ctx, f.ann, "host-1", turn, park)
	wantStatus(t, err, 409)
}

// The bots that joined hear of a question that ends with no answer too.
func TestTheBotsThatJoinedHearOfAQuestionWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		end  func(f *engineFixture, post string) error
		want string
	}{
		"dismissed": {func(f *engineFixture, post string) error {
			return f.s.DismissPost(f.ctx, f.ann, owner, "gamma-bot", post)
		}, "dismissed"},
		"taken back": {func(f *engineFixture, post string) error {
			return f.s.WithdrawPostWithReason(f.ctx, f.ann, "host-1", f.working("gamma-bot"), post, "It rains")
		}, "It rains"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, park := joinFixture(t)
			turn := f.background("alpha-bot")
			thread := f.count1(`SELECT thread_id::text FROM bot_turns WHERE id = '` + turn + `'`)
			f.joins(turn, park)
			f.says(turn, "I wait.")
			if err := c.end(f, park); err != nil {
				t.Fatal(err)
			}
			f.pass()
			has(t, "what alpha was told", strings.Join(f.chat(thread), "\n"), "Which park?", c.want)
		})
	}
}

// A topic's question whose record is released is open while the topic waits for it, whatever closed_at says, and
// can be joined; once it is answered there the joined bot has the owner's words.
func TestAReleasedQuestionIsOpenWhileItsTopicWaits(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	f.ownerMain("alpha-bot", false) // which stamps closed_at
	if got := f.count1(`SELECT status || ' ' || (closed_at IS NOT NULL) FROM bot_owner_posts`); got != "released true" {
		t.Fatalf("the record is %s", got)
	}
	beta := f.background("beta-bot")
	_, err := f.tryNotify(beta, Notice{Title: "May I spend?", Body: "20 or so.", Reason: ReasonDecision, Kind: "money"})
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), n.PostID, "Spend 20?", "open")
	thread := f.count1(`SELECT thread_id::text FROM bot_turns WHERE id = '` + beta + `'`)
	f.joins(beta, n.PostID)
	f.says(beta, "I wait.")
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_owner_post_joins WHERE told_at IS NOT NULL`); n != 0 {
		t.Fatal("told while the topic waits")
	}
	f.asks("Budget", "Yes, 20.")
	f.wantTopic("answered", topic, TopicOpen, 0)
	f.pass()
	has(t, "what beta was told", strings.Join(f.chat(thread), "\n"), "Spend 20?", "> Yes, 20.")
}

// A container bot sees and joins its own questions and those of topics, and no other bot's chat.
func TestAContainerBotSeesNoOtherBotsChat(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	_, turn, budget := f.question("beta-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	f.exec(`UPDATE bots SET runtime = 'container' WHERE slug = 'alpha-bot'`)
	alpha := f.working("alpha-bot")
	f.exec(`UPDATE bot_turns SET thread_id = (SELECT id FROM bot_threads h WHERE h.bot_id = bot_turns.bot_id AND h.is_background), runtime = 'container' WHERE id = $1`, alpha)
	_, err := f.tryNotify(alpha, Notice{Title: "Which boat?", Body: "Red or blue.", Reason: ReasonDecision, Kind: "money"})
	wantStatus(t, err, 422)
	has(t, "the refusal", err.Error(), budget.PostID, "Spend 20?")
	hasNot(t, "the refusal", err.Error(), park, "Which park?", "gamma")
	for range 2 { // open, then answered
		_, err = f.s.JoinQuestion(f.ctx, f.ann, "host-1", alpha, park)
		wantStatus(t, err, 403)
		hasNot(t, "the refusal", err.Error(), "Which park?", "Maple")
		f.exec(`UPDATE bot_owner_posts SET status = 'answered', closed_at = $2 WHERE id = $1`, park, f.clock.Now())
	}
	f.joins(alpha, budget.PostID)
	if n, err := f.tryNotify(alpha, Notice{Title: "Which boat?", Body: "Red or blue.", Reason: ReasonDecision, Kind: "money"}); err != nil {
		t.Fatal(err)
	} else {
		f.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = $2 WHERE id = $1`, alpha, f.clock.Now())
		f.joins(f.working("alpha-bot"), n.PostID) // its own, from another turn
	}
	// let out of Channels, it has the topics' no more
	f.topicWakes("alpha-bot", false)
	f.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = $1 WHERE status = 'running'`, f.clock.Now())
	_, err = f.s.JoinQuestion(f.ctx, f.ann, "host-1", f.working("alpha-bot"), budget.PostID)
	wantStatus(t, err, 403)
}

// The same words from the same bot are refused while they are open, also at once, and give the answer they had for a day.
func TestABotDoesNotAskTheSameTwice(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	ask := Notice{Title: "Spend 20?", Body: "I would.", Reason: ReasonDecision, New: true, Kind: "money"}
	one := f.background("alpha-bot")
	f.exec(`UPDATE bot_turns SET own_folder = true`)
	two := f.working("alpha-bot") // the same question by a notice, and in a topic of that title
	got := make(chan error, 2)
	atOnce(t, func() error { _, err := f.tryNotify(one, ask); got <- err; return nil }, func() error {
		_, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", two, CommsPost{Channel: "general", Topic: ask.Title, Text: ask.Body, Escalate: true, New: true, Kind: ask.Kind})
		got <- err
		return nil
	})
	close(got)
	refused := 0
	for err := range got {
		if err != nil {
			wantStatus(t, err, 409)
			refused++
		}
	}
	if refused != 1 || f.count(`SELECT count(*) FROM bot_owner_posts`) != 1 {
		t.Fatalf("%d refused, posts %q", refused, f.posts())
	}
	post := f.count1(`SELECT id::text FROM bot_owner_posts`)
	f.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = $1 WHERE status = 'running'`, f.clock.Now())
	again := f.working("alpha-bot")
	ask2 := func(isNew bool) error {
		_, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", again, CommsPost{Channel: "general", Topic: ask.Title, Text: "I  would.\n", Escalate: true, New: isNew, Kind: ask.Kind})
		return err
	}
	err := ask2(true)
	wantStatus(t, err, 409)
	has(t, "the refusal", err.Error(), post)
	f.post1("alpha-bot", owner, NewMessage{Text: "Yes, 20.", PostID: post})
	wantStatus(t, ask2(false), 422) // with the list, once
	err = ask2(false)
	wantStatus(t, err, 409)
	has(t, "the refusal", err.Error(), "Yes, 20.")
	if err := ask2(true); err != nil {
		t.Errorf("asked anew after its answer: %v", err)
	}
	// another bot's same words are its own
	if _, err := f.tryNotify(f.background("beta-bot"), ask); err != nil {
		t.Errorf("another bot: %v", err)
	}
}

// What is no question of the account's is not joined, nor by a goal, whose question is its checkpoint's.
func TestWhatIsNotJoined(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	turn := f.background("alpha-bot")
	for _, c := range []struct {
		turn, post string
		status     int
	}{{turn, "x", 404}, {turn, "11111111-1111-4111-8111-111111111111", 404}} {
		_, err := f.s.JoinQuestion(f.ctx, f.ann, "host-1", c.turn, c.post)
		wantStatus(t, err, c.status)
	}
	own := f.notify(turn, Notice{Title: "Which boat?", Body: "Red or blue.", Reason: ReasonDecision, Kind: "money"})
	_, err := f.s.JoinQuestion(f.ctx, f.ann, "host-1", turn, own.PostID)
	wantStatus(t, err, 409)
	if err := f.s.DismissPost(f.ctx, f.ann, owner, "gamma-bot", park); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.JoinQuestion(f.ctx, f.ann, "host-1", turn, park)
	wantStatus(t, err, 409)
	_, round := f.goalRound("beta-bot", "Sort the shed", "agent-3")
	_, err = f.s.JoinQuestion(f.ctx, f.ann, "host-1", round, own.PostID)
	wantStatus(t, err, 409)
	f.bot(f.bob, "bobs-bot")
	if _, err := f.s.JoinQuestion(f.ctx, f.bob, "host-1", turn, own.PostID); Status(err) != 404 {
		t.Errorf("another account: %v", err)
	}
}

// passes has the main chat's turn of slug pass on, to post, what the owner writes there in one turn.
func (f *engineFixture) passes(slug, post string, texts ...string) (turn string) {
	f.t.Helper()
	for _, text := range texts {
		m := f.post1(slug, owner, NewMessage{Text: text})
		if turn != "" && m.TurnID != turn {
			f.t.Fatal("two turns")
		}
		turn = m.TurnID
	}
	f.atWork(turn, "agent-main-"+slug)
	if _, err := f.s.PassAnswerOn(f.ctx, f.ann, "host-1", turn, post); err != nil {
		f.t.Fatal(err)
	}
	return turn
}

// heardBy is what Intelligence wrote to slug, in its threads.
func (f *engineFixture) heardBy(slug string) string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(m.body, '|' ORDER BY m.id), '') FROM bot_messages m JOIN bots b ON b.id = m.bot_id WHERE m.origin_class = 'system' AND b.slug = '` + slug + `'`)
}

func (f *engineFixture) askedAgain(b Bot, a asking) (string, error) {
	f.t.Helper()
	tx, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback(f.ctx) //nolint:errcheck // it only read
	return askedAgainTx(f.ctx, tx, b, a, f.clock.Now())
}

// An answer of several messages is all of them, in order, for whoever hears of it: one that joined before it or
// after it, one that is shown the question, and one that asks the same again.
func TestAnAnswerIsAllThatTheOwnerSaid(t *testing.T) {
	t.Parallel()
	const terms, thanks = "Maple Park, but only if it is under $100.", "Thanks!"
	whole := terms + "\n\n" + thanks
	ask := Notice{Title: "Which park?", Body: "Maple Park or the boathouse.", Reason: ReasonDecision}
	for name, asked := range map[string]func(t *testing.T) (*engineFixture, string){
		"in the main chat": joinFixture,
		"in a topic": func(t *testing.T) (*engineFixture, string) {
			f, _, _ := ownerFixture(t)
			f.ownerMain("gamma-bot", true)
			_, turn, n := f.question("gamma-bot", "Picnic", ask.Title, "")
			f.says(turn, "Asked.")
			return f, n.PostID
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, park := asked(t)
			early := f.background("beta-bot")
			f.joins(early, park)
			f.says(early, "I wait.")
			f.passes("gamma-bot", park, terms, thanks)

			late := f.background("alpha-bot")
			if n := f.joins(late, park); n.Answer != whole {
				t.Errorf("who joins after it has %q, want %q", n.Answer, whole)
			}
			f.pass()
			before := f.heardBy("beta-bot")
			has(t, "who joined before it", before, terms, thanks)
			if strings.Index(before, terms) > strings.Index(before, thanks) {
				t.Errorf("the words are out of order: %q", before)
			}

			_, err := f.tryNotify(late, Notice{Title: "Which bridge?", Body: "Old or new.", Reason: ReasonDecision})
			wantStatus(t, err, 422)
			has(t, "the questions there are", err.Error(), terms+" "+thanks)

			// in the same words as before, by who asked
			title, body := f.count1(`SELECT title FROM bot_owner_posts`), f.count1(`SELECT body FROM bot_owner_posts`)
			gamma, err := f.s.Get(f.ctx, f.ann, "gamma-bot")
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.askedAgain(gamma, asking{title: title, body: body})
			wantStatus(t, err, 409)
			has(t, "the refusal", err.Error(), terms+" "+thanks)
		})
	}
}

// What the owner said to one question is no answer to another that the same turn passed on, nor is what they add to
// the first once both are answered.
func TestAnAnswerIsOfItsQuestionAlone(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	boat := f.asksOwner("gamma-bot", "Which boat?") // it waits behind the first
	early := f.background("beta-bot")
	f.joins(early, park)
	f.exec(`UPDATE bot_owner_post_joins SET turn_id = NULL`) // a turn joins one
	f.joins(early, boat)
	f.says(early, "I wait.")
	turn := f.passes("gamma-bot", park, "Maple Park.", "Bring chairs.")
	f.clock.Add(time.Minute)
	f.pass()
	for _, more := range []struct{ post, text string }{{boat, "The red one."}, {park, "Yes, pay the $400 deposit."}} {
		m := f.post1("gamma-bot", owner, NewMessage{Text: more.text})
		f.exec(`UPDATE bot_messages SET turn_id = $2, steer_command_id = NULL WHERE id = $1`, m.ID, turn) // said as the turn was at work
		if _, err := f.s.PassAnswerOn(f.ctx, f.ann, "host-1", turn, more.post); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(time.Minute)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages c JOIN bot_messages m ON m.id = c.copy_of_message_id WHERE m.body LIKE 'Yes, pay%'`); n != 1 {
		t.Fatalf("what they added was passed on %d times", n)
	}

	late := f.background("alpha-bot")
	if n := f.joins(late, park); !strings.HasPrefix(n.Answer, "Maple Park.\n\nBring chairs.") || strings.Contains(n.Answer, "red") {
		t.Errorf("the first answer is %q", n.Answer)
	}
	if n := f.joins(late, boat); n.Answer != "The red one." {
		t.Errorf("the second answer is %q", n.Answer)
	}
	_, err := f.tryNotify(late, Notice{Title: "Which bridge?", Body: "Old or new.", Reason: ReasonDecision})
	wantStatus(t, err, 422)
	has(t, "the questions there are", err.Error(), `The owner: "The red one."`)
	gamma, err := f.s.Get(f.ctx, f.ann, "gamma-bot")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.askedAgain(gamma, asking{title: "Which boat?", body: "Maple Park or the boathouse."})
	wantStatus(t, err, 409)
	has(t, "the refusal", err.Error(), `they answered: "The red one."`)
	f.pass()
	for _, told := range strings.Split(f.heardBy("beta-bot"), "|") {
		if red := strings.Contains(told, "The red one."); red != strings.Contains(told, "Which boat?") || red && (strings.Contains(told, "deposit") || strings.Contains(told, "chairs")) {
			t.Errorf("who joined was told %q", told)
		}
	}
	has(t, "who joined both", f.heardBy("beta-bot"), "Bring chairs.", "The red one.")
}

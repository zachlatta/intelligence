package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Channels beside a main chat that is the owner's alone (OwnerMain).

// ownerFixture is commsFixture with OwnerMain on for alpha-bot and beta-bot.
func ownerFixture(t *testing.T) (f *engineFixture, alpha, beta Bot) {
	t.Helper()
	f = commsFixture(t)
	f.exec(`UPDATE bots SET name = initcap(split_part(slug, '-', 1))`)
	return f, f.ownerMain("alpha-bot", true), f.ownerMain("beta-bot", true)
}

func (f *engineFixture) atWork(id, agent string) hostclient.BotTurnStartArgs {
	f.t.Helper()
	if _, _, ok := f.started(id); !ok {
		f.pass()
	}
	return f.run(id, agent)
}

// owes is what waits on the owner: "kind title", by kind.
func (f *engineFixture) owes() string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(kind || ' ' || title, '; ' ORDER BY kind, title), '') FROM needs_you`)
}

func (f *engineFixture) wantOwed(when, want string) {
	f.t.Helper()
	if got := f.owes(); got != want {
		f.t.Errorf("%s: Needs you has %q, want %q", when, got, want)
	}
}

// told is the notices sent but for those of ordinary replies: "title -> url".
func (f *engineFixture) told() string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(title || ' -> ' || url, '; ' ORDER BY id), '') FROM notification_events WHERE kind <> 'bot_reply'`)
}

// A topic's question is one row of Needs you and one notice: of its post in the main chat with OwnerMain on, of the
// topic, with nothing in the chat, with it off.
func TestATopicsDecisionIsOneRowAndOneNotice(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		on        bool
		row, post string
		messages  int
	}{"owner's main chat": {true, "decision Spend 20?", PostPosted, 1}, "one chat": {false, "topic Budget", PostReleased, 0}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := commsFixture(t)
			b := f.ownerMain("alpha-bot", c.on)
			p := f.asks("Budget", "@alpha-bot plan the feed")
			id := p.Wakes[0].TurnID
			f.atWork(id, "agent-1")
			if _, err := f.s.Notify(f.ctx, f.ann, "host-1", id, Notice{Title: "Spend 20?", Reason: ReasonDecision}); err == nil {
				t.Error("a decision with nothing to decide on was taken")
			}
			n := f.notify(id, Notice{Title: "Spend 20?", Body: "I would.", Reason: ReasonDecision})
			if !n.Notified || n.PostID == "" || n.Post != c.post {
				t.Errorf("notified = %+v", n)
			}
			f.says(id, "I asked @owner whether to spend 20.")
			f.wantOwed("asked", c.row)
			link := "/bots/channels/general/" + p.Topic.ID
			if c.on {
				link = f.count1(`SELECT '/bots/alpha-bot?message=' || message_id FROM bot_owner_posts`)
			}
			if got := f.told(); !strings.HasSuffix(got, "Spend 20? -> "+link) || strings.Contains(got, ";") {
				t.Errorf("notices = %q, want one to %s", got, link)
			}
			if posts, messages := f.count(`SELECT count(*) FROM bot_owner_posts`), f.count(`SELECT count(*) FROM bot_messages`); posts != 1 || messages != c.messages {
				t.Errorf("%d posts and %d messages beside the topic, want 1 and %d", posts, messages, c.messages)
			}
			v := f.topic(p.Topic.ID)
			if m := v.Messages[1]; m.Bot != "alpha-bot" || m.Body != "**Spend 20?**\n\nI would." {
				t.Errorf("the topic has %+v", m)
			}
			// a plain message in the chat answers nothing
			f.does(f.post1("alpha-bot", owner, NewMessage{Text: "Yes"}).TurnID, "agent-main", "Yes to what?")
			f.wantOwed("after a plain message in the chat", c.row)
			if got := f.topic(p.Topic.ID); got.Topic.Status != TopicWaitingOwner || len(got.Messages) != len(v.Messages) {
				t.Errorf("the topic took a message of the chat's for its answer: %+v", got.Topic)
			}
			if q := f.asks("Budget", "Yes, 20."); q.Wakes[0].Bot != b.Slug {
				t.Errorf("wakes = %+v", q.Wakes)
			}
			f.wantOwed("answered in the topic", "")
		})
	}
}

// A turn beside no topic asks in the main chat or in a topic, not in both; a goal asks as goals do.
func TestOneQuestionIsAskedInOnePlace(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	agent := Token(f.token(f.ann, "input"), "")
	first := f.post1("alpha-bot", agent, NewMessage{Text: "Plan it"}).TurnID
	f.atWork(first, "agent-1")
	n := f.notify(first, Notice{Title: "Spend 20?", Body: "I would.", Reason: ReasonDecision})
	post := func(turn, text string, escalate bool) error {
		_, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", turn, CommsPost{Channel: "general", Topic: "Budget", Text: text, Escalate: escalate, New: true, Kind: "money"})
		return err
	}
	for _, err := range []error{post(first, "@owner may I spend 20?", false), post(first, "May I spend 20?", true)} {
		wantStatus(t, err, 409)
		if err != nil && !strings.Contains(err.Error(), n.PostID) {
			t.Errorf("%v does not name the post", err)
		}
	}
	if err := post(first, "I asked whether to spend 20.", false); err != nil {
		t.Error(err)
	}
	f.wantOwed("posted, then escalated", "decision Spend 20?")
	f.says(first, "")

	second := f.post1("beta-bot", agent, NewMessage{Text: "Plan it"}).TurnID
	f.atWork(second, "agent-2")
	if err := post(second, "@owner may I spend 30?", false); err != nil {
		t.Fatal(err)
	}
	_, err := f.s.Notify(f.ctx, f.ann, "host-1", second, Notice{Title: "Spend 30?", Body: "I would.", Reason: ReasonDecision, New: true, Kind: "money"})
	wantStatus(t, err, 409)
	if err != nil && !strings.Contains(err.Error(), `"Budget"`) {
		t.Errorf("%v does not name the topic", err)
	}
	f.wantOwed("escalated, then posted", "decision Budget; decision Spend 20?")
	f.says(second, "")

	_, round := f.goalRound("gamma-bot", "Sort the shed", "agent-3")
	wantStatus(t, post(round, "@owner which shelf?", false), 409)
	if err := post(round, "@_owner I am at the shelves", false); err != nil {
		t.Error(err)
	}
}

// What the owner asked of one bot goes along from topic turn to topic turn, and its outcome reaches their
// chat with that bot once.
func TestWhatTheOwnerAskedForGoesThroughATopicAndComesBackOnce(t *testing.T) {
	t.Parallel()
	f, alpha, _ := ownerFixture(t)
	asked := f.post1("alpha-bot", owner, NewMessage{Text: "Is the ferry on time?"})
	f.atWork(asked.TurnID, "agent-main")
	p := f.tells(asked.TurnID, "Ferry", "@beta-bot which platform?")
	f.says(asked.TurnID, "I am finding out.")
	carries := func(who, id string) {
		t.Helper()
		if tn, _ := f.turn(id); tn.AskedMessageID != asked.ID || tn.Reports {
			t.Errorf("%s's turn works for message %d (reports: %v), want %d", who, tn.AskedMessageID, tn.Reports, asked.ID)
		}
	}
	beta := p.Wakes[0].TurnID
	carries("beta", beta)
	a := f.atWork(beta, "agent-b")
	has(t, "beta's prompt", asks(a.Prompt), "The owner asked Alpha for this", "> Is the ferry on time?", "it tells them the outcome",
		"> @beta-bot which platform?", "bot @alpha-bot", CommsRule)
	hasNot(t, "beta's prompt", asks(a.Prompt), "An answer to another bot goes back to it by itself", "You are in the background")
	_, err := f.s.Notify(f.ctx, f.ann, "host-1", beta, Notice{Title: "Platform 3", Reason: ReasonAsked})
	wantStatus(t, err, 400) // alpha tells them
	f.says(beta, "Platform 3. @alpha-bot")

	back := f.topicTurn("alpha-bot", p.Topic.ID)
	carries("alpha", back)
	a = f.atWork(back, "agent-a")
	has(t, "alpha's prompt", asks(a.Prompt), "They asked you for this", "--reason asked", "> Platform 3. @alpha-bot")
	f.notify(back, Notice{Title: "Platform 3", Body: "It is on time.", Reason: ReasonAsked})
	f.tells(back, "Ferry", "Told them. @beta-bot is it still so?")
	f.says(back, NoReply)
	again := f.topicTurn("beta-bot", p.Topic.ID)
	f.atWork(again, "agent-b")
	f.says(again, "Yes. @alpha-bot")
	last := f.topicTurn("alpha-bot", p.Topic.ID)
	carries("alpha", last)
	f.atWork(last, "agent-a")
	_, err = f.s.Notify(f.ctx, f.ann, "host-1", last, Notice{Title: "Still 3", Reason: ReasonAsked})
	wantStatus(t, err, 409) // told
	f.says(last, "")
	f.clock.Add(silentAfter + time.Minute)
	f.pass()
	f.pass()
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE bot_id = $1 AND asked_message_id = $2`, alpha.ID, asked.ID); n != 1 || f.count(`SELECT count(*) FROM bot_owner_posts`) != 1 {
		t.Errorf("the owner was told %d times", n)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE untold`); n != 0 {
		t.Error("the bot was woken for an outcome that was told")
	}
}

// topicTurn is the turn of slug that waits in topic.
func (f *engineFixture) topicTurn(slug, topic string) string {
	f.t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(f.ctx, `SELECT t.id::text FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = $1 AND t.topic_id = $2::uuid AND t.status IN ('queued', 'starting')`,
		slug, topic).Scan(&id); err != nil {
		f.t.Fatalf("no turn of %s waits in the topic: %v", slug, err)
	}
	return id
}

// Work that ends in a topic with nobody told wakes the bot the owner asked, as any does. While the
// topic waits on them it is not over: they have the question already.
func TestATopicThatWaitsOnTheOwnerIsNotTakenForASilentEnd(t *testing.T) {
	t.Parallel()
	f, alpha, _ := ownerFixture(t)
	asked := f.post1("alpha-bot", owner, NewMessage{Text: "Book the ferry"})
	f.atWork(asked.TurnID, "agent-main")
	p := f.tells(asked.TurnID, "Ferry", "@beta-bot book it")
	f.says(asked.TurnID, "On it.")
	beta := p.Wakes[0].TurnID
	f.atWork(beta, "agent-b")
	f.says(beta, "@owner the 9:00 or the 11:00?")
	woken := func() int { return f.count(`SELECT count(*) FROM bot_messages WHERE untold AND bot_id = $1`, alpha.ID) }
	for range 3 {
		f.clock.Add(silentAfter + time.Minute)
		f.pass()
	}
	if woken() != 0 || f.count(`SELECT count(*) FROM bot_owner_posts`) != 1 {
		t.Error("the question that waits was brought to them in more than its one post")
	}
	f.wantOwed("waiting", "decision Ferry")

	q := f.asks("Ferry", "The 9:00.")
	next := q.Wakes[0].TurnID
	if tn, _ := f.turn(next); tn.AskedMessageID != asked.ID {
		t.Errorf("the turn the answer woke works for %d, want %d", tn.AskedMessageID, asked.ID)
	}
	f.atWork(next, "agent-b")
	f.says(next, "Booked, seat 12.")
	f.clock.Add(silentAfter + time.Minute)
	f.pass()
	if woken() != 1 {
		t.Fatalf("alpha was woken %d times with the outcome", woken())
	}
	has(t, "what woke it", strings.Join(f.chat(alpha.BackgroundThreadID), "\n"), "Beta said last", "> Booked, seat 12.")
}

// The owner's reply to a post from a topic goes to the topic, in their words, and wakes the bot that
// posted and no other; what comes of it is a post again, unless the topic then asks them.
func TestAReplyToATopicsPostGoesToTheTopic(t *testing.T) {
	t.Parallel()
	f, alpha, _ := ownerFixture(t)
	p := f.asks("Heating", "@beta-bot @alpha-bot watch the boiler")
	id := f.topicTurn("alpha-bot", p.Topic.ID)
	f.atWork(id, "agent-1")
	n := f.notify(id, Notice{Title: "The boiler is off", Body: "It is 4 degrees.", Reason: ReasonUrgent})
	if n.PostID == "" || !n.Notified {
		t.Fatalf("notified = %+v", n)
	}
	f.says(id, "Told the owner.")
	beta := f.topicTurn("beta-bot", p.Topic.ID)
	f.atWork(beta, "agent-b")
	f.says(beta, "Watching.")
	f.wantOwed("urgent", "")

	reply := func(text, post string) string {
		t.Helper()
		m := f.post1("alpha-bot", owner, NewMessage{Text: text, PostID: post})
		if m.ThreadID != alpha.DefaultThreadID || m.TurnID != "" {
			t.Errorf("the reply = %+v, want it in the main chat with no turn there", m)
		}
		v := f.topic(p.Topic.ID)
		if last := v.Messages[len(v.Messages)-1]; last.Sender != SenderOwner || last.Body != text {
			t.Errorf("the topic ends with %+v", last)
		}
		if len(v.Topic.Queued) != 1 || v.Topic.Queued[0] != "alpha-bot" {
			t.Errorf("woken: %v, want alpha-bot alone", v.Topic.Queued)
		}
		id := f.topicTurn("alpha-bot", p.Topic.ID)
		if tn, _ := f.turn(id); tn.AskedMessageID != m.ID || !tn.Reports {
			t.Errorf("its turn = works for %d, reports %v", tn.AskedMessageID, tn.Reports)
		}
		return id
	}
	next := reply("Turn it on, and ask @beta-bot to watch", n.PostID)
	a := f.atWork(next, "agent-1")
	has(t, "its prompt", asks(a.Prompt), "They answered you in your main chat", "> Turn it on, and ask @beta-bot to watch")
	f.says(next, "It is on again.")
	outcome := f.count1(`SELECT id::text FROM bot_owner_posts WHERE reason = 'asked' AND title = 'It is on again.' AND status = 'posted'`)

	next = reply("And tomorrow?", outcome)
	f.atWork(next, "agent-1")
	f.says(next, "@owner on from 6:00 or 7:00?")
	f.wantOwed("asked in the topic", "decision Heating")
	if n := f.count(`SELECT count(*) FROM bot_owner_posts`); n != 3 {
		t.Errorf("%d posts, want 3: the question is the topic's and the chat's in one", n)
	}
}

// With its switch off the bot cannot be woken in the topic, so the words go to its background, and none is lost.
func TestAReplyToAPostFromATopicTheBotLeftIsNotLost(t *testing.T) {
	t.Parallel()
	f, alpha, _ := ownerFixture(t)
	p := f.asks("Heating", "@alpha-bot watch the boiler")
	id := p.Wakes[0].TurnID
	f.atWork(id, "agent-1")
	n := f.notify(id, Notice{Title: "The boiler is off", Reason: ReasonUrgent})
	f.says(id, "Told the owner.")
	had := len(f.topic(p.Topic.ID).Messages)
	f.topicWakes("alpha-bot", false)
	f.post1("alpha-bot", owner, NewMessage{Text: "Turn it on", PostID: n.PostID})
	if got := len(f.topic(p.Topic.ID).Messages); got != had {
		t.Errorf("the topic has %d messages, had %d", got, had)
	}
	a := f.atWork(f.queued(alpha.BackgroundThreadID), "agent-bg")
	has(t, "the background's prompt", asks(a.Prompt), "Turn it on")
	hasNot(t, "the background's prompt", a.Prompt, "comms post")
}

// A topic's turn is background work of the lowest rank: the main chat starts beside it at once, and
// it starts only when neither side has work due.
func TestATopicNeverTakesTheMainChatsPlace(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	for _, places := range []int{2, 3} {
		f.maxTurns("alpha-bot", places)
		topic := f.asks("Plan", "@alpha-bot what is next?").Wakes[0].TurnID
		f.atWork(topic, "agent-t")
		main := f.post1("alpha-bot", owner, NewMessage{Text: "Hi"}).TurnID
		back := f.post1("alpha-bot", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "A report"}).TurnID
		f.pass()
		for what, id := range map[string]string{"the main chat": main, "the background": back} {
			if _, _, ok := f.started(id); !ok {
				t.Errorf("%d places: %s waited for a topic", places, what)
			}
		}
		f.run(main, "agent-main")
		f.run(back, "agent-bg")
		f.says(topic, "Nothing.")
		next := f.asks("Plan", "@alpha-bot and now?").Wakes[0].TurnID
		f.pass()
		if _, _, ok := f.started(next); ok && places == 2 {
			t.Error("a topic started in the last place, which is the chat's")
		}
		f.says(main, "Hello.")
		f.says(back, "")
		f.atWork(next, "agent-t")
		f.says(next, "Still nothing.")
	}
}

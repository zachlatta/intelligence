package bot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/needshistory"
	"github.com/zachlatta/intelligence/internal/subbroker"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// One question is one record (README, Bots: Channels, The main chat): what a topic asks the owner is a post
// of the bot that asked too, and an answer in either place ends it in both.

// question has slug's turn in a new topic by title, asked to by the owner, ask them with a notice: the topic, and the turn.
func (f *engineFixture) question(slug, title, ask, urgency string) (topic, turn string, n Notified) {
	f.t.Helper()
	p := f.asks(title, "@"+slug+" see to it")
	turn = p.Wakes[0].TurnID
	f.atWork(turn, "agent-"+title)
	n = f.notify(turn, Notice{Title: ask, Body: "I would.", Reason: ReasonDecision, Urgency: urgency})
	return p.Topic.ID, turn, n
}

// posts is every decision's "status title", oldest first.
func (f *engineFixture) posts() string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(status || ' ' || title, '; ' ORDER BY created_at, id), '') FROM bot_owner_posts WHERE reason = 'decision'`)
}

func (f *engineFixture) wantPosts(when, want string) {
	f.t.Helper()
	if got := f.posts(); got != want {
		f.t.Errorf("%s: the posts are %q, want %q", when, got, want)
	}
}

func (f *engineFixture) wantTopic(when, topic, status string, asking int) {
	f.t.Helper()
	if v := f.topic(topic); v.Topic.Status != status || len(v.Topic.Asking) != asking {
		f.t.Errorf("%s: the topic is %s with %d questions, want %s with %d", when, v.Topic.Status, len(v.Topic.Asking), status, asking)
	}
}

func (f *engineFixture) noticed() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM notification_events WHERE kind <> 'bot_reply'`)
}

// closeCards is what the server's sweep does with the notices and the history, after the posts.
func (f *engineFixture) closeCards() {
	f.t.Helper()
	if err := webpush.CloseCards(f.ctx, f.d.Owner, nil); err != nil {
		f.t.Fatal(err)
	}
	if err := needshistory.Reconcile(f.ctx, f.d.Owner); err != nil {
		f.t.Fatal(err)
	}
}

// inBothChats runs fn for bots whose main chat is the owner's alone (on), and for bots with one chat for all. It sets
// the switch of each itself: what a new bot starts with decides nothing here.
func inBothChats(t *testing.T, fixture func(*testing.T) *engineFixture, fn func(t *testing.T, f *engineFixture, on bool)) {
	t.Helper()
	for name, on := range map[string]bool{"owner's main chat": true, "one chat for all": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := fixture(t)
			for _, slug := range strings.Split(f.count1(`SELECT string_agg(slug, ',' ORDER BY slug) FROM bots`), ",") {
				f.ownerMain(slug, on)
			}
			fn(t, f, on)
		})
	}
}

// rowKind is the kind of the one row of Needs you that a topic's question has.
func rowKind(on bool) string {
	if on {
		return "decision"
	}
	return "topic"
}

// wantRows checks every row of Needs you, with its words: "kind title, asker: detail", by kind, title and detail.
func (f *engineFixture) wantRows(when string, want ...string) {
	f.t.Helper()
	got := f.count1(`SELECT coalesce(string_agg(kind || ' ' || title || ', ' || asker || ': ' || detail, E'\n--\n' ORDER BY kind, title, detail), '') FROM needs_you`)
	if all := strings.Join(want, "\n--\n"); got != all {
		f.t.Errorf("%s: Needs you has\n%s\nwant\n%s", when, got, all)
	}
}

// wantMore checks how many questions Needs you says wait behind those it shows.
func (f *engineFixture) wantMore(when string, want int) {
	f.t.Helper()
	if got := f.count(`SELECT coalesce(sum(more_waiting), 0) FROM needs_you`); got != want {
		f.t.Errorf("%s: %d more wait, want %d", when, got, want)
	}
}

// A topic's question is one post in the asking bot's main chat, one row and one notice. The answer in the
// chat goes to the topic, which waits no more.
func TestATopicsQuestionIsAnsweredInTheMainChat(t *testing.T) {
	t.Parallel()
	f, alpha, _ := ownerFixture(t)
	topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
	if !n.Notified || n.PostID == "" || n.Post != PostPosted {
		t.Fatalf("notified = %+v", n)
	}
	f.says(turn, "I asked @owner whether to spend 20.")
	f.wantOwed("asked", "decision Spend 20?")
	f.wantPosts("asked", "posted Spend 20?")
	f.wantTopic("asked", topic, TopicWaitingOwner, 1)
	if got := f.count1(`SELECT string_agg(body, '|') FROM bot_messages WHERE thread_id = '` + alpha.DefaultThreadID + `'`); got != "**Spend 20?**\n\nI would." {
		t.Errorf("the main chat has %q", got)
	}
	if got := f.told(); !strings.Contains(got, "Spend 20? -> /bots/alpha-bot") || strings.Contains(got, ";") {
		t.Errorf("notices = %q, want one that leads to the main chat", got)
	}

	m := f.post1("alpha-bot", owner, NewMessage{Text: "Yes, 20.", PostID: n.PostID})
	f.wantOwed("answered", "")
	f.wantPosts("answered", "answered Spend 20?")
	f.wantTopic("answered", topic, TopicOpen, 0)
	v := f.topic(topic)
	if last := v.Messages[len(v.Messages)-1]; last.Sender != SenderOwner || last.Body != "Yes, 20." {
		t.Errorf("the topic ends with %+v", last)
	}
	next := f.topicTurn("alpha-bot", topic)
	if tn, _ := f.turn(next); tn.AskedMessageID != m.ID || !tn.Reports {
		t.Errorf("its turn works for %d, reports %v", tn.AskedMessageID, tn.Reports)
	}
	f.closeCards()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE card_kind = 'decision' AND card_closed_at IS NOT NULL`); n != 1 {
		t.Errorf("%d notices closed with the answer, want 1", n)
	}
	// the outcome is a post of its own: that it asked first is no reason to keep it
	f.atWork(next, "agent-Budget")
	f.says(next, "Bought it.")
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE reason = 'asked' AND title = 'Bought it.'`); n != 1 {
		t.Errorf("the outcome was told %d times", n)
	}
}

// The answer in the topic closes the chat's copy, its row and its notice.
func TestATopicsQuestionIsAnsweredInTheTopic(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	_, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	a := f.asks("Budget", "Yes, 20.")
	f.wantOwed("answered", "")
	if got := f.count1(`SELECT status || ' ' || answer_topic_message_id || ' ' || coalesce(answer_message_id::text, '-') FROM bot_owner_posts`); got != fmt.Sprintf("answered %d -", a.Message.ID) {
		t.Errorf("the post is %q", got)
	}
	f.closeCards()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE card_kind = 'decision' AND card_closed_at IS NULL`); n != 0 {
		t.Errorf("%d notices still open", n)
	}
	if got := f.count1(`SELECT closed_by || ' ' || close_reason FROM needs_you_history`); got != "owner answered" {
		t.Errorf("the history says %q", got)
	}
	// what they add to the post later goes to the topic too, and ends no other question there
	f.tells(f.working("beta-bot"), "Budget", "@owner monthly?")
	f.post1("alpha-bot", owner, NewMessage{Text: "Or 30.", PostID: n.PostID})
	v := f.topic(a.Topic.ID)
	if last := v.Messages[len(v.Messages)-1]; last.Body != "Or 30." || len(v.Topic.Asking) != 1 {
		t.Errorf("the topic ends with %+v and %d questions", last, len(v.Topic.Asking))
	}
}

// A question written with @owner is one too. An answer to one bot's post ends that question alone.
func TestAnAnswerEndsOneQuestionOfTheTopic(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	alpha, beta := f.working("alpha-bot"), f.working("beta-bot")
	p := f.tells(alpha, "Fence", "@owner cedar or pine?")
	f.clock.Add(time.Minute)
	f.tells(beta, "Fence", "@owner red or blue?")
	f.wantPosts("asked", "posted Fence; posted Fence")
	f.wantOwed("asked", "decision Fence; decision Fence")
	post := f.count1(`SELECT id::text FROM bot_owner_posts WHERE body LIKE '%cedar%'`)
	f.post1("alpha-bot", owner, NewMessage{Text: "Cedar.", PostID: post})
	f.wantPosts("one answered", "answered Fence; posted Fence")
	f.wantTopic("one answered", p.Topic.ID, TopicWaitingOwner, 1)
	f.asks("Fence", "Blue.")
	f.wantPosts("both answered", "answered Fence; answered Fence")
	f.wantTopic("both answered", p.Topic.ID, TopicOpen, 0)
	f.wantOwed("both answered", "")
}

// Behind the bot's open decision a topic's question waits, once in the count, and the phone hears as it is posted.
func TestATopicsQuestionWaitsBehindTheOpenDecision(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	first := f.asksOwner("alpha-bot", "Which park?")
	before := f.noticed()
	topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
	if n.Notified || n.Post != PostWaiting || n.PostID == "" {
		t.Errorf("notified = %+v", n)
	}
	f.says(turn, "Asked.")
	f.pass()
	f.wantPosts("queued", "posted Which park?; waiting Spend 20?")
	f.wantOwed("queued", "decision Which park?")
	if got := f.count(`SELECT more_waiting FROM needs_you`); got != 1 {
		t.Errorf("%d more wait, want 1", got)
	}
	f.wantTopic("queued", topic, TopicWaitingOwner, 1)
	if f.noticed() != before {
		t.Error("the phone was told of a question that waits")
	}
	f.clock.Add(time.Minute)
	f.post1("alpha-bot", owner, NewMessage{Text: "Maple Park.", PostID: first})
	f.pass()
	f.wantOwed("posted", "decision Spend 20?")
	if f.noticed() != before+1 {
		t.Errorf("%d notices of it, want 1", f.noticed()-before)
	}
}

// An urgent one waits for no phone: its topic has the row, and once it is posted no second notice goes out, the first
// stands for the post, and the history has the question once.
func TestAnUrgentQuestionThatWaitsIsToldAtOnceAndOnce(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	first := f.asksOwner("alpha-bot", "Which park?")
	before := f.noticed()
	topic, turn, n := f.question("alpha-bot", "Pipes", "Shut the water off?", UrgencyUrgent)
	if !n.Notified || n.Post != PostWaiting {
		t.Errorf("notified = %+v", n)
	}
	f.says(turn, "Asked.")
	f.pass()
	f.closeCards()
	f.wantOwed("queued", "decision Which park?; topic Pipes")
	if got := f.count(`SELECT max(more_waiting) FROM needs_you`); got != 0 {
		t.Errorf("%d more wait, want 0: its topic has its row", got)
	}
	if got := f.told(); !strings.HasSuffix(got, "Shut the water off? -> /bots/channels/general/"+topic) {
		t.Errorf("notices = %q", got)
	}
	event := `SELECT card_kind || CASE WHEN card_closed_at IS NULL THEN ' open' ELSE ' closed' END FROM notification_events WHERE title LIKE '%water%'`
	if got := f.count1(event); got != "topic open" {
		t.Errorf("its notice is %q", got)
	}

	f.clock.Add(time.Minute)
	f.post1("alpha-bot", owner, NewMessage{Text: "Maple Park.", PostID: first})
	f.pass()
	f.closeCards()
	f.wantOwed("posted", "decision Shut the water off?")
	if f.noticed() != before+1 {
		t.Errorf("%d notices of it, want 1", f.noticed()-before)
	}
	if got := f.count1(event); got != "decision open" {
		t.Errorf("its notice is %q once it is posted", got)
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE card_kind = 'topic' AND card_closed_at IS NULL`); n != 0 {
		t.Errorf("%d notices of the topic are left open", n)
	}
	if err := needshistory.Shown(f.ctx, f.d.Owner, f.ann, []needshistory.Card{{Kind: "decision", ID: n.PostID}}); err != nil {
		t.Fatal(err)
	}
	history := `SELECT count(*) || ' ' || count(*) FILTER (WHERE closed_at IS NULL) FROM needs_you_history WHERE id = '` + n.PostID + `'`
	if got := f.count1(history); got != "1 1" {
		t.Errorf("the history has %q of it, want one, open", got)
	}
	f.asks("Pipes", "Yes, off.")
	f.closeCards()
	if got := f.count1(event); got != "decision closed" {
		t.Errorf("its notice is %q once it is answered", got)
	}
	if got := f.count1(history); got != "1 0" {
		t.Errorf("the history has %q of it, want one, closed", got)
	}
}

// An urgent question that is answered in its topic while it waits closes its notice too.
func TestAnUrgentQuestionAnsweredWhileItWaitsClosesItsNotice(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	f.asksOwner("alpha-bot", "Which park?")
	_, turn, _ := f.question("alpha-bot", "Pipes", "Shut the water off?", UrgencyUrgent)
	f.says(turn, "Asked.")
	f.asks("Pipes", "Yes, off.")
	f.closeCards()
	if n := f.count(`SELECT count(*) FROM notification_events WHERE title LIKE '%water%' AND card_closed_at IS NOT NULL`); n != 1 {
		t.Errorf("%d notices closed, want 1", n)
	}
	f.wantOwed("answered", "decision Which park?")
	f.wantPosts("answered", "posted Which park?; answered Shut the water off?")
}

// Wherever its row is, a topic's question has a record and one notice. Of a bot with one chat for all it is released from
// the start: the topic has the row, and nothing is in the chat.
func TestAQuestionOfABotWithOneChatHasARecord(t *testing.T) {
	t.Parallel()
	inBothChats(t, commsFixture, func(t *testing.T, f *engineFixture, on bool) {
		topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
		f.says(turn, "Asked.")
		f.pass()
		status, row, link, messages := PostReleased, "topic Budget", "/bots/channels/general/"+topic, 0
		if on {
			status, row, messages = PostPosted, "decision Spend 20?", 1
			link = f.count1(`SELECT '/bots/alpha-bot?message=' || message_id FROM bot_owner_posts`)
		}
		f.wantPosts("asked", status+" Spend 20?")
		f.wantOwed("asked", row)
		if !n.Notified || n.Post != status || f.noticed() != 1 || !strings.HasSuffix(f.told(), " -> "+link) {
			t.Errorf("notified = %+v, notices = %q", n, f.told())
		}
		if got := f.count(`SELECT count(*) FROM bot_messages WHERE role = 'bot'`); got != messages {
			t.Errorf("%d messages in its chat, want %d", got, messages)
		}
		f.asks("Budget", "Yes.")
		f.wantPosts("answered", "answered Spend 20?")
		f.wantOwed("answered", "")
		f.closeCards()
		if n := f.count(`SELECT count(*) FROM notification_events WHERE card_closed_at IS NULL`); n != 0 {
			t.Errorf("%d notices still open", n)
		}
	})
}

// A bot's second question in a topic is in Needs you while the first waits: counted behind it in the bot's main chat, and
// posted there, and told, once the first is answered; with one chat for all, both are in the topic's row.
func TestASecondQuestionIsCountedThenPosted(t *testing.T) {
	t.Parallel()
	inBothChats(t, questionsFixture, func(t *testing.T, f *engineFixture, on bool) {
		alpha := f.working("alpha-bot")
		first := f.tells(alpha, "Fence", "@owner cedar or pine?")
		id := first.Topic.ID
		f.clock.Add(time.Minute)
		f.tells(alpha, "Fence", "@owner red or blue?")
		if err := f.e.tendPosts(f.ctx); err != nil { // the first is open still
			t.Fatal(err)
		}
		before := f.noticed()
		if on {
			f.wantPosts("both asked", "posted Fence; waiting Fence")
			f.wantRows("both asked", "decision Fence, Alpha: @owner cedar or pine?")
			f.wantMore("both asked", 1)
		} else {
			f.wantPosts("both asked", "released Fence; released Fence")
			f.wantRows("both asked", "topic Fence, Alpha: Alpha: @owner cedar or pine?\n\nAlpha: @owner red or blue?")
			f.wantMore("both asked", 0)
		}
		f.wantTopic("both asked", id, TopicWaitingOwner, 2)

		f.clock.Add(time.Minute)
		if on {
			post := f.count1(`SELECT id::text FROM bot_owner_posts WHERE status = 'posted'`)
			f.post1("alpha-bot", owner, NewMessage{Text: "Cedar.", PostID: post})
		} else if _, err := f.settles(alpha, id, fmt.Sprint(f.post("alpha-bot", "Cedar.").ID), first.Message.ID); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := f.e.tendPosts(f.ctx); err != nil {
				t.Fatal(err)
			}
		}
		f.wantRows("the first answered", rowKind(on)+" Fence, Alpha: @owner red or blue?")
		f.wantMore("the first answered", 0)
		f.wantTopic("the first answered", id, TopicWaitingOwner, 1)
		told := 0
		if on {
			told = 1
			f.wantPosts("the first answered", "answered Fence; posted Fence")
		} else {
			f.wantPosts("the first answered", "answered Fence; released Fence")
		}
		if got := f.noticed() - before; got != told {
			t.Errorf("%d notices as the second came up, want %d", got, told)
		}
		f.asks("Fence", "Blue.")
		f.wantRows("both answered")
		f.wantPosts("both answered", "answered Fence; answered Fence")
	})
}

func questionFactsFixture(t *testing.T) *engineFixture {
	t.Helper()
	f, _, _ := ownerFixture(t)
	f.e.liveFactsTimeout = 15 * time.Second                                // as in factsFixture
	f.clock.Add(time.Now().UTC().Truncate(time.Second).Sub(f.clock.Now())) // the views ask Postgres for the time
	return f
}

// These tests check how a question in three sources is counted. Read each in turn with its own
// deadline. TestASlowLiveFactIsCutOff exercises all seven reads together under the turn's deadline.
func (f *engineFixture) questionFacts() liveFacts {
	facts := liveFacts{at: f.clock.Now()}
	read := func(src *liveSource[liveItem], name, sql string) {
		ctx, cancel := context.WithTimeout(f.ctx, f.e.liveFactsBudget())
		defer cancel()
		var wg sync.WaitGroup
		readLive(ctx, f.e, &wg, make(chan struct{}, 1), name, src, func(q subbroker.Querier) ([]liveItem, error) {
			return readLiveItems(ctx, q, sql, f.ann)
		})
		wg.Wait()
	}
	read(&facts.needs, "needs_you", liveNeedsSQL)
	read(&facts.posts, "bot posts", livePostsSQL)
	read(&facts.topics, "waiting topics", liveTopicsSQL)
	return facts
}

// The primary bot's live facts have a topic's question once too, wherever it is: posted, behind the bot's open
// decision, urgent there, or with the topic alone.
func TestLiveFactsHaveATopicsQuestionOnce(t *testing.T) {
	t.Parallel()
	f := questionFactsFixture(t)
	want := func(when string, total int, titles ...string) {
		t.Helper()
		got := f.questionFacts().text(nil)
		wantAll(t, when, got, append(titles, fmt.Sprintf("Needs the owner: %d\n", total))...)
	}
	_, turn, _ := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	want("posted", 1, "Spend 20?")
	_, turn, _ = f.question("alpha-bot", "Paint", "Green or blue?", "")
	f.says(turn, "Asked.")
	want("one behind it", 2, "Spend 20?", "Green or blue?")
	_, turn, _ = f.question("alpha-bot", "Pipes", "Shut the water off?", UrgencyUrgent)
	f.says(turn, "Asked.")
	want("an urgent one behind it", 3, "Spend 20?", "Green or blue?", "Pipes")
	f.ownerMain("beta-bot", false)
	_, turn, _ = f.question("beta-bot", "Van", "Rent a van?", "")
	f.says(turn, "Asked.")
	want("of a bot with one chat for all", 4, "Spend 20?", "Green or blue?", "Pipes", "Van")

	// without the view, what the posts and topics have is each there once
	f.breaks("VIEW", "needs_you")
	got := f.questionFacts().text(nil)
	wantAll(t, "without the view", got, "Needs the owner: at least 4; needs_you not checked (read failed)\n", "Spend 20?", "Green or blue?", "Shut the water off?", "Van")
}

// Whatever ends a question in one place ends it in the other.
func TestAQuestionEndsInBothPlaces(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status, note string
		end          func(f *engineFixture, topic, post string) error
	}{
		"dismissed": {PostDismissed, "dismissed", func(f *engineFixture, _, post string) error {
			return f.s.DismissPost(f.ctx, f.ann, owner, "alpha-bot", post)
		}},
		"withdrawn by its post": {PostWithdrawn, "took back its question to the owner: Found a coupon", func(f *engineFixture, _, post string) error {
			return f.s.WithdrawPostWithReason(f.ctx, f.ann, "host-1", f.working("alpha-bot"), post, "Found a coupon")
		}},
		"withdrawn in its topic": {PostWithdrawn, "took back its question to the owner: Found a coupon", func(f *engineFixture, topic, _ string) error {
			_, err := f.withdraws(f.working("alpha-bot"), topic, "Found a coupon", 0)
			return err
		}},
		"settled": {PostAnswered, "", func(f *engineFixture, topic, _ string) error {
			f.clock.Add(time.Minute)
			_, err := f.settles(f.working("beta-bot"), topic, fmt.Sprint(f.post("beta-bot", "Yes, spend the 20.").ID), 0)
			return err
		}},
		"resolved by the owner": {PostDismissed, "Resolved by the owner", func(f *engineFixture, topic, _ string) error {
			_, err := f.s.ResolveTopic(f.ctx, f.ann, topic, "")
			return err
		}},
		"decided by the owner": {PostAnswered, "Resolved by the owner: Spend it", func(f *engineFixture, topic, _ string) error {
			_, err := f.s.ResolveTopic(f.ctx, f.ann, topic, "Spend it")
			return err
		}},
		"resolved by a bot": {PostWithdrawn, "Resolved by @beta-bot", func(f *engineFixture, topic, _ string) error {
			_, err := f.s.HostResolveTopic(f.ctx, f.ann, "host-1", f.working("beta-bot"), topic, "Not needed")
			return err
		}},
		"its bot archived": {PostWithdrawn, "no answer", func(f *engineFixture, _, _ string) error { return f.s.Delete(f.ctx, f.ann, owner, "alpha-bot") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _, _ := ownerFixture(t)
			topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
			f.says(turn, "Asked.")
			if err := c.end(f, topic, n.PostID); err != nil {
				t.Fatal(err)
			}
			f.pass()
			f.wantOwed(name, "")
			f.wantPosts(name, c.status+" Spend 20?")
			v := f.topic(topic)
			if v.Topic.Status == TopicWaitingOwner || len(v.Topic.Asking) != 0 {
				t.Errorf("the topic is %s with %d questions", v.Topic.Status, len(v.Topic.Asking))
			}
			has(t, "the topic", strings.Join(f.notes(topic), "\n"), c.note)
			if err := f.s.DismissPost(f.ctx, f.ann, owner, "alpha-bot", n.PostID); err == nil && c.status != PostDismissed && name != "its bot archived" {
				t.Error("it was dismissed after that")
			}
		})
	}
}

// A chat's turn that asks in a topic has the answer go there, whichever thread it is of.
func TestAChatTurnsQuestionInATopicIsAnsweredThere(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	p := f.tells(f.working("alpha-bot"), "Fence", "@owner cedar or pine?")
	post := f.count1(`SELECT id::text FROM bot_owner_posts`)
	f.post1("alpha-bot", owner, NewMessage{Text: "Cedar.", PostID: post})
	f.wantTopic("answered", p.Topic.ID, TopicOpen, 0)
	v := f.topic(p.Topic.ID)
	if last := v.Messages[len(v.Messages)-1]; last.Sender != SenderOwner || last.Body != "Cedar." {
		t.Errorf("the topic ends with %+v", last)
	}
	f.topicTurn("alpha-bot", p.Topic.ID)
}

// With its topic wakes off the bot has the answer in its background, and the topic has it too and waits no more.
func TestAnAnswerReachesABotThatLeftTheTopic(t *testing.T) {
	t.Parallel()
	f, alpha, _ := ownerFixture(t)
	topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	f.topicWakes("alpha-bot", false)
	f.post1("alpha-bot", owner, NewMessage{Text: "Yes, 20.", PostID: n.PostID})
	f.wantTopic("answered", topic, TopicOpen, 0)
	a := f.atWork(f.queued(alpha.BackgroundThreadID), "agent-bg")
	has(t, "the background's prompt", asks(a.Prompt), "Yes, 20.")
}

// Turned off, the main chat gives the question back to its topic, which waits on.
func TestTurningTheMainChatOffGivesTheQuestionBackToItsTopic(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	topic, turn, _ := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	f.ownerMain("alpha-bot", false)
	f.pass()
	f.wantPosts("off", "released Spend 20?")
	f.wantOwed("off", "topic Budget")
	f.wantTopic("off", topic, TopicWaitingOwner, 1)
	f.asks("Budget", "Yes.")
	f.wantPosts("answered", "answered Spend 20?")
	f.wantOwed("answered", "")
}

// Two servers that tend the posts, and an owner who answers in both places at once, make one post, one notice and
// one answer, and none waits for another for ever.
func TestTwoServersAskAQuestionOnce(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	first := f.asksOwner("alpha-bot", "Which park?")
	topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	before := f.noticed()
	f.post1("alpha-bot", owner, NewMessage{Text: "Maple Park.", PostID: first})
	other := NewEngine(f.s)
	other.Logf = t.Logf
	atOnce(t, func() error { return f.e.tendPosts(f.ctx) }, func() error { return other.tendPosts(f.ctx) },
		func() error { return f.e.tendPosts(f.ctx) }, func() error { return other.tendPosts(f.ctx) })
	f.wantPosts("tended", "answered Which park?; posted Spend 20?")
	if got := f.noticed() - before; got != 1 {
		t.Errorf("%d notices, want 1", got)
	}
	if got := f.count(`SELECT count(*) FROM bot_messages WHERE body LIKE '**Spend 20?%'`); got != 1 {
		t.Errorf("posted %d times", got)
	}
	atOnce(t, func() error {
		_, _, err := f.s.Post(f.ctx, f.ann, owner, "alpha-bot", NewMessage{Text: "Yes.", PostID: n.PostID})
		return err
	}, func() error {
		_, err := f.s.PostTopic(f.ctx, f.ann, owner, CommsPost{Channel: "general", Topic: "Budget", Text: "Yes, 20."})
		return err
	}, func() error { return f.e.tendPosts(f.ctx) }, func() error { return other.tendPosts(f.ctx) })
	f.wantPosts("answered", "answered Which park?; answered Spend 20?")
	f.wantTopic("answered", topic, TopicOpen, 0)
	f.wantOwed("answered", "")
}

// Bots that ask and wake each other in two topics at once each get their question in, with no deadlock.
func TestBotsAskAndWakeEachOtherInExistingTopics(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	// Posting by id avoids the channel lock taken when opening a topic by title.
	fence := f.asks("Fence", "Choose a wood.").Topic.ID
	paint := f.asks("Paint", "Choose a colour.").Topic.ID
	alpha, beta := f.working("alpha-bot"), f.working("beta-bot")

	// Keep both senders' foreign key locks until both posts finish, as if each had
	// just inserted its message when the other tried to lock the bots.
	tx, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM bots WHERE slug IN ('alpha-bot', 'beta-bot') FOR KEY SHARE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	ask := func(turn, topic, other, text string) func() error {
		return func() error {
			p, err := f.s.HostPostTopic(ctx, f.ann, "host-1", turn, CommsPost{Topic: topic, Text: "@" + other + " @owner " + text, New: true, Kind: "money"})
			if err != nil {
				return fmt.Errorf("asking while @%s is posting: %w", other, err)
			}
			if !p.Escalated || len(p.Wakes) != 1 || p.Wakes[0].Bot != other || p.Wakes[0].Status != WakeQueued {
				return fmt.Errorf("wanted a question waking @%s, got %+v", other, p)
			}
			return nil
		}
	}
	atOnce(t, ask(alpha, fence, "beta-bot", "Buy cedar?"), ask(beta, paint, "alpha-bot", "Buy red?"))
	f.wantTopic("fence", fence, TopicWaitingOwner, 1)
	f.wantTopic("paint", paint, TopicWaitingOwner, 1)
}

func TestBotsThatAskInTwoTopicsAtOnceDoNotBlockEachOther(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	for i := range 5 {
		alpha, beta := f.working("alpha-bot"), f.working("beta-bot")
		ask := func(turn, topic, text string) func() error {
			return func() error {
				_, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", turn, CommsPost{Channel: "general", Topic: topic, Text: text, Escalate: true, New: true, Kind: "money"})
				return err
			}
		}
		atOnce(t, ask(alpha, fmt.Sprint("Fence ", i), "@beta-bot and the owner: cedar or pine?"), ask(beta, fmt.Sprint("Paint ", i), "@alpha-bot and the owner: red or blue?"))
		f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE status IN ('running', 'queued')`)
	}
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE topic_message_id IS NOT NULL`); n != 10 {
		t.Errorf("%d records of 10 questions", n)
	}
}

// atOnce runs fns together and fails for each error.
func atOnce(t *testing.T, fns ...func() error) {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, len(fns))
	for _, fn := range fns {
		wg.Go(func() {
			<-start
			errs <- fn()
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

// The posts alone are not read: a topic's question that needs_you has as a decision is not there as a topic too.
func TestLiveFactsWithoutThePostsHaveATopicsQuestionOnce(t *testing.T) {
	t.Parallel()
	f := questionFactsFixture(t)
	_, turn, _ := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	f.ownerMain("beta-bot", false)
	_, turn, _ = f.question("beta-bot", "Van", "Rent a van?", "")
	f.says(turn, "Asked.")
	check := func(when string, facts liveFacts, not string, want ...string) {
		t.Helper()
		got := facts.text(nil)
		wantAll(t, when, got, want...)
		if not != "" && strings.Contains(got, not) {
			t.Errorf("%s: it has %q:\n%s", when, not, got)
		}
	}
	facts := f.questionFacts()
	check("all sources", facts, `"Budget"`, "Needs the owner: 2\n", `"Spend 20?"`, `"Van"`)
	facts.posts.rows, facts.posts.why = nil, "timed out"
	check("no posts", facts, `"Budget"`, "Needs the owner: at least 2; bot posts not checked (timed out)", `"Spend 20?"`, `"Van"`)
	facts.needs.rows, facts.needs.why = nil, "timed out"
	check("nor needs_you", facts, "", "Needs the owner: at least 2; needs_you not checked (timed out), bot posts not checked (timed out)", `"Budget"`, `"Van"`)

	f.breaks("TABLE", "bot_owner_posts")
	check("the read failed", f.questionFacts(), `"Budget"`, "Needs the owner: at least 2; bot posts not checked (read failed)\n", `"Spend 20?"`, `"Van"`)
}

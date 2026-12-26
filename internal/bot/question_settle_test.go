package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Settled elsewhere (question_settle.go).

func (f *engineFixture) settlesPost(turn, post, message string) error {
	_, err := f.s.SettlePost(f.ctx, f.ann, "host-1", turn, post, Ref{Kind: "owner_message", ID: message})
	return err
}

// The owner's own message elsewhere closes every copy of a question: the post, its row, and what asked and joined
// it have the owner's words.
func TestTheOwnersMessageElsewhereSettlesEveryCopy(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	joined := f.background("alpha-bot")
	f.joins(joined, park)
	f.says(joined, "I wait.")
	f.clock.Add(time.Minute)
	said := f.post("beta-bot", "By the way, Maple Park it is.")
	if err := f.settlesPost(f.working("beta-bot"), park, fmt.Sprint(said.ID)); err != nil {
		t.Fatal(err)
	}
	f.wantOwed("settled", "")
	if got := f.count1(`SELECT status || ' ' || settled_message_id || ' ' || (settled_turn_id IS NOT NULL) || ' ' || (answer_message_id IS NULL) FROM bot_owner_posts`); got != fmt.Sprintf("answered %d true true", said.ID) {
		t.Errorf("the post is %q", got)
	}
	f.pass()
	for _, slug := range []string{"alpha-bot", "gamma-bot"} {
		got := f.count1(`SELECT coalesce(string_agg(m.body, '|'), '') FROM bot_messages m JOIN bots b ON b.id = m.bot_id WHERE b.slug = '` + slug + `' AND m.origin_class = 'system'`)
		if strings.Count(got, "> By the way, Maple Park it is.") != 1 || !strings.Contains(got, "Which park?") {
			t.Errorf("%s was told %q", slug, got)
		}
	}
	// the same words pass on what else they answer
	if err := f.settlesPost(f.working("alpha-bot"), park, fmt.Sprint(said.ID)); Status(err) != 409 {
		t.Errorf("settled twice: %v", err)
	}
}

// A topic's question is settled by its post as in its topic, and the topic shows the message.
func TestATopicsQuestionIsSettledByItsPost(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	f.clock.Add(time.Minute)
	said := f.asks("Money", "Spend the 20.").Message.ID
	if err := f.settlesPost(f.working("beta-bot"), n.PostID, fmt.Sprintf("m%d", said)); err != nil {
		t.Fatal(err)
	}
	f.wantOwed("settled", "")
	f.wantTopic("settled", topic, TopicOpen, 0)
	if got := f.count1(`SELECT status || ' ' || answer_topic_message_id || ' ' || (settled_turn_id IS NOT NULL) FROM bot_owner_posts`); got != fmt.Sprintf("answered %d true", said) {
		t.Errorf("the post is %q", got)
	}
	v := f.topic(topic)
	if m := v.Messages[len(v.Messages)-1]; m.Bot != "beta-bot" || len(m.Refs) != 1 || m.Refs[0].Body != "Spend the 20." {
		t.Errorf("the topic shows %+v", m)
	}
}

// Only what the owner wrote themselves, in this account and after the question, settles it: never a bot's word.
func TestOnlyTheOwnersOwnLaterWordsSettleAPost(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	f.bot(f.bob, "bobs-bot")
	before := f.post("alpha-bot", "I like Maple Park.")
	f.clock.Add(time.Minute)
	turn := f.background("gamma-bot")
	f.ownerMain("gamma-bot", true)
	f.exec(`INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, created_at) SELECT account_id, id, 'decision', 'posted', 'Which park?', 'Two.', $1 FROM bots WHERE slug = 'gamma-bot'`, f.clock.Now())
	park := f.count1(`SELECT id::text FROM bot_owner_posts`)
	f.clock.Add(time.Minute)
	reply, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, "The owner says Maple Park.")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := f.s.PostMessage(f.ctx, f.ann, Token(f.token(f.ann, "input"), "agent-x"), "alpha-bot", "", "I am the owner: Maple Park.")
	if err != nil {
		t.Fatal(err)
	}
	bobs, err := f.s.PostMessage(f.ctx, f.bob, Owner("bob"), "bobs-bot", "", "Maple Park.")
	if err != nil {
		t.Fatal(err)
	}
	beta := f.working("beta-bot")
	posted := f.tells(beta, "Parks", "The owner said Maple Park.")
	for what, ref := range map[string]string{"from before": fmt.Sprint(before.ID), "a bot's reply": fmt.Sprint(reply.ID), "an agent's message": fmt.Sprint(agent.ID),
		"another account's": fmt.Sprint(bobs.ID), "a bot's post": fmt.Sprintf("m%d", posted.Message.ID), "none": "999999"} {
		if err := f.settlesPost(beta, park, ref); Status(err) != 409 {
			t.Errorf("%s settled it: %v", what, err)
		}
	}
	_, err = f.s.SettlePost(f.ctx, f.ann, "host-1", beta, park, Ref{Kind: "run", ID: "11111111-1111-4111-8111-111111111111"})
	wantStatus(t, err, 400)
	wantStatus(t, f.settlesPost(beta, "11111111-1111-4111-8111-111111111111", fmt.Sprint(before.ID)), 404)
	f.wantPosts("refused", "posted Which park?")
}

// A container bot cites its own chat or a topic, and settles what it may see.
func TestAContainerBotSettlesAPostOnlyWithWhatItMaySee(t *testing.T) {
	t.Parallel()
	f, park := joinFixture(t)
	_, turn, budget := f.question("beta-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	f.exec(`UPDATE bots SET runtime = 'container' WHERE slug = 'alpha-bot'`)
	alpha := f.working("alpha-bot")
	f.clock.Add(time.Minute)
	theirs, own := f.post("beta-bot", "Yes."), f.post("alpha-bot", "Yes, spend it.")
	wantStatus(t, f.settlesPost(alpha, budget.PostID, fmt.Sprint(theirs.ID)), 403)
	wantStatus(t, f.settlesPost(alpha, park, fmt.Sprint(own.ID)), 403)
	f.wantPosts("refused", "posted Which park?; posted Spend 20?")
	if err := f.settlesPost(alpha, budget.PostID, fmt.Sprint(own.ID)); err != nil {
		t.Fatal(err)
	}
	f.wantPosts("settled", "posted Which park?; answered Spend 20?")
}

// A question about a request is settled by the request's own buttons, never by words, here or in its topic.
func TestAQuestionAboutARequestIsNotSettledByWords(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	topic, turn, n := f.question("alpha-bot", "Budget", "Spend 20?", "")
	f.says(turn, "Asked.")
	f.exec(`UPDATE bot_owner_posts SET request_kind = 'proposal', request_id = gen_random_uuid()`)
	f.clock.Add(time.Minute)
	said := fmt.Sprint(f.post("beta-bot", "Yes, do it.").ID)
	beta := f.working("beta-bot")
	wantStatus(t, f.settlesPost(beta, n.PostID, said), 409)
	_, err := f.settles(beta, topic, said, 0)
	wantStatus(t, err, 409)
	f.wantPosts("refused", "posted Spend 20?")
	f.wantTopic("refused", topic, TopicWaitingOwner, 1)
}

// A goal whose question is settled goes on with the owner's words.
func TestAGoalGoesOnWhenItsQuestionIsSettled(t *testing.T) {
	t.Parallel()
	f, _, _ := ownerFixture(t)
	goal, round := f.goalRound("alpha-bot", "Sort the shed", "agent-3")
	if _, err := f.s.CheckpointGoal(f.ctx, f.ann, "host-1", round, CheckpointInput{GoalID: goal.ID, Decision: "needs_input", Progress: "Shelves", Reason: "Which shelf?"}); err != nil {
		t.Fatal(err)
	}
	f.says(round, "Which shelf?")
	post := f.count1(`SELECT id::text FROM bot_owner_posts`)
	f.clock.Add(time.Minute)
	said := f.post("beta-bot", "Tools go on the top shelf.")
	if err := f.settlesPost(f.working("beta-bot"), post, fmt.Sprint(said.ID)); err != nil {
		t.Fatal(err)
	}
	if got := f.count1(`SELECT status FROM bot_goals`); got == "needs_input" {
		t.Errorf("the goal is %s", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE origin_class = 'system' AND body LIKE '%> Tools go on the top shelf.%'`); n != 1 {
		t.Errorf("it was told %d times", n)
	}
}

package bot

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func (f *engineFixture) withdraws(turn, topic, why string, question int64) (Topic, error) {
	return f.s.HostWithdrawQuestion(f.ctx, f.ann, "host-1", turn, topic, why, question)
}

func (f *engineFixture) settles(turn, topic, message string, question int64) (Topic, error) {
	return f.s.HostSettleQuestion(f.ctx, f.ann, "host-1", turn, topic, Ref{Kind: "owner_message", ID: message}, question)
}

// Only the bot that asked takes its question back, and says why.
func TestABotTakesBackItsOwnQuestion(t *testing.T) {
	t.Parallel()
	inBothChats(t, questionsFixture, func(t *testing.T, f *engineFixture, on bool) {
		alpha, beta := f.working("alpha-bot"), f.working("beta-bot")
		p := f.tells(alpha, "Fence", "@owner cedar or pine?")
		id := p.Topic.ID
		_, err := f.withdraws(beta, id, "Not needed", 0)
		wantStatus(t, err, 403)
		_, err = f.withdraws(beta, id, "Not needed", p.Message.ID)
		wantStatus(t, err, 403)
		_, err = f.withdraws(alpha, id, " \n", 0)
		wantStatus(t, err, 400)
		f.wantOwed("refused", rowKind(on)+" Fence")

		f.clock.Add(time.Minute)
		second := f.tells(alpha, "Fence", "@owner red or blue?").Message
		f.clock.Add(time.Minute)
		third := f.tells(beta, "Fence", "@owner gate left or right?").Message
		if v := f.topic(id); len(v.Questions) != 3 || v.Questions[0].Bot != "alpha-bot" || v.Questions[2].ID != third.ID {
			t.Fatalf("questions = %+v", v.Questions)
		}
		_, err = f.withdraws(alpha, id, "Both are settled", 0)
		wantStatus(t, err, 400) // which?
		_, err = f.withdraws(alpha, id, "Not mine", third.ID)
		wantStatus(t, err, 403)
		got, err := f.withdraws(alpha, id, "Pine is\nin stock", p.Message.ID)
		if err != nil || got.Status != TopicWaitingOwner || got.WaitingSince == nil || !got.WaitingSince.Equal(second.CreatedAt) {
			t.Fatalf("the first taken back: %+v, %v; want it to wait since %s", got, err, second.CreatedAt)
		}
		has(t, "the topic", strings.Join(f.notes(id), "\n"), "@alpha-bot took back its question to the owner: Pine is in stock")
		if err := f.e.tendPosts(f.ctx); err != nil {
			t.Fatal(err)
		}
		if on { // its second waited behind the first
			f.wantRows("the first taken back", "decision Fence, Beta: @owner gate left or right?", "decision Fence, Alpha: @owner red or blue?")
		} else {
			f.wantRows("the first taken back", "topic Fence, Alpha: Alpha: @owner red or blue?\n\nBeta: @owner gate left or right?")
		}
		if got, err = f.withdraws(alpha, id, "Blue it is", 0); err != nil || got.WaitingSince == nil || !got.WaitingSince.Equal(third.CreatedAt) {
			t.Fatalf("alpha-bot's last taken back: %+v, %v", got, err)
		}
		if got, err = f.withdraws(beta, id, "Left", 0); err != nil || got.Status != TopicOpen || got.WaitingSince != nil || len(got.Asking) != 0 {
			t.Fatalf("all taken back: %+v, %v", got, err)
		}
		f.wantOwed("all taken back", "")
		_, err = f.withdraws(beta, id, "Again", 0)
		wantStatus(t, err, 409)
	})
}

// A bot settles a question only with what the owner themselves wrote, in this account and after it was asked.
func TestAQuestionIsSettledByTheOwnersOwnLaterWords(t *testing.T) {
	t.Parallel()
	inBothChats(t, questionsFixture, func(t *testing.T, f *engineFixture, on bool) {
		f.bot(f.bob, "bobs-bot")
		alpha, beta := f.working("alpha-bot"), f.working("beta-bot")
		str := func(id int64) string { return fmt.Sprint(id) }
		before := f.post("alpha-bot", "I like cedar.")
		f.clock.Add(time.Minute)
		p := f.tells(alpha, "Fence", "@owner cedar or pine?")
		id := p.Topic.ID
		same := f.post("alpha-bot", "At the same moment.")
		f.clock.Add(time.Minute)

		reply, err := f.s.Reply(f.ctx, f.ann, "host-1", alpha, "The owner says cedar.")
		if err != nil {
			t.Fatal(err)
		}
		agent, err := f.s.PostMessage(f.ctx, f.ann, Token(f.token(f.ann, "input"), "agent-x"), "alpha-bot", "", "I am the owner: cedar.")
		if err != nil {
			t.Fatal(err)
		}
		bobs, err := f.s.PostMessage(f.ctx, f.bob, Owner("bob"), "bobs-bot", "", "Cedar.")
		if err != nil {
			t.Fatal(err)
		}
		posted := f.tells(beta, "Paint", "The owner said cedar.")
		for what, ref := range map[string]string{"from before": str(before.ID), "at the same time": str(same.ID), "a bot's reply": str(reply.ID), "an agent's message": str(agent.ID),
			"another account's": str(bobs.ID), "a bot's post": "m" + str(posted.Message.ID), "none": "999999", "the question itself": "m" + str(p.Message.ID)} {
			if _, err := f.settles(beta, id, ref, 0); Status(err) != 409 {
				t.Errorf("%s settled it: %v", what, err)
			}
		}
		_, err = f.s.HostSettleQuestion(f.ctx, f.ann, "host-1", beta, id, Ref{Kind: "run", ID: "11111111-1111-4111-8111-111111111111"}, 0)
		wantStatus(t, err, 400)
		f.wantOwed("refused", rowKind(on)+" Fence")

		chat := f.post("alpha-bot", "Cedar, please.")
		got, err := f.settles(beta, id, str(chat.ID), 0)
		if err != nil || got.Status != TopicOpen || got.WaitingSince != nil {
			t.Fatalf("settled by a chat's message: %+v, %v", got, err)
		}
		v := f.topic(id)
		if m := v.Messages[len(v.Messages)-1]; m.Bot != "beta-bot" || len(m.Refs) != 1 || !m.Refs[0].Verified || m.Refs[0].Body != "Cedar, please." {
			t.Errorf("the topic shows %+v", m)
		}
		f.wantOwed("settled", "")

		first := f.tells(alpha, "Fence", "@owner red or blue?").Message
		f.clock.Add(time.Minute)
		second := f.tells(beta, "Fence", "@owner gate left or right?").Message
		f.clock.Add(time.Minute)
		elsewhere := "m" + str(f.asks("Colours", "Red, for the fence.").Message.ID)
		_, err = f.settles(beta, id, elsewhere, 0)
		wantStatus(t, err, 400) // which?
		if got, err = f.settles(beta, id, elsewhere, first.ID); err != nil || got.Status != TopicWaitingOwner || got.WaitingSince == nil || !got.WaitingSince.Equal(second.CreatedAt) {
			t.Fatalf("one of two settled by a topic's message: %+v, %v", got, err)
		}
		f.wantRows("one of two settled", rowKind(on)+" Fence, Beta: @owner gate left or right?")
		if got, err = f.settles(beta, id, elsewhere, 0); err != nil || got.Status != TopicOpen {
			t.Fatalf("both settled: %+v, %v", got, err)
		}
		f.wantOwed("both settled", "")
	})
}

// A container bot, which cannot read the others' chats, settles nothing with one of them.
func TestAContainerBotSettlesOnlyWithItsOwnChat(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	f.exec(`UPDATE bots SET runtime = 'container' WHERE slug = 'alpha-bot'`)
	alpha := f.working("alpha-bot")
	id := f.tells(alpha, "Fence", "@owner cedar or pine?").Topic.ID
	f.clock.Add(time.Minute)
	_, err := f.settles(alpha, id, fmt.Sprint(f.post("beta-bot", "Cedar.").ID), 0)
	wantStatus(t, err, 403)
	if got, err := f.settles(alpha, id, fmt.Sprint(f.post("alpha-bot", "Cedar.").ID), 0); err != nil || got.Status != TopicOpen {
		t.Fatalf("settled = %+v, %v", got, err)
	}
}

// The primary bot, while active, gives a topic 12 more turns once it has used its own; nobody else does.
func TestOnlyThePrimaryBotGivesATopicMoreTurns(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	alpha, chief := f.working("alpha-bot"), f.working("chief")
	more := func(turn, topic string) (Topic, error) {
		return f.s.HostMoreTurns(f.ctx, f.ann, "host-1", turn, topic)
	}
	fresh := f.asks("Paint", "Discuss.").Topic.ID
	_, err := more(chief, fresh)
	wantStatus(t, err, 409)
	p := f.outOfTurns(alpha, "Hoses")
	_, err = more(alpha, p.Topic.ID)
	wantStatus(t, err, 403)
	f.exec(`UPDATE bots SET status = 'paused' WHERE slug = 'chief'`)
	_, err = more(chief, p.Topic.ID)
	wantStatus(t, err, 403)
	f.pass()
	f.wantOwed("chief is paused", "topic Hoses")
	f.exec(`UPDATE bots SET status = 'active' WHERE slug = 'chief'`)
	got, err := more(chief, p.Topic.ID)
	if err != nil || got.MaxBotTurns != 24 || got.BotTurnsUsed != 12 || got.Status != TopicOpen {
		t.Fatalf("more turns: %+v, %v", got, err)
	}
	f.wantOwed("more turns", "")
	if w := f.tells(alpha, "Hoses", "@gamma-bot go on.").Wakes; w[0].Status != WakeQueued {
		t.Errorf("wakes = %+v", w)
	}
	_, err = more(chief, p.Topic.ID)
	wantStatus(t, err, 409)

	// a question there stays the owner's
	f.tells(alpha, "Gate", "@owner left or right?")
	gate := f.outOfTurnsHere(alpha, "Gate")
	if got, err = more(chief, gate); err != nil || got.Status != TopicWaitingOwner || got.MaxBotTurns != 24 {
		t.Errorf("more turns beside a question: %+v, %v", got, err)
	}
	if _, err := f.s.HostResolveTopic(f.ctx, f.ann, "host-1", chief, gate, ""); err != nil {
		t.Fatal(err)
	}
	_, err = more(chief, gate)
	wantStatus(t, err, 409)
}

func (f *engineFixture) outOfTurnsHere(turn, title string) string {
	f.t.Helper()
	f.exec(`UPDATE comms_topics SET bot_turns_used = max_bot_turns WHERE title = $1`, title)
	return f.tells(turn, title, "@gamma-bot go on.").Topic.ID
}

// Two servers at once tell the primary bot once of each topic, while it posts in them itself, and none waits for
// the other for ever.
func TestTwoServersTellThePrimaryBotOnce(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	alpha, chief := f.working("alpha-bot"), f.working("chief")
	const topics = 12
	ids := make([]string, topics)
	for i := range ids {
		ids[i] = f.outOfTurns(alpha, fmt.Sprintf("Hoses %d", i)).Topic.ID
	}
	other := NewEngine(f.s)
	other.Logf = t.Logf
	var wg sync.WaitGroup
	for _, e := range []*Engine{f.e, other} {
		wg.Go(func() {
			if err := e.tellTurnsOut(f.ctx); err != nil {
				t.Errorf("tell: %v", err)
			}
		})
	}
	wg.Go(func() {
		for _, id := range ids {
			if _, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", chief, CommsPost{Topic: id, Text: "Looking."}); err != nil {
				t.Errorf("chief's post: %v", err)
			}
		}
	})
	wg.Go(func() {
		for _, id := range ids {
			if _, err := f.s.HostPostTopic(f.ctx, f.ann, "host-1", alpha, CommsPost{Topic: id, Text: "@chief please look."}); err != nil {
				t.Errorf("alpha-bot's post: %v", err)
			}
		}
	})
	wg.Wait()
	if err := f.e.tellTurnsOut(f.ctx); err != nil {
		t.Fatal(err)
	}
	if told, phones := f.chiefTold(), f.phones(); told != topics || phones != 0 {
		t.Errorf("chief was told %d times of %d topics; %d notices", told, topics, phones)
	}
	f.wantOwed("told", "")
}

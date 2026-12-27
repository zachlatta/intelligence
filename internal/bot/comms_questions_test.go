package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// questionsFixture is commsFixture with the bots' own names, and chief as the account's primary bot, in Channels too.
func questionsFixture(t *testing.T) *engineFixture {
	t.Helper()
	f := commsFixture(t)
	f.bot(f.ann, "chief")
	f.topicWakes("chief", true)
	f.exec(`UPDATE bots SET name = initcap(split_part(slug, '-', 1)), is_primary = false`)
	f.exec(`UPDATE bots SET is_primary = true WHERE slug = 'chief'`)
	return f
}

// outOfTurns is a topic by that title whose bots have used its turns, where turn's bot asks gamma-bot to go on.
func (f *engineFixture) outOfTurns(turn, title string) CommsPosted {
	f.t.Helper()
	id := f.asks(title, "Discuss.").Topic.ID
	f.exec(`UPDATE comms_topics SET bot_turns_used = max_bot_turns WHERE id = $1`, id)
	return f.tells(turn, title, "@gamma-bot go on.")
}

// askedOfOwner is what the topics' rows of Needs you show: "asker: detail".
func (f *engineFixture) askedOfOwner() string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(asker || ': ' || detail, E'\n' ORDER BY title), '') FROM needs_you WHERE kind = 'topic'`)
}

// chiefTold is how often chief was told that a topic is out of turns, and phones how many notices the owner had.
func (f *engineFixture) chiefTold() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM bot_messages m JOIN bots b ON b.id = m.bot_id WHERE b.slug = 'chief' AND m.role = 'user' AND m.origin_class <> 'owner' AND m.body LIKE 'A topic in Channels has used%'`)
}

func (f *engineFixture) phones() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM notification_events`) + len(f.push.msgs)
}

// What the topic asks stays what Needs you and the phone say it asks, whoever writes there since.
func TestAQuestionStaysWhateverIsSaidSince(t *testing.T) {
	t.Parallel()
	inBothChats(t, questionsFixture, func(t *testing.T, f *engineFixture, on bool) {
		id := f.asks("Fence", "@alpha-bot plan it").Wakes[0].TurnID
		f.atWork(id, "agent-1")
		f.clock.Add(time.Minute)
		f.notify(id, Notice{Title: "Which wood?", Body: "Cedar or pine?", Reason: ReasonDecision})
		beta, gamma := f.working("beta-bot"), f.working("gamma-bot")
		for i, turn := range []string{beta, gamma, beta} {
			f.clock.Add(time.Minute)
			f.tells(turn, "Fence", fmt.Sprintf("Noted %d.", i))
		}
		question, second := "topic Fence, Alpha: **Which wood?**\n\nCedar or pine?", []string{"topic Fence, Alpha: Alpha: **Which wood?**\n\nCedar or pine?\n\nBeta: @owner red or blue?"}
		if on { // each in the main chat of the bot that asked
			question = "decision Which wood?, Alpha: Cedar or pine?"
			second = []string{"decision Fence, Beta: @owner red or blue?", question}
		}
		f.wantRows("asked", question)
		if got := f.count1(`SELECT string_agg(title || ' ' || body, '; ') FROM notification_events`); !strings.Contains(got, "Which wood?") || strings.Contains(got, "Noted") {
			t.Errorf("the phone was told %q", got)
		}
		since := f.count1(`SELECT waiting_since::text FROM comms_topics`)
		f.clock.Add(time.Minute)
		f.tells(beta, "Fence", "@owner red or blue?")
		f.wantRows("with a second question", second...)
		if got := f.count1(`SELECT waiting_since::text FROM comms_topics`); got != since {
			t.Errorf("it waits since %s, want %s", got, since)
		}
		f.asks("Fence", "Cedar, and blue.")
		f.wantOwed("answered", "")
	})
}

// That bots' turns are used up is for the primary bot, once; the owner is asked nothing.
func TestOutOfTurnsIsForThePrimaryBotOnce(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	alpha := f.working("alpha-bot")
	p := f.outOfTurns(alpha, "Hoses")
	f.pass()
	f.wantOwed("out of turns", "")
	f.tells(alpha, "Hoses", "@gamma-bot please?")
	f.pass()
	if told, phones := f.chiefTold(), f.phones(); told != 1 || phones != 0 || p.Topic.Status != TopicOpen {
		t.Fatalf("chief was told %d times, %d notices, the topic is %s", told, phones, p.Topic.Status)
	}
	has(t, "what chief was told", f.count1(`SELECT string_agg(body, '') FROM bot_messages WHERE body LIKE 'A topic in Channels has used%'`),
		`"Hoses"`, "general", p.Topic.ID, "Not woken: ", "gamma-bot", "comms turns "+p.Topic.ID)
	f.wantOwed("asked again", "")
	// the owner's post makes room, and the next time it runs out is another
	f.asks("Hoses", "Go on.")
	f.exec(`UPDATE comms_topics SET bot_turns_used = max_bot_turns WHERE id = $1`, p.Topic.ID)
	f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now(), settled_at = now(), outcome = 'canceled' WHERE kind = 'comms'`)
	f.tells(alpha, "Hoses", "@gamma-bot once more?")
	f.pass()
	if told := f.chiefTold(); told != 2 {
		t.Errorf("chief was told %d times of two times it ran out", told)
	}
}

// A question in a topic that has no turns left either still waits on the owner, and is what they see.
func TestAQuestionInATopicOutOfTurnsStaysTheOwners(t *testing.T) {
	t.Parallel()
	inBothChats(t, questionsFixture, func(t *testing.T, f *engineFixture, on bool) {
		alpha := f.working("alpha-bot")
		f.tells(alpha, "Hoses", "@owner long or short?")
		f.exec(`UPDATE comms_topics SET bot_turns_used = max_bot_turns`)
		f.clock.Add(time.Minute)
		f.tells(alpha, "Hoses", "@gamma-bot measure it.")
		f.pass()
		f.wantRows("out of turns", rowKind(on)+" Hoses, Alpha: @owner long or short?")
		if n := f.chiefTold(); n != 1 {
			t.Errorf("chief was told %d times", n)
		}
	})
}

// Where no primary bot can be told, the owner is, in words that say what is the matter.
func TestOutOfTurnsWaitsOnTheOwnerWithNoPrimaryBotToTell(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ before, after, want string }{
		"none":           {`UPDATE bots SET is_primary = false`, ``, "waiting for the owner"},
		"paused":         {`UPDATE bots SET status = 'paused' WHERE slug = 'chief'`, ``, "waiting for the owner"},
		"not let in":     {`UPDATE bots SET comms_wakes_enabled = false WHERE slug = 'chief'`, ``, "waiting for the owner"},
		"paused between": {``, `UPDATE bots SET status = 'paused' WHERE slug = 'chief'`, "no primary bot can be told now"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := questionsFixture(t)
			alpha := f.working("alpha-bot")
			f.exec(c.before + `;`)
			f.outOfTurns(alpha, "Hoses")
			f.exec(c.after + `;`)
			f.pass()
			f.pass()
			got := f.askedOfOwner()
			if !strings.HasPrefix(got, "Channels: Topic paused at 12/12 bot turns") || !strings.Contains(got, c.want) || !strings.Contains(got, "gamma-bot") || f.chiefTold() != 0 {
				t.Errorf("Needs you has %q, chief was told %d times", got, f.chiefTold())
			}
			f.wantOwed("out of turns", "topic Hoses")
			f.asks("Hoses", "Go on.")
			f.wantOwed("answered", "")
		})
	}
}

// What the owner asked a bot for, and that ends in a topic out of turns, does not wait on them: the bot they
// asked hears how it ended.
func TestWorkThatEndsInATopicOutOfTurnsIsOver(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	f.ownerMain("alpha-bot", true)
	asked := f.post1("alpha-bot", owner, NewMessage{Text: "Book the ferry"})
	f.atWork(asked.TurnID, "agent-main")
	beta := f.tells(asked.TurnID, "Ferry", "@beta-bot book it").Wakes[0].TurnID
	f.says(asked.TurnID, "On it.")
	f.exec(`UPDATE comms_topics SET bot_turns_used = max_bot_turns`)
	f.atWork(beta, "agent-b")
	f.says(beta, "@gamma-bot is it open?")
	for range 3 {
		f.clock.Add(silentAfter + time.Minute)
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM bot_messages m JOIN bots b ON b.id = m.bot_id WHERE m.untold AND b.slug = 'alpha-bot'`); n != 1 {
		t.Errorf("alpha-bot was woken %d times with the outcome, want once", n)
	}
	f.wantOwed("out of turns", "")
}

// The server before this one goes on with the new columns there, which it does not know: its writes to
// comms_topics, verbatim.
func TestThePreviousServersTopicsHaveTheirQuestion(t *testing.T) {
	t.Parallel()
	f := questionsFixture(t)
	const previousSave = `UPDATE comms_topics SET status = $2, owner_bot_id = nullif($3, '')::uuid, bot_turns_used = $4, max_bot_turns = $5, last_message_at = $6,
			waiting_since = CASE WHEN $2 <> 'waiting_owner' THEN NULL WHEN status = 'waiting_owner' THEN waiting_since ELSE $6 END,
			resolved_at = CASE WHEN $2 = 'resolved' THEN coalesce(resolved_at, $6) END
		WHERE id = $1`
	id := f.asks("Fence", "Plan it.").Topic.ID
	says := func(slug, text, status string) {
		t.Helper()
		f.clock.Add(time.Minute)
		f.exec(`INSERT INTO comms_messages (account_id, topic_id, sender_type, sender_bot_id, body, created_at) SELECT $1, $2, 'bot', id, $4, $5 FROM bots WHERE slug = $3`, f.ann, id, slug, text, f.clock.Now())
		f.exec(previousSave, id, status, "", 3, 12, f.clock.Now())
	}
	wants := func(when, want string) {
		t.Helper()
		if got := f.askedOfOwner(); got != want {
			t.Errorf("%s: Needs you has %q, want %q", when, got, want)
		}
	}
	says("alpha-bot", "@owner cedar or pine?", "waiting_owner")
	says("beta-bot", "Noted.", "waiting_owner")
	wants("asked", "Alpha: @owner cedar or pine?")
	says("beta-bot", "Go on.", "open")
	wants("answered", "")
	if n := f.count(`SELECT cardinality(asking_message_ids) FROM comms_topics`); n != 0 {
		t.Errorf("%d questions left in an open topic", n)
	}
	says("beta-bot", "@owner red or blue?", "waiting_owner")
	says("alpha-bot", "Noted.", "waiting_owner")
	wants("asked again", "Beta: @owner red or blue?")
	f.exec(previousSave, id, "resolved", "", 3, 12, f.clock.Now())
	wants("resolved", "")
}

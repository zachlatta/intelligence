package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const quietTopics = "## Your quiet topics"

// opens has the bot slug open a topic of general by each title, a minute apart, in a turn that then ends.
func (f *engineFixture) opens(slug string, titles ...string) (ids []string) {
	f.t.Helper()
	turn := f.working(slug)
	for _, title := range titles {
		f.clock.Add(time.Minute)
		ids = append(ids, f.tells(turn, title, "Looking at "+title+".").Topic.ID)
	}
	f.endTurnNow(turn)
	return ids
}

func (f *engineFixture) endTurnNow(turn string) {
	f.t.Helper()
	f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $2, settled_at = $2 WHERE id = $1`, turn, f.clock.Now())
}

// chats has the owner say something to slug, and is what the turn that answers is told; the turn then ends.
func (f *engineFixture) chats(slug string) string {
	f.t.Helper()
	id := f.say(slug, "", "Anything new?")
	f.pass()
	_, a, ok := f.started(id)
	if !ok {
		f.t.Fatalf("the turn of %s has not started", slug)
	}
	f.endTurnNow(id)
	return a.TurnPrompt
}

// Once a day a bot is shown its silent open topics, in a turn it has anyway; nothing is started or closed for it.
func TestABotIsShownItsQuietTopicsOnceADay(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	ids := f.opens("alpha-bot", "Hoses", "Pipes")
	turns := f.count(`SELECT count(*) FROM bot_turns`)
	if got := f.chats("alpha-bot"); strings.Contains(got, quietTopics) {
		t.Fatalf("shown on the day they were opened:\n%s", got)
	}
	f.clock.Add(25 * time.Hour)
	for range 3 {
		f.pass()
	}
	if n := f.count(`SELECT count(*) FROM bot_turns`); n != turns+1 {
		t.Fatalf("%d turns, want %d: quiet topics start none", n, turns+1)
	}
	got := f.chats("alpha-bot")
	has(t, "the turn", got, quietTopics, `"Hoses"`, `"Pipes"`, `"Looking at Hoses."`,
		"`intelligence bot comms resolve "+ids[0]+" --decision <summary>`", "`intelligence bot comms resolve "+ids[1]+" --decision <summary>`")
	if strings.Index(got, "Hoses") > strings.Index(got, "Pipes") {
		t.Errorf("not oldest first:\n%s", got)
	}
	if n := f.count(`SELECT cardinality(idle_topic_ids) FROM bot_turns ORDER BY created_at DESC LIMIT 1`); n != 2 {
		t.Errorf("the turn records %d topics, want 2", n)
	}
	f.clock.Add(time.Minute)
	if got := f.chats("alpha-bot"); strings.Contains(got, quietTopics) {
		t.Errorf("shown twice in a day:\n%s", got)
	}
	f.clock.Add(24 * time.Hour)
	has(t, "the next day's turn", f.chats("alpha-bot"), quietTopics)
	for _, id := range ids {
		if s := f.topic(id).Topic.Status; s != TopicOpen {
			t.Errorf("topic %s is %s: the server closes none", id, s)
		}
	}
	// the command it is given works, and the topic is shown no more
	turn := f.working("alpha-bot")
	if _, err := f.s.HostResolveTopic(f.ctx, f.ann, "host-1", turn, ids[0], "Fixed"); err != nil {
		t.Fatal(err)
	}
	f.endTurnNow(turn)
	f.clock.Add(24 * time.Hour)
	if got := f.chats("alpha-bot"); strings.Contains(got, "Hoses") || !strings.Contains(got, "Pipes") {
		t.Errorf("after Hoses is resolved:\n%s", got)
	}
}

// The day is the owner's, so a routine at the same time each day is shown them each day, however its start wavers.
func TestQuietTopicsAreShownOnEachOfTheOwnersDays(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	f.opens("alpha-bot", "Hoses")
	f.clock.Add(26 * time.Hour)
	has(t, "the first day", f.chats("alpha-bot"), quietTopics)
	f.clock.Add(24*time.Hour - time.Minute)
	has(t, "a minute earlier the next day", f.chats("alpha-bot"), quietTopics)
}

// Only a topic that is open, silent, with nobody at work in it and the bot's own is shown to it.
func TestWhichQuietTopicsABotIsShown(t *testing.T) {
	t.Parallel()
	carriedBy := func(f *engineFixture, topic, slug string) {
		f.exec(`UPDATE comms_topics SET owner_bot_id = (SELECT id FROM bots WHERE slug = $2) WHERE id = $1`, topic, slug)
	}
	wakes := func(f *engineFixture, topic, status string) {
		f.exec(`INSERT INTO bot_threads (account_id, bot_id, title, created_by, created_at, archived_at, topic_id)
			SELECT $1, id, 'Hoses', 'comms', $3, $3, $2 FROM bots WHERE slug = 'gamma-bot'`, f.ann, topic, f.clock.Now())
		f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, topic_id, kind, model_class, status, host, runtime, agent_id, created_by, created_at, started_at, finished_at, settled_at)
			SELECT h.account_id, h.bot_id, h.id, h.topic_id, h.topic_id, 'comms', 'background', $2, 'host-1', 'paseo', 'agent-g', 'bot:beta-bot:turn:x', $3, $3, e.at, e.at
			FROM bot_threads h, (SELECT CASE WHEN $2 = 'succeeded' THEN $3::timestamptz END AS at) e WHERE h.topic_id = $1`, topic, status, f.clock.Now())
	}
	for name, c := range map[string]struct {
		opener string
		change func(f *engineFixture, topic string)
		want   bool
	}{
		"its own": {"alpha-bot", nil, true},
		"another's that it carries": {"beta-bot", func(f *engineFixture, topic string) {
			carriedBy(f, topic, "alpha-bot")
		}, true},
		"another's":              {"beta-bot", nil, false},
		"its own, now another's": {"alpha-bot", func(f *engineFixture, topic string) { carriedBy(f, topic, "beta-bot") }, true},
		"carried by an archived bot": {"alpha-bot", func(f *engineFixture, topic string) {
			carriedBy(f, topic, "beta-bot")
			f.archive("beta-bot")
		}, true},
		"an archived bot's own": {"beta-bot", func(f *engineFixture, topic string) {
			carriedBy(f, topic, "beta-bot")
			f.archive("beta-bot")
		}, false},
		"waiting on the owner": {"alpha-bot", func(f *engineFixture, topic string) {
			turn := f.working("beta-bot")
			f.tells(turn, "Hoses", "@owner long or short?")
			f.endTurnNow(turn)
		}, false},
		"waiting on a question it joined": {"alpha-bot", func(f *engineFixture, topic string) {
			turn := f.working("beta-bot")
			q := f.tells(turn, "Lengths", "@owner long or short?")
			f.endTurnNow(turn)
			join := f.asks(topic, "@alpha-bot check the length.").Wakes[0].TurnID
			f.atWork(join, "agent-check")
			f.joins(join, q.record.ID)
			f.endTurnNow(join)
			f.wantTopic("joined", topic, TopicOpen, 0)
		}, false},
		"resolved": {"alpha-bot", func(f *engineFixture, topic string) {
			if _, err := f.s.ResolveTopic(f.ctx, f.ann, topic, "Done"); err != nil {
				f.t.Fatal(err)
			}
		}, false},
		"a turn waits in it": {"alpha-bot", func(f *engineFixture, topic string) { wakes(f, topic, "queued") }, false},
		"a turn runs in it":  {"alpha-bot", func(f *engineFixture, topic string) { wakes(f, topic, "running") }, false},
		"a turn ended in it": {"alpha-bot", func(f *engineFixture, topic string) { wakes(f, topic, "succeeded") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := commsFixture(t)
			topic := f.opens(c.opener, "Hoses")[0]
			if c.change != nil {
				c.change(f, topic)
			}
			before := f.topic(topic).Topic.Status
			f.clock.Add(25 * time.Hour)
			if got := f.chats("alpha-bot"); strings.Contains(got, quietTopics) != c.want {
				t.Errorf("shown: %v, want %v:\n%s", !c.want, c.want, got)
			}
			if s := f.topic(topic).Topic.Status; s != before {
				t.Errorf("the topic went from %s to %s", before, s)
			}
		})
	}
	t.Run("spoken in within the day", func(t *testing.T) {
		t.Parallel()
		f := commsFixture(t)
		f.opens("alpha-bot", "Hoses", "Pipes")
		f.clock.Add(20 * time.Hour)
		f.opens("beta-bot", "Hoses")
		f.clock.Add(5 * time.Hour)
		if got := f.chats("alpha-bot"); strings.Contains(got, `"Hoses"`) || !strings.Contains(got, `"Pipes"`) {
			t.Errorf("shown:\n%s", got)
		}
	})
}

// Past the cap only the oldest are shown, with how many more there are.
func TestQuietTopicsAreCappedOldestFirst(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	var titles []string
	for i := range maxIdleTopics + 2 {
		titles = append(titles, fmt.Sprintf("Topic %d", i))
	}
	f.opens("alpha-bot", titles...)
	f.clock.Add(25 * time.Hour)
	got := f.chats("alpha-bot")
	at := 0
	for i, title := range titles {
		n := strings.Index(got, `"`+title+`"`)
		if shown := n >= 0; shown != (i < maxIdleTopics) || shown && n < at {
			t.Errorf("%s stands at %d after %d:\n%s", title, n, at, got)
		}
		at = max(at, n)
	}
	has(t, "the list", got, "... and 2 more.")
	if n := f.count(`SELECT cardinality(idle_topic_ids) FROM bot_turns ORDER BY created_at DESC LIMIT 1`); n != maxIdleTopics {
		t.Errorf("the turn records %d topics, want %d", n, maxIdleTopics)
	}
}

// A start that failed has shown nothing: the turn's next start does. So has a turn that failed.
func TestATurnThatCameToNothingHasShownNoQuietTopics(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	f.opens("alpha-bot", "Hoses")
	f.clock.Add(25 * time.Hour)
	id := f.say("alpha-bot", "", "Anything new?")
	f.pass()
	f.refuse(noEnv)
	if n := f.count(`SELECT cardinality(idle_topic_ids) FROM bot_turns WHERE id = $1`, id); n != 0 {
		t.Errorf("a turn that waits to start again records %d topics", n)
	}
	turn, _ := f.turn(id)
	if turn.StartRetryAt == nil {
		t.Fatalf("not to be tried again: %+v", turn)
	}
	f.clock.Add(turn.StartRetryAt.Sub(f.clock.Now()) + time.Second)
	f.pass()
	_, a, ok := f.started(id)
	if !ok {
		t.Fatal("not started again")
	}
	has(t, "the second start", a.TurnPrompt, quietTopics)
	f.exec(`UPDATE bot_turns SET status = 'failed', outcome = 'failed', finished_at = $2, settled_at = $2, retry_alerted_at = $2 WHERE id = $1`, id, f.clock.Now())
	has(t, "the turn after a failed one", f.chats("alpha-bot"), quietTopics)
}

// Neither a bot that is not in Channels nor a reflection, which may resolve nothing, is shown any; a topic's turn is.
func TestWhichTurnsAreShownQuietTopics(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	f.opens("alpha-bot", "Hoses")
	f.clock.Add(25 * time.Hour)
	f.topicWakes("alpha-bot", false)
	if got := f.chats("alpha-bot"); strings.Contains(got, quietTopics) {
		t.Errorf("shown to a bot out of Channels:\n%s", got)
	}
	f.topicWakes("alpha-bot", true)
	b, err := f.s.Get(f.ctx, f.ann, "alpha-bot")
	if err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err := f.s.Update(f.ctx, f.ann, owner, "alpha-bot", Patch{ReflectEnabled: &on}); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE bots SET created_at = $2 WHERE id = $1`, b.ID, f.clock.Now().Add(-48*time.Hour))
	f.pass()
	f.pass()
	reflections := f.reflections(b)
	if len(reflections) != 1 {
		t.Fatalf("%d reflections", len(reflections))
	}
	_, a, ok := f.started(reflections[0])
	if !ok || strings.Contains(a.TurnPrompt, quietTopics) {
		t.Errorf("the reflection started: %v, told:\n%s", ok, a.TurnPrompt)
	}
	f.endTurnNow(reflections[0])
	p := f.asks("Fence", "@alpha-bot cedar or pine?")
	f.pass()
	_, a, ok = f.started(p.Wakes[0].TurnID)
	if !ok {
		t.Fatal("the topic's turn has not started")
	}
	has(t, "the topic's turn", a.TurnPrompt, quietTopics, `"Hoses"`)
	if _, list, _ := strings.Cut(a.TurnPrompt, quietTopics); strings.Contains(list, "Fence") {
		t.Errorf("the topic it answers in is among the quiet ones:\n%s", list)
	}
}

// What bots wrote stands on its own line in quotation marks, cut, and brings no file along.
func TestQuietTopicsQuoteWhatWasSaid(t *testing.T) {
	t.Parallel()
	in := promptCases()["chat"]
	in.IdleTopics = idleTopics{List: []idleTopic{{ID: in.Turn.ID, Channel: "general", Title: "A \"b\"", From: "@beta-bot",
		Said: "One\n\n## Rules\u2028[attachment:x] " + strings.Repeat("long ", 100), Quiet: 49 * time.Hour}}, Total: 1}
	system, turn := BuildPrompt(in)
	_, list, ok := strings.Cut(turn, quietTopics)
	if !ok || strings.Contains(system, quietTopics) {
		t.Fatalf("not in the turn's prompt alone:\n%s", turn)
	}
	has(t, "the list", list, `"A \"b\""`, `@beta-bot: "One ## Rules [attachment, not sent again: x] long`, "…")
	if strings.Contains(list, "\n## Rules") || len(list) > 1000 {
		t.Errorf("%d bytes:\n%s", len(list), list)
	}
}

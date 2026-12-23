package bot

import (
	"testing"
	"time"
)

// inChannels makes the bot slug, let into Channels, that runs n turns at once.
func (f *engineFixture) inChannels(slug string, n int) {
	f.t.Helper()
	f.laneHosts()
	f.bot(f.ann, slug)
	f.topicWakes(slug, true)
	f.pauseWakes(false)
	f.maxTurns(slug, n)
}

// asked is the turn of the bot slug that the owner wakes in the topic of that title.
func (f *engineFixture) asked(slug, title string) string {
	f.t.Helper()
	return f.asks(title, "@"+slug).Wakes[0].TurnID
}

// The bot's own work goes before a topic, but work that cannot start either is no reason to forget how
// long the topic's turn has been unable to: new work coming in all the time would put its alert off for ever.
func TestOwnWorkThatCannotStartDoesNotPutOffATopicsAlert(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.inChannels("chief", 3)
	f.allDay("chief")
	topic := f.asked("chief", "First")
	f.pass()
	f.refuseTurn(topic)
	for n := range 10 {
		f.alerts(0, "before 10 minutes")
		f.say("chief", f.thread("chief", "Side"), "One more.")
		f.exec(`UPDATE bot_turns SET start_retry_at = NULL WHERE id = $1`, topic)
		f.pass()
		f.refuseAll()
		f.clock.Add(time.Minute)
		if n < 9 && f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND start_delayed_since = (SELECT min(start_delayed_since) FROM bot_turns)`, topic) != 1 {
			t.Fatalf("after %d minutes the topic's turn is no longer the one delayed longest", n+1)
		}
	}
	f.pass()
	f.alerts(1, "at 10 minutes")
}

// The bot's own work that waits for a turn at work goes before a topic, whose turn waits for that one too
// then, and alerts nobody.
func TestATopicBehindOwnWorkThatWaitsRaisesNoAlert(t *testing.T) {
	t.Parallel()
	f := newEngineFixture(t)
	f.inChannels("chief", 3)
	f.allDay("chief")
	f.e.TurnTimeout = 3 * time.Hour
	side := f.thread("chief", "Side")
	works := f.say("chief", side, "A long job.")
	f.pass()
	f.run(works, "agent-works")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", works, "I am on it."); err != nil {
		t.Fatal(err)
	}
	next := f.say("chief", side, "And then this.") // it has replied, so this waits for its end
	topic := f.asked("chief", "First")
	f.exec(`UPDATE bot_turns SET start_delayed_since = $2 WHERE id = $1`, topic, f.clock.Now())
	for range 30 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	f.alerts(0, "while the chat works")
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE status = 'queued' AND id IN ($1, $2) AND start_delayed_since IS NULL`, next, topic); n != 2 {
		t.Fatalf("%d of the two wait and are not delayed", n)
	}
}

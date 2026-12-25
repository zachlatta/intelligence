package bot

import (
	"strings"
	"testing"
	"time"
)

// toldAlerts are the notices of failures sent: "title | body".
func (f *engineFixture) toldAlerts() string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(title || ' | ' || body, '; ' ORDER BY id), '') FROM notification_events WHERE kind = 'bot_alert'`)
}

// passesAfter has the engine look again several times over d.
func (f *engineFixture) passesAfter(d time.Duration) {
	f.t.Helper()
	for range 5 {
		f.clock.Add(d / 5)
		f.pass()
	}
}

// repliedOnTheWay is the owner's message to chief whose turn, at work on agent, has replied on the way.
func repliedOnTheWay(t *testing.T) (*engineFixture, Message) {
	t.Helper()
	f := newEngineFixture(t)
	f.botOff(f.ann, "chief")
	f.exec(`UPDATE bots SET name = 'Chief'`)
	m, _ := f.startChat("chief", "Book the picnic", "agent-1")
	f.agent("agent-1", "running", 0, "")
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Looking for a table now."); err != nil {
		t.Fatal(err)
	}
	return f, m
}

// The bot replied on the way to the owner and its turn then failed at work: they are told once, in true words,
// that it stopped, for their message did get a reply.
func TestATurnThatStopsAfterAReplyIsToldOnce(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		fails func(f *engineFixture, m Message)
		want  string
	}{
		"timed out": {func(f *engineFixture, _ Message) {
			f.e.TurnTimeout = time.Hour
			f.clock.Add(61 * time.Minute)
			f.pass()
		}, "Chief was stopped after 60 minutes | A turn ran too long and was stopped: it timed out after 60 minutes."}, // time_limit.go's words
		"its agent's session ended": {func(f *engineFixture, _ Message) {
			f.clock.Add(time.Minute)
			f.agent("agent-1", "closed", 0, "")
			f.passesAfter(5 * time.Minute)
		}, "Chief stopped before finishing: its agent closed"},
		"it said so": {func(f *engineFixture, m Message) {
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "the calendar is closed"); err != nil {
				f.t.Fatal(err)
			}
		}, "Chief stopped before finishing: the calendar is closed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, m := repliedOnTheWay(t)
			c.fails(f, m)
			f.passesAfter(time.Hour)
			if turn, _ := f.turn(m.TurnID); turn.Status != TurnFailed {
				t.Fatalf("the turn is %s", turn.Status)
			}
			got := f.toldAlerts()
			if strings.Count(got, " | ") != 1 || !strings.Contains(got, c.want) || strings.Contains(got, "not answered") {
				t.Errorf("alerts = %q, want one with %q", got, c.want)
			}
			if n := f.count(`SELECT count(*) FROM bot_turns WHERE id = $1 AND retry_alerted_at IS NOT NULL`, m.TurnID); n != 1 {
				t.Error("the turn is not marked as told")
			}
		})
	}
}

// In quiet hours it waits, and is told once they end, unless there is nothing to tell by then: the owner had it
// tried again, or wrote again and was answered.
func TestAStoppedTurnWaitsForQuietHours(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		then func(f *engineFixture, m Message)
		want int
	}{
		"nothing since": {func(*engineFixture, Message) {}, 1},
		"a later message, answered": {func(f *engineFixture, _ Message) {
			f.clock.Add(time.Second) // startChat takes the newest start
			next, _ := f.startChat("chief", "And the picnic?", "agent-1")
			f.agent("agent-1", "running", 0, "")
			f.says(next.TurnID, "Booked for Friday.")
		}, 0},
		"a later message, not answered yet": {func(f *engineFixture, _ Message) {
			f.post1("chief", owner, NewMessage{Text: "And the picnic?"})
		}, 1},
		"tried again": {func(f *engineFixture, m Message) {
			f.exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, created_by, created_at, finished_at, retry_of_turn_id, host, settled_at)
				SELECT account_id, bot_id, thread_id, kind, 'succeeded', 'test', $2, $2, id, host, $2 FROM bot_turns WHERE id = $1`, m.TurnID, f.clock.Now())
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, m := repliedOnTheWay(t)
			f.exec(`UPDATE bots SET quiet_hours = '{"start":"11:00","end":"14:00","tz":"UTC"}'`)
			if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "the calendar is closed"); err != nil {
				t.Fatal(err)
			}
			f.agent("agent-1", "idle", 0, "")
			f.pass()
			f.landCollects()
			if got := f.toldAlerts(); got != "" {
				t.Fatalf("told in quiet hours: %q", got)
			}
			c.then(f, m)
			f.exec(`UPDATE bots SET status = 'paused'`) // what waits to start is another matter
			f.passesAfter(150 * time.Minute)
			f.passesAfter(time.Hour)
			got := f.toldAlerts()
			if strings.Count(got, "Chief stopped before finishing: ") != c.want || strings.Count(got, " | ") != c.want {
				t.Errorf("alerts = %q, want %d", got, c.want)
			}
		})
	}
}

// What was told before is told as it was: a message with no reply, or an ack alone, was not answered; a turn that
// finished its work, or that no owner's message is in, says nothing.
func TestOtherEndsAreToldAsBefore(t *testing.T) {
	t.Parallel()
	t.Run("an ack is no reply", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Book the picnic", "agent-1")
		if _, err := f.s.AckReply(f.ctx, f.ann, "host-1", m.TurnID, "Looking."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "the calendar is closed"); err != nil {
			t.Fatal(err)
		}
		f.passesAfter(time.Hour)
		if got := f.toldAlerts(); strings.Count(got, " | ") != 1 || !strings.Contains(got, "could not finish | Your message was not answered: the calendar is closed") {
			t.Errorf("alerts = %q", got)
		}
	})
	t.Run("another bot's request", func(t *testing.T) {
		t.Parallel()
		f := newEngineFixture(t)
		f.bot(f.ann, "chief")
		m := f.post1("chief", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "Book the picnic"})
		f.pass()
		f.run(m.TurnID, "agent-1")
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", m.TurnID, "Looking."); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.Fail(f.ctx, f.ann, "host-1", m.TurnID, "the calendar is closed"); err != nil {
			t.Fatal(err)
		}
		f.passesAfter(time.Hour)
		if got := f.toldAlerts(); got != "" {
			t.Errorf("alerts = %q", got)
		}
	})
	t.Run("it finished", func(t *testing.T) {
		t.Parallel()
		f, m := repliedOnTheWay(t)
		f.end(m.TurnID, nil)
		f.passesAfter(time.Hour)
		if got := f.toldAlerts(); got != "" {
			t.Errorf("alerts = %q", got)
		}
	})
	t.Run("a provider's error that a retry got past", func(t *testing.T) {
		t.Parallel()
		f, m := repliedOnTheWay(t)
		f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
		f.passesAfter(20 * time.Second)
		f.landCollects()
		f.pass()
		retry := f.count1(`SELECT id::text FROM bot_turns WHERE retry_of_turn_id = $1`, m.TurnID)
		f.does(retry, "agent-2", "Booked for Friday.")
		f.passesAfter(time.Hour)
		if got := f.toldAlerts(); got != "" {
			t.Errorf("alerts = %q", got)
		}
	})
}

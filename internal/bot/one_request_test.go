package bot

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

const (
	feedPost = "@beta-bot please restart the parser on the feed box and tell me the count"
	feedAsk  = "Please restart the parser on the feed box. The brief is in Channels, in 'Feed is late'."
)

// messages has the turn of a bot send text to the bot slug, as `intelligence bot message` does.
func (f *engineFixture) messages(turn, slug string, in NewMessage) Message {
	f.t.Helper()
	a := Token(f.token(f.ann, "input"), f.count1(`SELECT agent_id FROM bot_turns WHERE id = $1`, turn))
	a.Host, a.SendingTurn = "host-1", turn
	return f.post1(slug, a, in)
}

// woken are the turns of the bot slug: "kind status", oldest first.
func (f *engineFixture) woken(slug string) string {
	f.t.Helper()
	return f.count1(`SELECT coalesce(string_agg(t.kind || ' ' || t.status, ', ' ORDER BY t.created_at, t.id), '') FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = $1`, slug)
}

func (f *engineFixture) wantWoken(when, slug, want string) {
	f.t.Helper()
	if got := f.woken(slug); got != want {
		f.t.Errorf("%s: %s has the turns %q, want %q", when, slug, got, want)
	}
}

func TestWhatIsOneRequest(t *testing.T) {
	t.Parallel()
	topic := lockedTopic{id: "5b1f7c2e-0000-4000-8000-000000000001", title: "Feed is late"}
	for name, c := range map[string]struct {
		message, post string
		want          bool
	}{
		"the same words":            {"restart the parser on the feed box please", feedPost, true},
		"it names the topic":        {"Urgent: see 'Feed is Late' in Channels", feedPost, true},
		"it names the topic's id":   {"See topic 5b1f7c2e-0000-4000-8000-000000000001", feedPost, true},
		"another job":               {"Renew the certificate of the example.com site", feedPost, false},
		"the same but for a number": {"please restart parser on the feed box 12", "@beta-bot please restart parser on the feed box 14, and the other one", false},
		"too short to tell":         {"Any news?", "@beta-bot any news?", false},
	} {
		if got := sameRequest(c.message, c.post, topic); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// One turn asks a bot in a topic and in a message: it wakes one turn, which has both, with a link, and its
// answer goes to the topic and back to the bot that asked.
func TestAPostAndThenAMessageWakeOneTurn(t *testing.T) {
	t.Parallel()
	f, _, beta := ownerFixture(t)
	from := f.working("alpha-bot")
	p := f.tells(from, "Feed is late", feedPost)
	f.clock.Add(time.Second)
	m := f.messages(from, "beta-bot", NewMessage{Text: feedAsk})
	f.wantWoken("after both", "beta-bot", "comms queued")
	if m.TurnID != p.Wakes[0].TurnID || !strings.Contains(m.AnswerNote, "/bots/channels/general/"+p.Topic.ID) {
		t.Fatalf("the message has turn %s and the note %q, want the topic's turn %s and a link", m.TurnID, m.AnswerNote, p.Wakes[0].TurnID)
	}
	a := f.atWork(m.TurnID, "agent-b")
	has(t, "the turn", a.TurnPrompt, "tell me the count", "The brief is in Channels", "It is one job", messageURL(beta, m.ThreadID, m.ID))
	f.agent("agent-b", "idle", 1, "Restarted: 14 items.")
	for range 9 {
		f.clock.Add(2 * time.Second)
		f.pass()
	}
	v := f.topic(p.Topic.ID)
	if last := v.Messages[len(v.Messages)-1]; last.Body != "Restarted: 14 items." {
		t.Errorf("the topic ends with %+v", last)
	}
	if got := f.count1(`SELECT string_agg(body, '; ') FROM bot_messages WHERE answer_to_message_id = $1`, m.ID); got != "Restarted: 14 items." {
		t.Errorf("the bot that asked got %q back", got)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE steer_command_id IS NOT NULL`); n != 0 {
		t.Errorf("what the turn started with was told to it again, %d times", n)
	}
	f.wantWoken("at the end", "beta-bot", "comms succeeded")
}

// The other way round: the message woke a turn, which is told of the post, and the topic says who does it.
func TestAMessageAndThenAPostWakeOneTurn(t *testing.T) {
	t.Parallel()
	f, _, beta := ownerFixture(t)
	from := f.working("alpha-bot")
	m := f.messages(from, "beta-bot", NewMessage{Text: feedAsk})
	f.clock.Add(time.Second)
	p := f.tells(from, "Feed is late", feedPost)
	f.wantWoken("after both", "beta-bot", "message queued")
	link := messageURL(beta, m.ThreadID, m.ID)
	if w := p.Wakes[0]; w.Status != WakeJoined || w.TurnID != m.TurnID || !strings.Contains(w.Reason, link) {
		t.Fatalf("wakes = %+v, want the message's turn joined", p.Wakes)
	}
	if notes := f.notes(p.Topic.ID); len(notes) != 1 || !strings.Contains(notes[0], "@beta-bot") || !strings.Contains(notes[0], link) {
		t.Errorf("the topic says %q", notes)
	}
	if p.Topic.BotTurnsUsed != 0 {
		t.Errorf("a turn that was not woken counts in the topic: %d", p.Topic.BotTurnsUsed)
	}
	a := f.atWork(m.TurnID, "agent-b")
	has(t, "the turn", a.TurnPrompt, sameRequestLead, "tell me the count", "/bots/channels/general/"+p.Topic.ID)
	f.says(m.TurnID, "Restarted.")
	f.pass()
	f.wantWoken("at the end", "beta-bot", "message succeeded")
}

// The first turn is starting, or at work, when the second comes: its agent is told, once, as soon as it can be.
func TestATurnAtWorkIsToldOfTheSecondWay(t *testing.T) {
	t.Parallel()
	for name, running := range map[string]bool{"starting": false, "running": true} {
		for order, postFirst := range map[string]bool{"post first": true, "message first": false} {
			t.Run(name+", "+order, func(t *testing.T) {
				t.Parallel()
				f, _, _ := ownerFixture(t)
				from := f.working("alpha-bot")
				var turn string
				if postFirst {
					turn = f.tells(from, "Feed is late", feedPost).Wakes[0].TurnID
				} else {
					turn = f.messages(from, "beta-bot", NewMessage{Text: feedAsk}).TurnID
				}
				f.pass()
				if running {
					f.run(turn, "agent-b")
				}
				f.clock.Add(time.Second)
				want := feedAsk
				if postFirst {
					f.messages(from, "beta-bot", NewMessage{Text: feedAsk})
				} else {
					f.tells(from, "Feed is late", feedPost)
					want = sameRequestLead
				}
				f.pass()
				if !running {
					if n := len(f.commands(hostclient.SendMessageKind)); n != 0 {
						t.Fatalf("%d messages went to an agent that has not started", n)
					}
					f.run(turn, "agent-b")
				}
				f.pass()
				f.pass()
				sent := f.commands(hostclient.SendMessageKind)
				if len(sent) != 1 || !strings.Contains(string(sent[0].Args), strings.Split(want, "'")[0]) {
					t.Fatalf("the agent was sent %+v, want one message with %q", sent, want)
				}
				f.finish(sent[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
				if got := f.woken("beta-bot"); strings.Contains(got, ",") {
					t.Errorf("beta-bot has the turns %q, want one", got)
				}
			})
		}
	}
}

// Nothing said is lost: what a turn at work was never told, and what waited in a topic that was settled first,
// gets a turn of its own.
func TestWhatNeverReachedTheTurnGetsOneOfItsOwn(t *testing.T) {
	t.Parallel()
	t.Run("undelivered", func(t *testing.T) {
		t.Parallel()
		f, _, _ := ownerFixture(t)
		from := f.working("alpha-bot")
		turn := f.tells(from, "Feed is late", feedPost).Wakes[0].TurnID
		f.pass()
		f.run(turn, "agent-b")
		f.clock.Add(time.Second)
		m := f.messages(from, "beta-bot", NewMessage{Text: feedAsk})
		f.pass()
		f.finish(f.commands(hostclient.SendMessageKind)[0].ID, hostclient.CommandFailed, nil, "no such agent")
		if got := f.count1(`SELECT t.kind FROM bot_messages m JOIN bot_turns t ON t.id = m.turn_id WHERE m.id = $1`, m.ID); got != "message" {
			t.Errorf("the message is a %s turn's", got)
		}
	})
	t.Run("ended while it was starting", func(t *testing.T) {
		t.Parallel()
		f, _, _ := ownerFixture(t)
		from := f.working("alpha-bot")
		turn := f.tells(from, "Feed is late", feedPost).Wakes[0].TurnID
		f.pass()
		f.clock.Add(time.Second)
		f.messages(from, "beta-bot", NewMessage{Text: feedAsk})
		f.run(turn, "agent-b")
		f.end(turn, nil)
		f.pass()
		if got := f.woken("beta-bot"); !strings.HasPrefix(got, "comms succeeded, message ") {
			t.Errorf("turns = %q", got)
		}
	})
	t.Run("the topic was settled", func(t *testing.T) {
		t.Parallel()
		f, _, _ := ownerFixture(t)
		from := f.working("alpha-bot")
		p := f.tells(from, "Feed is late", feedPost)
		f.clock.Add(time.Second)
		f.messages(from, "beta-bot", NewMessage{Text: feedAsk})
		if _, err := f.s.ResolveTopic(f.ctx, f.ann, p.Topic.ID, "Never mind"); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			f.pass()
		}
		if got := f.woken("beta-bot"); !strings.Contains(got, "comms canceled") || !strings.Contains(got, "message starting") {
			t.Errorf("turns = %q", got)
		}
	})
}

// Two requests are two turns: other words, another turn of the sender's, a while later, or an urgent message,
// which wakes the bot as it always did.
func TestTwoRequestsStillWakeTwoTurns(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		in    NewMessage
		wait  time.Duration
		other bool
	}{
		"another job":  {in: NewMessage{Text: "Renew the certificate of the example.com site"}},
		"later":        {in: NewMessage{Text: feedAsk}, wait: 3 * time.Minute},
		"another turn": {in: NewMessage{Text: feedAsk}, other: true},
		"urgent":       {in: NewMessage{Text: feedAsk, Urgent: true}},
	} {
		for order, postFirst := range map[string]bool{"post first": true, "message first": false} {
			if name == "urgent" && !postFirst {
				continue // it woke the bot as ever, and the post joins it
			}
			t.Run(name+", "+order, func(t *testing.T) {
				t.Parallel()
				f, _, _ := ownerFixture(t)
				from := f.working("alpha-bot")
				send := []func(turn string){
					func(turn string) { f.tells(turn, "Feed is late", feedPost) },
					func(turn string) { f.messages(turn, "beta-bot", c.in) },
				}
				if !postFirst {
					slices.Reverse(send)
				}
				send[0](from)
				if c.other {
					f.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = $2, settled_at = $2, collected_at = $2 WHERE id = $1`, from, f.clock.Now())
					from = f.working("alpha-bot")
				}
				f.clock.Add(c.wait)
				send[1](from)
				if n := f.count(`SELECT count(*) FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = 'beta-bot' AND t.status = 'queued'`); n != 2 {
					t.Errorf("beta-bot has the turns %q, want two", f.woken("beta-bot"))
				}
			})
		}
	}
}

// Two bots that post for each other at once, in two topics, do not wait for each other: a post under way holds its
// sender's row as a foreign key does, and that keeps no other post from waking the sender.
func TestABotIsWokenWhileItsOwnPostIsUnderWay(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	from := f.working("alpha-bot")
	tx, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM bots WHERE slug = 'beta-bot' FOR KEY SHARE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	p, err := f.s.HostPostTopic(ctx, f.ann, "host-1", from, CommsPost{Channel: "general", Topic: "Feed is late", Text: feedPost})
	if err != nil {
		t.Fatalf("the post waits for the other bot's: %v", err)
	}
	if len(p.Wakes) != 1 || p.Wakes[0].Status != WakeQueued {
		t.Errorf("wakes = %+v", p.Wakes)
	}
}

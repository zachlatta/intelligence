package bot

import (
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// askedFixture is Chief, whom the owner asks, and Scout, whom Chief asks, both with OwnerMain on.
type askedFixture struct {
	*engineFixture
	chief, scout Bot
	asked        Message // the owner's
}

func newAskedFixture(t *testing.T) *askedFixture {
	t.Helper()
	f := &askedFixture{engineFixture: newEngineFixture(t)}
	f.chief, f.scout = f.onBot("chief", "Chief"), f.onBot("scout", "Scout")
	f.primary(f.chief)
	return f
}

// hand has the owner ask Chief, which asks Scout and answers them; it returns Scout's turn.
func (f *askedFixture) hand(opts DelegateOptions) string {
	f.t.Helper()
	f.asked = f.post1("chief", owner, NewMessage{Text: "Is the ferry on time?", NotAnswer: true})
	f.pass()
	f.run(f.asked.TurnID, "agent-a")
	res, err := f.s.DelegateWithOptions(f.ctx, f.ann, "host-1", f.asked.TurnID, "scout", "Check the ferry's platform", opts)
	if err != nil {
		f.t.Fatal(err)
	}
	f.says(f.asked.TurnID, "Yes, it leaves at nine.")
	return res.Message.TurnID
}

func (f *askedFixture) heard() string {
	f.t.Helper()
	return f.queued(f.chief.BackgroundThreadID)
}

func (f *askedFixture) later(d time.Duration) {
	f.t.Helper()
	f.clock.Add(d)
	f.pass()
	f.pass()
}

// fails starts turn id on agent and has it fail.
func (f *askedFixture) fails(id, agent, why string) {
	f.t.Helper()
	if _, _, ok := f.started(id); !ok {
		f.pass()
	}
	f.run(id, agent)
	if _, err := f.s.Fail(f.ctx, f.ann, "host-1", id, why); err != nil {
		f.t.Fatal(err)
	}
	f.clock.Add(2 * time.Second)
	f.pass()
	f.collect(id, nil)
}

// want counts posts and notices alike, as a post sends one, and leaves out the notice of Chief's own answer.
func (f *askedFixture) want(when string, posts, woken int) {
	f.t.Helper()
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE bot_id = $1`, f.chief.ID); n != posts {
		f.t.Errorf("%s: %d posts, want %d", when, n, posts)
	}
	if posts == 0 {
		var got string
		_ = f.d.Owner.QueryRow(f.ctx, `SELECT coalesce(string_agg(body, ' // '), '') FROM bot_owner_posts`).Scan(&got)
		if got != "" {
			f.t.Errorf("posted: %s", got)
		}
	}
	if n := f.count(`SELECT count(*) FROM notification_events WHERE kind <> 'bot_reply'`); n != posts {
		f.t.Errorf("%s: %d notices, want %d", when, n, posts)
	}
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE asked_message_id = $1 AND untold AND thread_id = $2`, f.asked.ID, f.chief.BackgroundThreadID); n != woken {
		f.t.Errorf("%s: Chief was woken %d times, want %d", when, n, woken)
	}
}

const askedAndUntold = "The owner asked for this and has not been told"

// The bot the owner asked hears the outcome and keeps quiet on purpose: that is its decision. No post, no
// notice, ever; its main chat knows why, and does not make it news.
func TestAnOutcomeKeptQuietOnPurposeIsNotToldToTheOwner(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		why   string
		quiet func(f *askedFixture, id string)
	}{
		"bot quiet --summary": {"They have the time already", func(f *askedFixture, id string) {
			if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", id, "They have the time already"); err != nil {
				f.t.Fatal(err)
			}
			f.end(id, nil)
		}},
		"NO_REPLY": {"kept quiet on purpose", func(f *askedFixture, id string) {
			f.agent("agent-a-bg", "idle", 1, NoReply)
			f.end(id, nil)
		}},
		"NO_REPLY with why": {"They have the time already", func(f *askedFixture, id string) {
			f.agent("agent-a-bg", "idle", 1, NoReply+": They have the time already.")
			f.end(id, nil)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAskedFixture(t)
			f.does(f.hand(DelegateOptions{}), "agent-b", "Platform 3.")
			id := f.heard()
			f.pass()
			a := f.run(id, "agent-a-bg")
			has(t, "the prompt", asks(a.Prompt), "Platform 3.", "Is the ferry on time?", "intelligence bot quiet --summary", NoReply)
			c.quiet(f, id)
			if tn, _ := f.turn(id); tn.Status != TurnSucceeded || tn.Outcome != "no_change" {
				t.Fatalf("turn = %s %s", tn.Status, tn.Outcome)
			}
			for _, d := range []time.Duration{silentAfter / 2, silentAfter, time.Hour, silentWithin} {
				f.later(d)
				f.want("after "+d.String(), 0, 0)
			}
			p := f.does(f.post1("chief", owner, NewMessage{Text: "Any news on it?"}).TurnID, "agent-a", "No.")
			has(t, "the main chat's prompt", p.TurnPrompt, "What your background work did", "kept quiet on purpose about what the owner asked", "Is the ferry on time?", c.why)
			p = f.does(f.post1("chief", owner, NewMessage{Text: "Thanks"}).TurnID, "agent-a", "Sure.")
			hasNot(t, "the next prompt", p.TurnPrompt, "kept quiet on purpose")
		})
	}
}

// The last turn failed, or another bot's ended and its words reached nobody: the bot the owner asked is woken in
// its background, once, with the words, and decides. The owner hears nothing before that, and nothing if it keeps quiet.
func TestWhatReachedNobodyFirstWakesTheBotTheOwnerAsked(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		words []string
		lose  func(f *askedFixture)
	}{
		"its own turn fails": {[]string{"Chief's last turn on it failed: crashed", "Platform 3."}, func(f *askedFixture) {
			f.does(f.hand(DelegateOptions{}), "agent-b", "Platform 3.")
			f.fails(f.heard(), "agent-a-bg", "crashed")
		}},
		"its own turn fails on both tries": {[]string{"Chief's last turn on it failed", "503", "Platform 3."}, func(f *askedFixture) {
			f.does(f.hand(DelegateOptions{}), "agent-b", "Platform 3.")
			id := f.heard()
			f.pass()
			f.run(id, "agent-a-bg")
			again := f.runProviderRetry(id, "agent-a-bg")
			f.run(again, "agent-a-bg2")
			f.agent("agent-a-bg2", "idle", 1, "API Error: 503 Service Unavailable")
			f.later(2 * time.Second)
			f.later(2 * time.Second)
			f.collect(again, nil)
		}},
		"the other bot's words are dropped": {[]string{"Scout said last:", "Platform 3."}, func(f *askedFixture) {
			id := f.hand(DelegateOptions{})
			f.ownerMain("chief", false) // an answer does not go back while it is off
			f.does(id, "agent-b", "Platform 3.")
			f.ownerMain("chief", true)
			f.later(silentAfter)
		}},
		"the other bot says nothing": {[]string{"Scout had the last turn on it, and kept quiet. Its reason: No signal"}, func(f *askedFixture) {
			id := f.hand(DelegateOptions{})
			f.pass()
			f.run(id, "agent-b")
			if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", id, "No signal"); err != nil {
				f.t.Fatal(err)
			}
			f.end(id, nil)
			f.want("before it counts as over", 0, 0)
			f.later(silentAfter)
		}},
	} {
		for _, tells := range []bool{false, true} {
			after := map[bool]string{false: ", and it keeps quiet", true: ", and it tells them"}[tells]
			t.Run(name+after, func(t *testing.T) {
				t.Parallel()
				f := newAskedFixture(t)
				c.lose(f)
				f.want("woken", 0, 1)
				id := f.heard()
				say, posts := "", 0
				if tells {
					say, posts = "It leaves from platform 3.", 1
				}
				a := f.does(id, "agent-a-again", say)
				has(t, "the prompt", asks(a.Prompt), append(c.words, askedAndUntold, "Is the ferry on time?")...)
				for range 3 {
					f.later(silentAfter * 2)
				}
				f.want("in the end", posts, 1)
				if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE title = 'It leaves from platform 3.' AND reason = 'asked' AND asked_message_id = $1`, f.asked.ID); n != posts {
					t.Errorf("%d posts with its words", n)
				}
			})
		}
	}
}

// The words it is woken with ask for no files again: one that is gone would fail this turn as it did the last.
func TestTheRecoveryAsksForNoFilesAgain(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	gone := "[attachment:99999999-9999-4999-8999-999999999999]"
	f.does(f.hand(DelegateOptions{}), "agent-b", "Platform 3, see "+gone)
	first := f.heard()
	for range 3 {
		f.later(2 * time.Second)
	}
	if tn, _ := f.turn(first); tn.Status != TurnFailed {
		t.Fatalf("the turn whose file is gone is %s, want failed", tn.Status)
	}
	a := f.does(f.heard(), "agent-a-again", "It leaves from platform 3.")
	has(t, "the prompt", asks(a.Prompt), askedAndUntold, "Platform 3, see")
	hasNot(t, "the prompt", asks(a.Prompt), gone)
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE title = 'It leaves from platform 3.' AND asked_message_id = $1`, f.asked.ID); n != 1 {
		t.Errorf("%d posts with its words, want 1", n)
	}
	f.later(silentAfter * 2)
	if n := f.count(`SELECT count(*) FROM bot_owner_posts`); n != 1 {
		t.Errorf("%d posts in all, want 1", n)
	}
}

// Only when the turn that was to recover it comes to nothing too does the owner get the post, once, with the words.
func TestTheOwnerIsToldWhenTheRecoveryFailsToo(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(f *askedFixture, id string){
		"it fails": func(f *askedFixture, id string) { f.fails(id, "agent-a-again", "crashed again") },
		"it ends without a word": func(f *askedFixture, id string) {
			f.pass()
			f.run(id, "agent-a-again")
			f.end(id, nil)
			f.want("just ended", 0, 1)
			f.later(silentAfter)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newAskedFixture(t)
			f.does(f.hand(DelegateOptions{}), "agent-b", "Platform 3.")
			f.fails(f.heard(), "agent-a-bg", "crashed")
			f.want("first", 0, 1)
			end(f, f.heard())
			for range 3 {
				f.later(silentAfter * 2)
			}
			f.want("in the end", 1, 1)
			var body, chat string
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT p.body, m.body FROM bot_owner_posts p JOIN bot_messages m ON m.id = p.message_id AND m.thread_id = $2 WHERE p.asked_message_id = $1`,
				f.asked.ID, f.chief.DefaultThreadID).Scan(&body, &chat); err != nil {
				t.Fatalf("the owner is not told in the main chat: %v", err)
			}
			has(t, "the post", body, "Platform 3.")
			hasNot(t, "the post", body, askedAndUntold)
		})
	}
}

// Once something they asked was told of, a later outcome of it that is lost still reaches the bot they asked.
func TestASecondLostOutcomeStillReachesTheBotAsked(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	f.e.TurnTimeout = 24 * time.Hour
	id := f.hand(DelegateOptions{})
	f.pass()
	f.run(id, "agent-b")
	one, two := f.clock.Now().Add(time.Hour).Format(time.RFC3339), f.clock.Now().Add(3*time.Hour).Format(time.RFC3339)
	for name, at := range map[string]*string{"First check": &one, "Second check": &two} {
		if _, err := f.s.HostCreateRoutine(f.ctx, f.ann, "host-1", id, RoutineSpec{Name: str(name), Instructions: str("Check."), At: at}); err != nil {
			t.Fatal(err)
		}
	}
	f.says(id, "")
	check := func() string {
		t.Helper()
		var id string
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE bot_id = $1 AND kind = 'routine' AND status IN ('queued', 'starting') AND reports`, f.scout.ID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	f.later(time.Hour + time.Minute)
	f.fails(check(), "agent-b1", "crashed one")
	f.does(f.heard(), "agent-a-bg", "The first check could not run.")
	f.want("after the first", 1, 1)
	f.later(2 * time.Hour)
	f.fails(check(), "agent-b2", "crashed two")
	if n := f.count(`SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND thread_id = $2 AND body LIKE '%crashed two%'`, f.chief.ID, f.chief.BackgroundThreadID); n != 1 {
		t.Fatalf("Chief heard of the second %d times, want once", n)
	}
	f.want("before Chief tells the second", 1, 1)
	f.does(f.heard(), "agent-a-bg2", "The second check could not run either.")
	for range 3 {
		f.later(silentAfter * 2)
	}
	f.want("after the second", 2, 1)
}

// Nothing is over while it is at work, told of it, or never meant to be heard of.
func TestWorkStillOpenOrToldIsNotTakenForLost(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	id := f.hand(DelegateOptions{})
	f.pass()
	f.run(id, "agent-b")
	f.e.TurnTimeout = 24 * time.Hour
	f.later(time.Hour)
	f.want("while it is at work", 0, 0)
	f.says(id, "Platform 3.")
	f.does(f.heard(), "agent-a-bg", "It leaves from platform 3.")
	f.later(silentAfter * 2)
	f.want("told", 1, 0)
	f.does(f.hand(DelegateOptions{NoAnswer: true}), "agent-b", "Noted.")
	f.later(silentAfter * 2)
	f.want("with no answer wanted", 1, 0)
}

// A container bot keeps quiet in the background in the same way.
func TestAContainerBotKeepsQuietWithWhy(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t)
	id := f.post1("scout", Token(f.token(f.ann, "input"), ""), NewMessage{Text: "FYI"}).TurnID
	f.exec(`UPDATE bot_turns SET status = 'running', runtime = 'container', host = 'host-1', agent_id = 'agent-c', started_at = $2 WHERE id = $1`, id, f.clock.Now())
	if _, err := f.s.FinishContainer(f.ctx, f.ann, "host-1", id, hostclient.BotContainerFinish{Answer: NoReply + ": known already"}); err != nil {
		t.Fatal(err)
	}
	if tn, _ := f.turn(id); tn.Outcome != "no_change" || tn.Summary != "known already" || tn.Status != hostclient.CommandSucceeded {
		t.Errorf("turn = %+v", tn)
	}
	f.wantChat("background", f.scout.BackgroundThreadID, "user external_untrusted: FYI")
}

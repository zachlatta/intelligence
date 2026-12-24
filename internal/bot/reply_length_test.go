package bot

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func words(n int) string { return strings.TrimSpace(strings.Repeat("leaf ", n)) }

var longReply = "The pump is on. " + words(ReplyWords)

// lengthFixture is an engine whose replies to the owner are checked, and chief's running turn with a message of theirs.
func lengthFixture(t *testing.T) (*engineFixture, string) {
	t.Helper()
	f := newEngineFixture(t)
	f.s.ReplyWords = ReplyWords
	f.bot(f.ann, "chief")
	m, _ := f.startChat("chief", "Is the pump on?", "agent-1")
	return f, m.TurnID
}

// refused has the turn reply with text, which is sent back.
func (f *engineFixture) refused(turn, text string) {
	f.t.Helper()
	_, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, text)
	var e *Error
	if !errors.As(err, &e) || e.Status != 422 {
		f.t.Fatalf("a reply over the limit = %v, want it sent back", err)
	}
	for _, want := range []string{"Not posted yet", "at most 60", "what is unsafe or broken", "only `Details`", "`intelligence bot reply`", "draft", "as it is", "whatever its length"} {
		if !strings.Contains(e.Msg, want) {
			f.t.Errorf("the refusal lacks %q: %s", want, e.Msg)
		}
	}
	if got := f.said(turn); len(got) != 0 {
		f.t.Fatalf("posted all the same: %q", got)
	}
}

func (f *engineFixture) said(turn string) []string {
	f.t.Helper()
	rows, err := f.d.Owner.Query(f.ctx, `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot' ORDER BY id`, turn)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (f *engineFixture) wantSaid(what, turn string, want ...string) {
	f.t.Helper()
	if got := f.said(turn); !slices.Equal(got, want) {
		f.t.Errorf("%s: posted %q, want %q", what, got, want)
	}
}

func (f *engineFixture) reply(turn, text string) {
	f.t.Helper()
	if _, err := f.s.Reply(f.ctx, f.ann, "host-1", turn, text); err != nil {
		f.t.Fatal(err)
	}
}

func TestReplyOverTheLimitIsSentBackOnce(t *testing.T) {
	t.Parallel()
	short := "The pump is on.\n\nDetails\n\n" + words(300)
	for name, second := range map[string]string{"then short": short, "over twice": "Still long. " + words(200), "the same again": longReply} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn := lengthFixture(t)
			f.refused(turn, longReply)
			f.reply(turn, second)
			f.end(turn, nil)
			f.wantSaid("the second try", turn, second)
			if got, _ := f.turn(turn); got.Outcome != "replied" || !got.Replied {
				t.Errorf("turn = %+v", got)
			}
		})
	}
}

func TestReplyWithinTheLimitIsPostedAtOnce(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"at the limit":          words(ReplyWords),
		"marks are no words":    "- " + strings.ReplaceAll(words(ReplyWords), " ", "\n- "),
		"long only in details":  words(ReplyWords) + "\n\nDetails\n\n" + words(400),
		"a quoted draft":        "Shall I send this?\n\n> " + words(200) + "\n> " + words(100),
		"a draft in a block":    "Shall I send this?\n\n```\n" + words(200) + "\n```",
		"a long one, after one": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn := lengthFixture(t)
			if text == "" { // what comes after a posted reply keeps nobody waiting, and is not sent back
				f.reply(turn, "On it.")
				f.reply(turn, longReply)
				f.wantSaid(name, turn, "On it.", longReply)
				return
			}
			f.reply(turn, text)
			f.wantSaid(name, turn, text)
		})
	}
}

// A list the owner asked for has no mark of its own: it is sent back once, and posted whole as it is.
func TestLongListIsPostedWholeAtTheSecondTry(t *testing.T) {
	t.Parallel()
	f, turn := lengthFixture(t)
	list := "The plants:\n\n" + strings.Repeat("- a fern by the window\n", 40)
	list = strings.TrimSpace(list)
	f.refused(turn, list)
	f.reply(turn, list)
	f.wantSaid("the list", turn, list)
}

// However a turn ends after its reply was sent back, that reply is posted, once.
func TestReplySentBackIsPostedWhenTheTurnEnds(t *testing.T) {
	t.Parallel()
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	over := func(f *engineFixture, d time.Duration) {
		f.pass()
		f.clock.Add(d)
		f.pass()
	}
	for name, c := range map[string]struct {
		end    func(t *testing.T, f *engineFixture, turn string)
		status string
	}{
		"done": {func(t *testing.T, f *engineFixture, turn string) {
			_, err := f.s.Done(f.ctx, f.ann, "host-1", turn, "")
			must(t, err)
		}, TurnSucceeded},
		"fail": {func(t *testing.T, f *engineFixture, turn string) {
			_, err := f.s.Fail(f.ctx, f.ann, "host-1", turn, "gave up")
			must(t, err)
		}, TurnFailed},
		"canceled": {func(t *testing.T, f *engineFixture, turn string) {
			_, err := f.s.CancelTurn(f.ctx, f.ann, owner, "chief", turn)
			must(t, err)
		}, TurnCanceled},
		"archived": {func(t *testing.T, f *engineFixture, _ string) { must(t, f.s.Delete(f.ctx, f.ann, owner, "chief")) }, TurnCanceled},
		"idle, with no other word": {func(_ *testing.T, f *engineFixture, _ string) {
			f.entry("agent-1", 1, f.clock.Now(), map[string]any{"type": "tool_call", "name": "Bash", "status": "completed"}) // the command that was refused
			f.agent("agent-1", "idle", 0, "")
			over(f, lateGrace)
		}, TurnSucceeded},
		"idle, with a final answer": {func(_ *testing.T, f *engineFixture, _ string) {
			f.agent("agent-1", "idle", 1, "I will leave it at that.")
			over(f, time.Second)
		}, TurnSucceeded},
		"its agent errors": {func(_ *testing.T, f *engineFixture, _ string) {
			f.agent("agent-1", "error", 0, "")
			over(f, 31*time.Second)
		}, TurnFailed},
		"a provider's error": {func(_ *testing.T, f *engineFixture, _ string) {
			f.exec(`UPDATE bot_turns SET provider = 'claude'`)
			f.agent("agent-1", "idle", 1, "API Error: Connection lost mid-response. The response above may be incomplete.")
			over(f, time.Second)
		}, TurnFailed},
		"its container ends": {func(t *testing.T, f *engineFixture, turn string) {
			f.exec(`UPDATE bot_turns SET runtime = 'container' WHERE id = $1`, turn)
			_, err := f.s.FinishContainer(f.ctx, f.ann, "host-1", turn, hostclient.BotContainerFinish{Answer: "I will leave it at that."})
			must(t, err)
		}, TurnSucceeded},
		"an older server ends it": {func(_ *testing.T, f *engineFixture, turn string) {
			f.exec(`UPDATE bot_turns SET status = 'succeeded', outcome = 'done', finished_at = $2 WHERE id = $1`, turn, f.clock.Now())
		}, TurnSucceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn := lengthFixture(t)
			f.refused(turn, longReply)
			c.end(t, f, turn)
			got, _ := f.turn(turn)
			if got.Status != c.status || !got.Replied {
				t.Errorf("turn = %+v, want it %s and replied", got, c.status)
			}
			if c.status == TurnSucceeded && got.Outcome != "replied" {
				t.Errorf("outcome = %q", got.Outcome)
			}
			f.clock.Add(5 * time.Minute)
			f.pass()
			f.wantSaid(name, turn, longReply)
			if n := f.count(`SELECT count(*) FROM bot_threads th JOIN bot_messages m ON m.thread_id = th.id AND m.created_at = th.last_message_at WHERE m.turn_id = $1 AND m.role = 'bot'`, turn); n != 1 {
				t.Error("the thread does not say when its newest message came")
			}
			if n := f.count(`SELECT count(*) FROM notification_events WHERE body LIKE '%not answered%'`); n != 0 {
				t.Error("the owner is told their message was not answered")
			}
			if c.status != TurnSucceeded {
				return
			}
			if n := f.count(`SELECT count(*) FROM notification_events WHERE kind = 'bot_reply' AND body LIKE 'The pump is on.%'`); n != 1 {
				t.Errorf("%d notices of the reply", n)
			}
		})
	}
}

// A turn that dies after its reply was sent back, with its host gone, is found by its time limit; the reply
// does not wait for that.
func TestReplySentBackWaitsTwoMinutesAtMost(t *testing.T) {
	t.Parallel()
	f, turn := lengthFixture(t)
	f.refused(turn, longReply)
	f.clock.Add(replyHeldFor - time.Second)
	f.pass()
	f.wantSaid("before its time", turn)
	f.clock.Add(time.Second)
	f.pass()
	f.wantSaid("after two minutes", turn, longReply)
	if got, _ := f.turn(turn); got.Status != TurnRunning || !got.Replied {
		t.Errorf("turn = %+v, want it running on", got)
	}
	f.reply(turn, "Short now.")
	f.end(turn, nil)
	f.wantSaid("a second try that came late", turn, longReply, "Short now.")
}

// Only what the owner reads as the answer to their message is checked.
func TestReplyLengthIsCheckedForTheOwnerOnly(t *testing.T) {
	t.Parallel()
	t.Run("another bot's message", func(t *testing.T) {
		t.Parallel()
		f, turn := lengthFixture(t)
		f.exec(`UPDATE bots SET is_primary = true WHERE slug = 'chief'`)
		f.bot(f.ann, "grower")
		asked, err := f.s.Delegate(f.ctx, f.ann, "host-1", turn, "grower", "Is the pump on?")
		if err != nil {
			t.Fatal(err)
		}
		f.pass()
		f.run(asked.TurnID, "agent-2")
		f.reply(asked.TurnID, longReply)
		f.wantSaid("to a bot", asked.TurnID, longReply)
	})
	t.Run("a routine", func(t *testing.T) {
		t.Parallel()
		f, _ := lengthFixture(t)
		id := f.count1(`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, created_by, started_at, running_at, host, agent_id)
			SELECT account_id, bot_id, thread_id, gen_random_uuid(), 'routine', 'running', 'scheduler', now(), now(), 'host-1', 'agent-3' FROM bot_turns LIMIT 1 RETURNING id::text`)
		f.reply(id, longReply)
		f.wantSaid("a routine", id, longReply)
	})
	t.Run("the owner's words passed on to the background", func(t *testing.T) {
		t.Parallel()
		f, turn := lengthFixture(t)
		f.exec(`UPDATE bot_messages SET copy_of_message_id = id WHERE turn_id = $1`, turn)
		f.reply(turn, longReply)
		f.wantSaid("in the background", turn, longReply)
	})
	t.Run("a topic in Channels", func(t *testing.T) {
		t.Parallel()
		f := commsFixture(t)
		f.s.ReplyWords = ReplyWords
		p := f.asks("Pump", "@alpha-bot is it on?")
		f.pass()
		id := p.Wakes[0].TurnID
		f.run(id, "agent-1")
		f.reply(id, longReply)
		if v := f.topic(p.Topic.ID); len(v.Messages) != 2 || v.Messages[1].Body != longReply {
			t.Errorf("topic = %+v", v)
		}
	})
	t.Run("turned off", func(t *testing.T) {
		t.Parallel()
		f, turn := lengthFixture(t)
		f.s.ReplyWords = 0
		f.reply(turn, longReply)
		f.wantSaid("with the check off", turn, longReply)
	})
	t.Run("turned off with one sent back", func(t *testing.T) {
		t.Parallel()
		f, turn := lengthFixture(t)
		f.refused(turn, longReply)
		f.s.ReplyWords = 0
		f.end(turn, nil)
		f.wantSaid("with the check off since", turn, longReply)
	})
}

// A bot with its legacy prompt was not told how to be short, so what it writes is posted at once, until its
// owner turns that prompt off: then the rules and this check both hold for it.
func TestLongReplyOfALegacyPromptBotIsPostedAtOnce(t *testing.T) {
	t.Parallel()
	f, turn := lengthFixture(t)
	legacy := func(on bool) {
		t.Helper()
		if _, err := f.s.Update(f.ctx, f.ann, owner, "chief", Patch{LegacyPrompt: &on}); err != nil {
			t.Fatal(err)
		}
	}
	legacy(true)
	f.reply(turn, longReply)
	f.wantSaid("with the legacy prompt", turn, longReply)
	if n := f.count(`SELECT count(*) FROM bot_turns WHERE reply_held_at IS NOT NULL`); n != 0 {
		t.Errorf("%d replies were kept as sent back", n)
	}
	f.end(turn, nil)

	legacy(false)
	m, _ := f.startChat("chief", "And the vents?", "agent-2")
	f.refused(m.TurnID, longReply)
	f.reply(m.TurnID, "The vents are open.")
	f.wantSaid("with the legacy prompt off", m.TurnID, "The vents are open.")
}

// While a reply is sent back the turn has answered: a new message gets a turn of its own, so the second
// try, which takes the first's place, is of the same messages; and the turn cannot keep quiet instead.
func TestTurnWithAReplySentBackTakesNoMoreMessages(t *testing.T) {
	t.Parallel()
	f, turn := lengthFixture(t)
	f.agent("agent-1", "running", 0, "")
	f.refused(turn, longReply)
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "And the vents?")
	if err != nil {
		t.Fatal(err)
	}
	if m.TurnID == turn || len(f.commands(hostclient.SendMessageKind)) != 0 {
		t.Errorf("the message joined the turn")
	}
	if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", turn, ""); Status(err) != 409 {
		t.Errorf("quiet = %v, want 409", err)
	}
}

// Nor is it told what the owner says in the main chat meanwhile, as a turn beside it that has not answered is:
// that note asks for a final answer in full, which would not be posted.
func TestTurnWithAReplySentBackIsNotToldOfTheMainChat(t *testing.T) {
	t.Parallel()
	for name, sentBack := range map[string]bool{"at work": false, "sent back": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			f.s.ReplyWords = ReplyWords
			f.onBot("chief", "Chief")
			turn := f.say("chief", f.thread("chief", "Pump"), "Is the pump on?")
			f.pass()
			f.run(turn, "agent-1")
			want := 1
			if sentBack {
				f.refused(turn, longReply)
				want = 0
			}
			f.say("chief", "", "Order nothing before Friday")
			f.pass()
			if n := len(f.commands(hostclient.SendMessageKind)); n != want {
				t.Errorf("%d notes to the turn, want %d", n, want)
			}
		})
	}
}

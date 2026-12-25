package bot

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// An answer is posted once it is whole. These tests are a host that sends it in pieces, as a real one does.

// works has agent-1 at work on a new chat turn, its message in the transcript.
func (f *endFixture) works() {
	f.t.Helper()
	f.ask("What is on this week?")
	f.confirm(false)
	f.entry("agent-1", 1, f.clock.Now(), asked("first"))
}

// cuts has agent-1 idle with text as the last of its transcript, and no word from its host that this is all, until the
// turn ends without it.
func (f *endFixture) cuts(text string) {
	f.t.Helper()
	f.entry("agent-1", 2, f.clock.Now(), said(text))
	f.clock.Add(100 * time.Millisecond)
	f.report("agent-1", "idle", f.ago(0))
	f.after(0)
	f.after(lateGrace - time.Second)
	f.open("while the rest may still come")
	f.after(time.Second)
}

// grows has the whole text come, d later, with or without the host's word.
func (f *endFixture) grows(d time.Duration, text string, word bool) {
	f.t.Helper()
	f.clock.Add(d)
	f.exec(`UPDATE transcript_entries SET item = $1, received_at = $2 WHERE agent_id = 'agent-1' AND seq_start = 2`, said(text), f.clock.Now())
	if word {
		f.synced("agent-1")
	}
	f.after(0)
}

func (f *endFixture) told() int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM notification_events`)
}

// The first piece is stored, the idle comes 104 ms after its time, both are over a second old when the engine first
// looks, and the rest comes four seconds later.
func TestAnAnswerIsPostedOnceItIsWhole(t *testing.T) {
	t.Parallel()
	for _, p := range endProviders {
		t.Run(p, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.works()
			f.provider(p)
			f.entry("agent-1", 2, f.clock.Now(), said(half))
			f.clock.Add(104 * time.Millisecond)
			f.report("agent-1", "idle", f.ago(0))
			f.clock.Add(1200 * time.Millisecond)
			f.silence(0)
			f.open("with the first piece alone")
			for range 3 {
				f.silence(time.Second)
				f.open("with the first piece alone")
			}
			f.grows(time.Second, whole, true)
			f.after(time.Second)
			f.ended("with all of it", whole)
			f.after(time.Minute)
			f.ended("later", whole)
			if n := f.told(); n != 1 {
				t.Errorf("%d notices", n)
			}
		})
	}
}

func TestACutAnswerIsPutRightOnce(t *testing.T) {
	t.Parallel()
	for name, word := range map[string]bool{"its host says it is whole": true, "an older host": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.works()
			f.cuts(half)
			f.ended("without the rest", half)
			id := f.count(`SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, f.turnID)
			f.grows(4*time.Second, whole, word)
			if !word {
				f.ended("while more may come", half)
				f.after(lateGrace)
			}
			f.ended("once it is all here", whole)
			if n := f.count(`SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND client_message_id = 'whole-' || id`, f.turnID); n != id {
				t.Errorf("message %d is marked as put right, want %d", n, id)
			}
			f.grows(time.Second, whole+" And more.", true)
			f.after(time.Minute)
			f.ended("after it was put right once", whole)
			if n := f.told(); n != 1 {
				t.Errorf("%d notices, want no second one", n)
			}
		})
	}
}

// What is not the beginning of a whole answer that came in time is left as it is.
func TestWhatIsNotACutAnswerIsLeftAlone(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		text string
		late time.Duration
	}{
		"another text": {"Something else, and longer than what was posted before it.", time.Second},
		"too late":     {whole, cutWindow + time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.works()
			f.cuts(half)
			f.grows(tc.late, tc.text, true)
			f.after(time.Minute)
			f.ended("later", half)
		})
	}
	t.Run("a bot reply and the owner's message", func(t *testing.T) {
		t.Parallel()
		f := newEndFixture(t)
		f.works()
		if _, err := f.s.Reply(f.ctx, f.ann, "host-1", f.turnID, half); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(time.Second)
		f.entry("agent-1", 2, f.clock.Now(), said(whole))
		f.report("agent-1", "idle", f.ago(0))
		f.synced("agent-1")
		f.after(0)
		f.after(lateGrace)
		f.entry("agent-1", 3, f.clock.Now(), said("What is on this week? Nothing."))
		f.synced("agent-1")
		f.after(time.Minute)
		if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot' AND body = $2 AND client_message_id IS NULL`, f.turnID, half); n != 1 {
			t.Errorf("the reply was changed: %q", f.replies())
		}
		if n := f.count(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'user' AND body = 'What is on this week?'`, f.turnID); n != 1 {
			t.Error("the owner's message was changed")
		}
	})
}

// What must never be posted is not, however it was split; and nothing is kept quiet for its beginning alone.
func TestTheBeginningOfAQuietWordOrAnErrorIsNotPosted(t *testing.T) {
	t.Parallel()
	const apiError = `API Error: 529 {"type":"error"}`
	for name, tc := range map[string]struct {
		first, all, want, status, outcome string
	}{
		"NO_ and REPLY":              {"NO_", "NO_REPLY", "", TurnSucceeded, "no_change"},
		"HEARTBEAT and _OK":          {"HEARTBEAT", "HEARTBEAT_OK", "", TurnSucceeded, "no_change"},
		"NO_ and an answer":          {"NO_", "NO_ENTRY signs are up at the gate.", "NO_ENTRY signs are up at the gate.", TurnSucceeded, "replied"},
		"NO_REPLY and an answer":     {"NO_REPLY", "NO_REPLYING is the flag to change.", "NO_REPLYING is the flag to change.", TurnSucceeded, "replied"},
		"an API error":               {"API Error: 5", apiError, "", TurnFailed, "failed"},
		"NO_ and nothing more":       {"NO_", "NO_", "", TurnSucceeded, "done"},
		"NO, which is all there was": {"NO", "NO", "NO", TurnSucceeded, "replied"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Check"), Instructions: str("Check."), Every: str("1h")}); err != nil {
				t.Fatal(err)
			}
			f.clock.Add(time.Hour)
			f.pass()
			if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE kind = 'routine'`).Scan(&f.turnID); err != nil {
				t.Fatal(err)
			}
			c, _, _ := f.started(f.turnID)
			f.start = c.ID
			f.confirm(false)
			f.entry("agent-1", 1, f.clock.Now(), asked("first"))
			f.cuts(tc.first)
			if got := f.replies(); got != "" {
				t.Fatalf("posted %q", got)
			}
			if tc.all != tc.first {
				f.grows(4*time.Second, tc.all, true)
			}
			f.after(lateGrace)
			f.after(time.Minute)
			if got := f.replies(); got != tc.want {
				t.Errorf("posted %q, want %q", got, tc.want)
			}
			turn, _ := f.turn(f.turnID)
			if turn.Status != tc.status || turn.Outcome != tc.outcome {
				t.Errorf("the turn is %s, %s (%s), want %s, %s", turn.Status, turn.Outcome, turn.Error, tc.status, tc.outcome)
			}
			if held := strings.Contains(turn.Summary, cutOff); held != (tc.want == "" && tc.outcome == "done") {
				t.Errorf("summary = %q", turn.Summary)
			}
		})
	}
}

func TestBeginsUnposted(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]bool{
		"": false, "N": true, "NO_REP": true, "NO_REPLY": false, "No": false, "HEART": true, "HEARTBEAT_OK": false, "NO_REPLY to that": false,
		"API Err": true, "API Error: 50": true, "⚠": true, "⚠ UNAVAIL": true, "You": false, "You've hit": true, "Your week is free": false,
		"API Error: 500 means that the server failed, not you.": false, "Two meetings.": false,
	} {
		if got := beginsUnposted(text); got != want {
			t.Errorf("beginsUnposted(%q) = %v, want %v", text, got, want)
		}
	}
}

// A turn the bot kept quiet itself posts nothing that comes after, whatever it is.
func TestATurnItsBotKeptQuietStaysQuiet(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	f.works()
	f.entry("agent-1", 2, f.clock.Now(), map[string]any{"type": "tool_call", "name": "Bash", "status": "completed",
		"detail": map[string]any{"type": "shell", "command": "intelligence bot quiet"}})
	if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", f.turnID, "nothing new"); err != nil {
		t.Fatal(err)
	}
	f.agent("agent-1", "idle", 0, "")
	f.after(0)
	f.after(time.Second)
	f.entry("agent-1", 3, f.clock.Now(), said("NO_REPLYING, as nothing changed."))
	f.synced("agent-1")
	f.after(lateGrace)
	f.after(time.Minute)
	f.ended("later", "")
}

// A turn that ended itself with bot done reads its final answer once it is whole, too.
func TestBotDonePostsItsAnswerWhole(t *testing.T) {
	t.Parallel()
	for name, late := range map[string]bool{"the rest comes later": true, "it is all here": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEndFixture(t)
			f.works()
			if _, err := f.s.Done(f.ctx, f.ann, "host-1", f.turnID, ""); err != nil {
				t.Fatal(err)
			}
			f.clock.Add(time.Second)
			if !late {
				f.agent("agent-1", "idle", 2, whole)
				f.after(0)
				f.after(time.Second)
				f.ended("a second later", whole)
				return
			}
			f.entry("agent-1", 2, f.clock.Now(), said(half))
			f.clock.Add(104 * time.Millisecond)
			f.report("agent-1", "idle", f.ago(0))
			for range 4 {
				f.after(2 * time.Second)
				f.ended("with the first piece alone", "")
			}
			f.grows(0, whole, true)
			f.after(time.Second)
			f.ended("with all of it", whole)
		})
	}
}

// A restart, a pass again and two engines at once put an answer right once, and pass it on once.
func TestTwoEnginesPutAnAnswerRightOnce(t *testing.T) {
	t.Parallel()
	f := newCutBetweenBots(t)
	f.exec(`UPDATE transcript_entries SET item = $1, received_at = $2 WHERE agent_id = 'agent-scout' AND seq_start = 1`, said(whole), f.clock.Now())
	f.synced("agent-scout")
	var wg sync.WaitGroup
	for range 2 {
		e := NewEngine(f.s)
		e.Logf = t.Logf
		wg.Go(func() {
			for range 3 {
				if err := e.mendCut(f.ctx); err != nil {
					t.Errorf("mendCut: %v", err)
				}
			}
		})
	}
	wg.Wait()
	f.wantReplaced()
	f.e = NewEngine(f.s)
	f.e.Logf = t.Logf
	f.after(time.Second)
	f.wantReplaced()
}

// cutBetweenBots is scout's answer to chief, posted and returned cut off.
type cutBetweenBots struct {
	*endFixture
	chief Bot
	asked Message // the owner's, to chief
}

func newCutBetweenBots(t *testing.T) *cutBetweenBots {
	t.Helper()
	f := &cutBetweenBots{endFixture: &endFixture{engineFixture: newEngineFixture(t)}}
	f.chief = f.onBot("chief", "Chief")
	f.onBot("scout", "Scout")
	f.primary(f.chief)
	f.asked = f.post1("chief", owner, NewMessage{Text: "Ask Scout"})
	f.pass()
	f.run(f.asked.TurnID, "agent-main")
	sent, err := f.s.Delegate(f.ctx, f.ann, "host-1", f.asked.TurnID, "scout", "What is on this week?")
	if err != nil {
		t.Fatal(err)
	}
	f.says(f.asked.TurnID, "Asked.")
	f.pass()
	f.turnID = sent.TurnID
	f.saysCut("agent-scout", half)
	f.ended("without the rest", half)
	if n := f.returned("body = $2", half); n != 1 {
		t.Fatalf("the cut answer went back %d times", n)
	}
	return f
}

// saysCut runs the turn on agent, which ends it with text, with no word that this is all.
func (f *cutBetweenBots) saysCut(agent, text string) {
	f.t.Helper()
	f.run(f.turnID, agent)
	f.entry(agent, 1, f.clock.Now(), said(text))
	f.clock.Add(100 * time.Millisecond)
	f.report(agent, "idle", f.ago(0))
	f.after(0)
	f.after(lateGrace)
}

func (f *cutBetweenBots) returned(where string, args ...any) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM bot_messages WHERE from_turn_id = $1 AND role = 'user' AND `+where, append([]any{f.turnID}, args...)...)
}

func (f *cutBetweenBots) wantReplaced() {
	f.t.Helper()
	f.ended("once it is all here", whole)
	if n := f.returned("body LIKE 'This replaces my last message to you, %' || $2 AND no_answer AND bot_id = $3", whole, f.chief.ID); n != 1 {
		f.t.Errorf("chief got the whole answer %d times", n)
	}
	if n := f.returned("true"); n != 2 {
		f.t.Errorf("chief got %d messages, want the cut one and the whole one", n)
	}
}

func TestABotThatGotACutAnswerGetsTheWholeOneOnce(t *testing.T) {
	t.Parallel()
	f := newCutBetweenBots(t)
	f.exec(`UPDATE transcript_entries SET item = $1, received_at = $2 WHERE agent_id = 'agent-scout' AND seq_start = 1`, said(whole), f.clock.Now())
	f.synced("agent-scout")
	f.after(0)
	f.wantReplaced()
	f.after(time.Minute)
	f.wantReplaced()
}

// The post in the main chat that a cut answer became reads whole too, with no second notice.
func TestAPostMadeFromACutAnswerIsPutRight(t *testing.T) {
	t.Parallel()
	f := newCutBetweenBots(t)
	f.collectAll(t)
	f.turnID = f.queued(f.chief.BackgroundThreadID)
	f.pass()
	const cut, all = "The boathouse is free on Tue", "The boathouse is free on Tuesday. The key is at the desk."
	f.saysCut("agent-bg", cut)
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE turn_id = $1 AND reason = 'asked' AND title = $2`, f.turnID, cut); n != 1 {
		t.Fatalf("the cut answer made %d posts", n)
	}
	notices := f.told()
	f.exec(`UPDATE transcript_entries SET item = $1, received_at = $2 WHERE agent_id = 'agent-bg' AND seq_start = 1`, said(all), f.clock.Now())
	f.synced("agent-bg")
	f.after(0)
	f.after(time.Minute)
	if n := f.count(`SELECT count(*) FROM bot_owner_posts p JOIN bot_messages m ON m.id = p.message_id
		WHERE p.turn_id = $1 AND p.title = 'The boathouse is free on Tuesday.' AND p.body = 'The key is at the desk.' AND m.body = E'**The boathouse is free on Tuesday.**\n\nThe key is at the desk.'`, f.turnID); n != 1 {
		t.Errorf("the post was not put right")
	}
	if n := f.count(`SELECT count(*) FROM bot_owner_posts WHERE turn_id = $1`, f.turnID); n != 1 {
		t.Errorf("%d posts", n)
	}
	if n := f.told(); n != notices {
		t.Errorf("%d more notices", n-notices)
	}
}

// cutInTopic is alpha-bot's answer in a topic, posted cut off.
type cutInTopic struct {
	*engineFixture
	topicID, turnID string
}

func newCutInTopic(t *testing.T) *cutInTopic {
	t.Helper()
	f := &cutInTopic{engineFixture: commsFixture(t)}
	p := f.asks("Feed is late", "@alpha-bot why is the feed late?")
	f.topicID, f.turnID = p.Topic.ID, p.Wakes[0].TurnID
	f.pass()
	f.run(f.turnID, "agent-a")
	const cut = "The parser st"
	f.entry("agent-a", 1, f.clock.Now(), said(cut))
	now := f.clock.Now()
	f.report("agent-a", "idle", &now)
	f.pass()
	f.clock.Add(lateGrace)
	f.pass()
	if got := f.says(); len(got) != 1 || got[0] != cut {
		t.Fatalf("the bot's messages = %q, want the cut one", got)
	}
	return f
}

// comes has all of the answer come, with its host's word.
func (f *cutInTopic) comes(all string) {
	f.t.Helper()
	f.clock.Add(4 * time.Second)
	f.exec(`UPDATE transcript_entries SET item = $1, received_at = $2 WHERE agent_id = 'agent-a' AND seq_start = 1`, said(all), f.clock.Now())
	f.synced("agent-a")
}

// says is what bots have said in the topic.
func (f *cutInTopic) says() (own []string) {
	f.t.Helper()
	for _, m := range f.topic(f.topicID).Messages {
		if m.Sender == SenderBot {
			own = append(own, m.Body)
		}
	}
	return own
}

// want checks that the topic's answer reads all, in messages messages of the bot, and that beta-bot was woken woken times.
func (f *cutInTopic) want(all string, messages, woken int) {
	f.t.Helper()
	own := f.says()
	if len(own) != messages || own[0] != all || !strings.HasSuffix(own[len(own)-1], all) {
		f.t.Errorf("the bot's messages = %q, want %d of %q", own, messages, all)
	}
	if n := f.count(`SELECT count(*) FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = 'beta-bot' AND t.kind = 'comms'`); n != woken {
		f.t.Errorf("beta-bot was woken %d times, want %d", n, woken)
	}
}

// A topic's answer is put right in place; a bot that it mentions gets the whole as a new message, once. A name in
// code is no mention.
func TestACutAnswerInATopicIsPutRight(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		all      string
		messages int // of the bot, after
		woken    int // beta-bot's turns
	}{
		"it mentions no one":                               {"The parser stopped, and email @media rules are fine.", 1, 0},
		"its end mentions another":                         {"The parser stopped. @beta-bot can you restart it?", 2, 1},
		"its end has a name in code":                       {"The parser stopped. Write `@beta-bot restart` or `@owner` to ask.", 1, 0},
		"its end has a name in a fence":                    {"The parser stopped. Write:\n\n```\n@beta-bot restart\n```\n\nThat is all.", 1, 0},
		"its end has a name in a fence that is not closed": {"The parser stopped. Write:\n\n```\n@beta-bot restart", 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCutInTopic(t)
			f.comes(tc.all)
			for range 3 {
				f.pass()
				f.clock.Add(time.Second)
			}
			f.want(tc.all, tc.messages, tc.woken)
			if v := f.topic(f.topicID); v.Topic.Status != TopicOpen {
				t.Errorf("the topic is %s", v.Topic.Status)
			}
		})
	}
}

// Two engines that find the same cut answer at once, each held at the turn's lock until both are there, a pass again, a
// restart, and an answer that grows once more: one message replaces it, and the bot it mentions is woken once.
func TestACutAnswerInATopicIsReplacedOnce(t *testing.T) {
	t.Parallel()
	const all = "The parser stopped. @beta-bot can you restart it?"
	f := newCutInTopic(t)
	f.comes(all)
	hold, err := f.d.Owner.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback(f.ctx) }()
	if _, err := hold.Exec(f.ctx, `SELECT 1 FROM bot_turns WHERE id = $1 FOR UPDATE`, f.turnID); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		e := NewEngine(f.s)
		e.Logf = t.Logf
		wg.Go(func() {
			for range 2 { // the second time as after a failure
				if err := e.mendCut(f.ctx); err != nil {
					t.Errorf("mendCut: %v", err)
				}
			}
		})
	}
	waiting := 0
	for deadline := time.Now().Add(10 * time.Second); waiting < 2 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		waiting = f.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`)
	}
	if err := hold.Rollback(f.ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if waiting != 2 {
		t.Fatalf("%d engines waited for the turn, want both", waiting)
	}
	if own := f.says(); len(own) != 2 || own[0] != all || !strings.HasPrefix(own[1], "This replaces my message m") || !strings.HasSuffix(own[1], all) {
		t.Fatalf("the bot's messages = %q", own)
	}
	f.e = NewEngine(f.s) // a restart
	f.e.Logf = t.Logf
	f.pass()
	f.comes(all + " Then tell @gamma-bot.")
	for range 3 {
		f.pass()
		f.clock.Add(time.Second)
	}
	f.want(all, 2, 1)
	if n := f.count(`SELECT count(*) FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE b.slug = 'gamma-bot'`); n != 0 {
		t.Errorf("gamma-bot was woken %d times", n)
	}
}

// Cutting a long text to what a topic's message holds makes no mention of a name in code, or of the beginning of one.
func TestCuttingATopicsTextMakesNoMention(t *testing.T) {
	t.Parallel()
	room := maxCommsBytes - len("\n[cut]")
	for name, end := range map[string]string{
		"in code":          " `@beta-bot restart` and more of it, to the end",
		"in a longer name": " @beta-bot-of-another-name and more of it, to the end",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			at := strings.Index(end, "@beta-bot") + len("@beta-bot") // it is cut right after this
			got := clipTopicText("@alpha-bot " + strings.Repeat("x", room-at-len("@alpha-bot ")) + end)
			wake, silent := parseMentions(got)
			if len(got) > maxCommsBytes || !strings.HasSuffix(got, "\n[cut]") || len(wake) != 1 || wake[0] != "alpha-bot" || len(silent) != 0 {
				t.Errorf("%d bytes, ending %q, mention %v and %v", len(got), got[len(got)-30:], wake, silent)
			}
		})
	}
}

// Cards come from the whole transcript: one that was not here when the cut answer was posted is added as it is put right.
func TestAPutRightAnswerHasTheCardsOfTheWholeTurn(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	_, _, _, token := f.seedPendingTargets(f.ann)
	f.works()
	f.cuts(half)
	f.ended("without the rest", half)
	id := int64(f.count(`SELECT id FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, f.turnID))
	if got := f.messageInvocations(id); len(got) != 0 {
		t.Fatalf("%d cards", len(got))
	}
	f.addToolCallEntry("host-1", "agent-1", 3, map[string]any{"type": "tool_call", "name": "run_command", "status": "completed",
		"detail": map[string]any{"type": "shell", "command": `pdw call intelligence__show_agent_token --data '{"id":"` + token + `"}'`,
			"output": "Command exited with code 0.\n\nCommand output:\n" + crlf(strings.ReplaceAll(agentTokenStdout(), exampleTokenID, token))}})
	f.grows(time.Second, whole, true)
	f.ended("once it is all here", whole)
	if got := f.messageInvocations(id); len(got) != 1 {
		t.Errorf("%d cards, want the one of the whole turn", len(got))
	}
}

// An error may come in pieces as well: the turn fails with all of it.
func TestAnErroredAgentsWordsAreReadWhole(t *testing.T) {
	t.Parallel()
	f := newEndFixture(t)
	f.works()
	f.entry("agent-1", 2, f.clock.Now(), said("API Err"))
	f.clock.Add(50 * time.Millisecond)
	f.report("agent-1", "error", f.ago(0))
	f.after(0)
	f.after(3 * time.Second)
	f.open("with a piece of the error")
	f.grows(0, `API Error: 529 {"type":"error"}`, true)
	f.failed("with all of it", "529")
	if n := f.count(`SELECT count(*) FROM commands WHERE kind = $1`, hostclient.BotTurnStartKind); n < 1 {
		t.Error("no start")
	}
}

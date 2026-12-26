package bot

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// An agent that wakes by itself after it answered (a command it had left running has ended) and has nothing to
// add says a quiet word. That is no answer to who asked: the answer before it is.

// The agent's own turns, as its host names them.
const (
	turnAsked  = "foreground-turn-maple-1"
	turnWoke   = "autonomous-turn-maple-2"
	turnWoke2  = "autonomous-turn-maple-3"
	turnAsked2 = "foreground-turn-maple-3"
)

// agentLine is one entry of a transcript: what was said in one of the agent's own turns, or item.
type agentLine struct {
	turn, text string
	item       map[string]any
}

func (l agentLine) entry() map[string]any {
	if l.item != nil {
		return l.item
	}
	return said(l.text)
}

// wokenKinds are the kinds of turn that an agent that woke by itself can end.
var wokenKinds = []string{"message", "asked by a bot", "topic", "routine"}

// woken is a running turn on agent-1 of one of wokenKinds.
type woken struct {
	*engineFixture
	kind, turnID, topicID string
}

func newWoken(t *testing.T, kind string) *woken {
	t.Helper()
	f := &woken{kind: kind}
	switch kind {
	case "message":
		f.engineFixture = newEngineFixture(t)
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Is the pump on?", "agent-1")
		f.turnID = m.TurnID
	case "asked by a bot":
		b := newAskedBetweenBots(t)
		f.engineFixture, f.turnID = b.engineFixture, b.turnID
		f.run(f.turnID, "agent-1")
	case "topic":
		f.engineFixture = commsFixture(t)
		p := f.asks("Pump", "@alpha-bot is the pump on?")
		f.topicID, f.turnID = p.Topic.ID, p.Wakes[0].TurnID
		f.pass()
		f.run(f.turnID, "agent-1")
	case "routine":
		f.engineFixture = newEngineFixture(t)
		f.bot(f.ann, "chief")
		if _, err := f.s.CreateRoutine(f.ctx, f.ann, owner, "chief", RoutineSpec{Name: str("Check"), Instructions: str("Check."), Every: str("1h")}); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(time.Hour)
		f.pass()
		if err := f.d.Owner.QueryRow(f.ctx, `SELECT id::text FROM bot_turns WHERE kind = 'routine'`).Scan(&f.turnID); err != nil {
			t.Fatal(err)
		}
		f.run(f.turnID, "agent-1")
	default:
		t.Fatalf("no kind %q", kind)
	}
	return f
}

// line writes l as entry seq of agent-1's transcript, or in place of it.
func (f *woken) line(seq int, l agentLine) {
	f.t.Helper()
	f.entry("agent-1", seq, f.clock.Now(), l.entry())
	f.exec(`UPDATE transcript_entries SET turn_id = $2 WHERE agent_id = 'agent-1' AND seq_start = $1`, seq, l.turn)
}

// grows has the rest of entry seq come, as text.
func (f *woken) grows(seq int, text string) {
	f.t.Helper()
	f.clock.Add(time.Second)
	f.exec(`UPDATE transcript_entries SET item = $2, received_at = $3 WHERE agent_id = 'agent-1' AND seq_start = $1`, seq, said(text), f.clock.Now())
	f.synced("agent-1")
	f.pass()
}

// says has agent-1 write lines and go idle; whole is its host's word that this is all.
func (f *woken) says(whole bool, lines ...agentLine) {
	f.t.Helper()
	for i, l := range lines {
		f.clock.Add(100 * time.Millisecond)
		f.line(i+1, l)
	}
	now := f.clock.Now()
	f.heard("agent-1", now)
	f.report("agent-1", "idle", &now)
	if whole {
		f.synced("agent-1")
	}
	f.pass()
	f.clock.Add(lateGrace + 2*time.Second)
	f.pass()
}

// posts is all that the turn's bot has said, in its chat and in the topic.
func (f *woken) posts() []string {
	f.t.Helper()
	out := f.turnReplies(f.turnID)
	if f.topicID != "" {
		for _, m := range f.topic(f.topicID).Messages {
			if m.Sender == SenderBot {
				out = append(out, m.Body)
			}
		}
	}
	return out
}

// want checks that the turn succeeded and posted want, now, after more passes, and after a restart, also one that
// came before the turn was settled.
func (f *woken) want(want ...string) {
	f.t.Helper()
	check := func(when string) {
		f.t.Helper()
		if turn, _ := f.turn(f.turnID); turn.Status != TurnSucceeded {
			f.t.Fatalf("%s: the turn is %s (%s), want it succeeded", when, turn.Status, turn.Error)
		}
		if got := f.posts(); !slices.Equal(got, want) {
			f.t.Fatalf("%s: posted %q, want %q", when, got, want)
		}
	}
	check("when it ended")
	f.clock.Add(time.Minute)
	f.pass()
	check("after another pass")
	f.e = NewEngine(f.s)
	f.e.Logf = f.t.Logf
	f.clock.Add(time.Minute)
	f.pass()
	check("after a restart")
	f.exec(`UPDATE bot_turns SET settled_at = NULL WHERE id = $1`, f.turnID)
	for range 3 {
		f.clock.Add(lateGrace + 2*time.Second)
		f.pass()
	}
	check("after a restart before it was settled")
}

// quiet is what a turn that ends on word posts: nothing, but the owner's own message always gets what was said last.
func (f *woken) quiet(word string) []string {
	if f.kind == "message" {
		return []string{word}
	}
	return nil
}

func eachWoken(t *testing.T, test func(t *testing.T, f *woken)) {
	t.Helper()
	for _, kind := range wokenKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			test(t, newWoken(t, kind))
		})
	}
}

func TestAnAnswerIsNotLostWhenItsAgentWakesWithNothingToAdd(t *testing.T) {
	t.Parallel()
	ran := map[string]any{"type": "tool_call", "name": "Bash", "status": "completed"}
	for name, lines := range map[string][]agentLine{
		"NO_REPLY":     {{turn: turnAsked, text: whole}, {turn: turnWoke, text: NoReply}},
		"HEARTBEAT_OK": {{turn: turnAsked, text: whole}, {turn: turnWoke, text: HeartbeatOK}},
		"it says why":  {{turn: turnAsked, text: whole}, {turn: turnWoke, text: "NO_REPLY: that was the old watcher."}},
		"it woke twice": {{turn: turnAsked, text: whole}, {turn: turnWoke, text: NoReply},
			{turn: turnWoke2, text: HeartbeatOK}},
		"it looked first": {{turn: turnAsked, text: whole}, {turn: turnWoke, text: "Looking at what ended."},
			{turn: turnWoke, item: ran}, {turn: turnWoke, text: NoReply}},
		"a note before the answer": {{turn: turnAsked, text: progress}, {turn: turnAsked, item: ran}, {turn: turnAsked, text: whole},
			{turn: turnWoke, text: NoReply}},
		// the entry of a command that was left running has the turn it ended in
		"the command itself": {{turn: turnWoke, item: ran}, {turn: turnAsked, text: whole}, {turn: turnWoke, item: ran},
			{turn: turnAsked, item: ran}, {turn: turnWoke, text: NoReply}},
		"what woke it had more to say, then nothing": {{turn: turnAsked, text: progress}, {turn: turnWoke, text: whole},
			{turn: turnWoke2, text: NoReply}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachWoken(t, func(t *testing.T, f *woken) {
				f.says(true, lines...)
				f.want(whole)
				if turn, _ := f.turn(f.turnID); turn.Outcome != "replied" {
					t.Errorf("outcome %q", turn.Outcome)
				}
				if f.kind == "asked by a bot" {
					if n := f.count(`SELECT count(*) FROM bot_messages WHERE from_turn_id = $1 AND role = 'user' AND body = $2`, f.turnID, whole); n != 1 {
						t.Errorf("the bot that asked got the answer %d times", n)
					}
				}
			})
		})
	}
}

// All that is quiet for another reason stays so.
func TestAQuietWordStaysQuiet(t *testing.T) {
	t.Parallel()
	const apiError = `API Error: 529 {"type":"error"}`
	for name, lines := range map[string][]agentLine{
		"in the turn of the text before it": {{turn: turnAsked, text: whole}, {turn: turnAsked, text: NoReply}},
		"the answer was quiet too":          {{turn: turnAsked, text: NoReply}, {turn: turnWoke, text: NoReply}},
		"a note and a quiet answer":         {{turn: turnAsked, text: progress}, {turn: turnAsked, text: NoReply}, {turn: turnWoke, text: NoReply}},
		"asked again":                       {{turn: turnAsked, text: whole}, {turn: turnAsked2, text: NoReply}},
		"asked again, and no words": {{turn: turnAsked, text: whole}, {turn: turnAsked2, item: asked("second")},
			{turn: turnWoke2, text: NoReply}},
		"asked while it was awake":                    {{turn: turnAsked, text: whole}, {turn: turnWoke, item: asked("second")}, {turn: turnWoke, text: NoReply}},
		"no turns, as of another host":                {{text: whole}, {text: NoReply}},
		"no turn of the answer":                       {{text: whole}, {turn: turnWoke, text: NoReply}},
		"no turn of the quiet word":                   {{turn: turnAsked, text: whole}, {text: NoReply}},
		"no turn of a text between":                   {{turn: turnAsked, text: whole}, {text: progress}, {turn: turnWoke, text: NoReply}},
		"an agent that does not say who began a turn": {{turn: "acp:maple-1", text: whole}, {turn: "acp:maple-2", text: NoReply}},
		"another such agent":                          {{turn: "codex-turn-maple-0", text: whole}, {turn: "codex-turn-maple-1", text: NoReply}},
		"a provider's error":                          {{turn: turnAsked, text: apiError}, {turn: turnWoke, text: NoReply}},
		"an error entry": {{turn: turnAsked, text: whole}, {turn: turnAsked, item: map[string]any{"type": "error", "text": apiError}},
			{turn: turnWoke, text: NoReply}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachWoken(t, func(t *testing.T, f *woken) {
				f.says(true, lines...)
				f.want(f.quiet(NoReply)...)
			})
		})
	}
	t.Run("the bot said so itself", func(t *testing.T) {
		t.Parallel()
		f := newWoken(t, "routine")
		if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", f.turnID, ""); err != nil {
			t.Fatal(err)
		}
		f.says(true, agentLine{turn: turnAsked, text: whole}, agentLine{turn: turnWoke, text: HeartbeatOK})
		f.want()
	})
}

func TestOtherWordsOfAnAgentThatWokeAreStillTheAnswer(t *testing.T) {
	t.Parallel()
	eachWoken(t, func(t *testing.T, f *woken) {
		f.says(true, agentLine{turn: turnAsked, text: progress}, agentLine{turn: turnWoke, text: whole})
		f.want(whole)
	})
}

// What was posted before is not posted again, and an answer after it is not lost.
func TestAWokenAgentsAnswerBesideWhatItPosted(t *testing.T) {
	t.Parallel()
	const first = "The pump is on. You have two meetings on Tuesday, and the afternoon is free."
	replied := func(turn string, m Message) agentLine {
		return agentLine{turn: turn, item: map[string]any{"type": "tool_call", "name": "Bash", "status": "completed",
			"detail": map[string]any{"type": "shell", "command": "intelligence bot reply 'x'", "output": printedReply(t, m)}}}
	}
	answer, quiet := agentLine{turn: turnAsked, text: whole}, agentLine{turn: turnWoke, text: NoReply}
	for name, tc := range map[string]struct {
		reply string
		lines func(Message) []agentLine
		want  []string
	}{
		"in the reply": {first, func(m Message) []agentLine { return []agentLine{replied(turnAsked, m), answer, quiet} }, []string{first}},
		"after the reply": {"The pump is on.", func(m Message) []agentLine { return []agentLine{replied(turnAsked, m), answer, quiet} },
			[]string{"The pump is on.", whole}},
		"before the reply":          {"The pump is on.", func(m Message) []agentLine { return []agentLine{answer, replied(turnAsked, m), quiet} }, []string{"The pump is on."}},
		"it replied once awake":     {"The pump is on.", func(m Message) []agentLine { return []agentLine{answer, replied(turnWoke, m), quiet} }, []string{"The pump is on."}},
		"a reply that has no place": {"The pump is on.", func(Message) []agentLine { return []agentLine{answer, quiet} }, []string{"The pump is on."}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newWoken(t, "message")
			m, err := f.s.Reply(f.ctx, f.ann, "host-1", f.turnID, tc.reply)
			if err != nil {
				t.Fatal(err)
			}
			f.says(true, tc.lines(m)...)
			f.want(tc.want...)
		})
	}
	for name, tc := range map[string]struct{ posted, want []string }{
		"in the topic":                   {[]string{whole}, []string{whole}},
		"in the topic, and more after":   {[]string{whole, "The gate is shut."}, []string{whole, "The gate is shut."}},
		"in the topic, among more words": {[]string{first}, []string{first}},
		"something else in the topic":    {[]string{"The gate is shut."}, []string{"The gate is shut.", whole}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newWoken(t, "topic")
			for _, text := range tc.posted {
				f.tells(f.turnID, f.topicID, text)
			}
			f.says(true, answer, quiet)
			f.want(tc.want...)
		})
	}
}

func TestAWokenAgentsAnswerAfterBotDone(t *testing.T) {
	t.Parallel()
	eachWoken(t, func(t *testing.T, f *woken) {
		if _, err := f.s.Done(f.ctx, f.ann, "host-1", f.turnID, ""); err != nil {
			t.Fatal(err)
		}
		f.says(true, agentLine{turn: turnAsked, text: whole}, agentLine{turn: turnWoke, text: NoReply})
		f.want(whole)
	})
}

// A reflection posts nothing, and its last word is what counts.
func TestAReflectionThatWokeStaysAsItWas(t *testing.T) {
	t.Parallel()
	f := &woken{engineFixture: newEngineFixture(t), kind: "reflect"}
	b := f.reflecting("chief")
	f.ownerSaid(b, "Is the pump on?", "Yes.")
	f.pass()
	f.turnID = f.wantReflections(b, 1, "after a pass")[0]
	f.pass()
	f.run(f.turnID, "agent-1")
	f.says(true, agentLine{turn: turnAsked, text: whole}, agentLine{turn: turnWoke, text: NoReply})
	f.want()
	if turn, _ := f.turn(f.turnID); turn.Outcome != "no_change" || turn.Summary != "" {
		t.Errorf("outcome %q, summary %q", turn.Outcome, turn.Summary)
	}
}

// The quiet word and the answer can each come in pieces, from a host that does not say when it is all.
func TestAWokenAgentsWordsInPieces(t *testing.T) {
	t.Parallel()
	t.Run("the quiet word", func(t *testing.T) {
		t.Parallel()
		eachWoken(t, func(t *testing.T, f *woken) {
			f.says(false, agentLine{turn: turnAsked, text: whole}, agentLine{turn: turnWoke, text: "NO_"})
			if got := f.posts(); len(got) != 0 {
				t.Fatalf("posted %q", got)
			}
			f.grows(2, NoReply)
			f.want(whole)
		})
	})
	t.Run("the quiet word, with no word from its host", func(t *testing.T) {
		t.Parallel()
		eachWoken(t, func(t *testing.T, f *woken) {
			f.says(false, agentLine{turn: turnAsked, text: whole}, agentLine{turn: turnWoke, text: NoReply})
			f.want(whole)
		})
	})
	t.Run("the answer", func(t *testing.T) {
		t.Parallel()
		eachWoken(t, func(t *testing.T, f *woken) {
			f.says(false, agentLine{turn: turnAsked, text: half}, agentLine{turn: turnWoke, text: NoReply})
			if got := f.posts(); !slices.Equal(got, []string{half}) {
				t.Fatalf("posted %q", got)
			}
			f.grows(1, whole)
			f.want(whole)
		})
	})
	t.Run("an answer that another text begins with", func(t *testing.T) {
		t.Parallel()
		f := newWoken(t, "message")
		f.says(true, agentLine{turn: turnAsked, text: half}, agentLine{turn: turnWoke, text: NoReply})
		f.clock.Add(time.Second)
		f.line(3, agentLine{turn: turnWoke2, text: whole})
		now := f.clock.Now()
		f.report("agent-1", "idle", &now)
		f.synced("agent-1")
		f.pass()
		f.want(half)
	})
}

// A container bot's host reads its agent's timeline itself, and has the same turns in it.
func TestAContainerBotsAnswerIsNotLostWhenItsAgentWakes(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		lines []agentLine
		want  string
	}{
		"it woke":         {[]agentLine{{turn: turnAsked, text: whole}, {turn: turnWoke, text: NoReply}}, whole},
		"it woke twice":   {[]agentLine{{turn: turnAsked, text: whole}, {turn: turnWoke, text: NoReply}, {turn: turnWoke2, text: NoReply}}, whole},
		"the same turn":   {[]agentLine{{turn: turnAsked, text: whole}, {turn: turnAsked, text: NoReply}}, NoReply},
		"no turns":        {[]agentLine{{text: whole}, {text: NoReply}}, NoReply},
		"an error before": {[]agentLine{{turn: turnAsked, text: `API Error: 529 {"type":"error"}`}, {turn: turnWoke, text: NoReply}}, NoReply},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			turn := boxedTurn(f)
			entries := []paseo.TimelineEntry{{SeqStart: 1, SeqEnd: 1, TurnID: tc.lines[0].turn, Item: json.RawMessage(`{"type":"user_message","text":"Status?"}`)}}
			for i, l := range tc.lines {
				item, err := json.Marshal(l.entry())
				if err != nil {
					t.Fatal(err)
				}
				entries = append(entries, paseo.TimelineEntry{SeqStart: i + 2, SeqEnd: i + 2, TurnID: l.turn, Item: item})
			}
			for range 2 {
				if _, err := f.s.FinishContainer(f.ctx, f.ann, "box-1", turn, hostclient.SummarizeBotTurn(entries, turn)); err != nil {
					t.Fatal(err)
				}
				f.pass()
				if got := strings.Join(f.turnReplies(turn), " // "); got != tc.want {
					t.Fatalf("posted %q, want %q", got, tc.want)
				}
			}
		})
	}
}

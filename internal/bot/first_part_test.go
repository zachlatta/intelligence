package bot

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestCheckedPartInstructions(t *testing.T) {
	t.Parallel()
	const previousBytes = 969
	if len(ackPrompt) > previousBytes+150 {
		t.Errorf("ackPrompt is %d bytes, limit %d", len(ackPrompt), previousBytes+150)
	}
	for _, rule := range []string{
		"An urgent step (an alert, heat, a lockout) always goes first.",
		"Keep quick answers (<30s) to one short reply.",
		"For >20s of tool work, start with one line using `intelligence bot reply --ack --text \"<what you're checking>\"`",
		"Say only what you're checking. If refused, go on. This line does not count as the checked part.",
		"After the first few checks and before each long step, send any checked part of the answer you have so far with `--ack`",
		"at most once per request, in at most 60 words",
		"For questions and tasks, say what you found or what you've done and verified, and what's still under way.",
		"Only report what no later step should change. Never guess or call unchecked work done.",
		"Skip this part if the full answer is seconds away.",
		"Finish all checks. If a later check changed the part you sent, say so first.",
		"Your final answer must stand alone.",
		"Explicitly answer every question and state the outcome of each action, briefly restating even results already sent.",
		"Report only verified facts and flag unknowns.",
		"After only an ack or this part, never end with NO_REPLY. The full answer is still owed.",
	} {
		if !strings.Contains(ackPrompt, rule) {
			t.Errorf("ackPrompt lacks %q", rule)
		}
	}
}

// Only a turn with a message of the owner's is told to send the part it has checked first, once, and in the turn's
// prompt: the shared rules, whose hash ends a session when it changes, do not have it.
func TestOnlyAnOwnersTurnIsToldToSendItsCheckedPartFirst(t *testing.T) {
	t.Parallel()
	b := Bot{ID: "11111111-2222-4333-8444-555555555555", Slug: "scout", Name: "Scout", Runtime: RuntimePaseo}
	box := b
	box.Runtime = RuntimeContainer
	lanes := b
	lanes.MaxTurns, lanes.CommsWakesEnabled, lanes.AllowEmergencyNotices = 2, true, true
	// Pin the pre-change session hash with topic wakes on. comms_prompt_test.go covers wakes off.
	if got := SharedRulesHash(lanes); got != "a6851558c69059fc" {
		t.Errorf("shared rules changed, hash %q", got)
	}
	message, routine, reflect := Turn{ID: "66666666-7777-4888-9999-000000000000", Kind: "message"}, Turn{Kind: "routine"}, Turn{Kind: KindReflect}
	asks := []Message{{ID: 1, Role: "user", Origin: OriginOwner, Body: "Is the shed locked?"}}
	other := []Message{{ID: 2, Role: "user", Origin: OriginBot, Author: "bot:chief", Body: "Is the shed locked?"}}
	for name, tc := range map[string]struct {
		in   PromptInput
		want int
	}{
		"the owner's message":          {PromptInput{Bot: b, Turn: message, Messages: asks}, 1},
		"their first":                  {PromptInput{Bot: b, Turn: message, Messages: asks, FirstOwnerTurn: true}, 1},
		"a session that goes on":       {PromptInput{Bot: b, Turn: message, Messages: asks, Continuing: true}, 1},
		"in a container":               {PromptInput{Bot: box, Turn: message, Messages: asks}, 1},
		"with topic wakes":             {PromptInput{Bot: lanes, Turn: message, Messages: asks}, 1},
		"empty owner text":             {PromptInput{Bot: b, Turn: message, Messages: []Message{{Origin: OriginOwner}}}, 1},
		"owner copy":                   {PromptInput{Bot: b, Turn: message, Messages: []Message{{Origin: OriginSystem, copyOf: 1}}}, 1},
		"no messages":                  {PromptInput{Bot: b, Turn: message}, 0},
		"owner only in history":        {PromptInput{Bot: b, Turn: message, History: asks, Messages: other}, 0},
		"scheduled background routine": {PromptInput{Bot: lanes, Turn: routine, Scheduled: true, Routine: &Routine{Name: "Sweep"}, Other: otherSide{Side: sideBackground}}, 0},
		"goal with owner input":        {PromptInput{Bot: b, Turn: Turn{Kind: "goal"}, Goal: &Goal{ID: message.ID}, Messages: asks}, 0},
		"two messages and another's":   {PromptInput{Bot: b, Turn: message, Messages: slices.Concat(asks, other, asks)}, 1},
		"a routine":                    {PromptInput{Bot: b, Turn: routine, Routine: &Routine{Name: "Sweep", Instructions: "Look."}}, 0},
		"another bot's request":        {PromptInput{Bot: b, Turn: message, Messages: other}, 0},
		"a reflection":                 {PromptInput{Bot: b, Turn: reflect}, 0},
		"a heartbeat":                  {PromptInput{Bot: b, Turn: Turn{Kind: "heartbeat"}}, 0},
	} {
		system, turn := BuildPrompt(tc.in)
		if n := strings.Count(turn, ackPrompt); n != tc.want {
			t.Errorf("%s: told %d times, want %d:\n%s", name, n, tc.want, turn)
		}
		if strings.Contains(system, "--ack") || strings.Contains(system, "checked part") {
			t.Errorf("%s: the shared rules have it, so its hash would end every session", name)
		}
	}
}

// ack posts text as a word before the turn's answer.
func (f *engineFixture) ack(turn, text string) {
	f.t.Helper()
	if _, err := f.s.AckReply(f.ctx, f.ann, "host-1", turn, text); err != nil {
		f.t.Fatal(err)
	}
	if got, _ := f.turn(turn); got.Replied || got.Held || got.Outcome != "" {
		f.t.Fatalf("after %q: replied %v, sent back %v, outcome %q, want a turn that has not answered", text, got.Replied, got.Held, got.Outcome)
	}
}

// A turn says what it is checking, then the part it has checked, then its answer: all three stay as they were sent, the
// owner's follow-up after the second still joins the turn, and the phone is told once, of the answer.
func TestTheCheckedPartGoesBeforeTheAnswer(t *testing.T) {
	t.Parallel()
	f, turn := lengthFixture(t)
	part := "The pump is on. Still checking its filter. " + words(ReplyWords-8)
	if n := wordsInView(part); n != ReplyWords {
		t.Fatalf("the part has %d words, want %d", n, ReplyWords)
	}
	f.ack(turn, "Looking at the pump.")
	f.ack(turn, part)
	f.pass()
	if n := f.count(`SELECT count(*) FROM notification_events`); len(f.push.msgs) != 0 || n != 0 {
		t.Fatalf("the phone was told before the answer: %+v, %d notices", f.push.msgs, n)
	}
	f.agent("agent-1", "running", 1, "")
	more, err := f.s.PostMessage(f.ctx, f.ann, owner, "chief", "", "And the valve?")
	if err != nil {
		t.Fatal(err)
	}
	if more.TurnID != turn {
		t.Fatalf("the follow-up went to turn %q, want %s", more.TurnID, turn)
	}
	steers := f.commands(hostclient.SendMessageKind)
	if len(steers) != 1 {
		t.Fatalf("%d messages to the agent, want the follow-up", len(steers))
	}
	f.finish(steers[0].ID, hostclient.CommandSucceeded, hostclient.CommandResult{}, "")
	f.clock.Add(steerGrace + time.Second)
	const answer = "The pump is on, its filter is clean and the valve is open."
	f.agent("agent-1", "idle", 2, answer)
	f.pass()
	f.clock.Add(2 * time.Second)
	f.pass()
	f.wantSaid("two parts and the answer", turn, "Looking at the pump.", part, answer)
	if len(f.push.msgs) != 1 || !strings.Contains(f.push.msgs[0].Body, answer) {
		t.Errorf("phone = %+v, want one notice, of the answer", f.push.msgs)
	}
}

// What a turn that ends without its answer leaves after the part it has checked. NO_REPLY is no way to end one that has
// not answered the owner: the word itself is posted, and told to their phone, as any last text is (keepsQuietTx). After
// `intelligence bot quiet` the part stays as the last word, and no one is told. Once the answer is sent, NO_REPLY adds nothing.
func TestACheckedPartIsNotTheAnswer(t *testing.T) {
	t.Parallel()
	const part = "The pump is on. Still checking its filter."
	for name, tc := range map[string]struct {
		end     func(f *engineFixture, turn string)
		outcome string
		said    []string
		phone   []string
	}{
		"NO_REPLY": {func(f *engineFixture, _ string) { f.agent("agent-1", "idle", 1, NoReply) }, "replied", []string{part, NoReply}, []string{NoReply}},
		"the answer sent, then NO_REPLY": {func(f *engineFixture, turn string) {
			f.reply(turn, "The pump is on and its filter is clean.")
			f.agent("agent-1", "idle", 1, NoReply)
		}, "replied", []string{part, "The pump is on and its filter is clean."}, []string{"The pump is on and its filter is clean."}},
		"quiet": {func(f *engineFixture, turn string) {
			if _, err := f.s.Quiet(f.ctx, f.ann, "host-1", turn, ""); err != nil {
				f.t.Fatal(err)
			}
			f.agent("agent-1", "idle", 1, "Nothing more.")
		}, "no_change", []string{part}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, turn := lengthFixture(t)
			f.ack(turn, part)
			tc.end(f, turn)
			f.pass()
			f.clock.Add(2 * time.Second)
			f.pass()
			if got, _ := f.turn(turn); got.Status != TurnSucceeded || got.Outcome != tc.outcome {
				t.Errorf("turn = %s, %s, want succeeded, %s", got.Status, got.Outcome, tc.outcome)
			}
			f.wantSaid(name, turn, tc.said...)
			var phone []string
			for _, p := range f.push.msgs {
				phone = append(phone, p.Body)
			}
			if !slices.Equal(phone, tc.phone) {
				t.Errorf("the phone was told %q, want %q", phone, tc.phone)
			}
		})
	}
}

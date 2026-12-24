package bot

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// placementStep is one entry of a turn's transcript: text the bot wrote, or a shell command it ran, whose
// output has {id0}, {id1}, ... for the ids of the turn's replies and {json0}, ... for what
// `intelligence bot reply` prints of them.
type placementStep struct {
	text   string
	cmd    string
	output string
	failed bool // it exited non-zero, as Paseo records it for Claude: the output is in the error
	codex  bool // the same for Codex, whose output stays in the detail
}

// printedReply is what `intelligence bot reply` prints of m.
func printedReply(t *testing.T, m Message) string {
	t.Helper()
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// items are the transcript entries of steps.
func (p *placedTurn) items(steps []placementStep) []map[string]any {
	p.f.t.Helper()
	fill := []string{"{back}", p.back}
	for i, m := range p.replies {
		fill = append(fill, fmt.Sprintf("{id%d}", i), fmt.Sprint(m.ID), fmt.Sprintf("{json%d}", i), printedReply(p.f.t, m))
	}
	var out []map[string]any
	for _, st := range steps {
		if st.cmd == "" {
			out = append(out, map[string]any{"type": "assistant_message", "text": st.text})
			continue
		}
		// The status is all there is to go by: the command's exit code is often not recorded.
		output := strings.NewReplacer(fill...).Replace(st.output)
		detail := map[string]any{"type": "shell", "command": st.cmd}
		item := map[string]any{"type": "tool_call", "name": "Bash", "status": "completed", "detail": detail}
		if st.failed || st.codex {
			item["status"] = "failed"
		}
		if st.failed {
			item["error"] = map[string]any{"type": "tool_result", "content": "Exit code 1\n" + output, "is_error": true}
		} else {
			detail["output"] = output
		}
		out = append(out, item)
	}
	return out
}

// boxedTurn starts a container bot's turn on box-1 that answers the owner.
func boxedTurn(f *engineFixture) string {
	f.t.Helper()
	f.e.Container = ContainerLauncher{}
	f.containerHost(f.ann, "box-1")
	f.publishImage()
	sp := spec("boxed")
	sp.Runtime = RuntimeContainer
	if _, err := f.s.Create(f.ctx, f.ann, owner, sp); err != nil {
		f.t.Fatal(err)
	}
	m, err := f.s.PostMessage(f.ctx, f.ann, owner, "boxed", "", "Status?")
	if err != nil {
		f.t.Fatal(err)
	}
	f.pass()
	f.finish(f.startOf(m.TurnID), hostclient.CommandSucceeded, hostclient.CommandResult{AgentID: "ag-c", WorkspaceID: "wks-c"}, "")
	return m.TurnID
}

// placedTurn is a turn on either runtime whose replies and transcript a test writes.
type placedTurn struct {
	f                   *engineFixture
	runtime, host, turn string
	replies             []Message
	back                string // what a reply that was sent back was answered with, {back} in an output
}

func startPlacedTurn(t *testing.T, runtime string) *placedTurn {
	t.Helper()
	p := &placedTurn{f: newEngineFixture(t), runtime: runtime, host: "host-1"}
	if runtime == RuntimeContainer {
		p.host, p.turn = "box-1", boxedTurn(p.f)
		return p
	}
	p.f.bot(p.f.ann, "chief")
	m, _ := p.f.startChat("chief", "Status?", "ag-1")
	p.turn = m.TurnID
	return p
}

func (p *placedTurn) reply(text string) {
	p.f.t.Helper()
	m, err := p.f.s.Reply(p.f.ctx, p.f.ann, p.host, p.turn, text)
	if err != nil {
		p.f.t.Fatal(err)
	}
	p.replies = append(p.replies, m)
}

// end has the turn's agent finish with the transcript of steps, and returns what the turn posted in all.
func (p *placedTurn) end(steps []placementStep) []string {
	f := p.f
	f.t.Helper()
	items := p.items(steps)
	if p.runtime == RuntimeContainer {
		entries := []paseo.TimelineEntry{}
		for i, item := range append([]map[string]any{{"type": "user_message", "text": "Status?"}}, items...) {
			b, err := json.Marshal(item)
			if err != nil {
				f.t.Fatal(err)
			}
			entries = append(entries, paseo.TimelineEntry{SeqStart: i + 1, SeqEnd: i + 1, Item: b})
		}
		if _, err := f.s.FinishContainer(f.ctx, f.ann, p.host, p.turn, hostclient.SummarizeBotTurn(entries, p.turn)); err != nil {
			f.t.Fatal(err)
		}
		f.pass()
	} else {
		for i, item := range items {
			f.entry("ag-1", i+1, f.clock.Now(), item)
		}
		f.agent("ag-1", "idle", len(items)+1, "")
		f.pass()
		f.clock.Add(lateGrace + 2*time.Second)
		f.pass()
	}
	if turn, _ := f.turn(p.turn); turn.Status != TurnSucceeded || turn.Outcome != "replied" {
		f.t.Fatalf("turn = %+v, want it to have replied and succeeded", turn)
	}
	return f.turnReplies(p.turn)
}

// A reply is placed where a call that ran `intelligence bot reply` shows its id, however little of the output
// is left, or where any call shows it whole. Only what the bot wrote after its last reply is posted, and
// nothing more while a reply is not placed.
func TestOnlyTextAfterThePlacedRepliesIsPosted(t *testing.T) {
	t.Parallel()
	const (
		before = "Let me write that up for you."
		answer = "All four sensors are fine."
		early  = "Checking the sensors now."
		second = "Two of four are done."
	)
	one, two := []string{early}, []string{early, second}
	for name, tc := range map[string]struct {
		posted []string
		steps  []placementStep
		want   string // what is posted after posted: "" for nothing
	}{
		// What bots really do: they shorten the output, and a pipe hides whether the reply was sent.
		"first two lines": {one, []placementStep{
			{text: before},
			{cmd: `intelligence bot reply --turn T --text "Checking the sensors now." | head -2`, output: "{\n  \"id\": {id0},\n"},
			{text: answer},
		}, answer},
		"first three lines, then another command": {one, []placementStep{
			{text: before},
			{cmd: `intelligence bot reply --turn T --text @r.md | head -3; rm r.md`, output: "{\n  \"id\": {id0},\n  \"botId\": \"b\",\n"},
			{text: answer},
		}, answer},
		"first four lines, then another command": {one, []placementStep{
			{text: before},
			{cmd: `intelligence bot reply --turn T --text @r.md | head -4; ls`, output: "{\n  \"id\": {id0},\n  \"botId\": \"b\",\n  \"threadId\": \"c\",\nnotes.md\n"},
			{text: answer},
		}, answer},
		"first characters, then another command": {one, []placementStep{
			{text: before},
			{cmd: `intelligence bot reply --turn T --text @r.md | head -c 300; rm r.md`, output: "{\n  \"id\": {id0},\n  \"botId\": \"b\",\n  \"thre"},
			{text: answer},
		}, answer},
		"only the line of the id": {one, []placementStep{
			{text: before},
			{cmd: `intelligence bot reply --turn T --text @r.md 2>&1 | grep -E '"id"' | head -1; rm -f r.md; ls; date`, output: "  \"id\": {id0},\nnotes.md\nThu\n"},
			{text: answer},
		}, answer},
		"in the middle of a long script": {one, []placementStep{
			{text: before},
			{cmd: "set -e\ncd notes\nls\ncat > r.md <<'EOF'\nIt's on its way.\nEOF\nfor i in 1; do\n  intelligence bot reply --turn T --text @r.md | head -2\ndone\nmake check\n",
				output: "a.md\nb.md\n{\n  \"id\": {id0},\nok 1\nok 2\n"},
			{text: answer},
		}, answer},

		"whole output": {one, []placementStep{
			{text: before}, {cmd: `intelligence bot reply --text @r.md`, output: "{json0}"}, {text: answer},
		}, answer},
		"whole output of a script": {one, []placementStep{
			{text: before}, {cmd: `./send.sh`, output: "sending\n{json0}sent\n"}, {text: answer},
		}, answer},
		"a later command of the call failed": {one, []placementStep{
			{text: before}, {cmd: `intelligence bot reply --text @r.md; grep -q nope r.md`, output: "{json0}", failed: true}, {text: answer},
		}, answer},
		"a later command of the call failed, in Codex": {one, []placementStep{
			{text: before}, {cmd: `intelligence bot reply --text @r.md; grep -q nope r.md`, output: "{json0}", codex: true}, {text: answer},
		}, answer},
		"a later command of the call failed after a shortened reply": {one, []placementStep{
			{text: before}, {cmd: `intelligence bot reply --text @r.md | head -2; grep -q nope r.md`, output: "{\n  \"id\": {id0},\n", failed: true}, {text: answer},
		}, answer},
		"two replies in one call": {two, []placementStep{
			{cmd: `intelligence bot reply --text @a.md | head -2 && intelligence bot reply --text @b.md | head -2`, output: "{\n  \"id\": {id0},\n{\n  \"id\": {id1},\n"}, {text: answer},
		}, answer},
		"a failed first try, then a second": {one, []placementStep{
			{cmd: `intelligence bot reply --text @r.md | head -2`, output: "error: the server is away\n"},
			{text: before},
			{cmd: `intelligence bot reply --text @r.md | head -2`, output: "{\n  \"id\": {id0},\n"},
			{text: answer},
		}, answer},

		"nothing after a shortened reply": {one, []placementStep{
			{text: before}, {cmd: `intelligence bot reply --text @r.md | head -2`, output: "{\n  \"id\": {id0},\n"},
		}, ""},
		"nothing after a whole reply": {one, []placementStep{
			{text: before}, {cmd: `intelligence bot reply --text @r.md`, output: "{json0}"},
		}, ""},
		"nothing after the second try": {one, []placementStep{
			{cmd: `intelligence bot reply --text @r.md`, output: "error: the server is away\n", failed: true},
			{text: before},
			{cmd: `intelligence bot reply --text @r.md`, output: "{json0}"},
		}, ""},
		"nothing after the last of two replies": {two, []placementStep{
			{cmd: `intelligence bot reply --text @a.md`, output: "{json0}"},
			{text: before},
			{cmd: `intelligence bot reply --text @b.md | head -2`, output: "{\n  \"id\": {id1},\n"},
		}, ""},

		"output thrown away": {one, []placementStep{
			{text: before}, {cmd: `intelligence bot reply --text @r.md >/dev/null`}, {text: answer},
		}, ""},
		"only one of two replies is placed": {two, []placementStep{
			{cmd: `intelligence bot reply --text @a.md`, output: "{json0}"},
			{text: before},
			{cmd: `intelligence bot reply --text @b.md >/dev/null`},
			{text: answer},
		}, ""},
		"the id of no reply of this turn": {one, []placementStep{
			{text: before}, {cmd: `intelligence bot reply --turn other --text @r.md | head -2`, output: "{\n  \"id\": 9{id0},\n"}, {text: answer},
		}, ""},
		"another turn's reply after this turn's": {one, []placementStep{
			{cmd: `intelligence bot reply --text @r.md | head -2`, output: "{\n  \"id\": {id0},\n"},
			{text: answer},
			{cmd: `intelligence bot reply --turn other --text @r.md | head -2`, output: "{\n  \"id\": 9{id0},\n"},
		}, answer},
		"the id alone in a call that sent no reply": {one, []placementStep{
			{text: before}, {cmd: `cat notes.json`, output: "{\n  \"id\": {id0},\n"}, {text: answer},
		}, ""},
	} {
		for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
			t.Run(name+"/"+runtime, func(t *testing.T) {
				t.Parallel()
				want := slices.Clone(tc.posted)
				if tc.want != "" {
					want = append(want, tc.want)
				}
				p := startPlacedTurn(t, runtime)
				for _, text := range tc.posted {
					p.reply(text)
				}
				if got := p.end(tc.steps); !slices.Equal(got, want) {
					t.Fatalf("replies = %q, want %q", got, want)
				}
			})
		}
	}
}

// A reply that was sent back as too long (tooLongTx) and the final text of its turn: exactly one is posted. A
// text written after the call that shows it was sent back is the second try; else what was sent back is posted.
func TestASentBackReplyOrTheFinalTextIsPosted(t *testing.T) {
	t.Parallel()
	const send, back = "intelligence bot reply --turn T --text @r.md", "intelligence: {back}\n"
	for name, tc := range map[string]struct {
		steps  []placementStep
		second string // sent with bot reply after the first was sent back
		early  string // "done": the turn ends itself, "waits": two minutes pass, before its last text
		want   []string
	}{
		"a final text after it":             {steps: []placementStep{{cmd: send, output: back, failed: true}, {text: "The pump is on."}}, want: []string{"The pump is on."}},
		"a final text after its first line": {steps: []placementStep{{cmd: send + " 2>&1 | head -1", output: back}, {text: "The pump is on."}}, want: []string{"The pump is on."}},
		"a final text after it, in Codex":   {steps: []placementStep{{cmd: send, output: back, codex: true}, {text: "The pump is on."}}, want: []string{"The pump is on."}},
		"text before it only":               {steps: []placementStep{{text: "Let me look."}, {cmd: send, output: back, failed: true}}, want: []string{longReply}},
		"NO_REPLY after it":                 {steps: []placementStep{{cmd: send, output: back, failed: true}, {text: NoReply}}, want: []string{longReply}},
		"its output thrown away":            {steps: []placementStep{{text: "Let me look."}, {cmd: send + " 2>/dev/null"}, {text: "The pump is on."}}, want: []string{longReply}},
		"a second try, then no more": {steps: []placementStep{{cmd: send, output: back, failed: true}, {text: "Shorter, then."}, {cmd: send, output: "{json0}"}},
			second: "The pump is on.", want: []string{"The pump is on."}},
		"a second try, then a final text": {steps: []placementStep{{cmd: send, output: back, failed: true}, {cmd: send + " | head -2", output: "{\n  \"id\": {id0},\n"}, {text: "It runs at 40 PSI."}},
			second: "The pump is on.", want: []string{"The pump is on.", "It runs at 40 PSI."}},
		"posted as the turn ended itself": {steps: []placementStep{{cmd: send, output: back, failed: true}, {text: "The pump is on."}}, early: "done", want: []string{longReply}},
		"posted after two minutes":        {steps: []placementStep{{cmd: send, output: back, failed: true}, {text: "The pump is on."}}, early: "waits", want: []string{longReply}},
	} {
		for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
			t.Run(name+"/"+runtime, func(t *testing.T) {
				t.Parallel()
				p := startPlacedTurn(t, runtime)
				p.f.s.ReplyWords = ReplyWords
				_, err := p.f.s.Reply(p.f.ctx, p.f.ann, p.host, p.turn, longReply)
				if Status(err) != 422 {
					t.Fatalf("a long reply = %v, want it sent back", err)
				}
				if tc.second != "" {
					p.reply(tc.second)
				}
				switch tc.early {
				case "done":
					if _, err := p.f.s.Done(p.f.ctx, p.f.ann, p.host, p.turn, ""); err != nil {
						t.Fatal(err)
					}
				case "waits":
					p.f.clock.Add(replyHeldFor)
					p.f.pass()
				}
				p.back = err.Error()
				if got := p.end(tc.steps); !slices.Equal(got, tc.want) {
					t.Fatalf("replies = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// A short word of what the turn is checking (AckReply) is no reply to place: the final text is posted, also
// after a reply that is placed.
func TestAnAckNeedsNoPlace(t *testing.T) {
	t.Parallel()
	const ack = `intelligence bot reply --ack --text "Looking." >/dev/null`
	for name, tc := range map[string]struct {
		replies []string
		steps   []placementStep
		want    []string
	}{
		"ack, then the answer": {nil, []placementStep{{cmd: ack}, {text: "The pump is on."}}, []string{"Looking.", "The pump is on."}},
		"ack, a reply, then the answer": {[]string{"Half done."}, []placementStep{{cmd: ack}, {cmd: "intelligence bot reply --text @r.md | head -2", output: "{\n  \"id\": {id0},\n"}, {text: "The pump is on."}},
			[]string{"Looking.", "Half done.", "The pump is on."}},
	} {
		for _, runtime := range []string{RuntimePaseo, RuntimeContainer} {
			t.Run(name+"/"+runtime, func(t *testing.T) {
				t.Parallel()
				p := startPlacedTurn(t, runtime)
				if _, err := p.f.s.AckReply(p.f.ctx, p.f.ann, p.host, p.turn, "Looking."); err != nil {
					t.Fatal(err)
				}
				for _, r := range tc.replies {
					p.reply(r)
				}
				if got := p.end(tc.steps); !slices.Equal(got, tc.want) {
					t.Fatalf("replies = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

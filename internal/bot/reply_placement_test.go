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
	failed bool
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

// placementItems are the transcript entries of steps in a turn that posted replies.
func placementItems(t *testing.T, steps []placementStep, replies []Message) []map[string]any {
	t.Helper()
	var fill []string
	for i, m := range replies {
		fill = append(fill, fmt.Sprintf("{id%d}", i), fmt.Sprint(m.ID), fmt.Sprintf("{json%d}", i), printedReply(t, m))
	}
	var out []map[string]any
	for _, st := range steps {
		if st.cmd == "" {
			out = append(out, map[string]any{"type": "assistant_message", "text": st.text})
			continue
		}
		// The status is all there is to go by: the command's exit code is often not recorded.
		status := "completed"
		if st.failed {
			status = "failed"
		}
		out = append(out, map[string]any{"type": "tool_call", "name": "Bash", "status": status, "detail": map[string]any{
			"type": "shell", "command": st.cmd, "output": strings.NewReplacer(fill...).Replace(st.output),
		}})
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

// endPlacedTurn has a turn on runtime send posted with `bot reply` and end with the transcript of steps, and
// returns what it posted in all.
func endPlacedTurn(t *testing.T, runtime string, posted []string, steps []placementStep) []string {
	t.Helper()
	f := newEngineFixture(t)
	host, turnID := "host-1", ""
	if runtime == RuntimeContainer {
		host, turnID = "box-1", boxedTurn(f)
	} else {
		f.bot(f.ann, "chief")
		m, _ := f.startChat("chief", "Status?", "ag-1")
		turnID = m.TurnID
	}
	var replies []Message
	for _, text := range posted {
		m, err := f.s.Reply(f.ctx, f.ann, host, turnID, text)
		if err != nil {
			t.Fatal(err)
		}
		replies = append(replies, m)
	}
	items := placementItems(t, steps, replies)
	if runtime == RuntimeContainer {
		entries := []paseo.TimelineEntry{}
		for i, item := range append([]map[string]any{{"type": "user_message", "text": "Status?"}}, items...) {
			b, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			entries = append(entries, paseo.TimelineEntry{SeqStart: i + 1, SeqEnd: i + 1, Item: b})
		}
		if _, err := f.s.FinishContainer(f.ctx, f.ann, host, turnID, hostclient.SummarizeBotTurn(entries, turnID)); err != nil {
			t.Fatal(err)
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
	if turn, _ := f.turn(turnID); turn.Status != TurnSucceeded || turn.Outcome != "replied" {
		t.Fatalf("turn = %+v, want it to have replied and succeeded", turn)
	}
	return f.turnReplies(turnID)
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
				if got := endPlacedTurn(t, runtime, tc.posted, tc.steps); !slices.Equal(got, want) {
					t.Fatalf("replies = %q, want %q", got, want)
				}
			})
		}
	}
}

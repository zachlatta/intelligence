package hostclient

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/zachlatta/intelligence/internal/paseo"
	"github.com/zachlatta/intelligence/internal/runner"
)

func TestSummarizeBotTurn(t *testing.T) {
	t.Parallel()
	const turn = "11111111-2222-4333-8444-555555555555"
	said := func(kind, text string) map[string]any { return map[string]any{"type": kind, "text": text} }
	ran := func(cmd string, output any) map[string]any {
		return map[string]any{"type": "tool_call", "status": "completed", "detail": map[string]any{"type": "shell", "command": cmd, "output": output}}
	}
	const send = "intelligence bot reply --text @r.md"
	failed := func(cmd string, err any) map[string]any { // as Paseo records it for Claude, without an output
		return map[string]any{"type": "tool_call", "status": "failed", "error": err, "detail": map[string]any{"type": "shell", "command": cmd}}
	}
	for name, tc := range map[string]struct {
		items []map[string]any
		want  BotContainerFinish
	}{
		"the last text, without replies": {
			[]map[string]any{said("user_message", "Go."), said("assistant_message", "Looking."), said("assistant_message", " Done. "), said("assistant_message", " ")},
			BotContainerFinish{Answer: "Done."},
		},
		"text before the owner's newest message is no answer": {
			[]map[string]any{said("assistant_message", "Looking."), said("user_message", "Also the pump.")},
			BotContainerFinish{},
		},
		"an error is the agent's last text": {
			[]map[string]any{said("assistant_message", "Looking."), said("error", "API Error: 503")},
			BotContainerFinish{Answer: "API Error: 503"},
		},
		"ids before and after the text, in order": {
			[]map[string]any{ran(send+" | head -2", "{\n  \"id\": 41,\n"), said("assistant_message", "Half done."), ran("bash -lc '"+send+"' | grep id", "  \"id\": 42,\n")},
			BotContainerFinish{Answer: "Half done.", ReplyIDs: []int64{41, 42}, RepliesBefore: 1},
		},
		"a whole reply of this turn, from any command": {
			[]map[string]any{ran("./send.sh", `sent {"id":42,"role":"bot","turnId":"`+turn+`"} ok`), said("assistant_message", "Done.")},
			BotContainerFinish{Answer: "Done.", ReplyIDs: []int64{42}, RepliesBefore: 1},
		},
		"output in an object": {
			[]map[string]any{ran(send, map[string]any{"output": "{\"id\":42,"}), said("assistant_message", "Done.")},
			BotContainerFinish{Answer: "Done.", ReplyIDs: []int64{42}, RepliesBefore: 1},
		},
		"a failed call has its output in its error, in any shape": {
			[]map[string]any{
				failed(send+"; false", map[string]any{"type": "tool_result", "content": "Exit code 1\n{\n  \"id\": 41,\n", "is_error": true}),
				failed("./send.sh", map[string]any{"content": `{"id":42,"role":"bot","turnId":"` + turn + `"}`}),
				failed(send, map[string]any{"content": []any{map[string]any{"type": "text", "text": "Exit code 1\nintelligence: " + ReplySentBack + " 90 words"}}}),
				failed(send, "{\"id\": 43,"),
				failed(send, map[string]any{"message": "{\"id\": 44,"}),
				failed(send, map[string]any{"content": 7, "code": 1}),
				failed(send, []any{nil, 1}),
				said("assistant_message", "Done."),
			},
			BotContainerFinish{Answer: "Done.", ReplyIDs: []int64{41, 42, SentBackID, 43, 44}, RepliesBefore: 5},
		},
		"an error of another shape loses nothing else of the call": {
			[]map[string]any{{"type": "tool_call", "status": "failed", "error": 1, "detail": map[string]any{"command": send, "output": "{\"id\": 42,"}}},
			BotContainerFinish{ReplyIDs: []int64{42}},
		},
		"no id from another command, another turn, a quoted text or a failed reply": {
			[]map[string]any{
				ran("cat notes.json", "{\n  \"id\": 42,\n"),
				ran("./send.sh", `{"id":42,"role":"bot","turnId":"66666666-7777-4888-9999-000000000001"}`),
				ran(send+" | tail -3", `  "body": "the \"id\": 42 is wrong",`),
				ran(send, "error: the server is away"),
				ran(send+" >/dev/null", nil),
				said("assistant_message", "Done."),
			},
			BotContainerFinish{Answer: "Done."},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var entries []paseo.TimelineEntry
			for i, item := range tc.items {
				b, err := json.Marshal(item)
				if err != nil {
					t.Fatal(err)
				}
				entries = append(entries, paseo.TimelineEntry{SeqStart: i + 1, SeqEnd: i + 1, Item: b})
			}
			if got := SummarizeBotTurn(entries, turn); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("summary = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The answers before the last are those of the agent's own turns that it followed with turns it began by itself.
func TestSummarizeBotTurnEarlierAnswers(t *testing.T) {
	t.Parallel()
	const asked, woke, woke2, asked2 = "foreground-turn-a-1", "autonomous-turn-a-2", "autonomous-turn-a-3", "foreground-turn-a-3"
	type entry struct{ turn, kind, text string }
	for name, tc := range map[string]struct {
		entries      []entry
		want, synced []string
	}{
		"one turn":                 {[]entry{{asked, "assistant_message", "A"}, {asked, "assistant_message", "B"}}, nil, nil},
		"it woke":                  {[]entry{{asked, "assistant_message", "A"}, {asked, "assistant_message", "B"}, {woke, "assistant_message", "C"}}, []string{"B"}, []string{"B"}},
		"it woke twice":            {[]entry{{asked, "assistant_message", "A"}, {woke, "assistant_message", "B"}, {woke, "assistant_message", "C"}, {woke2, "assistant_message", "D"}}, []string{"C", "A"}, []string{"C", "A"}},
		"it was asked again":       {[]entry{{asked, "assistant_message", "A"}, {asked2, "user_message", "?"}, {asked2, "assistant_message", "B"}}, nil, nil},
		"asked, and did only work": {[]entry{{asked, "assistant_message", "A"}, {asked2, "tool_call", ""}, {woke, "assistant_message", "B"}}, nil, nil},
		"a cut call has no turn":   {[]entry{{asked, "assistant_message", "A"}, {"", "tool_call", ""}, {woke, "assistant_message", "B"}}, []string{"A"}, []string{"A"}},
		"a text has no turn":       {[]entry{{asked, "assistant_message", "A"}, {"", "assistant_message", "B"}, {woke, "assistant_message", "C"}}, nil, nil},
		"other agents' turns":      {[]entry{{"acp:a", "assistant_message", "A"}, {"acp:b", "assistant_message", "B"}}, nil, nil},
		"a follow-up in the turn":  {[]entry{{asked, "assistant_message", "A"}, {asked, "user_message", "?"}, {woke, "assistant_message", "B"}}, nil, []string{"A"}},
		"an error":                 {[]entry{{asked, "assistant_message", "A"}, {asked, "error", "E"}, {woke, "assistant_message", "B"}}, []string{"E"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var entries []paseo.TimelineEntry
			for _, e := range tc.entries {
				b, err := json.Marshal(map[string]string{"type": e.kind, "text": e.text})
				if err != nil {
					t.Fatal(err)
				}
				entries = append(entries, paseo.TimelineEntry{TurnID: e.turn, Item: b})
			}
			texts := func(list []runner.EarlierAnswer) (out []string) {
				for _, x := range list {
					out = append(out, x.Answer)
				}
				return out
			}
			if got := texts(SummarizeBotTurn(entries, "").Earlier); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("a host's earlier answers = %q, want %q", got, tc.want)
			}
			if got := texts(SummarizeSyncedTurn(entries, "").Earlier); !reflect.DeepEqual(got, tc.synced) {
				t.Errorf("a synced transcript's earlier answers = %q, want %q", got, tc.synced)
			}
		})
	}
}

package hostclient

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/zachlatta/intelligence/internal/paseo"
)

// Where a bot turn's replies stand in its agent's transcript (README, Bots: Reconciling): only what
// the agent wrote after its last `intelligence bot reply` is a final answer still to post. The server
// reads a Paseo turn's synced transcript with SummarizeBotTurn, and a container turn's host its
// timeline; AnswerAfterReplies then decides for both, from the replies the server recorded.

// SummarizeBotTurn reads a turn's transcript: the last text its agent wrote, and the ids of the
// replies its tool calls show, in order.
func SummarizeBotTurn(entries []paseo.TimelineEntry, turnID string) BotContainerFinish {
	var out BotContainerFinish
	for _, e := range entries {
		var it struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(e.Item, &it) != nil {
			continue
		}
		switch it.Type {
		case "user_message":
			out.Answer = ""
		case "tool_call":
			for _, id := range shownReplyIDs(e.Item, turnID) {
				if !slices.Contains(out.ReplyIDs[out.RepliesBefore:], id) {
					out.ReplyIDs = append(out.ReplyIDs, id)
				}
			}
		case "assistant_message", "error":
			if text := strings.TrimSpace(it.Text); text != "" {
				out.Answer, out.RepliesBefore = text, len(out.ReplyIDs)
			}
		}
	}
	return out
}

// AnswerAfterReplies is the final answer of a turn that posted the replies recorded: f's, if it was
// written after all of them. It is "" when one comes later or f does not show it, since the answer
// may then be from before that reply. An id that is not recorded counts for nothing.
func AnswerAfterReplies(f BotContainerFinish, recorded map[int64]bool) string {
	placed := map[int64]bool{}
	for i, id := range f.ReplyIDs {
		if !recorded[id] {
			continue
		}
		if i >= f.RepliesBefore {
			return ""
		}
		placed[id] = true
	}
	if len(placed) == 0 || len(placed) < len(recorded) {
		return ""
	}
	return f.Answer
}

// ReplySentBack begins what `intelligence bot reply` answers when it sent a reply back as too long, and
// SentBackID stands for that reply among the ids a transcript shows: it was not posted, so it has none.
const (
	ReplySentBack       = "Not posted yet: the owner would see"
	SentBackID    int64 = 0
)

// shownID is the line of a reply's id in what `intelligence bot reply` prints, which bots shorten.
var shownID = regexp.MustCompile(`"id":\s*(\d+)`)

// shownReplyIDs are the ids of bot replies that a transcript's tool_call shows: of each reply of turnID
// it printed whole, and, when its command has `intelligence bot reply`, each `"id": N`, and SentBackID
// when it says that one was sent back. Whether the command failed says nothing: another command in it may have.
// Paseo has a failed command's output in the call's error for Claude, and in its detail for Codex.
func shownReplyIDs(item []byte, turnID string) []int64 {
	var it struct {
		Detail struct {
			Command string          `json:"command"`
			Output  json.RawMessage `json:"output"`
		} `json:"detail"`
		Error json.RawMessage `json:"error"`
		Input struct {
			Command string `json:"command"`
		} `json:"input"`
	}
	if json.Unmarshal(item, &it) != nil {
		return nil
	}
	output := toolText(it.Detail.Output) + "\n" + toolText(it.Error)
	ids := wholeReplyIDs(output, turnID)
	if strings.Contains(cmp.Or(it.Detail.Command, it.Input.Command), "intelligence bot reply") {
		for _, m := range shownID.FindAllStringSubmatch(output, -1) {
			if id, err := strconv.ParseInt(m[1], 10, 64); err == nil && id > 0 {
				ids = append(ids, id)
			}
		}
		if strings.Contains(output, ReplySentBack) {
			ids = append(ids, SentBackID)
		}
	}
	return ids
}

// toolText is the text in a tool_call's detail.output or error: a string, or what an object or a list holds
// of it. Any other shape is its JSON.
func toolText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		var parts []string
		for _, e := range list {
			parts = append(parts, toolText(e))
		}
		return strings.Join(parts, "\n")
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) == nil {
		for _, key := range []string{"output", "content", "text", "message"} {
			if v, ok := obj[key]; ok {
				return toolText(v)
			}
		}
	}
	return string(raw)
}

// wholeReplyIDs are the ids of the JSON objects in s that are bot replies of turnID.
func wholeReplyIDs(s, turnID string) []int64 {
	if turnID == "" || !strings.Contains(s, turnID) {
		return nil
	}
	var ids []int64
	for i := 0; i < len(s); i++ {
		if s[i] != '{' {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(s[i:]))
		var msg struct {
			ID     int64  `json:"id"`
			Role   string `json:"role"`
			TurnID string `json:"turnId"`
		}
		if dec.Decode(&msg) != nil {
			continue
		}
		if msg.ID > 0 && msg.Role == "bot" && msg.TurnID == turnID {
			ids = append(ids, msg.ID)
		}
		i += int(dec.InputOffset()) - 1
	}
	return ids
}

package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// Needs you has a topic's question, whatever is said there since, and the routes that end it do. The topic's row
// has it whole; a decision's is cut, as any other's, and the main chat has the whole.
func TestATopicsQuestionIsWholeAndEnds(t *testing.T) {
	t.Parallel()
	commsDemoInBothChats(t, func(t *testing.T, h http.Handler, turn string, host map[string]string, on bool) {
		ts := h.(*testServer)
		d := ts.d.Owner
		if _, err := d.Exec(t.Context(), `UPDATE bots SET is_primary = false`); err != nil {
			t.Fatal(err)
		}
		do := func(op string, body map[string]any) (int, string) {
			t.Helper()
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/comms/"+op, string(b), host)
			return rec.Code, rec.Body.String()
		}
		post := func(text string) bot.CommsPosted {
			t.Helper()
			code, body := do("post", map[string]any{"channel": "general", "topic": "Fence", "text": text, "new": true, "kind": "money"})
			var p bot.CommsPosted
			if err := json.Unmarshal([]byte(body), &p); code != http.StatusCreated || err != nil {
				t.Fatalf("post = %d %s", code, body)
			}
			return p
		}
		// asks checks that question is all that needs the owner, and that its row shows shown of it
		asks := func(question, shown string) {
			t.Helper()
			needs, err := readNeedsYou(t.Context(), d)
			if err != nil {
				t.Fatal(err)
			}
			if on {
				wantTopicsDecision(t, ts, needs, "Fence: "+shown, question, 0)
			} else if len(needs.Items) != 1 || needs.Items[0].Kind != "topic" || needs.Items[0].Text != "“Fence”: "+question || needs.Items[0].Asker != "alpha-bot" {
				t.Fatalf("needs you = %+v, want the whole question", needs)
			}
		}
		nothing := func(when string) {
			t.Helper()
			if needs, err := readNeedsYou(t.Context(), d); err != nil || len(needs.Items) != 0 {
				t.Fatalf("%s, still needs you: %+v (%v)", when, needs, err)
			}
		}
		question := "@owner " + strings.Repeat("Cedar costs more and lasts longer. ", 15) + "Cedar or pine?"
		p := post(question)
		for i := range 3 {
			post(fmt.Sprintf("Noted %d.", i))
		}
		asks(question, strings.TrimRight(question[:260], " ")+"…") // each letter is one byte
		if code, body := do("read", map[string]any{"topic": p.Topic.ID}); code != 200 || !strings.Contains(body, fmt.Sprintf(`"questions":[{"id":%d,`, p.Message.ID)) || !strings.Contains(body, question) {
			t.Errorf("read = %d %s", code, body)
		}
		if code, body := do("turns", map[string]any{"topic": p.Topic.ID}); code != http.StatusForbidden {
			t.Errorf("turns for a bot that is not the main one = %d %s", code, body)
		}
		if code, body := do("withdraw", map[string]any{"topic": p.Topic.ID, "why": "Pine is in stock"}); code != 200 || !strings.Contains(body, `"status":"open"`) {
			t.Fatalf("withdraw = %d %s", code, body)
		}
		nothing("taken back")
		post("@owner red or blue?")
		asks("@owner red or blue?", "@owner red or blue?")
		rec := call(t, h, http.MethodPost, "/api/bots/alpha-bot/messages", `{"text":"Blue."}`, sameOriginFetch)
		var m bot.Message
		decodeBotBody(t, rec.Body.Bytes(), &m)
		if code, body := do("settle", map[string]any{"topic": p.Topic.ID, "ref": map[string]any{"kind": "owner_message", "id": fmt.Sprint(m.ID)}}); code != 200 || !strings.Contains(body, `"status":"open"`) {
			t.Fatalf("settle = %d %s", code, body)
		}
		nothing("settled")
		wantTopicsRecords(t, ts, p.Topic.ID, "withdrawn answered")
	})
}

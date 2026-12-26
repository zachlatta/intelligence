package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// Needs you has a topic's question whole, whatever is said there since, and the routes that end it do.
func TestATopicsQuestionIsWholeAndEnds(t *testing.T) {
	t.Parallel()
	h, turn, host := commsDemo(t)
	d := h.(*testServer).d.Owner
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
	question := "@owner " + strings.Repeat("Cedar costs more and lasts longer. ", 15) + "Cedar or pine?"
	p := post(question)
	for i := range 3 {
		post(fmt.Sprintf("Noted %d.", i))
	}
	needs, err := readNeedsYou(t.Context(), d)
	if err != nil || len(needs.Items) != 1 || needs.Items[0].Text != "“Fence”: "+question || needs.Items[0].Asker != "alpha-bot" {
		t.Fatalf("needs you = %+v (%v), want the whole question", needs, err)
	}
	if code, body := do("read", map[string]any{"topic": p.Topic.ID}); code != 200 || !strings.Contains(body, fmt.Sprintf(`"questions":[{"id":%d,`, p.Message.ID)) {
		t.Errorf("read = %d %s", code, body)
	}
	if code, body := do("turns", map[string]any{"topic": p.Topic.ID}); code != http.StatusForbidden {
		t.Errorf("turns for a bot that is not the main one = %d %s", code, body)
	}
	if code, body := do("withdraw", map[string]any{"topic": p.Topic.ID, "why": "Pine is in stock"}); code != 200 || !strings.Contains(body, `"status":"open"`) {
		t.Fatalf("withdraw = %d %s", code, body)
	}
	post("@owner red or blue?")
	rec := call(t, h, http.MethodPost, "/api/bots/alpha-bot/messages", `{"text":"Blue."}`, sameOriginFetch)
	var m bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &m)
	if code, body := do("settle", map[string]any{"topic": p.Topic.ID, "ref": map[string]any{"kind": "owner_message", "id": fmt.Sprint(m.ID)}}); code != 200 || !strings.Contains(body, `"status":"open"`) {
		t.Fatalf("settle = %d %s", code, body)
	}
	if needs, err = readNeedsYou(t.Context(), d); err != nil || len(needs.Items) != 0 {
		t.Fatalf("settled, still needs you: %+v (%v)", needs, err)
	}
}

package web

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// The thread menu's own query (threadsQuery in ts/bots_next/engine.ts), read as the page reads it,
// says what each thread's turns are doing: nothing for an idle thread, whether it has never had a
// turn or only ended ones.
func TestBotsThreadsQuery(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	source, err := os.ReadFile("ts/bots_next/engine.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)export function threadsQuery\\(botId: string\\): string \\{\\s+return `([^`]+)`").FindSubmatch(source)
	if m == nil {
		t.Fatal("engine.ts has no threadsQuery")
	}
	query := strings.ReplaceAll(string(m[1]), "${sqlLiteral(botId)}", "'"+chief.ID+"'")
	if strings.Contains(query, "${") {
		t.Fatalf("threadsQuery takes something this test does not know: %s", query)
	}

	want := map[string]string{"Main": "queued"} // the main thread's message waits for its turn
	for title, statuses := range map[string][]string{
		"Never asked":        nil,
		"Answered":           {"succeeded", "failed"},
		"Asked":              {"queued", "succeeded"},
		"Working, one waits": {"running", "queued"},
	} {
		rec := call(t, h, http.MethodPost, "/api/bots/chief/threads", `{"title":"`+title+`"}`, sameOriginFetch)
		var th bot.Thread
		decodeBotBody(t, rec.Body.Bytes(), &th)
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, finished_at)
			SELECT b.account_id, b.id, $2, 'message', s, 'host-1', CASE WHEN s IN ('succeeded', 'failed') THEN now() END FROM bots b, unnest($3::text[]) s WHERE b.id = $1`, chief.ID, th.ID, statuses); err != nil {
			t.Fatal(err)
		}
		switch title {
		case "Asked":
			want[title] = "queued"
		case "Working, one waits":
			want[title] = "running"
		default:
			want[title] = ""
		}
	}
	body, err := json.Marshal(map[string]string{"query": query})
	if err != nil {
		t.Fatal(err)
	}
	rec := call(t, h, http.MethodPost, "/api/sql", string(body), sameOriginFetch)
	var got struct {
		Rows [][]any `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("/api/sql = %d %s", rec.Code, rec.Body)
	}
	if len(got.Rows) != len(want) {
		t.Fatalf("%d threads, want %d: %v", len(got.Rows), len(want), got.Rows)
	}
	for _, row := range got.Rows {
		title, _ := row[1].(string)
		if status, _ := row[3].(string); status != want[title] {
			t.Errorf("thread %q is %q, want %q", title, status, want[title])
		}
	}
}

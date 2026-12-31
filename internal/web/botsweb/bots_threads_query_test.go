package botsweb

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
// turn or only ended ones. It lists the main thread, the 99 last active, and the one shown however old.
func TestBotsThreadsQuery(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	source, err := os.ReadFile("../ts/bots_next/engine.ts")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)export function threadsQuery\\(botId: string, shown: string\\): string \\{\\s+return `([^`]+)`").FindSubmatch(source)
	if m == nil {
		t.Fatal("engine.ts has no threadsQuery")
	}
	list := func(shown string) [][]any {
		t.Helper()
		query := strings.NewReplacer("${sqlLiteral(botId)}", "'"+chief.ID+"'", "${sqlLiteral(shown)}", "'"+shown+"'").Replace(string(m[1]))
		if strings.Contains(query, "${") {
			t.Fatalf("threadsQuery takes something this test does not know: %s", query)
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
		return got.Rows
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
	rows := list(chief.DefaultThreadID)
	if len(rows) != len(want) {
		t.Fatalf("%d threads, want %d: %v", len(rows), len(want), rows)
	}
	for _, row := range rows {
		title, _ := row[1].(string)
		if status, _ := row[3].(string); status != want[title] {
			t.Errorf("thread %q is %q, want %q", title, status, want[title])
		}
	}

	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO bot_threads (account_id, bot_id, title, created_at)
		SELECT account_id, id, 'Old ' || n, now() - n * interval '1 hour' FROM bots, generate_series(1, 130) n WHERE id = $1`, chief.ID); err != nil {
		t.Fatal(err)
	}
	var old string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text FROM bot_threads WHERE title = 'Old 130'`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if rows := list(chief.DefaultThreadID); len(rows) != 100 || rows[0][1] != "Main" {
		t.Errorf("%d threads, the first %v, want the newest 100, Main first", len(rows), rows[0])
	}
	// the background thread is in the list however long nothing happened there
	if rec := call(t, h, http.MethodPut, "/api/bots/chief", `{"ownerMain":true}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("switch on = %d %s", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE bot_threads SET created_at = now() - interval '1 year', last_message_at = NULL WHERE is_background`); err != nil {
		t.Fatal(err)
	}
	if rows := list(chief.DefaultThreadID); len(rows) != 100 || rows[1][1] != "Background" || rows[1][6] != true {
		t.Errorf("%d threads, the second %v, want the background one", len(rows), rows[1])
	}
	if _, err := d.Owner.Exec(t.Context(), `DELETE FROM bot_threads WHERE is_background`); err != nil {
		t.Fatal(err)
	}
	if rows := list(old); len(rows) != 101 || rows[0][1] != "Main" || rows[100][0] != old {
		t.Errorf("%d threads, the first %v and the last %v, want the newest 100 and the one shown", len(rows), rows[0], rows[len(rows)-1])
	}
}

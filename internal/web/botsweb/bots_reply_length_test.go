package botsweb

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// A reply too long for the owner answers its turn's host 422 once, with what to do; sent again it is posted.
func TestBotTurnReplySendsALongOneBackOnce(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "", func(c *Config) { c.BotReplyWords = bot.ReplyWords })
	_, turn := startedBotTurn(t, h, "fern")
	key := keyOf(t, h, "host-1")
	long := `{"text":"` + strings.Repeat("leaf ", bot.ReplyWords+1) + `"}`
	send := func() (int, string) {
		rec := call(t, h, http.MethodPost, "/api/bot-turns/"+turn+"/reply", long, hostJSON(key))
		return rec.Code, rec.Body.String()
	}
	if code, body := send(); code != http.StatusUnprocessableEntity || !strings.Contains(body, "would see 61 words at once") || !strings.Contains(body, "only `Details`") {
		t.Fatalf("a long reply = %d %s", code, body)
	}
	if held := needsValue[string](t, d, `SELECT held_reply FROM bot_turns WHERE id = $1 AND reply_held_at IS NOT NULL`, turn); !strings.HasPrefix(held, "leaf") {
		t.Errorf("kept %q", held)
	}
	if code, body := send(); code != http.StatusCreated {
		t.Fatalf("the second try = %d %s", code, body)
	}
	// how often, and what it took, by README's query
	if got := runSQLAPI(t, h, h.(*testServer).Cookie, `SELECT date(t.reply_held_at) AS day, count(*), percentile_cont(0.5) WITHIN GROUP (ORDER BY m.created_at - t.reply_held_at) AS median_wait
		FROM bot_turns t JOIN LATERAL (SELECT min(created_at) AS created_at FROM bot_messages WHERE turn_id = t.id AND role = 'bot') m ON true WHERE t.reply_held_at IS NOT NULL GROUP BY 1 ORDER BY 1`); len(got.Rows) != 1 {
		t.Errorf("counted %v", got.Rows)
	}
}

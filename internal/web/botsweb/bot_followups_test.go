package botsweb

import (
	"net/http"
	"strings"
	"testing"
)

// A turn's reply may promise to come back: the answer says until when, SQL shows the promise, and a bad time, an
// empty one or an ack posts nothing.
func TestABotPromisesToComeBack(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	_, turn := startedBotTurn(t, h, "beta-bot")
	reply := func(body string) (int, string) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/reply", body, hostJSON(key))
		return rec.Code, rec.Body.String()
	}
	for _, body := range []string{`{"text":"Later.","later":"-1h"}`, `{"text":"Later.","later":""}`, `{"text":"Later.","later":"2h","ack":true}`} {
		if code, said := reply(body); code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", body, code, said)
		}
	}
	if code, said := reply(`{"text":"Later.","later":"2h"}`); code != http.StatusCreated || !strings.Contains(said, "Promise kept for you until") {
		t.Fatalf("promise = %d %s", code, said)
	}
	code, res := sqlPost(t, h, q(`SELECT count(*), string_agg(q.body, '') FROM bot_followups f JOIN bot_messages q ON q.id = f.asked_message_id JOIN bot_messages r ON r.id = f.promise_message_id
		WHERE f.closed_at IS NULL AND r.body = 'Later.' AND f.turn_id = '`+turn+`'`))
	if code != http.StatusOK || res.Rows[0][1] != "Look after the runs." {
		t.Errorf("SQL shows %d %+v", code, res.Rows)
	}
}

package web

import (
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// TestBotStreamMarksTalkBetweenBots: a message of another bot and the reply to it are marked, with
// what it is about, unless they are for the owner; and each message says until when it waited.
func TestBotStreamMarksTalkBetweenBots(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	ctx := t.Context()
	username := h.acct.Username
	// each turn: its messages' origins, what it is, and its reply
	for _, c := range []struct{ kind, set, origins, ask, reply string }{
		{"message", "", "{bot}", "From helper. The example plan is up.", "plain reply"},
		{"message", "asked_owner = true", "{bot}", "x", "asked reply"},
		{"message", "notify_count = 1", "{external_untrusted}", "x", "notified reply"},
		{"message", "", "{bot,owner}", "x", "mixed reply"},
		{"message", "", "{bot}", "x", "**" + upperFirst(username) + ", which day?** named reply"},
		{"message", "", "{}", "", "unasked reply"},
		{"routine", "", "{}", "", "routine reply"},
		{"goal", "", "{}", "", "goal reply"},
	} {
		if _, err := d.Owner.Exec(ctx, `WITH t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, created_by, created_at, started_at, finished_at, host)
				SELECT account_id, bot_id, id, gen_random_uuid(), $2, 'succeeded', 'test', now(), now(), now(), 'host-1' FROM bot_threads WHERE id = $1 RETURNING *),
			u AS (INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id)
				SELECT account_id, bot_id, thread_id, 'user', o, 'bot:helper', $4, id FROM t, unnest($3::text[]) o)
			INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id)
				SELECT account_id, bot_id, thread_id, 'bot', 'bot', 'turn:x', $5, id FROM t`, chief.DefaultThreadID, c.kind, c.origins, c.ask, c.reply); err != nil {
			t.Fatal(c.reply, err)
		}
		if c.set != "" {
			if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET `+c.set+` WHERE id = (SELECT turn_id FROM bot_messages WHERE body = $1)`, c.reply); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns t SET trigger_message_id = (SELECT min(id) FROM bot_messages WHERE turn_id = t.id AND role = 'user') WHERE trigger_message_id IS NULL`); err != nil {
		t.Fatal(err)
	}
	_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream", "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	between := map[string]bool{}
	for _, f := range log.of("message") {
		m := decodeFrame[botStreamMessage](t, f)
		between[m.Body] = m.BetweenBots
		switch {
		case m.Body == "From helper. The example plan is up." && m.About != "The example plan is up.":
			t.Errorf("about = %q", m.About)
		case m.Body == "What needs me **today**?" && m.WaitedUntil != nil:
			t.Errorf("a waiting message waited until %v", m.WaitedUntil)
		case m.Role == "user" && m.Body == "x" && m.WaitedUntil == nil:
			t.Errorf("an answered message still waits: %+v", m)
		}
	}
	for body, want := range map[string]bool{
		"From helper. The example plan is up.": true, "plain reply": true, "asked reply": false, "notified reply": false, "mixed reply": false, "unasked reply": false,
		"**" + upperFirst(username) + ", which day?** named reply": false, "routine reply": false, "goal reply": false, "What needs me **today**?": false,
	} {
		if got, ok := between[body]; !ok || got != want {
			t.Errorf("%q: between bots = %v (sent %v), want %v", body, got, ok, want)
		}
	}
}

func upperFirst(s string) string { return string(s[0]-'a'+'A') + s[1:] }

// TestBotStreamSaysWhyATurnFailedAndTakesARetry: a turn that failed after it started says why in a
// plain sentence, and may be retried once: its messages then go with the new turn.
func TestBotStreamSaysWhyATurnFailedAndTakesARetry(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	ctx := t.Context()
	_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream", "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'failed', outcome = 'failed', host = 'host-1', started_at = now(), finished_at = now(), settled_at = now(),
		error = 'API Error: 529 {"type":"error"}' WHERE bot_id = $1`, chief.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, fleet.NotifySQL, fleet.BotTopic(chief.ID)); err != nil {
		t.Fatal(err)
	}
	failed := decodeFrame[botStreamTurns](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "turns" })).Turns[0]
	if failed.Failure != "The model was too busy to answer." || !failed.CanRetry || len(failed.MessageIDs) != 1 {
		t.Fatalf("failed = %+v", failed)
	}
	retry := "/api/bots/chief/turns/" + failed.ID + "/retry"
	if w := call(t, h, http.MethodPost, retry, `{}`, sameOriginFetch); w.Code != http.StatusOK {
		t.Fatalf("retry = %d %s", w.Code, w.Body)
	}
	turns := decodeFrame[botStreamTurns](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "turns" })).Turns
	if len(turns) != 2 || turns[0].Status != "queued" || len(turns[0].MessageIDs) != 1 || turns[1].CanRetry || len(turns[1].MessageIDs) != 0 {
		t.Fatalf("after the retry = %+v", turns)
	}
	if w := call(t, h, http.MethodPost, retry, `{}`, sameOriginFetch); w.Code != http.StatusConflict {
		t.Fatalf("a second retry = %d %s", w.Code, w.Body)
	}
}

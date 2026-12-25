package web

import (
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// An answer that was posted cut off and put right since is whole on the owner's page: in a chat that was open, in one
// that comes back, and in one that opens.
func TestThePageShowsAnAnswerThatWasPutRight(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	const cut, whole = "The boathouse is free on Tue", "The boathouse is free on Tuesday."
	var id int64
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
		SELECT account_id, bot_id, id, 'bot', 'bot', 'turn:x', $2 FROM bot_threads WHERE id = $1 RETURNING id`, chief.DefaultThreadID, cut).Scan(&id); err != nil {
		t.Fatal(err)
	}
	isIt := func(f sseFrame) bool {
		return f.Event == "message" && decodeFrame[botStreamMessage](t, f).ID == id
	}
	_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream", "")
	var log runStreamLog
	first := log.read(t, r, isIt)
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	was := decodeFrame[botStreamMessage](t, first)
	if was.Body != cut || first.ID == "" {
		t.Fatalf("first = %+v", first)
	}
	putRight(t, d, chief, id, whole)
	again := log.read(t, r, isIt)
	if m := decodeFrame[botStreamMessage](t, again); m.Body != whole || again.ID != "" || m.Rev == "" || m.Rev == was.Rev {
		t.Errorf("the open chat got %+v, want the whole text with a new rev and no new place to resume from", again)
	}
	for name, last := range map[string]string{"one that comes back": first.ID, "one that opens": ""} {
		_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream", last)
		var log runStreamLog
		if m := decodeFrame[botStreamMessage](t, log.read(t, r, isIt)); m.Body != whole {
			t.Errorf("%s: %q", name, m.Body)
		}
	}
}

func putRight(t *testing.T, d dbtest.DB, b bot.Bot, id int64, text string) {
	t.Helper()
	if _, err := d.Owner.Exec(t.Context(), `UPDATE bot_messages SET body = $2, client_message_id = 'whole-' || id WHERE id = $1`, id, text); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), fleet.NotifySQL, fleet.BotTopic(b.ID)); err != nil {
		t.Fatal(err)
	}
}

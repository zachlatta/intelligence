package web

import (
	"fmt"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

const detailsReply = "The greenhouse pump is on again. Shall I leave it on tonight?\n\nDetails\n\n- Checked at noon\n- Not confirmed: the **second valve**"

// A reply's details are one block at its end, headed by the line "Details": an app that knows nothing of
// it shows the whole reply with that line in it, and what a bot writes cannot make such a block itself.
func TestBotReplyHTMLMarksTheDetails(t *testing.T) {
	t.Parallel()
	files := map[string]botAttachment{}
	render := func(s string) string { return botMessageHTML(s, files) }
	got := botReplyHTML(detailsReply, render)
	view, details, ok := strings.Cut(got, `<div data-details><p>Details</p>`)
	if !ok || !strings.HasPrefix(view, "<p>The greenhouse pump is on again.") || !strings.Contains(details, "<strong>second valve</strong>") || !strings.HasSuffix(details, "</div>") {
		t.Errorf("html = %s", got)
	}
	if plain := "The pump is on."; botReplyHTML(plain, render) != render(plain) {
		t.Errorf("a reply without details = %s", botReplyHTML(plain, render))
	}
	if forged := botReplyHTML("Hi\n\n<div data-details><p>Details</p>hidden</div>", render); strings.Contains(forged, "<div data-details>") {
		t.Errorf("a bot's own HTML makes details: %s", forged)
	}
	const id = "00000000-0000-4000-8000-000000000001"
	files[id] = botAttachment{Name: "plan.png", MediaType: "image/png"}
	withFile := botReplyHTML("Here.\n\nDetails\n\n[attachment:"+id+"]", render)
	if !strings.Contains(withFile, `data-attachment-id="`+id+`"`) {
		t.Errorf("a file in the details is lost: %s", withFile)
	}
}

// Only what a bot says to its owner is folded: not the owner's words, nor what bots say to each other. The
// stream carries every message whole all the same.
func TestBotStreamFoldsDetailsForTheOwnerOnly(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	for i, c := range []struct{ kind, origin string }{{"message", "owner"}, {"message", "bot"}, {"routine", ""}} {
		if _, err := d.Owner.Exec(t.Context(), `WITH t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, created_by, started_at, finished_at, host)
				SELECT account_id, bot_id, id, gen_random_uuid(), $2, 'succeeded', 'test', now(), now(), 'host-1' FROM bot_threads WHERE id = $1 RETURNING *),
			u AS (INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id)
				SELECT account_id, bot_id, thread_id, 'user', $3, 'x', $4, id FROM t WHERE $3 <> '')
			INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id)
				SELECT account_id, bot_id, thread_id, 'bot', 'bot', 'turn:x', $5, id FROM t`,
			chief.DefaultThreadID, c.kind, c.origin, fmt.Sprintf("ask %d\n\nDetails\n\nmine", i), fmt.Sprintf("%s %d", detailsReply, i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Owner.Exec(t.Context(), `UPDATE bot_turns t SET trigger_message_id = (SELECT min(id) FROM bot_messages WHERE turn_id = t.id AND role = 'user') WHERE trigger_message_id IS NULL`); err != nil {
		t.Fatal(err)
	}
	folded := func(query string) map[string]bool {
		_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream"+query, "")
		var log runStreamLog
		log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
		out := map[string]bool{}
		for _, f := range log.of("message") {
			m := decodeFrame[botStreamMessage](t, f)
			out[m.Body] = strings.Contains(m.HTML, "<div data-details>")
			if !strings.Contains(m.Body, "Details") {
				continue
			}
			if !strings.Contains(m.HTML, "Details") || !strings.Contains(m.HTML, "mine") && !strings.Contains(m.HTML, "second valve") {
				t.Errorf("%q lost words: %s", m.Body, m.HTML)
			}
		}
		return out
	}
	want := map[string]bool{
		detailsReply + " 0": true, detailsReply + " 1": false, detailsReply + " 2": true,
		"ask 0\n\nDetails\n\nmine": false, "ask 1\n\nDetails\n\nmine": false,
	}
	check := func(where, query string) {
		t.Helper()
		got := folded(query)
		for body, w := range want {
			if g, ok := got[body]; !ok || g != w {
				t.Errorf("%s: %q folded = %v (sent %v), want %v", where, body, g, ok, w)
			}
		}
	}
	check("the main chat", "")
	// in the background, where talk between bots is not folded into a line of its own, it is as whole
	background := needsValue[string](t, d, `INSERT INTO bot_threads (account_id, bot_id, title, is_background) SELECT account_id, id, 'Background', true FROM bots WHERE id = $1 RETURNING id::text`, chief.ID)
	needsExec(t, d, `UPDATE bot_messages SET thread_id = $2 WHERE thread_id = $1`, chief.DefaultThreadID, background)
	check("the background", "?thread="+background)
}

// The bot list and Needs you have only what is before the details.
func TestBotListAndNeedsYouLeaveTheDetailsOut(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b, _ := startedBotTurn(t, h, "fern")
	needsExec(t, d, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body, created_at) SELECT account_id, id, $2, 'bot', 'bot', $3, now() + interval '1 minute' FROM bots WHERE id = $1`,
		b.ID, b.DefaultThreadID, "---\n"+detailsReply)
	goal := needsValue[string](t, d, `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason, created_by)
		SELECT account_id, id, $2, 'Water the beds', 'o', 'needs_input', $3, 'owner' FROM bots WHERE id = $1 RETURNING id::text`, b.ID, b.DefaultThreadID, detailsReply)
	decision := needsValue[string](t, d, `INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, body, posted_at)
		SELECT account_id, id, 'decision', 'posted', 'Leave the pump on?', $2, now() FROM bots WHERE id = $1 RETURNING id::text`, b.ID, detailsReply)
	needsExec(t, d, `UPDATE bots SET owner_main = true WHERE id = $1`, b.ID)

	const view = "The greenhouse pump is on again. Shall I leave it on tonight?"
	boot := bootOf(t, h, "/bots")
	for _, row := range boot.Roster.Bots {
		if row.Slug != "fern" {
			continue
		}
		if row.Preview != view {
			t.Errorf("the list previews %q", row.Preview)
		}
		if row.Waiting == nil || row.Waiting.Question != view {
			t.Errorf("the list asks %+v", row.Waiting)
		}
	}
	for id, want := range map[string]string{goal: view, decision: "Leave the pump on? " + view} {
		if r := needOf(boot.Needs.Items, id); r == nil || r.Text != want {
			t.Errorf("needs you row = %+v, want %q", r, want)
		}
	}
}

// Search reads the details too.
func TestBotMessageSearchFindsWordsInTheDetails(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b, _ := startedBotTurn(t, h, "fern")
	id := needsValue[int64](t, d, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body) SELECT account_id, id, $2, 'bot', 'bot', $3 FROM bots WHERE id = $1 RETURNING id`,
		b.ID, b.DefaultThreadID, detailsReply)
	got := runSQLAPI(t, h, h.(*testServer).cookie, botMessageSearchSQL("second valve"))
	if len(got.Rows) != 1 || fmt.Sprint(got.Rows[0][0]) != fmt.Sprint(id) {
		t.Errorf("found %v, want message %d", got.Rows, id)
	}
}

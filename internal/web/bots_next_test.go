package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// POST /api/bots/{id}/messages with a clientMessageId may be sent again: the retry answers 200
// with the message already posted, and the stream carries the id so the page can match its own.
func TestBotMessageRetryPostsOnce(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	const body = `{"text":"Book the example room","clientMessageId":"try-1"}`
	first := call(t, h, http.MethodPost, "/api/bots/chief/messages", body, sameOriginFetch)
	again := call(t, h, http.MethodPost, "/api/bots/chief/messages", body, sameOriginFetch)
	if first.Code != http.StatusCreated || again.Code != http.StatusOK {
		t.Fatalf("first = %d, again = %d %s", first.Code, again.Code, again.Body)
	}
	var a, b bot.Message
	decodeBotBody(t, first.Body.Bytes(), &a)
	decodeBotBody(t, again.Body.Bytes(), &b)
	if a.ID != b.ID || a.TurnID != b.TurnID || b.ClientID != "try-1" {
		t.Fatalf("retry = %+v, first %+v", b, a)
	}
	var n int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM bot_messages WHERE bot_id = $1 AND body = 'Book the example room'`, chief.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("messages = %d, %v", n, err)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Other words","clientMessageId":"try-1"}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("other words = %d %s", rec.Code, rec.Body)
	}

	_, r := openBotStream(t, serve(t, h), h.(*testServer).cookie, "/api/bots/chief/stream", "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	msgs := log.of("message")
	if m := decodeFrame[botStreamMessage](t, msgs[len(msgs)-1]); m.ClientMessageID != "try-1" || m.ID != a.ID {
		t.Fatalf("streamed message = %+v", m)
	}
}

// A bot's stream names every live goal with the thread it works in, so a page never mistakes
// another thread's goal for its own.
func TestBotStreamGoalsCarryTheirThread(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	rec := call(t, h, http.MethodPost, "/api/bots/chief/threads", `{"title":"Side"}`, sameOriginFetch)
	var side bot.Thread
	decodeBotBody(t, rec.Body.Bytes(), &side)
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/goals", `{"title":"Main goal","objective":"Tidy the example docs","threadId":"`+chief.DefaultThreadID+`"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("goal = %d %s", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, created_by)
		SELECT account_id, bot_id, $2, 'Side goal', 'Ask about the example room', 'needs_input', created_by FROM bot_goals WHERE bot_id = $1`, chief.ID, side.ID); err != nil {
		t.Fatal(err)
	}
	_, r := openBotStream(t, serve(t, h), h.(*testServer).cookie, "/api/bots/chief/stream?thread="+side.ID, "")
	var log runStreamLog
	st := decodeFrame[botStreamState](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "bot" }))
	threads := map[string]string{}
	for _, g := range st.Goals {
		threads[g.Title] = g.ThreadID
	}
	if len(st.Goals) != 2 || threads["Main goal"] != chief.DefaultThreadID || threads["Side goal"] != side.ID {
		t.Fatalf("goals = %+v", st.Goals)
	}
	if st.ActiveGoal == nil || st.ActiveGoal.Title != "Side goal" { // the thread's, for the classic page's strip
		t.Fatalf("active goal = %+v", st.ActiveGoal)
	}
}

// A page that resumes a chat it already has asks for the cards of messages it was sent before
// (?cards=all): a card captured while it was away would otherwise never show.
func TestBotStreamResumeSendsCards(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	var id int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT max(id) FROM bot_messages WHERE bot_id = $1`, chief.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ts := h.(*testServer)
	_, _, _, tokID := seedCardTestTargets(t, ts, ts.acct.ID)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
		SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', 'show_agent_token', $2::jsonb FROM bot_messages WHERE id = $1`,
		id, `{"id":"`+tokID+`","agentTokenURL":"https://example.com/agent-tokens#token-`+tokID+`"}`); err != nil {
		t.Fatal(err)
	}
	srv := serve(t, h)
	cards := func(path string) int {
		_, r := openBotStream(t, srv, h.(*testServer).cookie, path, "9999999")
		var log runStreamLog
		log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
		return len(log.of("cards"))
	}
	if n := cards("/api/bots/chief/stream"); n != 0 {
		t.Fatalf("a plain resume sent %d cards, want none", n)
	}
	if n := cards("/api/bots/chief/stream?cards=all"); n != 1 {
		t.Fatalf("cards=all sent %d cards, want 1", n)
	}
}

// GET /api/bots/stream keeps the whole roster live: it opens with every bot, sends them again
// when one changes, and is the account's own.
func TestBotRosterStream(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	cookie := h.(*testServer).cookie
	resp, r := openBotStream(t, srv, cookie, "/api/bots/stream", "")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var log runStreamLog
	ros := decodeFrame[botRoster](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "roster" }))
	find := func(ros botRoster, slug string) botRosterRow {
		t.Helper()
		i := slices.IndexFunc(ros.Bots, func(b botRosterRow) bool { return b.Slug == slug })
		if i < 0 {
			t.Fatalf("no %s in %+v", slug, ros)
		}
		return ros.Bots[i]
	}
	c := find(ros, "chief")
	if len(ros.Bots) != 3 || c.ID != chief.ID || !c.Primary || c.Unread != 1 || c.Label != "Queued" || c.DefaultThreadID != chief.DefaultThreadID ||
		c.Preview != "Two things: the example launch review and a reply to the vendor." || c.LastMessageAt == nil {
		t.Fatalf("chief = %+v", c)
	}
	if b := find(ros, "helper"); b.Status != "paused" || b.Archived {
		t.Fatalf("helper = %+v", b)
	}
	if b := find(ros, "gone"); !b.Archived {
		t.Fatalf("gone = %+v", b)
	}
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })

	if rec := call(t, h, http.MethodPost, "/api/bots/chief/read", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("read = %d %s", rec.Code, rec.Body)
	}
	next := decodeFrame[botRoster](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "roster" }))
	if c := find(next, "chief"); c.Unread != 0 {
		t.Fatalf("after reading: %+v", c)
	}

	if resp, _ := openBotStream(t, srv, nil, "/api/bots/stream", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("signed out = %d", resp.StatusCode)
	}
	other := sessionFor(t, h.(*testServer).store, extraAccountFor(t, h, "someone-else"))
	_, r2 := openBotStream(t, srv, other, "/api/bots/stream", "")
	var log2 runStreamLog
	if got := decodeFrame[botRoster](t, log2.read(t, r2, func(f sseFrame) bool { return f.Event == "roster" })); len(got.Bots) != 0 {
		t.Fatalf("another account sees %+v", got)
	}
}

// The new app is one page at every one of its addresses, signed in only, with its script, style
// sheet and first data; a bot, thread or page the account does not have is not found.
func TestBotsNextPages(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	chief := seedBotPages(t, h)
	for _, path := range []string{"/bots-next", "/bots-next/chief", "/bots-next/" + chief.ID, "/bots-next/chief?thread=" + chief.DefaultThreadID, "/bots-next/chief/pages/weekly-plan"} {
		rec := get(t, h, path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
		for _, want := range []string{`<div id="bots-next"`, `src="/bots_next.js"`, `href="/bots_next.css"`, `id="bots-next-data"`, `viewport-fit=cover`} {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s: no %s", path, want)
			}
		}
	}
	page := get(t, h, "/bots-next/chief/pages/weekly-plan", nil).Body.String()
	if !strings.Contains(page, "<strong>Ship</strong>") || strings.Contains(page, "<script>alert(1)") {
		t.Errorf("living page is not rendered and safe: %s", page)
	}
	for _, path := range []string{"/bots-next/nobody", "/bots-next/chief/pages/none"} {
		if rec := get(t, h, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, rec.Code)
		}
	}
	if rec := call(t, anon(h), http.MethodGet, "/bots-next/chief?thread=x", "", nil); rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "bots-next") {
		t.Errorf("signed out = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	other := sessionFor(t, h.(*testServer).store, extraAccountFor(t, h, "someone-else"))
	if rec := call(t, anon(h), http.MethodGet, "/bots-next/chief", "", nil, other); rec.Code != http.StatusNotFound {
		t.Errorf("another account = %d", rec.Code)
	}
	for path, kind := range map[string]string{"/bots_next.js": "text/javascript", "/bots_next.css": "text/css"} {
		plain := call(t, h, http.MethodGet, path, "", nil)
		zipped := call(t, h, http.MethodGet, path, "", map[string]string{"Accept-Encoding": "gzip"})
		if plain.Code != http.StatusOK || !strings.HasPrefix(plain.Header().Get("Content-Type"), kind) || plain.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s = %d %v", path, plain.Code, plain.Header())
		}
		if zipped.Header().Get("Content-Encoding") != "gzip" || zipped.Header().Get("Vary") != "Accept-Encoding" || zipped.Body.Len() >= plain.Body.Len() {
			t.Errorf("%s zipped = %v, %d of %d bytes", path, zipped.Header(), zipped.Body.Len(), plain.Body.Len())
		}
		if rec := call(t, h, http.MethodGet, path, "", map[string]string{"If-None-Match": plain.Header().Get("ETag")}); rec.Code != http.StatusNotModified {
			t.Errorf("%s revalidated = %d", path, rec.Code)
		}
	}
	// Its style sheet sets nothing on the page's root: ui.css's variables there are the top bar's too.
	if strings.Contains(string(botsNextCSS), ":root") {
		t.Error("bots_next.css has a :root rule")
	}
	// The classic app stays the default, and each links to the other.
	if classic := get(t, h, "/bots/chief", nil).Body.String(); !strings.Contains(classic, `href="/bots-next/chief`) {
		t.Error("the classic chat has no link to the new app")
	}
	if classic := get(t, h, "/bots", nil).Body.String(); !strings.Contains(classic, `href="/bots-next"`) {
		t.Error("the classic roster has no link to the new app")
	}
}

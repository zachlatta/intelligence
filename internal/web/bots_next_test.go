package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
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
	if st.ActiveGoal == nil || st.ActiveGoal.Title != "Side goal" { // the thread's own, before the bot's others
		t.Fatalf("active goal = %+v", st.ActiveGoal)
	}
}

// A goal that waits for the owner shows its question, in the chat and in the roster, also while
// another goal of the bot runs, and an answer names it.
func TestBotWaitingGoalShowsBesideARunningOne(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/goals", `{"title":"Sort the photos","objective":"Sort"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("goal = %d %s", rec.Code, rec.Body)
	}
	var id string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, blocked_reason, created_by, updated_at)
		SELECT account_id, bot_id, $2, 'Plan the picnic', 'Plan it', 'needs_input', E'Which **day** suits you?\n\n- Saturday\n- Sunday', created_by, now() - interval '1 day' FROM bot_goals WHERE bot_id = $1
		RETURNING id::text`, chief.ID, chief.DefaultThreadID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	question := "Which day suits you?\nSaturday\nSunday"
	_, r := openBotStream(t, serve(t, h), h.(*testServer).cookie, "/api/bots/chief/stream", "")
	var log runStreamLog
	st := decodeFrame[botStreamState](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "bot" }))
	if st.ActiveGoal == nil || st.ActiveGoal.ID != id || st.ActiveGoal.Question != question || len(st.Goals) != 2 || st.Goals[1].Question != "" {
		t.Fatalf("goals = %+v, active %+v", st.Goals, st.ActiveGoal)
	}
	row := func() botRosterRow {
		for _, b := range bootOf(t, h, "/bots").Roster.Bots {
			if b.Slug == "chief" {
				return b
			}
		}
		t.Fatal("no chief")
		return botRosterRow{}
	}
	want := botWaitingGoal{ID: id, ThreadID: chief.DefaultThreadID, Title: "Plan the picnic", Question: question}
	if b := row(); b.Waiting == nil || *b.Waiting != want || b.WaitingGoals != 1 || b.GoalTitle != "Sort the photos" {
		t.Fatalf("roster = %+v, waiting %+v", b, b.Waiting)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Sunday","goalId":"00000000-0000-4000-8000-000000000000"}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("an answer to no goal = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Sunday","goalId":"`+id+`"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body)
	}
	if b := row(); b.Waiting != nil || b.WaitingGoals != 0 {
		t.Fatalf("still waiting: %+v", b.Waiting)
	}
}

// The stream says who wrote each message and where the history and the unread messages begin, and
// pages back to the first one.
func TestBotStreamSendersAndHistory(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	if _, err := d.Owner.Exec(t.Context(), `DELETE FROM bot_messages WHERE bot_id = $1`, chief.ID); err != nil {
		t.Fatal(err)
	}
	var first, last int64
	if err := d.Owner.QueryRow(t.Context(), `WITH m AS (INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
		SELECT account_id, id, $2, 'user', CASE WHEN n % 2 = 0 THEN 'owner' ELSE 'bot' END, CASE WHEN n % 2 = 0 THEN 'account:ann' ELSE 'bot:chief:turn:x' END, 'Entry ' || n
		FROM bots, generate_series(1, 220) n WHERE id = $1 ORDER BY n RETURNING id) SELECT min(id), max(id) FROM m`, chief.ID, chief.DefaultThreadID).Scan(&first, &last); err != nil {
		t.Fatal(err)
	}
	var unread int64
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body)
		SELECT account_id, id, $2, 'bot', 'bot', 'x', 'News' FROM bots WHERE id = $1 RETURNING id`, chief.ID, chief.DefaultThreadID).Scan(&unread); err != nil {
		t.Fatal(err)
	}
	srv, cookie := serve(t, h), h.(*testServer).cookie
	page := func(query string) (hist botStreamHistory, msgs []botStreamMessage) {
		_, r := openBotStream(t, srv, cookie, "/api/bots/chief/stream"+query, "")
		var log runStreamLog
		log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
		for _, f := range log.of("message") {
			msgs = append(msgs, decodeFrame[botStreamMessage](t, f))
		}
		return decodeFrame[botStreamHistory](t, log.of("history")[0]), msgs
	}
	hist, msgs := page("")
	if hist.FirstID != first || hist.LastID != unread || hist.UnreadID != unread || hist.LatestID != msgs[len(msgs)-1].ID || len(msgs) != botStreamTail {
		t.Fatalf("history = %+v with %d messages, want first %d, last %d, unread %d, latest %d", hist, len(msgs), first, unread, unread, msgs[len(msgs)-1].ID)
	}
	if m := msgs[len(msgs)-1]; m.FromOwner || m.Sender != "Chief" {
		t.Errorf("a bot's message = %+v", m)
	}
	if m := msgs[len(msgs)-2]; !m.FromOwner || m.Sender != "" {
		t.Errorf("the owner's message = %+v", m)
	}
	if m := msgs[len(msgs)-3]; m.FromOwner || m.Sender != "Chief" {
		t.Errorf("another bot's message = %+v", m)
	}
	seen := len(msgs)
	for msgs[0].ID > first {
		before := msgs[0].ID
		if hist, msgs = page("?before_event_id=" + strconv.FormatInt(before, 10)); len(msgs) == 0 || hist.FirstID != first || msgs[len(msgs)-1].ID != before-1 {
			t.Fatalf("the page before %d = %d messages, %+v", before, len(msgs), hist)
		}
		seen += len(msgs)
	}
	if seen != 221 || msgs[0].Body != "Entry 1" {
		t.Errorf("paged back over %d messages to %q", seen, msgs[0].Body)
	}
	// as far back as a message a page wants to open at, in one go
	if _, msgs = page("?before_event_id=" + strconv.FormatInt(last-100, 10) + "&after_event_id=" + strconv.FormatInt(first+4, 10)); msgs[0].ID != first+5 || msgs[len(msgs)-1].ID != last-101 {
		t.Errorf("back to a message = %d to %d", msgs[0].ID, msgs[len(msgs)-1].ID)
	}
	if rec := get(t, h, "/api/bots/chief/stream?before_event_id=x", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("a bad before_event_id = %d", rec.Code)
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

// bootOf is what the app's page at path gives it to start from.
func bootOf(t *testing.T, h http.Handler, path string) botsNextBoot {
	t.Helper()
	rec := get(t, h, path, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
	}
	_, data, ok := strings.Cut(rec.Body.String(), `<script type="application/json" id="bots-next-data">`)
	data, _, ended := strings.Cut(data, "</script>")
	if !ok || !ended {
		t.Fatalf("%s carries no first data: %s", path, rec.Body)
	}
	var boot botsNextBoot
	decodeBotBody(t, []byte(data), &boot)
	return boot
}

// slugsOf are the slugs of the roster's bots, in its order.
func slugsOf(ros botRoster) []string {
	out := []string{}
	for _, b := range ros.Bots {
		out = append(out, b.Slug)
	}
	return out
}

// /bots, a bot's address and a living page's all serve the one app, signed in only, with its script,
// style sheet and first data; a bot, thread or page the account does not have is not found.
func TestBotsNextPages(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	chief := seedBotPages(t, h)
	paths := []string{"/bots", "/bots?new=1", "/bots/chief", "/bots/" + chief.ID, "/bots/chief?thread=" + chief.DefaultThreadID,
		"/bots/chief?thread=" + strings.ToUpper(chief.DefaultThreadID), "/bots/chief/pages/weekly-plan"}
	for _, path := range paths {
		rec := get(t, h, path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
		if rec.Header().Get("X-Intelligence-App") == "" {
			t.Errorf("%s: no X-Intelligence-App, so sw.js cannot tell it from a proxy's answer", path)
		}
		body := rec.Body.String()
		if first, _, ok := strings.Cut(body, `src="/pwa.js"`); !ok || !strings.Contains(first, `src="/bots_next.js"`) {
			t.Fatalf("%s: the chat bundle waits behind the shared scripts", path)
		}
		for _, want := range []string{
			`<div id="bots-next"`, `src="/bots_next.js"`, `href="/bots_next.css"`, `id="bots-next-data"`, `viewport-fit=cover`,
			// Bots in the page switcher, the page one is on; the What's New note stays off the chat app
			`href="/bots" id="bots-nav" aria-current="page">Bots`, `id="nav-sw-bots"`, `data-quiet-whatsnew`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: no %s", path, want)
			}
		}
		if strings.Index(body, `href="/workflows"`) > strings.Index(body, `href="/bots"`) {
			t.Errorf("%s: Bots is not after Workflows in the page switcher", path)
		}
		// It writes through the API alone, and there is one Bots app: no page names another.
		for _, no := range []string{`method="post"`, `action="/bots`, `/bots-next`, `/bots.js`} {
			if strings.Contains(body, no) {
				t.Errorf("%s has %s", path, no)
			}
		}
	}
	for _, old := range []string{"Back to classic Bots", "Open in classic Bots", "/bots-next", "/bots-classic"} {
		if strings.Contains(string(botsNextJS), old) {
			t.Errorf("the app still says %q", old)
		}
	}
	page := get(t, h, "/bots/chief/pages/weekly-plan", nil).Body.String()
	if !strings.Contains(page, "<h1>Weekly plan</h1>") || !strings.Contains(page, "<strong>Ship</strong>") || strings.Contains(page, "<script>alert(1)") {
		t.Errorf("living page is not rendered and safe: %s", page)
	}
	for _, path := range []string{"/bots/nobody", "/bots/gone", "/bots/chief/pages/missing", "/bots/chief/pages/..%2fSOUL", "/bots/chief?thread=not-a-uuid", "/bots.js", "/bots-classic"} {
		if rec := get(t, h, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, rec.Code)
		}
	}
	for _, path := range []string{"/bots/nobody", "/bots/chief/pages/missing"} {
		if get(t, h, path, nil).Header().Get("X-Intelligence-App") == "" {
			t.Errorf("%s: its 404 has no X-Intelligence-App, so sw.js would show the offline copy", path)
		}
	}
	if rec := call(t, anon(h), http.MethodGet, "/bots/chief?thread=x", "", nil); rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "bots") {
		t.Errorf("signed out = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	other := sessionFor(t, h.(*testServer).store, extraAccountFor(t, h, "someone-else"))
	if rec := call(t, anon(h), http.MethodGet, "/bots/chief", "", nil, other); rec.Code != http.StatusNotFound {
		t.Errorf("another account = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodGet, "/bots", "", nil, other); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"slug":"chief"`) {
		t.Errorf("another account's roster = %d %s", rec.Code, rec.Body)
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
}

// Where the app was before it became /bots goes to the same address there, with its query.
func TestBotsNextMovedToBots(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	chief := seedBotPages(t, h)
	for from, to := range map[string]string{
		"/bots-next":                                "/bots",
		"/bots-next/":                               "/bots/",
		"/bots-next?new=1":                          "/bots?new=1",
		"/bots-next/chief":                          "/bots/chief",
		"/bots-next/chief?thread=th%2D1&x=a%20b":    "/bots/chief?thread=th%2D1&x=a%20b",
		"/bots-next/chief/pages/weekly-plan":        "/bots/chief/pages/weekly-plan",
		"/bots-next/chief/pages/a%2Fb":              "/bots/chief/pages/a%2Fb",
		"/bots-next/" + chief.ID + "?thread=" + "x": "/bots/" + chief.ID + "?thread=x",
	} {
		rec := get(t, h, from, nil)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != to {
			t.Errorf("%s = %d %q, want %q", from, rec.Code, rec.Header().Get("Location"), to)
		}
	}
	if rec := call(t, anon(h), http.MethodGet, "/bots-next/chief", "", nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Errorf("signed out = %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

// A message may say the time zone its page is in; the account's last one is read with SQL.
func TestBotMessageReportsTheOwnersTimeZone(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	seedBotPages(t, h)
	for _, body := range []string{`{"text":"Hello","timeZone":"Europe/Berlin"}`, `{"text":"Again","timeZone":"Nowhere/AtAll"}`, `{"text":"And again"}`} {
		if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("%s = %d %s", body, rec.Code, rec.Body)
		}
	}
	code, r := sqlPost(t, h, q("SELECT value->>'time_zone', updated_at IS NOT NULL FROM settings WHERE scope = 'owner' AND key = 'time_zone'"))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != "Europe/Berlin" || r.Rows[0][1] != true {
		t.Fatalf("the owner's zone = %d %+v", code, r)
	}
}

// A failed session lookup on /bots returns HTTP 500 with X-Intelligence-App: 1 so sw.js shows
// the app's own error instead of treating it as a proxy outage.
func TestBotsPageSessionLookupErrorSetsAppHeader(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/bots", nil)
	req.AddCookie(h.(*testServer).cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET /bots with canceled context = %d %s, want 500", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("X-Intelligence-App"); got != "1" {
		t.Fatalf("X-Intelligence-App = %q, want %q", got, "1")
	}
}

func TestBotsNextShellScriptOrder(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	page := get(t, h, "/bots-shell", nil).Body.String()
	saved := strings.Index(page, `src="/bots_saved.js?shell=`)
	chat := strings.Index(page, `src="/bots_next.js?shell=`)
	shared := strings.Index(page, `src="/pwa.js?shell=`)
	if saved < 0 || saved >= chat || chat >= shared {
		t.Fatalf("script positions: saved %d, chat %d, shared %d", saved, chat, shared)
	}
}

func TestBotStreamColdCards(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	chief := seedBotPages(t, h)
	ts := h.(*testServer)
	var queries sentQueries
	rec := httptest.NewRecorder()
	s := &botPageStreamer{a: ts.srv, ctx: t.Context(), v: viewer{acct: ts.acct, pool: tracedPool(t, d, &queries)}, r: httptest.NewRequest(http.MethodGet, "/api/bots/chief/stream", nil), w: rec, flusher: rec,
		ref: botRef{ID: chief.ID, Slug: chief.Slug, Thread: chief.DefaultThreadID}, cursor: &streamCursor{}, cardKeys: map[int64]string{}, mended: map[int64]bool{}}
	defer s.unfollow()
	for _, first := range []bool{true, false} {
		queries.sent = nil
		if err := s.refresh(first); err != nil {
			t.Fatal(err)
		}
		reads := 0
		for _, q := range queries.sent {
			if strings.Contains(q.SQL, "FROM bot_mcp_app_invocations") {
				reads++
			}
		}
		if reads != 1 {
			t.Errorf("first=%v: read cards %d times, want once", first, reads)
		}
	}
}

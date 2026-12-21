package web

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// triageSkill is chief's own skill: a SKILL.md in its skills directory.
var triageSkill = hostclient.BotSkillsDir + "/triage/SKILL.md"

// seedBotPages makes the throwaway bots the bot page tests read: chief (primary, with a living
// page, a memory note, a skill, a routine with a gate-skipped and a fired slot, and a short chat),
// helper (paused) and gone (archived).
func seedBotPages(t *testing.T, h http.Handler) bot.Bot {
	t.Helper()
	ts := h.(*testServer)
	create := func(body string) bot.Bot {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s = %d %s", body, rec.Code, rec.Body)
		}
		var b bot.Bot
		decodeBotBody(t, rec.Body.Bytes(), &b)
		return b
	}
	chief := create(`{"slug":"chief","name":"Chief","emoji":"🧭","role":"Keeps the week on track.","template":"chief-of-staff","primary":true,
		"provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`)
	create(`{"slug":"helper","name":"Helper","emoji":"🛠️","provider":"codex","model":"gpt-6","bgProvider":"codex","bgModel":"gpt-6-mini","runtime":"container"}`)
	create(`{"slug":"gone","name":"Gone bot","provider":"codex","model":"gpt-6","bgProvider":"codex","bgModel":"gpt-6-mini"}`)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, "/api/bots/helper", `{"status":"paused"}`},
		{http.MethodDelete, "/api/bots/gone", ``},
		{http.MethodPut, "/api/bots/chief/files", `{"path":"pages/weekly-plan.md","content":"# Weekly plan\n\n- **Ship** the example launch\n- Review <script>alert(1)</script> notes\n"}`},
		{http.MethodPut, "/api/bots/chief/files", `{"path":"memory/2026-12-20.md","content":"Example owner prefers short notes."}`},
		{http.MethodPut, "/api/bots/chief/files", `{"path":"` + triageSkill + `","content":"# Triage\n\nSort the inbox by urgency."}`},
		{http.MethodPost, "/api/bots/chief/messages", `{"text":"What needs me **today**?"}`},
	} {
		if rec := call(t, h, c.method, c.path, c.body, sameOriginFetch); rec.Code >= 300 {
			t.Fatalf("%s %s = %d %s", c.method, c.path, rec.Code, rec.Body)
		}
	}
	rec := call(t, h, http.MethodPost, "/api/bots/chief/routines", `{"name":"Morning sweep","instructions":"Check the example queue.","cron":"0 7 * * *","tz":"UTC","gateCommand":"test -s queue.txt"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("routine = %d %s", rec.Code, rec.Body)
	}
	var routine bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &routine)
	ctx := t.Context()
	if _, err := ts.d.Owner.Exec(ctx, `INSERT INTO bot_routine_firings (account_id, bot_id, routine_id, kind, slot, status, reason, gate_summary, fired_by, at)
		VALUES ($1, $2, $3, 'scheduled', now() - interval '1 day', 'gate_skipped', '', 'Queue empty: nothing to do', 'scheduler', now() - interval '1 day'),
		       ($1, $2, $3, 'scheduled', now() - interval '2 days', 'gate_failed', 'gate timed out', '', 'scheduler', now() - interval '2 days')`,
		ts.acct.ID, chief.ID, routine.ID); err != nil {
		t.Fatal(err)
	}
	// the bot answers in its thread, as a turn's host would
	if _, err := ts.d.Owner.Exec(ctx, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
		VALUES ($1, $2, $3, 'bot', 'bot', 'turn:x', 'Two things: the **example launch** review and a reply to the vendor.', now())`,
		ts.acct.ID, chief.ID, chief.DefaultThreadID); err != nil {
		t.Fatal(err)
	}
	return chief
}

// TestBotsRosterListsTheAccountsBots: /bots reads the account's bots through its own role: the
// primary first with its badge, each with its emoji, status, models, runtime, counts and newest
// message; paused and archived ones in their own folded sections; a New bot form that writes
// through POST /api/bots; and Bots in the page switcher beside Workflows.
func TestBotsRosterListsTheAccountsBots(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	seedBotPages(t, h)

	page := get(t, h, "/bots", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("/bots = %d %s", page.Code, page.Body)
	}
	body := page.Body.String()
	if i := strings.Index(body, "</main>"); i < 0 {
		t.Fatalf("/bots did not render whole: %s", body[max(0, len(body)-600):])
	}
	for _, want := range []string{
		`<a data-shortcut="8" data-kbd="⌘8" href="/bots" id="bots-nav" aria-current="page">Bots<span id="bots-unread"></span></a>`,
		`id="nav-sw-bots"`, `aria-label="1 unread message" data-unread>1</span>`,
		`🧭`, `Chief`, `Two things: the **example launch** review`,
		`bot-dot queued`, `data-bots-new`, `<option value="chief-of-staff"`, `src="/bots.js"`, `<time datetime=`, `data-inbox-time`,
		`Paused`, `Helper`, `Archived`, `Gone bot`, `value="pdw_read" checked`, `value="skills_read" checked`,
		// the primary bot's hero spotlight, with its star; a calm search pill
		`class="bot-hero"`, `href="/bots/chief" data-bot-hero`, `class="bot-star"`, `placeholder="Search"`,
		// the What's New note stays off the chat app (the switcher keeps its dot)
		`data-quiet-whatsnew`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/bots lacks %q", want)
		}
	}
	// the inbox is calm: no technical pills (model, runtime, routine and page counts) in its rows
	roster := body[strings.Index(body, `aria-label="Bot roster"`):strings.Index(body, `id="bot-new-modal"`)]
	for _, noisy := range []string{`claude-opus-5-5`, `V1 Paseo`, `V2 Container`, `1 page`, `1 routine`, `class="badge`, `unread</span>`} {
		if strings.Contains(roster, noisy) {
			t.Errorf("the roster shows the technical pill %q", noisy)
		}
	}
	if strings.Index(body, ">Chief<") > strings.Index(body, ">Helper<") {
		t.Error("the primary bot is not first")
	}
	if strings.Contains(body, `method="post"`) || strings.Contains(body, `action="/bots`) {
		t.Error("the roster posts a form to a page route")
	}
	if strings.Count(body, "data-unread>") != 1 {
		t.Errorf("unread badges = %d, want only chief's", strings.Count(body, "data-unread>"))
	}
	// read, its badge goes
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/read", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("read = %d %s", rec.Code, rec.Body)
	}
	if body := get(t, h, "/bots", nil).Body.String(); strings.Contains(body, "data-unread>") {
		t.Error("a read bot still shows unread")
	}
	if strings.Index(body, `href="/workflows"`) > strings.Index(body, `href="/bots"`) {
		t.Error("Bots is not after Workflows in the page switcher")
	}

	// another account sees none of them
	other := sessionFor(t, h.(*testServer).store, extraAccountFor(t, h, "other"))
	rec := call(t, anon(h), http.MethodGet, "/bots", "", nil, other)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `href="/bots/chief"`) {
		t.Fatalf("other account's roster = %d, shows chief: %v", rec.Code, strings.Contains(rec.Body.String(), `href="/bots/chief"`))
	}
	if rec := call(t, anon(h), http.MethodGet, "/bots", "", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("signed out = %d", rec.Code)
	}
}

// TestBotPageShowsChatAndInspector: /bots/{slug} renders the chat (Markdown, local times, the
// composer that posts through the API) and the inspector's tabs: living pages rendered safely,
// memory, skills (shared ones read-only), routines with their firing log, and soul & settings.
func TestBotPageShowsChatAndInspector(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "throwaway" })
	chief := seedBotPages(t, h)

	page := get(t, h, "/bots/chief", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("/bots/chief = %d %s", page.Code, page.Body)
	}
	body := page.Body.String()
	for _, want := range []string{
		`data-bot-id="` + chief.ID + `"`, `data-thread-id="` + chief.DefaultThreadID + `"`,
		`What needs me <strong>today</strong>?`, `<strong>example launch</strong>`, `<time datetime=`,
		`id="bot-composer"`, `aria-label="New chat"`, `id="dictate"`,
		`data-tab="pages"`, `data-tab="memory"`, `data-tab="skills"`, `data-tab="routines"`, `data-tab="settings"`,
		`pages/weekly-plan.md`, `<h1>Weekly plan</h1>`, `href="/bots/chief/pages/weekly-plan"`,
		`MEMORY.md`, `memory/2026-12-20.md`, triageSkill, `read-only`,
		`Morning sweep`, `test -s queue.txt`, `data-test-gate="`, `data-test-gate title=`, `>Test gate</button>`, `data-gate-result`, `gate skipped`, `Queue empty: nothing to do`, `gate failed`, `Run now`, `Pause`,
		`SOUL.md`, `AGENTS.md`, `data-bot-settings`, `src="/bots.js"`, `src="/submitkeys.js"`,
		`<input type="checkbox" name="isolatedSession" checked>`, // a new routine is isolated by default
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/bots/chief lacks %q", want)
		}
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Error("a living page's raw HTML reached the page")
	}
	if strings.Contains(body, `method="post"`) {
		t.Error("the bot page posts a form to a page route")
	}

	// its living page has a permalink of its own
	perm := get(t, h, "/bots/chief/pages/weekly-plan", nil)
	if perm.Code != http.StatusOK {
		t.Fatalf("permalink = %d", perm.Code)
	}
	for _, want := range []string{`<h1>Weekly plan</h1>`, `<strong>Ship</strong>`, `href="/bots/chief"`, `owner`, `<time datetime=`} {
		if !strings.Contains(perm.Body.String(), want) {
			t.Errorf("permalink lacks %q", want)
		}
	}
	if strings.Contains(perm.Body.String(), "<script>alert(1)</script>") {
		t.Error("permalink carries the page's raw HTML")
	}

	for path, want := range map[string]int{
		"/bots/nobody":                  http.StatusNotFound,
		"/bots/chief/pages/missing":     http.StatusNotFound,
		"/bots/chief/pages/..%2fSOUL":   http.StatusNotFound,
		"/bots/gone":                    http.StatusNotFound,
		"/bots/chief?thread=not-a-uuid": http.StatusNotFound,
	} {
		if rec := get(t, h, path, nil); rec.Code != want {
			t.Errorf("%s = %d, want %d", path, rec.Code, want)
		}
	}
	other := sessionFor(t, h.store, extraAccountFor(t, h, "other"))
	if rec := call(t, anon(h), http.MethodGet, "/bots/chief", "", nil, other); rec.Code != http.StatusNotFound {
		t.Fatalf("another account's view of chief = %d", rec.Code)
	}
}

// TestBotsChatFirstMobileLayoutAndNewBotModal verifies the redesigned 2-column desktop +
// mobile-first chat layout, slide-over workspace drawer, Living Page pills, zero-friction
// New bot modal with starter pills and collapsible Advanced settings, and Primary toggle in Settings.
func TestBotsChatFirstMobileLayoutAndNewBotModal(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "throwaway" })
	seedBotPages(t, h)

	// /bots: sidebar search, starter pills, collapsible Advanced settings.
	roster := get(t, h, "/bots", nil).Body.String()
	for _, want := range []string{
		`class="bots-app"`,
		`data-roster-search`,
		`What should this bot do?`,
		`data-starter="chief-of-staff"`,
		`data-starter="home-monitor"`,
		`data-starter="blank"`,
		`Advanced settings`,
		`bot-new-modal`,
	} {
		if !strings.Contains(roster, want) {
			t.Errorf("/bots lacks %q", want)
		}
	}

	// /bots/chief: 2-column desktop sidebar with roster, mobile back link, Living Page pill,
	// New chat button, slide-over Workspace drawer, Primary checkbox in Settings, and safe-area composer.
	chat := get(t, h, "/bots/chief", nil).Body.String()
	for _, want := range []string{
		`class="bots-app"`,
		`class="bots-sidebar"`,
		`data-roster-search`,
		`href="/bots"`,
		`aria-label="Back to Bots"`,
		`data-open-page="weekly-plan"`,
		`aria-label="New chat"`,
		`data-workspace-toggle`,
		`data-workspace-tab="settings"`,
		`id="bot-workspace-drawer"`,
		`name="primary"`,
		`id="bot-page-drawer"`,
		`id="dictate"`,
		`data-quiet-whatsnew`,
		// T3-style slim header: the name opens a thread menu (threads, New chat, living pages)
		`data-thread-menu`, `href="/bots/chief?thread=`, `data-thread-link`,
		// one pill composer: + attach slot, a short placeholder, mic, a round send and a stop button
		`class="composer-pill"`, `id="bot-attach-slot"`, `placeholder="Message Chief…"`, `data-short-placeholder="Ask anything"`,
		`class="send-btn"`, `class="stop-btn" data-cancel-turn hidden`,
		`<div class="msg-meta">`, // a plain div: the site's footer rule stays out of the thread
	} {
		if !strings.Contains(chat, want) {
			t.Errorf("/bots/chief lacks %q", want)
		}
	}
	for _, gone := range []string{
		`<footer class="msg-meta">`,
		`Enter sends, Shift+Enter`,                                  // a placeholder that clipped on phones
		`class="page-pills"`,                                        // the second header row
		`<span class="badge blue">Primary</span>`, `data-bot-label`, // pill stacks in the header
		`<select id="bot-thread"`, `>Workspace</button>`, `class="btn sm" data-new-thread`, // bordered text buttons
	} {
		if strings.Contains(chat, gone) {
			t.Errorf("/bots/chief still has %q", gone)
		}
	}
}

// TestBotsRosterIsAnInbox: after the primary bot, the bot with the newest message comes first,
// like a messaging inbox; a bot with none sorts by when it was made.
func TestBotsRosterIsAnInbox(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	for _, body := range []string{
		`{"slug":"alpha","name":"Alpha","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		`{"slug":"zulu","name":"Zulu","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		`{"slug":"mike","name":"Mike","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
	} {
		if rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/zulu/messages", `{"text":"Hello"}`, sameOriginFetch); rec.Code >= 300 {
		t.Fatalf("message = %d %s", rec.Code, rec.Body)
	}
	body := get(t, h, "/bots", nil).Body.String()
	zulu, mike, alpha := strings.Index(body, `data-bot="zulu"`), strings.Index(body, `data-bot="mike"`), strings.Index(body, `data-bot="alpha"`)
	if zulu < 0 || !(zulu < mike && mike < alpha) {
		t.Errorf("roster order: zulu %d, mike %d, alpha %d; want zulu (newest message), then mike (newest made), then alpha", zulu, mike, alpha)
	}
}

// TestInboxTimeIsShortAndRelative: the roster's timestamps read like a messaging inbox.
func TestInboxTimeIsShortAndRelative(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC) // a Monday
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{now.Add(-20 * time.Second), "Just now"},
		{now.Add(-2 * time.Minute), "2m"},
		{now.Add(-3 * time.Hour), "3h"},
		{time.Date(2026, 12, 20, 23, 0, 0, 0, time.UTC), "Yesterday"},
		{time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC), "Saturday"},
		{time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC), ""}, // inboxAt shows the date
		{time.Date(2025, 12, 2, 9, 0, 0, 0, time.UTC), ""},
		{now.Add(time.Minute), "Just now"}, // a clock a little ahead
	} {
		if got := inboxTime(now, c.at); got != c.want {
			t.Errorf("inboxTime(%s) = %q, want %q", c.at, got, c.want)
		}
	}
	if got := string(inboxAt(now, now.Add(-2*time.Minute))); !strings.Contains(got, `data-inbox-time`) || !strings.Contains(got, `>2m</time>`) {
		t.Errorf("inboxAt = %s", got)
	}
	// longer ago, the date, which the browser writes in its own zone
	if got := string(inboxAt(now, time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))); !strings.Contains(got, `<time data-inbox-time datetime="2026-12-02T09:00:00Z" data-format="day"`) {
		t.Errorf("inboxAt (older) = %s", got)
	}
}

// TestBotAvatarToneIsStable: each bot keeps one avatar colour, from its slug.
func TestBotAvatarToneIsStable(t *testing.T) {
	t.Parallel()
	a, b := botRow{Slug: "chief"}, botRow{Slug: "chief"}
	if a.Tone() != b.Tone() || a.Tone() < 0 || a.Tone() >= botTones {
		t.Fatalf("tone = %d, %d", a.Tone(), b.Tone())
	}
	seen := map[int]bool{}
	for _, s := range []string{"chief", "ops", "travel", "helper", "scout", "docs", "home", "finance"} {
		seen[botRow{Slug: s}.Tone()] = true
	}
	if len(seen) < 3 {
		t.Errorf("tones barely vary: %v", seen)
	}
}

func openBotStream(t *testing.T, srv *httptest.Server, cookie *http.Cookie, path, lastID string) (*http.Response, *bufio.Reader) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp, bufio.NewReader(resp.Body)
}

// TestBotStreamSendsMessagesTurnsAndTheRunningAgent: GET /api/bots/{id}/stream opens with the
// bot's state and its thread's messages, then sends each new message, each change of its turns,
// and the running turn's agent's transcript as rendered blocks; a reconnect with Last-Event-ID
// resends nothing it had; and it is the account's own.
func TestBotStreamSendsMessagesTurnsAndTheRunningAgent(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	ctx := t.Context()

	resp, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream", "")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var log runStreamLog
	first := log.read(t, r, func(sseFrame) bool { return true })
	if first.Event != "bot" {
		t.Fatalf("first event = %+v, want bot", first)
	}
	st := decodeFrame[botStreamState](t, first)
	if st.BotID != chief.ID || st.ThreadID != chief.DefaultThreadID || st.Status != "active" || st.QueuedTurns != 1 || st.Label != "Queued" {
		t.Fatalf("bot state = %+v", st)
	}
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	msgs := log.of("message")
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2", len(msgs))
	}
	m0 := decodeFrame[botStreamMessage](t, msgs[0])
	if m0.Role != "user" || !strings.Contains(m0.HTML, "<strong>today</strong>") || m0.ID == 0 || msgs[0].ID == "" {
		t.Fatalf("first message = %+v (id %q)", m0, msgs[0].ID)
	}
	turns := decodeFrame[botStreamTurns](t, log.of("turns")[0])
	if len(turns.Turns) != 1 || turns.Turns[0].Status != "queued" || turns.Turns[0].Kind != "message" {
		t.Fatalf("turns = %+v", turns)
	}

	// The owner sends another message: it streams in.
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"And the vendor reply?"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("post = %d %s", rec.Code, rec.Body)
	}
	live := decodeFrame[botStreamMessage](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "message" }))
	if live.Body != "And the vendor reply?" || live.Role != "user" {
		t.Fatalf("live message = %+v", live)
	}

	// The turn starts on host-1 with an agent: the stream says so and follows its transcript.
	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "bot-agent", WorkspaceID: "w-docs", Cwd: "/w/docs", Title: "Chief", Provider: "claude", Model: "claude-opus-5-5", Status: "running", CreatedAt: time.Now()})
	if ack := openStream(t, h, "host-1").call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	demo := &runPageDemo{Host: "host-1", reg: fleet.New(d.Owner), seq: map[string]int{}}
	if err := demo.add(ctx, "bot-agent", time.Now(), demoText("assistant_message", "Looking at the example launch checklist."),
		demoTool("Bash", "running", map[string]any{"type": "shell", "command": "cat pages/weekly-plan.md"})); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE bot_turns SET status = 'running', host = 'host-1', agent_id = 'bot-agent', started_at = now(), running_at = now()
		WHERE bot_id = $1 AND status = 'queued'`, chief.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(ctx, fleet.NotifySQL, fleet.BotTopic(chief.ID)); err != nil {
		t.Fatal(err)
	}
	running := decodeFrame[botStreamState](t, log.read(t, r, func(f sseFrame) bool {
		return f.Event == "bot" && decodeFrame[botStreamState](t, f).Label == "Running"
	}))
	if running.ActiveTurnID == "" || running.AgentURL != "/hosts/host-1/agents/bot-agent" {
		t.Fatalf("running state = %+v", running)
	}
	blk := decodeFrame[runStreamBlocks](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "blocks" }))
	if blk.AgentID != "bot-agent" || !strings.Contains(streamedHTML([]runStreamBlocks{blk}), "cat pages/weekly-plan.md") {
		t.Fatalf("blocks = %+v", blk)
	}
	ts := decodeFrame[botStreamTurns](t, log.of("turns")[len(log.of("turns"))-1])
	if ts.Turns[0].Status != "running" {
		t.Fatalf("turns after start = %+v", ts)
	}

	// Reconnecting with the last id resends no message or block it had.
	_ = resp.Body.Close()
	_, r2 := openBotStream(t, srv, h.cookie, "/api/bots/"+chief.ID+"/stream", log.lastID)
	var log2 runStreamLog
	log2.read(t, r2, func(f sseFrame) bool { return f.Event == "ready" })
	if n := len(log2.of("message")); n != 0 {
		t.Fatalf("resumed stream resent %d messages", n)
	}
	if n := len(log2.of("blocks")); n != 0 {
		t.Fatalf("resumed stream resent %d blocks", n)
	}

	// The account's own only.
	if resp, _ := openBotStream(t, srv, nil, "/api/bots/chief/stream", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("signed out = %d", resp.StatusCode)
	}
	other := sessionFor(t, h.store, extraAccountFor(t, h, "someone-else"))
	if resp, _ := openBotStream(t, srv, other, "/api/bots/chief/stream", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("another account = %d", resp.StatusCode)
	}
	if resp, _ := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream?thread=not-a-thread", ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("bad thread = %d", resp.StatusCode)
	}
}

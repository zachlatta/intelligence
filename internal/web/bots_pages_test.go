package web

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestBotsRosterListsTheAccountsBots: the app starts from the account's bots, read through its own
// role: the primary first, each with its emoji, state, newest message and unread count, then the
// paused and archived ones; and the presets its New bot form offers.
func TestBotsRosterListsTheAccountsBots(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "throwaway" })
	chief := seedBotPages(t, h)
	boot := bootOf(t, h, "/bots")
	if got := slugsOf(boot.Roster); !slices.Equal(got, []string{"chief", "helper", "gone"}) {
		t.Fatalf("roster = %v", got)
	}
	c, helper, gone := boot.Roster.Bots[0], boot.Roster.Bots[1], boot.Roster.Bots[2]
	if c.Avatar != "🧭" || c.Name != "Chief" || !c.Primary || c.Label != "Queued" || c.Unread != 1 || c.LastMessageAt == nil || c.LastMessageRole != "bot" ||
		!strings.HasPrefix(c.Preview, "Two things: the example launch review") || c.DefaultThreadID != chief.DefaultThreadID || c.Model != "claude/claude-opus-5-5" {
		t.Errorf("chief = %+v", c)
	}
	if helper.Status != "paused" || helper.Unread != 0 || !gone.Archived || gone.Avatar != "G" {
		t.Errorf("helper = %+v, gone = %+v", helper, gone)
	}
	presets := map[string]botsNextPreset{}
	for _, p := range boot.Presets {
		presets[p.Key] = p
	}
	if p := presets["chief-of-staff"]; p.Template != bot.TemplateChiefOfStaff || p.Emoji != "🧭" || p.Role == "" {
		t.Errorf("chief-of-staff preset = %+v", p)
	}
	if presets["blank"].Label == "" || presets["home-monitor"].Label == "" || boot.Dictation == "" {
		t.Errorf("boot = %+v", boot)
	}
	// read, it is no longer unread
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/read", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("read = %d %s", rec.Code, rec.Body)
	}
	if n := bootOf(t, h, "/bots/chief").Roster.Bots[0].Unread; n != 0 {
		t.Errorf("a read bot still has %d unread", n)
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
	// zulu has the newest message, then mike is the newest made
	if got := slugsOf(bootOf(t, h, "/bots").Roster); !slices.Equal(got, []string{"zulu", "mike", "alpha"}) {
		t.Errorf("roster order: %v", got)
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
// and what the running turn's agent does; a reconnect with Last-Event-ID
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
	demo := &runPageDemo{Host: "host-1", Reg: fleet.New(d.Owner), Seq: map[string]int{}}
	if err := demo.Add(ctx, "bot-agent", time.Now(), demoText("assistant_message", "Looking at the example launch checklist."),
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
	act := log.read(t, r, func(f sseFrame) bool { return f.Event == "activity" })
	if a := decodeFrame[botStreamActivity](t, act); a.AgentID != "bot-agent" || a.Doing != "Looking at the example launch checklist." {
		t.Fatalf("activity = %+v", a)
	}
	ts := decodeFrame[botStreamTurns](t, log.of("turns")[len(log.of("turns"))-1])
	if ts.Turns[0].Status != "running" || ts.Turns[0].StartedAt == nil || len(ts.Turns[0].MessageIDs) != 2 {
		t.Fatalf("turns after start = %+v", ts)
	}

	// Reconnecting with the last id resends no message it had.
	_ = resp.Body.Close()
	_, r2 := openBotStream(t, srv, h.cookie, "/api/bots/"+chief.ID+"/stream", log.lastID)
	var log2 runStreamLog
	log2.read(t, r2, func(f sseFrame) bool { return f.Event == "ready" })
	if n := len(log2.of("message")); n != 0 {
		t.Fatalf("resumed stream resent %d messages", n)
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

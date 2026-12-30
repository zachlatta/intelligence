package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestBotChoices(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		body string
		want []string
	}{
		"a question":           {"The notes are ready.\n\nWhen should they go out?\n\n1. Tonight\n2. **Tomorrow** at 9\n3. [Next week](https://example.com)", []string{"Tonight", "Tomorrow at 9", "Next week"}},
		"brackets, bold":       {"**Which one?**\n1) Red & blue\n2) Green", []string{"Red & blue", "Green"}},
		"blank lines between":  {"Which one?\n\n1. Red\n\n2. Green\n", []string{"Red", "Green"}},
		"details under it":     {"Which one?\n\n1. Red\n2. Green\n\nDetails\n\nRed is cheaper.", []string{"Red", "Green"}},
		"HTML is only words":   {"Which one?\n\n1. <b>Red</b>\n2. Green", []string{"<b>Red</b>", "Green"}},
		"no question":          {"I did this:\n\n1. Red\n2. Green", nil},
		"bullets":              {"Shall I?\n\n- Red\n- Green", nil},
		"more after it":        {"Which one?\n\n1. Red\n2. Green\n\nI start tomorrow.", nil},
		"one answer":           {"Shall I?\n\n1. Yes", nil},
		"ten":                  {"Which one?\n" + strings.Join([]string{"1. a", "2. b", "3. c", "4. d", "5. e", "6. f", "7. g", "8. h", "9. i", "10. j"}, "\n"), nil},
		"questions, not picks": {"Can you say?\n\n1. Who comes?\n2. When?", nil},
		"numbers skip":         {"Which one?\n\n1. Red\n3. Green", nil},
		"the same twice":       {"Which one?\n\n1. Red\n2. Red", nil},
		"long":                 {"Which one?\n\n1. " + strings.Repeat("long ", 40) + "\n2. Green", nil},
		"a command":            {"Which one?\n\n1. /goal cancel\n2. Green", nil},
		"turned-round words":   {"Which one?\n\n1. Red\u202e\n2. Green", nil},
		// a list to say yes to is no list of answers
		"yes to two jobs":     {"All is well so far.\n\n**Yes to both of these?**\n1. Finish the garden lamp job.\n2. Make the doorbell louder at night.", nil},
		"ok to":               {"OK to throw these out?\n\n1. The old seeds\n2. The cracked pots", nil},
		"should I":            {"I found two. Should I go with the first one?\n\n1. The red one\n2. The green one", nil},
		"can you":             {"It needs a key only you can make. Can you set it up?\n\n1. Open the settings\n2. Copy the key", nil},
		"want me to":          {"Want me to book it?\n\n1. Friday\n2. Saturday", nil},
		"a yes in disguise":   {"What do you say to both of these?\n\n1. Sell the bench\n2. Move the shed", nil},
		"no question word":    {"Both fine?\n\n1. The bench\n2. The shed", nil},
		"yes or no":           {"Shall I also water the ferns?\n\n1. Yes\n2. No, not yet", []string{"Yes", "No, not yet"}},
		"yes, and a job":      {"Shall I water the ferns?\n\n1. Yes\n2. The mosses", nil},
		"at what time":        {"All is packed. For the ferry, at what time do we leave?\n\n1. At 8\n2. At 9", []string{"At 8", "At 9"}},
		"which, a or b":       {"All set. Which day, Friday or Saturday?\n\n1. Friday\n2. Saturday", []string{"Friday", "Saturday"}},
		"when, then a yes":    {"When I am done, shall I sell these?\n\n1. The bench\n2. The shed", nil},
		"and which":           {"And _which_ colour?\n\n1. Red\n2. Blue", []string{"Red", "Blue"}},
		"approve":             {"Which one?\n\n1. Approve the plan\n2. Wait", nil},
		"approve, dressed up": {"What now?\n\n1. Wait\n2. ✅ **APPROVE** it", nil},
		"deny":                {"What now?\n\n1. [Deny](https://example.com) it\n2. Wait", nil},
		"reject":              {"What now?\n\n1. Wait\n2. ~~*rejected*~~", nil},
		"sign off":            {"What now?\n\n1. `Sign-off` on it\n2. Wait", nil},
		"yes, approve":        {"Shall I?\n\n1. Yes, approve it\n2. No", nil},
		"a file":              {"Which one?\n\n1. [attachment:7d1f0a52-93c4-4e0b-8a77-0f6f0c6f7f11]\n2. Green", nil},
	} {
		if got := botChoices(c.body); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// waitingChat is Chief at work in its main chat on the owner's first message, with two more that wait.
type waitingChat struct {
	t              *testing.T
	d              dbtest.DB
	h              *testServer
	chief          bot.Bot
	turn           string // the one at work
	first, second  bot.Message
	firstURL, page string
}

func newWaitingChat(t *testing.T) *waitingChat {
	t.Helper()
	d := dbtest.New(t)
	c := &waitingChat{t: t, d: d, h: newServer(t, d, d.Owner, "v"), page: "/api/bots/chief/stream"}
	c.chief = seedBotPages(t, c.h)
	report := wfReport()
	report.Paseo.Agents = append(slices.Clone(report.Paseo.Agents), hostclient.Agent{ID: "agent-chief", WorkspaceID: "w-docs", Cwd: "/w/docs",
		Title: "Chief", Provider: "claude", Model: "claude-opus-5-5", Status: "running", CreatedAt: time.Now()})
	if ack := openStream(t, c.h, "host-1").call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &report}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	c.turn = c.row(`UPDATE bot_turns SET status = 'running', host = 'host-1', agent_id = 'agent-chief', runtime = 'paseo', started_at = now(), running_at = now(), replied = true
		WHERE bot_id = $1 AND status = 'queued' RETURNING id::text`, c.chief.ID)
	post := func(text string) (m bot.Message) {
		rec := call(t, c.h, http.MethodPost, "/api/bots/chief/messages", `{"text":"`+text+`","clientMessageId":"c-`+strings.Fields(text)[0]+`"}`, sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("post = %d %s", rec.Code, rec.Body)
		}
		decodeBotBody(t, rec.Body.Bytes(), &m)
		return m
	}
	c.first, c.second = post("Water the ferns"), post("Order the seeds")
	c.row(`UPDATE bot_turns SET replied = false WHERE id = $1 RETURNING id::text`, c.turn)
	c.firstURL = fmt.Sprintf("/api/bots/chief/messages/%d", c.first.ID)
	return c
}

func (c *waitingChat) row(sql string, args ...any) (out string) {
	c.t.Helper()
	if err := c.d.Owner.QueryRow(c.t.Context(), sql, args...).Scan(&out); err != nil {
		c.t.Fatalf("%s: %v", sql, err)
	}
	return out
}

func TestWaitingBotMessageRoutes(t *testing.T) {
	t.Parallel()
	c := newWaitingChat(t)
	refused := func(method, path, body string) botWaitingRefusal {
		t.Helper()
		rec := call(t, c.h, method, path, body, sameOriginFetch)
		var r botWaitingRefusal
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || rec.Code != http.StatusConflict || r.Message == "" || r.Current == nil {
			t.Fatalf("%s %s = %d %s, want a refusal with the message", method, path, rec.Code, rec.Body)
		}
		return r
	}
	rec := call(t, c.h, http.MethodPut, c.firstURL, `{"text":"Water the **mosses**","expectText":"Water the ferns"}`, sameOriginFetch)
	var m botStreamMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || rec.Code != http.StatusOK || !strings.Contains(m.HTML, "<strong>mosses</strong>") || m.ID != c.first.ID {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body)
	}
	if r := refused(http.MethodPut, c.firstURL, `{"text":"Other","expectText":"Water the ferns"}`); r.Reason != bot.WaitingChanged || r.Current.Body != "Water the **mosses**" {
		t.Errorf("an edit of old words: %+v", r)
	}
	if rec := call(t, c.h, http.MethodPost, c.firstURL+"/send-now", `{}`, sameOriginFetch); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), c.turn) {
		t.Fatalf("send now = %d %s", rec.Code, rec.Body)
	}
	for method, body := range map[string]string{http.MethodPut: `{"text":"Other","expectText":"Water the **mosses**"}`, http.MethodDelete: ``} {
		if r := refused(method, c.firstURL, body); r.Reason != bot.WaitingTaken || r.Current.TurnID != c.turn {
			t.Errorf("%s once the bot has it: %+v", method, r)
		}
	}
	c.row(`UPDATE bot_turns SET replied = true WHERE id = $1 RETURNING id::text`, c.turn)
	second := fmt.Sprintf("/api/bots/chief/messages/%d", c.second.ID)
	if r := refused(http.MethodPost, second+"/send-now", `{}`); r.Reason != bot.WaitingNotNow || !strings.Contains(r.Message, "finishing up") || r.Current.TurnID != c.second.TurnID {
		t.Errorf("send now to a reply that is done: %+v", r)
	}
	if rec := call(t, c.h, http.MethodDelete, second, ``, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	for _, path := range []string{second, "/api/bots/chief/messages/nothing"} {
		if rec := call(t, c.h, http.MethodDelete, path, ``, sameOriginFetch); rec.Code != http.StatusNotFound {
			t.Errorf("remove %s = %d %s", path, rec.Code, rec.Body)
		}
	}
}

func TestWaitingBotMessageRoutesAreTheOwners(t *testing.T) {
	t.Parallel()
	c := newWaitingChat(t)
	token := map[string]string{"Authorization": "Bearer " + otherAccountToken(t, c.h, "other")}
	hostKey := map[string]string{"Authorization": "Bearer " + keyOf(t, c.h, "host-1")}
	other := sessionFor(t, c.h.store, extraAccountFor(t, c.h, "someone-else"))
	theirs := map[string]string{"Sec-Fetch-Site": "same-origin", "Cookie": other.Name + "=" + other.Value}
	for _, at := range []struct{ method, path, body string }{
		{http.MethodPut, c.firstURL, `{"text":"Other","expectText":"Water the ferns"}`},
		{http.MethodDelete, c.firstURL, ``},
		{http.MethodPost, c.firstURL + "/send-now", `{}`},
	} {
		for name, who := range map[string]struct {
			h      http.Handler
			header map[string]string
			want   int
		}{
			"nobody":          {anon(c.h), sameOriginFetch, http.StatusUnauthorized},
			"another account": {anon(c.h), theirs, http.StatusNotFound},
			"an MCP token":    {anon(c.h), token, http.StatusUnauthorized},
			"a host":          {anon(c.h), hostKey, http.StatusUnauthorized},
			"another site":    {c.h, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://example.net"}, http.StatusForbidden},
		} {
			if rec := call(t, who.h, at.method, at.path, at.body, who.header); rec.Code != who.want {
				t.Errorf("%s: %s %s = %d %s, want %d", name, at.method, at.path, rec.Code, rec.Body, who.want)
			}
		}
	}
	if rec := call(t, c.h, http.MethodPost, c.firstURL+"/send-now", ``, map[string]string{"Sec-Fetch-Site": "same-origin", "Content-Type": "text/plain"}); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("a form of another kind = %d", rec.Code)
	}
	if got := c.row(`SELECT body FROM bot_messages WHERE id = $1 AND turn_id = $2::uuid`, c.first.ID, c.first.TurnID); got != "Water the ferns" {
		t.Errorf("it says %q now", got)
	}
}

// Every open page hears of an edit and a removal, and one that was away hears of them when it is back.
func TestBotStreamSaysWhatTheOwnerChanged(t *testing.T) {
	t.Parallel()
	c := newWaitingChat(t)
	srv := serve(t, c.h)
	_, r := openBotStream(t, srv, c.h.cookie, c.page, "")
	var log runStreamLog
	ready := func(f sseFrame) bool { return f.Event == "ready" }
	if st := decodeFrame[botStreamState](t, log.read(t, r, ready)); st.NotNow != "" {
		t.Errorf("notNow = %q for a reply that takes messages", st.NotNow)
	}
	if len(log.of("edited"))+len(log.of("removed")) != 0 {
		t.Error("a new page is told of changes")
	}
	if rec := call(t, c.h, http.MethodPut, c.firstURL, `{"text":"Water the mosses","expectText":"Water the ferns"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("edit = %d %s", rec.Code, rec.Body)
	}
	edited := decodeFrame[botStreamMessage](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "edited" }))
	if edited.ID != c.first.ID || edited.Body != "Water the mosses" || edited.Rev == "" {
		t.Errorf("edited = %+v", edited)
	}
	if rec := call(t, c.h, http.MethodDelete, fmt.Sprintf("/api/bots/chief/messages/%d", c.second.ID), ``, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	gone := decodeFrame[botStreamRemoved](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "removed" }))
	if gone.ID != c.second.ID || gone.ClientMessageID != "c-Order" {
		t.Errorf("removed = %+v", gone)
	}

	_, r = openBotStream(t, srv, c.h.cookie, fmt.Sprintf("%s?after_event_id=%d", c.page, c.second.ID), "")
	var back runStreamLog
	back.read(t, r, ready)
	if e, g := back.of("edited"), back.of("removed"); len(e) != 1 || len(g) != 1 || decodeFrame[botStreamRemoved](t, g[0]).ID != c.second.ID {
		t.Errorf("a page that is back hears %d edited, %d removed", len(e), len(g))
	}
	c.row(`UPDATE bot_turns SET runtime = 'container', idle_since = now() WHERE id = $1 RETURNING id::text`, c.turn)
	// a turn beside the main chat was told of the message that waits
	beside := c.row(`INSERT INTO bot_threads (account_id, bot_id, title) SELECT account_id, id, 'Beside' FROM bots WHERE id = $1 RETURNING id::text`, c.chief.ID)
	c.row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, agent_id, started_at, finished_at, main_seen_id)
		SELECT account_id, id, $2::uuid, 'message', 'succeeded', 'host-1', 'agent-x', now(), now(), $3 FROM bots WHERE id = $1 RETURNING ''`, c.chief.ID, beside, c.first.ID)
	if _, err := c.d.Owner.Exec(t.Context(), fleet.NotifySQL, fleet.BotTopic(c.chief.ID)); err != nil {
		t.Fatal(err)
	}
	if st := decodeFrame[botStreamState](t, back.read(t, r, func(f sseFrame) bool { return f.Event == "bot" })); !strings.Contains(st.NotNow, "at this moment") || st.HeardTo != c.first.ID {
		t.Errorf("notNow = %q, heardTo = %d, want %d", st.NotNow, st.HeardTo, c.first.ID)
	}
}

// A turn is marked as stopped by the owner only when they stopped it, for good, and not when it ended in
// any other way.
func TestBotStreamSaysWhichTurnsTheOwnerStopped(t *testing.T) {
	t.Parallel()
	c := newWaitingChat(t)
	srv := serve(t, c.h)
	stops := func() []botStreamStop {
		t.Helper()
		_, r := openBotStream(t, srv, c.h.cookie, c.page, "")
		var log runStreamLog
		log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
		return decodeFrame[botStreamStops](t, log.of("stops")[0]).Stops
	}
	if got := stops(); len(got) != 0 {
		t.Fatalf("stops at first = %+v", got)
	}
	cancel := func(turn string) {
		t.Helper()
		if rec := call(t, c.h, http.MethodPost, "/api/bots/chief/turns/"+turn+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
		}
	}
	cancel(c.turn)
	asked := c.row(`SELECT max(id)::text FROM bot_messages WHERE turn_id = $1`, c.turn)
	if got := stops(); len(got) != 1 || got[0].TurnID != c.turn || fmt.Sprint(got[0].MessageID) != asked || !got[0].Began || got[0].At == "" {
		t.Fatalf("stopped = %+v", got)
	}
	cancel(c.first.TurnID) // it still waited
	if got := stops(); len(got) != 2 || got[0].Began || got[0].MessageID != c.second.ID {
		t.Fatalf("stopped while it waited = %+v", got)
	}

	// it stays, however many turns come after it, and none of these is one
	insert := `INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, outcome, error, canceled_by, host, started_at, finished_at)
		SELECT account_id, id, $2::uuid, 'message', $3, $3, $4, $5, 'host-1', now(), $6::timestamptz FROM bots, generate_series(1, 6) WHERE id = $1 RETURNING ''`
	for _, x := range [][3]string{{"failed", "boom", ""}, {"canceled", "", "scheduler"}, {"canceled", "", "agent-token:x"}, {"canceled", "", "message:removed"}, {"canceled", "", ""}} {
		c.row(insert, c.chief.ID, c.chief.DefaultThreadID, x[0], x[1], x[2], time.Now())
	}
	archived := time.Now().Truncate(time.Microsecond)
	c.row(insert, c.chief.ID, c.chief.DefaultThreadID, "canceled", "", bot.Owner(c.h.acct.Username).Name, archived)
	c.row(`INSERT INTO bot_archives (account_id, bot_id, archived_at) SELECT account_id, id, $2 FROM bots WHERE id = $1 RETURNING ''`, c.chief.ID, archived)
	if got := stops(); len(got) != 2 {
		t.Fatalf("stops = %+v, want the owner's two", got)
	}
	// a routine's run that they stopped has no message: its mark goes by its time
	run := c.row(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, status, host, started_at) SELECT account_id, id, $2::uuid, 'heartbeat', 'running', 'host-1', now() FROM bots WHERE id = $1 RETURNING id::text`, c.chief.ID, c.chief.DefaultThreadID)
	cancel(run)
	if got := stops(); len(got) != 3 || got[0].TurnID != run || got[0].MessageID != 0 {
		t.Fatalf("a stopped run = %+v", got)
	}
}

// A reply's answers go with it, but for one that asks for an approval: that has its own buttons.
func TestBotStreamSendsAQuestionsChoices(t *testing.T) {
	t.Parallel()
	c := newWaitingChat(t)
	say := func(body string) string {
		return c.row(`INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body) SELECT account_id, id, $2::uuid, 'bot', 'bot', 'seed', $3 FROM bots WHERE id = $1 RETURNING id::text`,
			c.chief.ID, c.chief.DefaultThreadID, body)
	}
	const question = "When?\n\n1. Tonight\n2. Tomorrow"
	plain, post, request, closed := say(question), say(question), say(question), say(question)
	for _, p := range [][3]string{{post, "", "posted"}, {request, "proposal", "posted"}, {closed, "", "answered"}} {
		c.row(`INSERT INTO bot_owner_posts (account_id, bot_id, reason, status, title, message_id, posted_at, request_kind, request_id)
			SELECT account_id, id, CASE WHEN $4 = '' THEN 'asked' ELSE 'decision' END, $3, 'When?', $2::bigint, now(), $4, CASE WHEN $4 = '' THEN NULL ELSE gen_random_uuid() END FROM bots WHERE id = $1 RETURNING ''`, c.chief.ID, p[0], p[2], p[1])
	}
	goal := c.row(`INSERT INTO bot_goals (account_id, bot_id, thread_id, title, objective, status, created_by) SELECT account_id, id, $2::uuid, 'Paint', 'Paint', 'needs_input', 'owner' FROM bots WHERE id = $1 RETURNING id::text`, c.chief.ID, c.chief.DefaultThreadID)
	c.row(`WITH t AS (INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, goal_id, goal_round, status, host, started_at, finished_at)
			SELECT account_id, bot_id, thread_id, 'goal', id, 1, 'succeeded', 'host-1', now(), now() FROM bot_goals WHERE id = $1 RETURNING id)
		UPDATE bot_messages SET turn_id = (SELECT id FROM t) WHERE id = $2::bigint RETURNING ''`, goal, plain)
	_, r := openBotStream(t, serve(t, c.h), c.h.cookie, c.page, "")
	var log runStreamLog
	log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	got := map[string]int{}
	for _, f := range log.of("message") {
		if m := decodeFrame[botStreamMessage](t, f); m.Role == "bot" {
			got[fmt.Sprint(m.ID)] = len(m.Choices)
			if want := map[bool]string{true: goal}[fmt.Sprint(m.ID) == plain]; m.GoalID != want {
				t.Errorf("message %d is of goal %q, want %q", m.ID, m.GoalID, want)
			}
		}
	}
	for id, want := range map[string]int{plain: 2, post: 2, request: 0, closed: 0} {
		if got[id] != want {
			t.Errorf("message %s has %d choices, want %d (%v)", id, got[id], want, got)
		}
	}
}

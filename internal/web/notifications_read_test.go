package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// phoneStream is an account with a bot, as the phone app and the web client see it.
type phoneStream struct {
	t       *testing.T
	d       dbtest.DB
	srv     *httptest.Server
	cookie  *http.Cookie
	account int64
}

func newPhoneStream(t *testing.T) *phoneStream {
	t.Helper()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "test")
	ensureChanges(h)
	p := &phoneStream{t: t, d: d, srv: httptest.NewServer(h)}
	t.Cleanup(p.srv.Close)
	resp := p.post("/api/accounts", `{"username":"alice","password":"correct-horse-battery-staple"}`)
	for _, ck := range resp.Cookies() {
		if ck.Name == sessionCookie {
			p.cookie = ck
		}
	}
	if p.cookie == nil {
		t.Fatal("signup: no session cookie")
	}
	p.scan(&p.account, `SELECT id FROM accounts WHERE username = 'alice'`)
	return p
}

func (p *phoneStream) post(path, body string) *http.Response {
	p.t.Helper()
	req, err := http.NewRequest("POST", p.srv.URL+path, strings.NewReader(body))
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if p.cookie != nil {
		req.AddCookie(p.cookie)
	}
	resp, err := p.srv.Client().Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		p.t.Fatal(err)
	}
	if resp.StatusCode >= 300 {
		p.t.Fatalf("POST %s: status %d", path, resp.StatusCode)
	}
	return resp
}

func (p *phoneStream) scan(dst any, sql string, args ...any) {
	p.t.Helper()
	if err := p.d.Owner.QueryRow(p.t.Context(), sql, args...).Scan(dst); err != nil {
		p.t.Fatal(err)
	}
}

func (p *phoneStream) id(sql string, args ...any) (id string) {
	p.t.Helper()
	p.scan(&id, sql, args...)
	return id
}

func (p *phoneStream) exec(sql string, args ...any) {
	p.t.Helper()
	if _, err := p.d.Owner.Exec(p.t.Context(), sql, args...); err != nil {
		p.t.Fatal(err)
	}
}

// bot makes one whose chats all count as the owner's, not only its main chat (ownerMain).
func (p *phoneStream) bot(slug string) string {
	p.t.Helper()
	p.post("/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"sonnet","ownerMain":false}`)
	return p.id(`SELECT id::text FROM bots WHERE slug = $1`, slug)
}

func (p *phoneStream) mainThread(bot string) string {
	p.t.Helper()
	return p.id(`SELECT id::text FROM bot_threads WHERE bot_id = $1::uuid AND is_default`, bot)
}

func (p *phoneStream) newThread(bot string) string {
	p.t.Helper()
	return p.id(`INSERT INTO bot_threads (account_id, bot_id, title, created_by) VALUES ($1, $2::uuid, 'Other', 'alice') RETURNING id::text`, p.account, bot)
}

// says posts a message of role in thread, of turn when it is not empty, and returns its id.
func (p *phoneStream) says(bot, thread, role, turn string) (id int64) {
	p.t.Helper()
	p.scan(&id, `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, turn_id, created_at)
		VALUES ($1, $2::uuid, $3::uuid, $4, CASE $4 WHEN 'user' THEN 'owner' ELSE 'bot' END, 'x', 'words', nullif($5, '')::uuid, now()) RETURNING id`,
		p.account, bot, thread, role, turn)
	return id
}

func (p *phoneStream) running(bot, thread string) string {
	p.t.Helper()
	return p.id(`INSERT INTO bot_turns (account_id, bot_id, thread_id, lane_id, kind, status, created_by, created_at, started_at, host, asked_owner)
		VALUES ($1, $2::uuid, $3::uuid, $3::uuid, 'message', 'running', 'owner', now(), now(), 'host-1', true) RETURNING id::text`, p.account, bot, thread)
}

func (p *phoneStream) urgent(bot string, ev webpush.NotificationEvent) int64 {
	p.t.Helper()
	ev.Kind, ev.ConversationID, ev.ConversationTitle = "bot_alert", "bot-"+bot, "Bot"
	ev.Title, ev.Body, ev.URL, ev.Urgency = "Check the furnace", "b", "/bots/x", "urgent"
	return p.event(ev)
}

func (p *phoneStream) event(ev webpush.NotificationEvent) int64 {
	p.t.Helper()
	p.scan(&ev.CreatedAt, `SELECT clock_timestamp()`)
	id, err := webpush.RecordEvent(p.t.Context(), p.d.Owner, p.account, ev)
	if err != nil {
		p.t.Fatal(err)
	}
	return id
}

// read is the web client showing a chat whose newest message is upTo.
func (p *phoneStream) read(bot string, upTo int64) {
	p.t.Helper()
	p.post("/api/bots/"+bot+"/read", fmt.Sprintf(`{"lastReadMessageId":%d}`, upTo))
}

func (p *phoneStream) open(query string) *bufio.Reader {
	p.t.Helper()
	ctx, cancel := context.WithCancel(p.t.Context())
	req, err := http.NewRequestWithContext(ctx, "GET", p.srv.URL+"/api/notifications/stream?clientId=phone"+query, nil)
	if err != nil {
		p.t.Fatal(err)
	}
	req.AddCookie(p.cookie)
	resp, err := p.srv.Client().Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { cancel(); _ = resp.Body.Close() })
	br := bufio.NewReader(resp.Body)
	if ev := readSSEEvent(p.t, br, 5*time.Second); ev.Event != "connected" {
		p.t.Fatalf("first event = %q, want connected", ev.Event)
	}
	return br
}

// wantRead is the next thing the phone hears: that exactly these notices were read.
func (p *phoneStream) wantRead(br *bufio.Reader, bot string, ids ...int64) {
	p.t.Helper()
	for {
		f := readSSEEvent(p.t, br, 5*time.Second)
		if f.Event == "notification" {
			continue
		}
		var got struct {
			ConversationID string  `json:"conversationId"`
			EventIDs       []int64 `json:"eventIds"`
		}
		if err := json.Unmarshal([]byte(f.Data), &got); err != nil {
			p.t.Fatal(err)
		}
		if f.Event != "conversation_read" || got.ConversationID != "bot-"+bot || !slices.Equal(got.EventIDs, ids) {
			p.t.Fatalf("the phone hears %s %s, want conversation_read of %v", f.Event, f.Data, ids)
		}
		return
	}
}

// replayed is the ids of the notices a phone gets back after updating from version 3.
func (p *phoneStream) replayed() []int64 {
	p.t.Helper()
	br, out := p.open("&replayUnread=true"), []int64{}
	for {
		switch f := readSSEEvent(p.t, br, 5*time.Second); f.Event {
		case "unread_replay":
			var ev webpush.NotificationEvent
			if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
				p.t.Fatal(err)
			}
			out = append(out, ev.ID)
		case "unread_replay_done":
			return out
		}
	}
}

func (p *phoneStream) wantReplayed(when string, ids ...int64) {
	p.t.Helper()
	if got := p.replayed(); !slices.Equal(got, ids) {
		p.t.Errorf("%s: replayed %v, want %v", when, got, ids)
	}
}

// Reading one chat of a bot leaves its notice in another chat unread: only reading the notice's own
// message clears it, live and in the replay.
func TestAnUrgentNoticeIsReadOnlyWithItsOwnMessage(t *testing.T) {
	t.Parallel()
	p := newPhoneStream(t)
	bot := p.bot("beta")
	first := p.says(bot, p.mainThread(bot), "bot", "")
	other := p.newThread(bot)
	turn := p.running(bot, other)
	notice := p.urgent(bot, webpush.NotificationEvent{TurnID: turn})
	second := p.says(bot, other, "bot", turn)
	p.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1::uuid`, turn)
	third := p.says(bot, p.newThread(bot), "bot", "")

	br := p.open("")
	p.read(bot, first)
	p.wantReplayed("with only the main chat read", notice)
	p.read(bot, second)
	p.wantRead(br, bot, notice) // and nothing before it
	p.wantReplayed("with the notice's message read, though not all of the bot's")
	if second >= third {
		t.Fatal("the bot has nothing unread")
	}
}

// A chat opened between a notice and the message its turn then posts has not shown that message.
func TestAChatOpenedBeforeTheNoticesMessageDoesNotReadIt(t *testing.T) {
	t.Parallel()
	for _, linked := range []bool{true, false} {
		t.Run(fmt.Sprintf("linked=%v", linked), func(t *testing.T) {
			t.Parallel()
			p := newPhoneStream(t)
			bot := p.bot("beta")
			thread := p.mainThread(bot)
			turn := p.running(bot, thread)
			asked := p.says(bot, thread, "user", turn)
			ev := webpush.NotificationEvent{}
			if linked {
				ev.TurnID = turn
			}
			notice := p.urgent(bot, ev)
			br := p.open("")
			p.read(bot, asked)
			p.wantReplayed("with the chat opened mid-turn", notice)

			reply := p.says(bot, thread, "bot", turn)
			p.exec(`UPDATE bot_turns SET status = 'succeeded', finished_at = now() WHERE id = $1::uuid`, turn)
			p.wantReplayed("with the message posted and unread", notice)
			p.read(bot, reply)
			p.wantRead(br, bot, notice)
			p.wantReplayed("with the message read")
		})
	}
}

// A notice linked to its message is read with it; one with no message of its own (a routine that could
// not start) is read once the bot has nothing unread.
func TestANoticeWithNoMessageIsReadWhenTheBotHasNothingUnread(t *testing.T) {
	t.Parallel()
	p := newPhoneStream(t)
	bot := p.bot("beta")
	thread := p.mainThread(bot)
	msg := p.says(bot, thread, "bot", "")
	linked := p.urgent(bot, webpush.NotificationEvent{MessageID: msg})
	alone := p.urgent(bot, webpush.NotificationEvent{})
	last := p.says(bot, thread, "bot", "")
	br := p.open("")
	p.read(bot, msg)
	p.wantRead(br, bot, linked)
	p.read(bot, last)
	p.wantRead(br, bot, alone)
	p.wantReplayed("with everything read")
	// A phone that was offline hears of both when it connects.
	p.wantRead(p.open(""), bot, linked, alone)
}

// The replay after an update from version 3 leaves out the oldest notices, never the newest.
func TestTheReplayKeepsTheNewestNotices(t *testing.T) {
	t.Parallel()
	p := newPhoneStream(t)
	var ids []int64
	for i := range unreadReplayLimit + 2 {
		ids = append(ids, p.urgent(p.bot(fmt.Sprintf("n%d", i)), webpush.NotificationEvent{}))
	}
	p.wantReplayed("over the limit", ids[2:]...)
}

// The replay is the unread bot notices only: a run's notices have no read state, so failed runs and
// asks would come back after every app update, whether they were looked at or not.
func TestTheReplayHasNoRunNotices(t *testing.T) {
	t.Parallel()
	p := newPhoneStream(t)
	wf := p.id(`INSERT INTO workflows (account_id, name, description, version, created_at, updated_at) VALUES ($1, 'Task', '', 1, now(), now()) RETURNING id::text`, p.account)
	p.exec(`INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) VALUES ($1, $2::uuid, 1, '{"steps":[{"title":"Do it"}]}', now())`, p.account, wf)
	tell := func(kind, status, title string) {
		run := p.id(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
			VALUES ($1, $2::uuid, 1, 'host-1', 'T', 'x', 0, $3, now(), now()) RETURNING id::text`, p.account, wf, status)
		p.event(webpush.NotificationEvent{Kind: kind, ConversationID: "workflow-" + run, ConversationTitle: "T", Title: title, Body: "b",
			URL: "/workflow-runs/" + run, Actions: []webpush.Action{{Action: "retry", Title: "Retry", URL: "/api/workflow-runs/" + run + "/retry"}}})
	}
	waiting := p.urgent(p.bot("beta"), webpush.NotificationEvent{})
	tell("workflow_failed", "failed", "Workflow run failed")
	tell("workflow_failed", "failed", "Nothing ran")
	tell("workflow_ask", "waiting", "Needs you")
	tell("workflow_ask", "parked_signoff", "Sign-off")
	p.wantReplayed("with runs that failed or wait", waiting)
}

// When more wait than a phone can show, the ordinary ones go first: an old emergency or urgent notice
// is never pushed out by newer ordinary notices, by failed runs or by notices that were read.
func TestTheReplayKeepsOldUrgentNoticesOverNewerOrdinaryOnes(t *testing.T) {
	t.Parallel()
	p := newPhoneStream(t)
	tell := func(bot, urgency, level string) int64 {
		return p.event(webpush.NotificationEvent{Kind: "bot_alert", ConversationID: "bot-" + bot, ConversationTitle: "Bot",
			Title: "Bot", Body: "b", URL: "/bots/x", Urgency: urgency, AlertLevel: level})
	}
	emergency := tell(p.bot("status"), "urgent", "emergency")
	urgent := tell(p.bot("deploy"), "urgent", "")
	p.exec(`UPDATE notification_events SET created_at = now() - interval '6 days' WHERE id = ANY ($1)`, []int64{emergency, urgent})

	var ordinary []int64
	for i := range unreadReplayLimit + 5 {
		ordinary = append(ordinary, tell(p.bot(fmt.Sprintf("n%d", i)), "normal", ""))
	}
	seen := p.bot("seen")
	msg := p.says(seen, p.mainThread(seen), "bot", "")
	p.event(webpush.NotificationEvent{Kind: "bot_alert", ConversationID: "bot-" + seen, ConversationTitle: "Bot",
		Title: "Bot", Body: "b", URL: "/bots/x", Urgency: "urgent", MessageID: msg})
	p.read(seen, msg)
	wf := p.id(`INSERT INTO workflows (account_id, name, description, version, created_at, updated_at) VALUES ($1, 'Task', '', 1, now(), now()) RETURNING id::text`, p.account)
	p.exec(`INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at) VALUES ($1, $2::uuid, 1, '{"steps":[{"title":"Do it"}]}', now())`, p.account, wf)
	for range 18 {
		run := p.id(`INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
			VALUES ($1, $2::uuid, 1, 'host-1', 'T', 'x', 0, 'failed', now(), now()) RETURNING id::text`, p.account, wf)
		p.event(webpush.NotificationEvent{Kind: "workflow_failed", ConversationID: "workflow-" + run, ConversationTitle: "T",
			Title: "Workflow run failed", Body: "b", URL: "/workflow-runs/" + run})
	}

	want := append([]int64{emergency, urgent}, ordinary[len(ordinary)-(unreadReplayLimit-2):]...)
	p.wantReplayed("with more than the limit waiting", want...)
}

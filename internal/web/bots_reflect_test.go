package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// The owner, or a token with input or bot_edit, has a bot reflect; what is under way is answered with, and
// the turn's host cannot bring anything out of it.
func TestBotReflectAPI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	acct := ts.acct.ID
	key := keyOf(t, h, "host-1")
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"helper","name":"Helper","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"reflectEnabled":true,"reflectEveryHours":24`) {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/helper/reflect", `{}`, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/helper/reflect", `{}`, tokenJSON(botToken(t, h, acct, "create"))); rec.Code != http.StatusForbidden {
		t.Errorf("a create token = %d %s", rec.Code, rec.Body)
	}
	var first, again botReflectResponse
	rec = call(t, anon(h), http.MethodPost, "/api/bots/helper/reflect", `{}`, tokenJSON(botToken(t, h, acct, "input")))
	if rec.Code != http.StatusCreated {
		t.Fatalf("an input token = %d %s", rec.Code, rec.Body)
	}
	decodeBotBody(t, rec.Body.Bytes(), &first)
	rec = call(t, h, http.MethodPost, "/api/bots/helper/reflect", `{}`, sameOriginFetch)
	decodeBotBody(t, rec.Body.Bytes(), &again)
	if rec.Code != http.StatusOK || !first.Queued || again.Queued || again.TurnID != first.TurnID {
		t.Errorf("asked again = %d %s, want 200 with turn %s", rec.Code, rec.Body, first.TurnID)
	}
	if _, err := ts.srv.bots.StartTurn(t.Context(), acct, first.TurnID, "host-1", "agent-1"); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"/reply":              `{"text":"Look what I did"}`,
		"/notify":             `{"title":"Done","body":"","urgency":"urgent"}`,
		"/routines":           `{"op":"create","name":"Digest","instructions":"Sum up","every":"1h"}`,
		"/goals":              `{"op":"create","objective":"Plan it"}`,
		"/agent-session":      `{"op":"request","scope":"all","actions":["launch"]}`,
		"/workflows/any/runs": `{"input":"Fix the docs"}`,
	} {
		if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+first.TurnID+path, body, withTurnKey(ts, keyed(hostJSON(key), "k"), first.TurnID)); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "a reflection only tidies") {
			t.Errorf("%s from a reflection = %d %s, want 403", path, rec.Code, rec.Body)
		}
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+first.TurnID+"/files", `{"op":"write","path":"USER.md","content":"Metric units."}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Errorf("a file from a reflection = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+first.TurnID+"/done", `{"summary":"Noted the units."}`, hostJSON(key)); rec.Code != http.StatusOK {
		t.Errorf("done = %d %s", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT concat_ws('|', last_reflect_status, last_reflect_summary, last_reflected_at IS NOT NULL, unread_count) FROM bot_status`))
	if code != http.StatusOK || res.Rows[0][0] != "succeeded|Noted the units.|t|0" {
		t.Errorf("bot_status = %d %+v", code, res.Rows)
	}
	for body, want := range map[string]int{`{"reflectEnabled":false,"reflectEveryHours":48}`: 200, `{"reflectEveryHours":0}`: 400, `{"reflectEveryHours":169}`: 400} {
		if rec := call(t, h, http.MethodPut, "/api/bots/helper", body, sameOriginFetch); rec.Code != want {
			t.Errorf("PUT %s = %d %s, want %d", body, rec.Code, rec.Body, want)
		}
	}
	if b, err := ts.srv.bots.Get(t.Context(), acct, "helper"); err != nil || b.ReflectEnabled || b.ReflectEveryHours != 48 {
		t.Errorf("after the settings = %+v, %v", b, err)
	}
}

// A reflection at work, or one that cannot start, shows in no chat and does not make the bot look busy.
func TestBotChatShowsNoReflection(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	chief := seedBotPages(t, h)
	srv := serve(t, h)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE bot_id = $1 AND status IN ('queued', 'starting', 'running')`, chief.ID)
	see := func(when string, wantStarts int) {
		t.Helper()
		_, r := openBotStream(t, srv, h.cookie, "/api/bots/chief/stream", "")
		var log runStreamLog
		st := decodeFrame[botStreamState](t, log.read(t, r, func(f sseFrame) bool { return f.Event == "ready" }))
		if st.ActiveTurnID != "" || st.QueuedTurns != 0 || st.Label != "Idle" || len(st.WorkingThreads) != 0 {
			t.Errorf("%s: the chat = %+v, want idle", when, st)
		}
		for _, f := range log.frames {
			if f.Event == "turns" && slices.ContainsFunc(decodeFrame[botStreamTurns](t, f).Turns, func(x botStreamTurn) bool { return x.Kind == bot.KindReflect }) {
				t.Errorf("%s: the chat has the reflection among its turns", when)
			}
			if f.Event == "starts" && len(decodeFrame[botStreamStarts](t, f).Starts) != wantStarts {
				t.Errorf("%s: the chat says the reflection cannot start", when)
			}
		}
		if c := bootOf(t, h, "/bots").Roster.Bots[0]; c.Slug != "chief" || c.Label != "Idle" {
			t.Errorf("%s: the roster has %s %s, want chief Idle", when, c.Slug, c.Label)
		}
	}
	exec(`DELETE FROM bot_turns WHERE start_failures > 0`)
	exec(`INSERT INTO bot_turns (account_id, bot_id, thread_id, kind, start_failures, error) VALUES ($1, $2, $3, 'reflect', 2, 'could not start: x')`, h.acct.ID, chief.ID, chief.DefaultThreadID)
	see("while it waits", 0)
	exec(`UPDATE bot_turns SET status = 'running', host = 'host-1', agent_id = 'agent-reflect', started_at = now() WHERE kind = 'reflect'`)
	see("while it runs", 0)
}

// Proposals carry the reflection settings, and one filed before them changes neither.
func TestBotProposalSetsReflection(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	propose := func(body string) string {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", body, hostJSON(key))
		if rec.Code != http.StatusCreated {
			t.Fatalf("propose %s = %d %s", body, rec.Code, rec.Body)
		}
		var p struct {
			ID string `json:"id"`
		}
		decodeBotBody(t, rec.Body.Bytes(), &p)
		return p.ID
	}
	approve := func(id string) {
		t.Helper()
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("approve = %d %s", rec.Code, rec.Body)
		}
	}
	want := func(when string, on bool, every int) {
		t.Helper()
		if b, err := ts.srv.bots.Get(t.Context(), ts.acct.ID, "scout"); err != nil || b.ReflectEnabled != on || b.ReflectEveryHours != every {
			t.Errorf("%s: %v every %d (%v), want %v every %d", when, b.ReflectEnabled, b.ReflectEveryHours, err, on, every)
		}
	}
	approve(propose(`{"operation":"bot_create","summary":"Create scout","bot":{"slug":"scout","name":"Scout","provider":"claude","model":"m","reflectEveryHours":12}}`))
	want("made by a proposal", true, 12)
	id := propose(`{"operation":"bot_update","botSlug":"scout","summary":"Less often","bot":{"reflectEnabled":false,"reflectEveryHours":72}}`)
	if page := get(t, h, "/workflow-proposals/"+id, nil).Body.String(); !strings.Contains(page, "Reflects by itself") || !strings.Contains(page, "at most every 72 hours") {
		t.Error("the review page does not say what changes about reflection")
	}
	approve(id)
	want("changed by a proposal", false, 72)
	id = propose(`{"operation":"bot_update","botSlug":"scout","summary":"Rename","bot":{"name":"Scout 2"}}`)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_proposals SET before_state = before_state - '{reflectEnabled,reflectEveryHours}'::text[],
		proposed_state = proposed_state - '{reflectEnabled,reflectEveryHours}'::text[] WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	approve(id)
	want("after a proposal from before the settings", false, 72)
}

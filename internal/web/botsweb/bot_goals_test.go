package botsweb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
)

func TestBotGoalsAPIAndTurnRoutesAndRLS(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	key1 := keyOf(t, h, "host-1")
	key2 := keyOf(t, h, "host-2")

	// Create primary bot and specialist bot.
	rec := call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"chief","name":"Chief","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","primary":true}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create chief = %d %s", rec.Code, rec.Body)
	}
	var chief bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &chief)

	rec = call(t, h, http.MethodPost, "/api/bots",
		`{"slug":"ops","name":"Ops","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create ops = %d %s", rec.Code, rec.Body)
	}

	// 1. Account-scoped goal writes: POST create, PATCH, pause, resume, cancel.
	// Reads go through /api/sql (no GET /api/bots/{id}/goals endpoints).
	rec = call(t, h, http.MethodPost, "/api/bots/chief/goals",
		`{"title":"Audit docs","objective":"Review all docs","criteria":"Zero broken links","maxRounds":8}`,
		sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create goal = %d %s", rec.Code, rec.Body)
	}
	var g bot.Goal
	decodeBotBody(t, rec.Body.Bytes(), &g)
	if g.Status != bot.GoalActive || g.MaxRounds != 8 {
		t.Fatalf("goal = %+v", g)
	}

	// Verify /api/sql reads bot_goals and bot_goal_events for the owner.
	sqlRead := func(handler http.Handler, query string, cookies ...*http.Cookie) [][]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"query": query})
		rec := call(t, handler, http.MethodPost, "/api/sql", string(payload), sameOriginFetch, cookies...)
		if rec.Code != http.StatusOK {
			t.Fatalf("/api/sql (%s) = %d %s", query, rec.Code, rec.Body)
		}
		var out struct {
			Rows [][]any `json:"rows"`
		}
		decodeBotBody(t, rec.Body.Bytes(), &out)
		return out.Rows
	}
	rows := sqlRead(h, `SELECT id::text, title, status, max_rounds FROM bot_goals WHERE bot_id = '`+chief.ID+`'::uuid`)
	if len(rows) != 1 || rows[0][0] != g.ID || rows[0][1] != "Audit docs" {
		t.Fatalf("sql bot_goals rows = %+v", rows)
	}
	evRows := sqlRead(h, `SELECT kind FROM bot_goal_events WHERE goal_id = '`+g.ID+`'::uuid`)
	if len(evRows) == 0 {
		t.Fatalf("expected bot_goal_events rows via /api/sql, got 0")
	}

	// Removed GET read endpoints are not registered (405 Method Not Allowed on POST/PATCH paths).
	if rec := call(t, h, http.MethodGet, "/api/bots/chief/goals", "", nil); rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/bots/chief/goals = %d, want 404 or 405", rec.Code)
	}
	if rec := call(t, h, http.MethodGet, "/api/bots/chief/goals/"+g.ID, "", nil); rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/bots/chief/goals/{id} = %d, want 404 or 405", rec.Code)
	}

	rec = call(t, h, http.MethodPatch, "/api/bots/chief/goals/"+g.ID, `{"maxRounds":10}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"maxRounds":10`) {
		t.Fatalf("patch goal = %d %s", rec.Code, rec.Body)
	}

	rec = call(t, h, http.MethodPost, "/api/bots/chief/goals/"+g.ID+"/pause", `{"reason":"checking"}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"paused"`) {
		t.Fatalf("pause goal = %d %s", rec.Code, rec.Body)
	}

	rec = call(t, h, http.MethodPost, "/api/bots/chief/goals/"+g.ID+"/resume", `{}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"active"`) {
		t.Fatalf("resume goal = %d %s", rec.Code, rec.Body)
	}

	// 2. Cross-account RLS isolation: another account sees 0 rows via /api/sql and gets 404 on writes.
	other := extraAccountFor(t, h, "other")
	otherCookie := sessionFor(t, ts.Store, other)
	if got := sqlRead(anon(h), `SELECT id::text FROM bot_goals`, otherCookie); len(got) != 0 {
		t.Fatalf("cross-account /api/sql bot_goals leaked %d rows", len(got))
	}
	if got := sqlRead(anon(h), `SELECT id FROM bot_goal_events`, otherCookie); len(got) != 0 {
		t.Fatalf("cross-account /api/sql bot_goal_events leaked %d rows", len(got))
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/bots/" + chief.ID + "/goals", `{"objective":"hijack"}`},
		{http.MethodPatch, "/api/bots/" + chief.ID + "/goals/" + g.ID, `{"maxRounds":99}`},
		{http.MethodPost, "/api/bots/" + chief.ID + "/goals/" + g.ID + "/pause", `{}`},
		{http.MethodPost, "/api/bots/" + chief.ID + "/goals/" + g.ID + "/cancel", `{}`},
	} {
		rec := call(t, anon(h), tc.method, tc.path, tc.body, sameOriginFetch, otherCookie)
		if rec.Code != http.StatusNotFound {
			t.Errorf("cross-account %s %s = %d, want 404", tc.method, tc.path, rec.Code)
		}
	}

	// 3. Turn-scoped routes: POST /api/bot-turns/{id}/goals (list, show, checkpoint) and delegate asGoal=true.
	bs := &bot.Store{DB: ts.DB.Owner}
	turn, err := bs.NextTurn(t.Context(), ts.Account.ID, chief.ID)
	if err != nil {
		m, merr := bs.PostMessage(t.Context(), ts.Account.ID, bot.Owner("ann"), chief.ID, "", "checking in")
		if merr != nil {
			t.Fatal(merr)
		}
		turn, err = bs.GetTurn(t.Context(), ts.Account.ID, m.TurnID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bs.StartTurn(t.Context(), ts.Account.ID, turn.ID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}

	// Wrong host is rejected (404).
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn.ID+"/goals", `{"op":"list"}`, hostJSON(key2)); rec.Code != http.StatusNotFound {
		t.Fatalf("wrong host POST goals = %d", rec.Code)
	}
	// Removed GET /api/bot-turns/{id}/goals is not registered.
	if rec := call(t, anon(h), http.MethodGet, "/api/bot-turns/"+turn.ID+"/goals", "", hostJSON(key1)); rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/bot-turns/{id}/goals = %d, want 404 or 405", rec.Code)
	}
	// Right host lists, shows, and checkpoints via POST.
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn.ID+"/goals", `{"op":"list","status":"open"}`, hostJSON(key1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), g.ID) {
		t.Fatalf("turn POST goals list = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn.ID+"/goals", `{"op":"show","id":"`+g.ID[:8]+`"}`, hostJSON(key1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"events"`) {
		t.Fatalf("turn POST goals show = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn.ID+"/goals",
		`{"op":"checkpoint","id":"`+g.ID+`","decision":"continue","progress":"Checked first half"}`,
		hostJSON(key1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Checked first half") {
		t.Fatalf("turn checkpoint = %d %s", rec.Code, rec.Body)
	}
	// A pause names what the goal waits for; what is not there is refused, and the goal goes on.
	post := func(body string) *httptest.ResponseRecorder {
		return call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn.ID+"/goals", body, hostJSON(key1))
	}
	for waitsFor, want := range map[string]int{"run:0badcafe": http.StatusConflict, "Chief": http.StatusBadRequest, "time:2020-01-02T03:04:05Z": http.StatusConflict} {
		if rec := post(`{"op":"pause","id":"` + g.ID + `","waitsFor":"` + waitsFor + `"}`); rec.Code != want || !strings.Contains(rec.Body.String(), "The goal is not paused") {
			t.Errorf("pause for %s = %d %s, want %d", waitsFor, rec.Code, rec.Body, want)
		}
	}
	rec = post(`{"op":"pause","id":"` + g.ID + `","waitsFor":"time:` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"paused"`) || strings.Contains(rec.Body.String(), "giverWoken") {
		t.Errorf("pause for a time = %d %s", rec.Code, rec.Body)
	}
	if rec := post(`{"op":"resume","id":"` + g.ID + `"}`); rec.Code != http.StatusOK {
		t.Errorf("resume = %d %s", rec.Code, rec.Body)
	}
	// as a client that knows no waitsFor sends it
	if rec := post(`{"op":"pause","id":"` + g.ID + `","reason":"Waiting"}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"pauseReason":"Waiting"`) {
		t.Errorf("pause = %d %s", rec.Code, rec.Body)
	}
	// Delegate asGoal=true creates a tracked goal on ops.
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn.ID+"/delegate",
		`{"to":"ops","text":"Audit host metrics","asGoal":true,"title":"Metrics audit","criteria":"Zero warnings"}`,
		hostJSON(key1))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"Metrics audit"`) {
		t.Fatalf("delegate asGoal = %d %s", rec.Code, rec.Body)
	}

	// Cancel goal via account API.
	rec = call(t, h, http.MethodPost, "/api/bots/chief/goals/"+g.ID+"/cancel", `{"reason":"done testing"}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"canceled"`) {
		t.Fatalf("cancel goal = %d %s", rec.Code, rec.Body)
	}
}

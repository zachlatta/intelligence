package web

import (
	"net/http"
	"strings"
	"testing"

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

	// 1. Account-scoped goal CRUD: POST, GET list, GET detail, PATCH, pause, resume, cancel.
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

	rec = call(t, h, http.MethodGet, "/api/bots/chief/goals?status=open", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list goals = %d %s", rec.Code, rec.Body)
	}
	var list botGoalListResponse
	decodeBotBody(t, rec.Body.Bytes(), &list)
	if len(list.Goals) != 1 || list.Goals[0].ID != g.ID {
		t.Fatalf("list = %+v", list.Goals)
	}

	rec = call(t, h, http.MethodGet, "/api/bots/chief/goals/"+g.ID[:8], "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get goal = %d %s", rec.Code, rec.Body)
	}
	var detail botGoalDetailResponse
	decodeBotBody(t, rec.Body.Bytes(), &detail)
	if detail.Goal.ID != g.ID || len(detail.Events) == 0 {
		t.Fatalf("detail = %+v", detail)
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

	// 2. Cross-account RLS isolation: another account cannot read or mutate ann's bot goals.
	other := extraAccountFor(t, h, "other")
	otherCookie := sessionFor(t, ts.store, other)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/bots/" + chief.ID + "/goals", ""},
		{http.MethodGet, "/api/bots/" + chief.ID + "/goals/" + g.ID, ""},
		{http.MethodPost, "/api/bots/" + chief.ID + "/goals", `{"objective":"hijack"}`},
		{http.MethodPost, "/api/bots/" + chief.ID + "/goals/" + g.ID + "/pause", `{}`},
		{http.MethodPost, "/api/bots/" + chief.ID + "/goals/" + g.ID + "/cancel", `{}`},
	} {
		rec := call(t, anon(h), tc.method, tc.path, tc.body, sameOriginFetch, otherCookie)
		if rec.Code != http.StatusNotFound {
			t.Errorf("cross-account %s %s = %d, want 404", tc.method, tc.path, rec.Code)
		}
	}

	// 3. Turn-scoped routes: GET/POST /api/bot-turns/{id}/goals and delegate asGoal=true.
	bs := &bot.Store{DB: ts.d.Owner}
	turn, err := bs.NextTurn(t.Context(), ts.acct.ID, chief.ID)
	if err != nil {
		// Re-queue a turn via message if round 1 was canceled on pause.
		m, merr := bs.PostMessage(t.Context(), ts.acct.ID, bot.Owner("ann"), chief.ID, "", "checking in")
		if merr != nil {
			t.Fatal(merr)
		}
		turn, err = bs.GetTurn(t.Context(), ts.acct.ID, m.TurnID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := bs.StartTurn(t.Context(), ts.acct.ID, turn.ID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}

	// Wrong host is rejected (404).
	if rec := call(t, anon(h), http.MethodGet, "/api/bot-turns/"+turn.ID+"/goals", "", hostJSON(key2)); rec.Code != http.StatusNotFound {
		t.Fatalf("wrong host GET goals = %d", rec.Code)
	}
	// Right host lists goals and checkpoints.
	rec = call(t, anon(h), http.MethodGet, "/api/bot-turns/"+turn.ID+"/goals?status=open", "", hostJSON(key1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), g.ID) {
		t.Fatalf("turn GET goals = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn.ID+"/goals",
		`{"op":"checkpoint","id":"`+g.ID+`","decision":"continue","progress":"Checked first half"}`,
		hostJSON(key1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Checked first half") {
		t.Fatalf("turn checkpoint = %d %s", rec.Code, rec.Body)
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

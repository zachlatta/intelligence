package botsweb

import (
	"net/http"
	"strings"
	"testing"
)

// The owner, or a token with bot_edit, sets how long a bot's turns may run; only the owner gives one turn
// a limit of its own. Both are readable with SQL.
func TestBotTurnLimitAPI(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	acct := ts.Account.ID
	keyOf(t, h, "host-1")
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"example-bot","name":"Example","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m","turnLimitMinutes":30}`, sameOriginFetch)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"turnLimitMinutes":30`) {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/example-bot", `{"turnLimitMinutes":45}`, tokenJSON(botToken(t, h, acct, "bot_edit"))); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"turnLimitMinutes":45`) {
		t.Errorf("a bot_edit token's change = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/example-bot", `{"turnLimitMinutes":5}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("5 minutes = %d %s, want 400", rec.Code, rec.Body)
	}

	rec = call(t, h, http.MethodPost, "/api/bots/example-bot/messages", `{"text":"Sort the seeds"}`, sameOriginFetch)
	var m struct {
		TurnID string `json:"turnId"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &m)
	path := "/api/bots/example-bot/turns/" + m.TurnID + "/limit"
	for _, action := range []string{"input", "launch", "bot_edit"} {
		if rec := call(t, anon(h), http.MethodPost, path, `{"minutes":60}`, tokenJSON(botToken(t, h, acct, action))); rec.Code/100 != 4 {
			t.Errorf("a token with %s = %d %s, want it refused", action, rec.Code, rec.Body)
		}
	}
	if rec := call(t, h, http.MethodPost, path, `{"minutes":60}`, sameOriginFetch); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"limitMinutes":60`) {
		t.Errorf("the owner's = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, path, `{"minutes":600}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("600 minutes = %d %s, want 400", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT concat_ws('|', b.turn_limit_minutes, t.turn_limit_minutes, t.timed_out) FROM bot_turns t JOIN bots b ON b.id = t.bot_id`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "45|60|f" {
		t.Errorf("limits by SQL = %d %+v", code, res.Rows)
	}
}

// Proposals carry a bot's turn limit, and one filed before it leaves it as it is.
func TestBotProposalSetsTurnLimit(t *testing.T) {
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
	approve := func(id string, want int) {
		t.Helper()
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("approve = %d %s", rec.Code, rec.Body)
		}
		if b, err := ts.App.Bots().Get(t.Context(), ts.Account.ID, "example-bot"); err != nil || b.TurnLimitMinutes != want {
			t.Errorf("limit = %d (%v), want %d", b.TurnLimitMinutes, err, want)
		}
	}
	approve(propose(`{"operation":"bot_create","summary":"Create it","bot":{"slug":"example-bot","name":"Example","provider":"claude","model":"m","turnLimitMinutes":30}}`), 30)
	id := propose(`{"operation":"bot_update","botSlug":"example-bot","summary":"Longer","bot":{"turnLimitMinutes":90}}`)
	if page := get(t, h, "/workflow-proposals/"+id, nil).Body.String(); !strings.Contains(page, "Longest turn") || !strings.Contains(page, "90 minutes") {
		t.Error("the review page does not say what changes about the turn limit")
	}
	approve(id, 90)
	id = propose(`{"operation":"bot_update","botSlug":"example-bot","summary":"Rename","bot":{"name":"Example 2"}}`)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_proposals SET before_state = before_state - 'turnLimitMinutes', proposed_state = proposed_state - 'turnLimitMinutes' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	approve(id, 90)
	approve(propose(`{"operation":"bot_update","botSlug":"example-bot","summary":"Back to the default","bot":{"turnLimitMinutes":0}}`), 0)
}

package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

// botToken inserts a live, claimed agent approval token of the fixture's account (or account)
// carrying actions, and returns the raw token.
func botToken(t *testing.T, h http.Handler, account int64, actions ...string) string {
	t.Helper()
	ts := h.(*testServer)
	raw := "iapt_" + strings.Repeat(actions[0][:1], 8) + strings.Join(actions, "") + jsonQuote(t.Name())[1:9]
	sum := sha256.Sum256([]byte(raw))
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO agent_approval_tokens
		(account_id, status, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, created_at,
		 request_expires_at, scope, scope_value, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash)
		VALUES ($1, 'approved', 'host-1', 'all', $2, 3600, gen_random_uuid()::text, now(), now() + interval '1 day', 'all', '', $2, 3600,
		        now(), now() + interval '1 hour', now(), $3)`, account, actions, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	return raw
}

func decodeBotBody(t *testing.T, body []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}

// TestBotAPIOwnerTokensAndHostTurns: the owner makes and changes bots in a browser; an agent
// token makes, seeds and messages them only within its actions, and every use is audited; a
// host acts only for the turn it runs, on that turn's bot's files only; and nobody without a
// session, token or the right host gets anything.
func TestBotAPIOwnerTokensAndHostTurns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	acct := ts.acct.ID
	key1 := keyOf(t, h, "host-1")
	key2 := keyOf(t, h, "host-2")

	// Anonymous and host-key callers cannot make bots.
	body := `{"slug":"chief","name":"Chief","template":"chief-of-staff","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5","primary":true}`
	if rec := call(t, anon(h), http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous create = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots", body, hostJSON(key1)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("host key create = %d", rec.Code)
	}
	rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("owner create = %d %s", rec.Code, rec.Body)
	}
	var chief bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &chief)
	if chief.Slug != "chief" || !chief.Primary || chief.DefaultThreadID == "" {
		t.Fatalf("bot = %+v", chief)
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/chief", `{"role":"Runs the week."}`, sameOriginFetch); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Runs the week.") {
		t.Fatalf("owner update = %d %s", rec.Code, rec.Body)
	}

	// Another account's session gets 404 for this bot.
	other := extraAccountFor(t, h, "other")
	otherCookie := sessionFor(t, ts.store, other)
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/chief/messages", `{"text":"hi"}`, sameOriginFetch, otherCookie); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-account message = %d %s", rec.Code, rec.Body)
	}

	// Agent tokens.
	creator := botToken(t, h, acct, "create")
	talker := botToken(t, h, acct, "input")
	if rec := call(t, anon(h), http.MethodPost, "/api/bots", `{"slug":"helper","name":"Helper","provider":"codex","model":"gpt-6","bgProvider":"codex","bgModel":"gpt-6-mini"}`, tokenJSON(talker)); rec.Code != http.StatusForbidden {
		t.Fatalf("input token create = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/bots", `{"slug":"helper","name":"Helper","provider":"codex","model":"gpt-6","bgProvider":"codex","bgModel":"gpt-6-mini"}`, tokenJSON(creator))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create token create = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/helper/files", `{"path":"USER.md","content":"From an agent."}`, tokenJSON(creator)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"originClass":"external_untrusted"`) {
		t.Fatalf("token file put = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/helper", `{"role":"x"}`, tokenJSON(creator)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token update (owner only) = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/helper/messages", `{"text":"hi"}`, tokenJSON(creator)); rec.Code != http.StatusForbidden {
		t.Fatalf("create token message = %d", rec.Code)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/bots/helper/routines", `{"name":"Poll","instructions":"Poll.","every":"1h"}`, tokenJSON(creator))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"status":"pending_approval"`) {
		t.Fatalf("token routine = %d %s", rec.Code, rec.Body)
	}
	var routine bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &routine)
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/helper/routines/"+routine.ID+"/approve", `{}`, tokenJSON(creator)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token approve = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/helper/routines/"+routine.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("owner approve = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/helper/routines/"+routine.ID+"/run", `{}`, tokenJSON(talker)); rec.Code != http.StatusCreated {
		t.Fatalf("token run = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/chief/messages", `{"text":"bad"}`, tokenJSON("iapt_unknown")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token = %d", rec.Code)
	}
	code, res := sqlPost(t, h, q(`SELECT string_agg(u.action || ':' || u.allowed, ',' ORDER BY u.id) FROM agent_approval_token_uses u JOIN bots b ON b.id = u.bot_id WHERE b.slug = 'helper'`))
	if code != http.StatusOK || res.Rows[0][0] != "bot_create:true,bot_file_put:true,bot_message:false,bot_routine_create:true,bot_routine_run:true" {
		t.Fatalf("audit = %d %+v", code, res.Rows)
	}

	// The owner messages chief; the turn runs on host-1.
	rec = call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"What needs me today?"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("owner message = %d %s", rec.Code, rec.Body)
	}
	var msg bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &msg)
	if _, err := ts.srv.bots.PutFile(t.Context(), acct, bot.Owner("someone"), "helper", "secret.md", "Helper's own note.", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.srv.bots.StartTurn(t.Context(), acct, msg.TurnID, "host-1", "agent-1"); err != nil {
		t.Fatal(err)
	}
	turnURL := "/api/bot-turns/" + msg.TurnID
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/reply", `{"text":"x"}`, map[string]string{"Content-Type": "application/json"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous reply = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/reply", `{"text":"x"}`, hostJSON(key2)); rec.Code != http.StatusNotFound {
		t.Fatalf("other host reply = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodGet, turnURL+"/files", "", map[string]string{"Authorization": "Bearer " + key2}); rec.Code != http.StatusNotFound {
		t.Fatalf("other host files = %d", rec.Code)
	}
	// Strict siloing: the turn sees chief's files only, whatever path or bot it names.
	rec = call(t, anon(h), http.MethodGet, turnURL+"/files", "", map[string]string{"Authorization": "Bearer " + key1})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "SOUL.md") || strings.Contains(rec.Body.String(), "secret.md") {
		t.Fatalf("turn list = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodGet, turnURL+"/files?path=secret.md", "", map[string]string{"Authorization": "Bearer " + key1}); rec.Code != http.StatusNotFound {
		t.Fatalf("turn reads another bot's file = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodGet, turnURL+"/files?path=../helper/secret.md", "", map[string]string{"Authorization": "Bearer " + key1}); rec.Code != http.StatusBadRequest {
		t.Fatalf("turn traversal = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/files", `{"op":"write","path":"MEMORY.md","content":"x","botId":"`+chief.ID+`"}`, hostJSON(key1)); rec.Code != http.StatusBadRequest {
		t.Fatalf("turn names a bot = %d (the server never takes one)", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodGet, turnURL+"/files?q=note", "", map[string]string{"Authorization": "Bearer " + key1}); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret.md") {
		t.Fatalf("turn search = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/files", `{"op":"write","path":"memory/2026-12-21.md","content":"Asked about today."}`, hostJSON(key1)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"originClass":"bot"`) {
		t.Fatalf("turn write = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/reply", `{"text":"Two things need you."}`, hostJSON(key1)); rec.Code != http.StatusCreated {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, turnURL+"/notify", `{"title":"Two things","body":"See chief.","urgency":"urgent"}`, hostJSON(key1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"notified":true`) {
		t.Fatalf("notify = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/done", `{"summary":"Answered."}`, hostJSON(key1)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"succeeded"`) {
		t.Fatalf("done = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/reply", `{"text":"late"}`, hostJSON(key1)); rec.Code != http.StatusConflict {
		t.Fatalf("reply after done = %d", rec.Code)
	}

	// SQL reads it all, as the account.
	code, res = sqlPost(t, h, q(`SELECT s.files, s.queued_turns, (SELECT count(*) FROM bot_messages m WHERE m.bot_id = s.id),
		(SELECT kind FROM notification_events WHERE conversation_id = 'bot-' || s.id::text) FROM bot_status s WHERE s.slug = 'chief'`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(4) || res.Rows[0][1] != float64(0) || res.Rows[0][2] != float64(2) || res.Rows[0][3] != "bot_alert" {
		t.Fatalf("bot_status = %d %+v", code, res.Rows)
	}

	// The owner deletes a file and the bot.
	if rec := call(t, h, http.MethodDelete, "/api/bots/chief/files", `{"path":"memory/2026-12-21.md"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("delete file = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, "/api/bots/chief", "", sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("delete bot = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"hi"}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("message a deleted bot = %d", rec.Code)
	}
	_ = d
}

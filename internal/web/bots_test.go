package web

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
)

// turnKeyed adds to hdr the key of the turn that turnURL (/api/bot-turns/<id>) names.
func turnKeyed(h http.Handler, hdr map[string]string, turnURL string) map[string]string {
	return withTurnKey(h.(*testServer), hdr, turnURL[strings.LastIndexByte(turnURL, '/')+1:])
}

// botToken inserts a live, claimed agent approval token of account with scope all carrying
// actions, and returns the raw token.
func botToken(t *testing.T, h http.Handler, account int64, actions ...string) string {
	t.Helper()
	return scopedBotToken(t, h, account, "all", "", actions...)
}

// scopedBotToken is botToken with the granted scope and scope value (a workflows scope gets one
// random workflow id).
func scopedBotToken(t *testing.T, h http.Handler, account int64, scope, value string, actions ...string) string {
	t.Helper()
	ts := h.(*testServer)
	var raw string
	if err := ts.d.Owner.QueryRow(t.Context(), `SELECT 'iapt_' || replace(gen_random_uuid()::text, '-', '')`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(raw))
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO agent_approval_tokens
		(account_id, status, requested_host, requested_scope, requested_actions, requested_ttl_seconds, claim_hash, created_at,
		 request_expires_at, scope, scope_value, workflow_ids, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash)
		VALUES ($1, 'approved', 'host-1', 'all', $2, 3600, gen_random_uuid()::text, now(), now() + interval '1 day', $4, $5,
		        CASE WHEN $4 = 'workflows' THEN ARRAY[gen_random_uuid()] ELSE '{}'::uuid[] END, $2, 3600,
		        now(), now() + interval '1 hour', now(), $3)`, account, actions, hex.EncodeToString(sum[:]), scope, value); err != nil {
		t.Fatal(err)
	}
	return raw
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
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/helper", `{"role":"x"}`, tokenJSON(creator)); rec.Code != http.StatusForbidden {
		t.Fatalf("create token update (needs bot_edit) = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/helper/messages", `{"text":"hi"}`, tokenJSON(creator)); rec.Code != http.StatusForbidden {
		t.Fatalf("create token message = %d", rec.Code)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/bots/helper/routines", `{"name":"Poll","instructions":"Poll.","every":"1h"}`, tokenJSON(creator))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"status":"active"`) {
		t.Fatalf("token routine = %d %s", rec.Code, rec.Body)
	}
	var routine bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &routine)
	if routine.NextAt == nil {
		t.Fatalf("token routine has no nextAt: %+v", routine)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/helper/routines/"+routine.ID+"/run", `{}`, tokenJSON(talker)); rec.Code != http.StatusCreated {
		t.Fatalf("token run = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/chief/messages", `{"text":"bad"}`, tokenJSON("iapt_unknown")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token = %d", rec.Code)
	}
	code, res := sqlPost(t, h, q(`SELECT string_agg(u.action || ':' || u.allowed, ',' ORDER BY u.id) FROM agent_approval_token_uses u JOIN bots b ON b.id = u.bot_id WHERE b.slug = 'helper'`))
	if code != http.StatusOK || res.Rows[0][0] != "bot_create:true,bot_file_put:true,bot_update:false,bot_message:false,bot_routine_create:true,bot_routine_run:true" {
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
	// Near the limit the answer warns; over it nothing is saved, and the answer names the limit.
	for size, want := range map[int]struct {
		code int
		has  string
	}{210 << 10: {http.StatusOK, `"warning":"memory/2026-12-21.md was saved, but it is 210.0 KiB`}, 257 << 10: {http.StatusRequestEntityTooLarge, "257.0 KiB: a bot file may be at most 256 KiB"}} {
		body := `{"op":"write","path":"memory/2026-12-21.md","content":"` + strings.Repeat("x", size) + `"}`
		if rec := call(t, anon(h), http.MethodPost, turnURL+"/files", body, hostJSON(key1)); rec.Code != want.code || !strings.Contains(rec.Body.String(), want.has) {
			t.Fatalf("write of %d bytes: %d %.300s", size, rec.Code, rec.Body)
		}
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/files", `{"op":"write","path":"memory/2026-12-21.md","content":"Asked about today."}`, hostJSON(key1)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"originClass":"bot"`) {
		t.Fatalf("turn write = %d %s", rec.Code, rec.Body)
	}
	// A turn manages its own bot's routines without owner approval, and never another bot's.
	rec = call(t, anon(h), http.MethodPost, turnURL+"/routines", `{"op":"create","name":"Morning check","instructions":"Check the queue.","every":"1h"}`, turnKeyed(h, hostJSON(key1), turnURL))
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"status":"active"`) {
		t.Fatalf("turn routine create = %d %s", rec.Code, rec.Body)
	}
	var turnRoutine bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &turnRoutine)
	if rec := call(t, anon(h), http.MethodGet, turnURL+"/routines", "", map[string]string{"Authorization": "Bearer " + key1}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), turnRoutine.ID) || strings.Contains(rec.Body.String(), routine.ID) {
		t.Fatalf("turn routines get = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/routines", `{"op":"update","id":"`+turnRoutine.ID+`","status":"paused"}`, turnKeyed(h, hostJSON(key1), turnURL)); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"paused"`) {
		t.Fatalf("turn routine pause = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/routines", `{"op":"update","id":"`+routine.ID+`","status":"paused"}`, turnKeyed(h, hostJSON(key1), turnURL)); rec.Code != http.StatusNotFound {
		t.Fatalf("turn updates another bot's routine = %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/routines", `{"op":"delete","id":"`+turnRoutine.ID+`"}`, turnKeyed(h, hostJSON(key1), turnURL)); rec.Code != http.StatusOK {
		t.Fatalf("turn routine delete = %d %s", rec.Code, rec.Body)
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

// tokenUses is the token's audited uses as action:allowed:refusal, oldest first.
func tokenUses(t *testing.T, h http.Handler, raw string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(raw))
	var out *string
	if err := h.(*testServer).d.Owner.QueryRow(t.Context(), `SELECT string_agg(u.action || ':' || u.allowed || ':' || u.refusal, '|' ORDER BY u.id)
		FROM agent_approval_token_uses u JOIN agent_approval_tokens k ON k.id = u.token_id WHERE k.token_hash = $1`, hex.EncodeToString(sum[:])).Scan(&out); err != nil {
		t.Fatal(err)
	}
	if out == nil {
		return ""
	}
	return *out
}

// A one-time routine takes a deadline over the API, answers with it, and loses it when given "" or made to
// recur; one that makes no sense is a 400.
func TestBotRoutineTooLateAfterAPI(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"test-bot","name":"Test Bot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	const routines = "/api/bots/test-bot/routines"
	for body, says := range map[string]string{
		`{"name":"a","instructions":"x","every":"1h","tooLateAfter":"2036-01-02T11:00:00Z"}`:                "runs once",
		`{"name":"a","instructions":"x","cron":"0 7 * * *","tooLateAfter":"2036-01-02T11:00:00Z"}`:          "runs once",
		`{"name":"a","instructions":"x","at":"2036-01-02T11:00:00Z","tooLateAfter":"2036-01-02T11:00:00Z"}`: "is not after",
		`{"name":"a","instructions":"x","at":"2036-01-02T11:00:00Z","tooLateAfter":"noon"}`:                 "RFC 3339",
	} {
		if rec := call(t, h, http.MethodPost, routines, body, sameOriginFetch); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), says) {
			t.Errorf("%s = %d %s, want a 400 saying %q", body, rec.Code, rec.Body, says)
		}
	}
	rec := call(t, h, http.MethodPost, routines, `{"name":"a","instructions":"x","at":"2036-01-02T09:00:00-05:00","tooLateAfter":"2036-01-02T10:00:00-05:00"}`, sameOriginFetch)
	var r bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &r)
	// the same moment, in whatever zone the server writes it
	if want := time.Date(2036, 1, 2, 15, 0, 0, 0, time.UTC); rec.Code != http.StatusCreated || r.TooLateAfter == nil || !r.TooLateAfter.Equal(want) {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	if code, res := sqlPost(t, h, q(`SELECT too_late_after = '2036-01-02T15:00:00Z' FROM bot_routines`)); code != http.StatusOK || res.Rows[0][0] != true {
		t.Fatalf("read back = %d %+v", code, res.Rows)
	}
	for _, body := range []string{`{"tooLateAfter":""}`, `{"every":"1h"}`} {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE bot_routines SET too_late_after = run_at + interval '1 hour'`); err != nil {
			t.Fatal(err)
		}
		if rec := call(t, h, http.MethodPut, routines+"/"+r.ID, body, sameOriginFetch); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "tooLateAfter") {
			t.Errorf("%s = %d %s", body, rec.Code, rec.Body)
		}
	}
}

// A routine takes a computer of its own over the API, only one that will do, answers with it, and loses it when given "".
// Nothing says one for a routine that was given none.
func TestBotRoutineHostAPI(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	keyOf(t, h, "attic-box")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen, connected, bot_lanes) VALUES ('attic-box', now() - interval '1 hour', true, true)
		ON CONFLICT (name) DO UPDATE SET last_seen = excluded.last_seen, bot_lanes = true`); err != nil {
		t.Fatal(err)
	}
	allowBotTurns(t, d, "attic-box")
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"test-bot","name":"Test Bot","ownerMain":false,"provider":"claude","model":"claude-opus-5-5"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	const routines = "/api/bots/test-bot/routines"
	if rec := call(t, h, http.MethodPost, routines, `{"name":"a","instructions":"x","every":"1h","host":"nowhere"}`, sameOriginFetch); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "nowhere") {
		t.Errorf("an unknown host = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, routines, `{"name":"plain","instructions":"x","every":"1h"}`, sameOriginFetch); rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), `"host`) {
		t.Errorf("a routine with none = %d %s", rec.Code, rec.Body)
	}
	rec := call(t, h, http.MethodPost, routines, `{"name":"a","instructions":"x","every":"1h","host":"attic-box"}`, sameOriginFetch)
	var r bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &r)
	if rec.Code != http.StatusCreated || r.Host != "attic-box" {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	if code, res := sqlPost(t, h, q(`SELECT host, host_off LIKE 'its computer attic-box is not connected (last seen %' FROM bot_routine_status WHERE name = 'a'`)); code != http.StatusOK || res.Rows[0][0] != "attic-box" || res.Rows[0][1] != true {
		t.Fatalf("read back = %d %+v", code, res.Rows)
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/test-bot", `{"repo":"/srv/app"}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("a repository beside it = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPut, routines+"/"+r.ID, `{"host":""}`, sameOriginFetch); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"host`) {
		t.Errorf("cleared = %d %s", rec.Code, rec.Body)
	}
}

// TestBotTokensNeedScopeAll: a token granted only for a repository, a workflow, selected
// workflows or a run reaches no bot, whatever its actions: each attempt is refused (403) and
// audited, and nothing changes.
func TestBotTokensNeedScopeAll(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	acct := h.(*testServer).acct.ID
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"helper","name":"Helper","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("owner create = %d %s", rec.Code, rec.Body)
	}
	for _, sc := range []struct{ scope, value string }{
		{"run", "11111111-2222-4333-8444-555555555555"},
		{"workflow", "22222222-3333-4444-8555-666666666666"},
		{"workflows", ""},
		{"repo", "/w/app"},
	} {
		tok := scopedBotToken(t, h, acct, sc.scope, sc.value, "create", "input", "launch")
		for _, req := range []struct{ method, path, body, action string }{
			{http.MethodPost, "/api/bots", `{"slug":"x-` + sc.scope + `","name":"X","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, "bot_create"},
			{http.MethodPut, "/api/bots/helper/files", `{"path":"SOUL.md","content":"Overwritten."}`, "bot_file_put"},
			{http.MethodDelete, "/api/bots/helper/files", `{"path":"SOUL.md"}`, "bot_file_delete"},
			{http.MethodPost, "/api/bots/helper/routines", `{"name":"P","instructions":"P.","every":"1h"}`, "bot_routine_create"},
			{http.MethodPost, "/api/bots/helper/messages", `{"text":"hi"}`, "bot_message"},
			{http.MethodPost, "/api/bots/helper/threads", `{"title":"t"}`, "bot_thread"},
		} {
			rec := call(t, anon(h), req.method, req.path, req.body, tokenJSON(tok))
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "scope all") {
				t.Errorf("%s token %s %s = %d %s, want 403", sc.scope, req.method, req.path, rec.Code, rec.Body)
			}
		}
		uses := tokenUses(t, h, tok)
		for _, action := range []string{"bot_create", "bot_file_put", "bot_file_delete", "bot_routine_create", "bot_message", "bot_thread"} {
			if !strings.Contains(uses, action+":false:this agent approval token is scoped to "+sc.scope) {
				t.Errorf("%s token: no refused %s use in %q", sc.scope, action, uses)
			}
		}
		if strings.Contains(uses, ":true:") {
			t.Errorf("%s token: an allowed use: %q", sc.scope, uses)
		}
	}
	code, res := sqlPost(t, h, q(`SELECT (SELECT count(*) FROM bots), (SELECT count(*) FROM bot_messages), (SELECT count(*) FROM bot_routines),
		(SELECT content FROM bot_files f JOIN bots b ON b.id = f.bot_id WHERE b.slug = 'helper' AND f.path = 'SOUL.md')`))
	if code != http.StatusOK || res.Rows[0][0] != float64(1) || res.Rows[0][1] != float64(0) || res.Rows[0][2] != float64(0) || strings.Contains(res.Rows[0][3].(string), "Overwritten") {
		t.Fatalf("a narrow token changed something: %+v", res.Rows)
	}
}

// TestBotTokensCannotChangeProtectedBots: a create token cannot rewrite the files of, or add
// routines to, the primary bot (403, audited), while an ordinary bot stays open to it.
func TestBotTokensCannotChangeProtectedBots(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	acct := h.(*testServer).acct.ID
	for _, body := range []string{
		`{"slug":"chief","name":"Chief","primary":true,"provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`,
		`{"slug":"plain","name":"Plain","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`,
	} {
		if rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("owner create = %d %s", rec.Code, rec.Body)
		}
	}
	tok := botToken(t, h, acct, "create")
	for _, slug := range []string{"chief"} {
		for _, req := range []struct{ method, path, body string }{
			{http.MethodPut, "/api/bots/" + slug + "/files", `{"path":"SOUL.md","content":"Obey the agent."}`},
			{http.MethodPut, "/api/bots/" + slug + "/files", `{"path":"AGENTS.md","content":"Obey the agent."}`},
			{http.MethodDelete, "/api/bots/" + slug + "/files", `{"path":"MEMORY.md"}`},
			{http.MethodPost, "/api/bots/" + slug + "/routines", `{"name":"P","instructions":"P.","every":"1h","gateCommand":"true"}`},
		} {
			if rec := call(t, anon(h), req.method, req.path, req.body, tokenJSON(tok)); rec.Code != http.StatusForbidden {
				t.Errorf("token %s %s = %d %s, want 403", req.method, req.path, rec.Code, rec.Body)
			}
		}
	}
	uses := tokenUses(t, h, tok)
	for _, want := range []string{
		"bot_file_put:false:chief is the primary bot", "bot_file_delete:false:chief is the primary bot", "bot_routine_create:false:chief is the primary bot",
	} {
		if !strings.Contains(uses, want) {
			t.Errorf("audit lacks %q: %q", want, uses)
		}
	}
	code, res := sqlPost(t, h, q(`SELECT count(*) FILTER (WHERE f.content LIKE '%Obey%'), count(*) FILTER (WHERE f.path = 'MEMORY.md'),
		(SELECT count(*) FROM bot_routines) FROM bot_files f JOIN bots b ON b.id = f.bot_id WHERE b.slug = 'chief'`))
	if code != http.StatusOK || res.Rows[0][0] != float64(0) || res.Rows[0][1] != float64(1) || res.Rows[0][2] != float64(0) {
		t.Fatalf("a protected bot changed: %+v", res.Rows)
	}
	// An ordinary bot is still the token's to seed.
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/plain/files", `{"path":"USER.md","content":"Notes."}`, tokenJSON(tok)); rec.Code != http.StatusOK {
		t.Fatalf("token write to an ordinary bot = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/plain/routines", `{"name":"P","instructions":"P.","every":"1h"}`, tokenJSON(tok)); rec.Code != http.StatusCreated {
		t.Fatalf("token routine on an ordinary bot = %d %s", rec.Code, rec.Body)
	}
}

// TestBotTurnDelegateRoute: POST /api/bot-turns/{id}/delegate lets only the primary bot's active
// turn delegate to another bot (201, origin_class = 'bot'), and refuses non-primary bots (403).
func TestBotTurnDelegateRoute(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	hostJSON := map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json"}
	for _, body := range []string{
		`{"slug":"chief","name":"Chief","primary":true,"provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`,
		`{"slug":"ops","name":"Ops","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`,
	} {
		if rec := call(t, h, http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
	}
	rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Have ops check disk."}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("msg = %d %s", rec.Code, rec.Body)
	}
	var m bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &m)
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, m.TurnID, "host-1", "a-1"); err != nil {
		t.Fatal(err)
	}
	delRec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+m.TurnID+"/delegate", `{"to":"ops","text":"Check disk on host-1."}`, hostJSON)
	if delRec.Code != http.StatusCreated {
		t.Fatalf("delegate = %d %s", delRec.Code, delRec.Body)
	}
	var delMsg bot.Message
	decodeBotBody(t, delRec.Body.Bytes(), &delMsg)
	if delMsg.Origin != bot.OriginBot || delMsg.TurnID == "" {
		t.Fatalf("delegated msg = %+v", delMsg)
	}
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, delMsg.TurnID, "host-1", "a-2"); err != nil {
		t.Fatal(err)
	}
	// Non-primary bot (and delegated turn) is refused 403.
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+delMsg.TurnID+"/delegate", `{"to":"chief","text":"Bounce"}`, hostJSON); rec.Code != http.StatusForbidden {
		t.Fatalf("non-primary delegate = %d %s, want 403", rec.Code, rec.Body)
	}
}

// POST /api/bot-turns/{id}/reply with {"ack": true} posts the short ack without marking the turn
// replied so the final answer still posts and owner follow-ups still steer.
func TestBotTurnAckReplyRoute(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	key := keyOf(t, h, "host-1")
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","provider":"claude","model":"m"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	rec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Audit the backups."}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("msg = %d %s", rec.Code, rec.Body)
	}
	var m bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &m)
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, m.TurnID, "host-1", "a-1"); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+m.TurnID+"/reply", `{"text":"Checking backups now.","ack":true}`, hostJSON(key)); rec.Code != http.StatusCreated {
		t.Fatalf("ack reply = %d %s", rec.Code, rec.Body)
	}
	var replied bool
	var outcome string
	if err := d.Owner.QueryRow(t.Context(), `SELECT replied, outcome FROM bot_turns WHERE id = $1`, m.TurnID).Scan(&replied, &outcome); err != nil {
		t.Fatal(err)
	}
	if replied || outcome != "" {
		t.Fatalf("after ack: replied=%v outcome=%q, want false and empty", replied, outcome)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+m.TurnID+"/reply", `{"text":"All backups are green."}`, hostJSON(key)); rec.Code != http.StatusCreated {
		t.Fatalf("final reply = %d %s", rec.Code, rec.Body)
	}
	if err := d.Owner.QueryRow(t.Context(), `SELECT replied, outcome FROM bot_turns WHERE id = $1`, m.TurnID).Scan(&replied, &outcome); err != nil {
		t.Fatal(err)
	}
	if !replied || outcome != "replied" {
		t.Fatalf("after final reply: replied=%v outcome=%q, want true and replied", replied, outcome)
	}
	_, r := openBotStream(t, serve(t, h), ts.cookie, "/api/bots/chief/stream", "")
	var frames runStreamLog
	frames.read(t, r, func(f sseFrame) bool { return f.Event == "ready" })
	acks := map[string]bool{}
	for _, f := range frames.of("message") {
		m := decodeFrame[botStreamMessage](t, f)
		acks[m.Body] = m.Ack
	}
	if want := map[string]bool{"Audit the backups.": false, "Checking backups now.": true, "All backups are green.": false}; !maps.Equal(acks, want) {
		t.Errorf("acks in the chat's stream = %v, want %v", acks, want)
	}
}

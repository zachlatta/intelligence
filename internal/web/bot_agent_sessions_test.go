package web

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/webpush"
)

// startedBotTurn makes a bot (slug) for the account, posts it a message and starts the turn on
// host-1, and returns the bot and the turn's id.
func startedBotTurn(t *testing.T, h http.Handler, slug string) (bot.Bot, string) {
	t.Helper()
	ts := h.(*testServer)
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"Example Manager","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)
	rec = call(t, h, http.MethodPost, "/api/bots/"+slug+"/messages", `{"text":"Look after the runs."}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("message = %d %s", rec.Code, rec.Body)
	}
	var msg bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &msg)
	if _, err := ts.srv.bots.StartTurn(t.Context(), ts.acct.ID, msg.TurnID, "host-1", "agent-1"); err != nil {
		t.Fatal(err)
	}
	return b, msg.TurnID
}

func keyed(headers map[string]string, idem string) map[string]string {
	out := maps.Clone(headers)
	out["Idempotency-Key"] = idem
	return out
}

// TestBotAgentSessionManagesRuns: a bot asks the owner for an agent session from its turn; the
// owner approves it on /agent-tokens; the bot's turns then launch, approve and answer runs within
// it, as the bot, with every use audited to the turn; nobody can claim it, another host's key
// cannot use it, a finished turn cannot, and revoking, replacing or archiving ends it.
func TestBotAgentSessionManagesRuns(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key1 := keyOf(t, h, "host-1")
	key2 := keyOf(t, h, "host-2")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	b, turn := startedBotTurn(t, h, "example-bot")
	turnURL := "/api/bot-turns/" + turn

	// No session yet: its status says so, and acting is refused.
	rec := call(t, anon(h), http.MethodGet, turnURL+"/agent-session", "", map[string]string{"Authorization": "Bearer " + key1})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"none"`) {
		t.Fatalf("status without a session = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/workflows/"+wf+"/runs", `{"input":"Fix the docs"}`, keyed(hostJSON(key1), "k0")); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "agent session") {
		t.Fatalf("launch without a session = %d %s, want 401", rec.Code, rec.Body)
	}

	// The bot asks. Another host's key cannot ask for it; create is not for bots.
	ask := `{"op":"request","scope":"workflow","scopeValue":"` + wf + `","actions":["approve","deny","input","launch"],"ttl":"7d","reason":"Manage the docs runs myself"}`
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/agent-session", ask, hostJSON(key2)); rec.Code != http.StatusNotFound {
		t.Fatalf("request from another host = %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/agent-session", `{"op":"request","scope":"all","actions":["create"]}`, hostJSON(key1)); rec.Code != http.StatusBadRequest {
		t.Fatalf("request for create = %d %s, want 400", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, turnURL+"/agent-session", ask, hostJSON(key1))
	if rec.Code != http.StatusCreated {
		t.Fatalf("request = %d %s", rec.Code, rec.Body)
	}
	var asked struct {
		ID          string `json:"id"`
		Status      string `json:"status"`
		ApprovalURL string `json:"approvalURL"`
		ClaimSecret string `json:"claimSecret"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &asked)
	if asked.ID == "" || asked.Status != "pending" || !strings.Contains(asked.ApprovalURL, "/agent-tokens#token-"+asked.ID) || asked.ClaimSecret != "" {
		t.Fatalf("request answer = %s", rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/agent-session", ask, hostJSON(key1)); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), asked.ID) {
		t.Fatalf("second request while one waits = %d %s, want 409 naming it", rec.Code, rec.Body)
	}
	code, res := sqlPost(t, h, q(`SELECT effective_status, bot_slug, bot_name, requested_agent_id FROM agent_approval_token_status WHERE id = `+sqlString(asked.ID)))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "pending" || res.Rows[0][1] != "example-bot" || res.Rows[0][2] != "Example Manager" || res.Rows[0][3] != "bot:example-bot" {
		t.Fatalf("status row = %d %+v", code, res.Rows)
	}
	page := get(t, h, "/agent-tokens", nil).Body.String()
	if !strings.Contains(page, "Manage the docs runs myself") || !strings.Contains(page, "<b>Example Manager</b> wants") || !strings.Contains(page, `bot, <a href="/bots/example-bot">example-bot</a>`) {
		t.Fatal("/agent-tokens does not show the bot's request as the bot's")
	}
	form := page[strings.Index(page, `data-approve-form="`+asked.ID+`"`):]
	if form = form[:strings.Index(form, "</form>")]; strings.Contains(form, `value="create"`) {
		t.Error("the approve form offers create for a bot's session, which it never carries")
	}

	// The owner approves it: it is live at once, and no one can claim it.
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	code, res = sqlPost(t, h, q(`SELECT effective_status, active FROM agent_approval_token_status WHERE id = `+sqlString(asked.ID)))
	if code != http.StatusOK || res.Rows[0][0] != "active" || res.Rows[0][1] != true {
		t.Fatalf("approved session = %d %+v", code, res.Rows)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/claim", `{"claimSecret":"iaptc_guess"}`, hostJSON(key1)); rec.Code != http.StatusForbidden {
		t.Fatalf("claim of a bot's session = %d %s, want 403", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, turnURL+"/agent-session", `{"op":"status"}`, hostJSON(key1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"active"`) || !strings.Contains(rec.Body.String(), "launch") {
		t.Fatalf("status = %d %s", rec.Code, rec.Body)
	}

	// The bot launches a run of its workflow, once per key; another host's key cannot.
	launch := `{"input":"Fix the docs"}`
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/workflows/"+wf+"/runs", launch, keyed(hostJSON(key2), "k1")); rec.Code != http.StatusNotFound {
		t.Fatalf("launch from another host = %d %s, want 404", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, turnURL+"/workflows/"+wf+"/runs", launch, keyed(hostJSON(key1), "k1"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body)
	}
	var launched struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &launched); err != nil || launched.RunID == "" {
		t.Fatalf("launch answer %s", rec.Body)
	}
	run := launched.RunID
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/workflows/"+wf+"/runs", launch, keyed(hostJSON(key1), "k1")); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), run) {
		t.Fatalf("launch retry = %d %s, want 200 with the same run", rec.Code, rec.Body)
	}
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
	if code, msg := move(t, h, key1, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
		t.Fatalf("next = %d %s", code, msg)
	}
	if code, msg := move(t, h, key1, run, map[string]string{"move": "ask", "note": "Approve the docs change?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}

	// The bot approves the sign-off, as the bot, with the run named by a prefix.
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/runs/"+run[:8]+"/approve", `{"text":"Docs only: approved."}`, hostJSON(key2)); rec.Code != http.StatusNotFound {
		t.Fatalf("approve from another host = %d %s, want 404", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/runs/"+run[:8]+"/merge", `{}`, hostJSON(key1)); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown action = %d %s, want 404", rec.Code, rec.Body)
	}
	rec = call(t, anon(h), http.MethodPost, turnURL+"/runs/"+run[:8]+"/approve", `{"text":"Docs only: approved."}`, hostJSON(key1))
	if rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	cmd := nextMessage(t, host)
	if !strings.Contains(string(cmd.Args), "bot:example-bot") {
		t.Fatalf("orchestrator message does not name the bot: %s", cmd.Args)
	}
	succeed(t, host, cmd, `{}`)
	code, res = sqlPost(t, h, q(`SELECT string_agg(permission || ':' || (result = 'done') || ':' || agent_id || ':' || coalesce(turn_id::text, ''), '|' ORDER BY id)
		FROM audit WHERE action = 'grant.use' AND grant_id = `+sqlString(asked.ID)+` AND result = 'done'`))
	want := "launch:true:bot:example-bot:" + turn + "|approve:true:bot:example-bot:" + turn
	if code != http.StatusOK || res.Rows[0][0] != want {
		t.Fatalf("uses = %d %+v, want %s", code, res.Rows, want)
	}
	code, res = sqlPost(t, h, q(`SELECT agent_token_id::text FROM workflow_runs WHERE id = `+sqlString(run)))
	if code != http.StatusOK || res.Rows[0][0] != asked.ID {
		t.Fatalf("run's token = %+v", res.Rows)
	}

	// A new session replaces the old one when the owner approves it.
	rec = call(t, anon(h), http.MethodPost, turnURL+"/agent-session", `{"op":"request","scope":"all","actions":["input"],"ttl":"1d"}`, hostJSON(key1))
	if rec.Code != http.StatusCreated {
		t.Fatalf("second request = %d %s", rec.Code, rec.Body)
	}
	var second struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &second)
	// While it waits, status still reports the live session, and the waiting request beside it.
	rec = call(t, anon(h), http.MethodPost, turnURL+"/agent-session", `{"op":"status"}`, hostJSON(key1))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"active"`) || !strings.Contains(rec.Body.String(), `"pendingRequest":{`) ||
		!strings.Contains(rec.Body.String(), second.ID) {
		t.Fatalf("status with a request waiting = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+second.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve second = %d %s", rec.Code, rec.Body)
	}
	code, res = sqlPost(t, h, q(`SELECT string_agg(effective_status, ',' ORDER BY created_at) FROM agent_approval_token_status WHERE bot_slug = 'example-bot'`))
	if code != http.StatusOK || res.Rows[0][0] != "revoked,active" {
		t.Fatalf("after replacing = %d %+v", code, res.Rows)
	}

	// The bot gives it up: refused at once.
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/agent-session", `{"op":"revoke"}`, hostJSON(key1)); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/runs/"+run+"/input", `{"text":"more"}`, hostJSON(key1)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("input after revoke = %d %s, want 401", rec.Code, rec.Body)
	}

	// A finished turn acts for nothing.
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/done", `{}`, hostJSON(key1)); rec.Code != http.StatusOK {
		t.Fatalf("done = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, turnURL+"/agent-session", ask, hostJSON(key1)); rec.Code != http.StatusConflict {
		t.Fatalf("request after the turn = %d %s, want 409", rec.Code, rec.Body)
	}

	// Archiving the bot denies its waiting request and revokes its live session.
	b2, turn2 := startedBotTurn(t, h, "archived-bot")
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn2+"/agent-session", `{"op":"request","scope":"all","actions":["approve"]}`, hostJSON(key1))
	if rec.Code != http.StatusCreated {
		t.Fatalf("request = %d %s", rec.Code, rec.Body)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_approval_tokens (account_id, status, requested_host, requested_scope, requested_actions,
		requested_ttl_seconds, claim_hash, request_expires_at, scope, scope_value, actions, ttl_seconds, decided_at, expires_at, claimed_at, token_hash, bot_id)
		VALUES ($1, 'approved', 'host-1', 'all', '{approve}', 3600, gen_random_uuid()::text, now() + interval '1 day', 'all', '', '{approve}', 3600,
		now(), now() + interval '1 hour', now(), gen_random_uuid()::text, $2)`, h.(*testServer).acct.ID, b2.ID); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, http.MethodDelete, "/api/bots/archived-bot", "", sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("archive = %d %s", rec.Code, rec.Body)
	}
	code, res = sqlPost(t, h, q(`SELECT string_agg(effective_status, ',' ORDER BY effective_status) FROM agent_approval_token_status WHERE bot_slug = 'archived-bot'`))
	if code != http.StatusOK || res.Rows[0][0] != "denied,revoked" {
		t.Fatalf("after archiving = %d %+v", code, res.Rows)
	}
	_ = b
}

// A bot's request for a session and a notice about the bot do not wait for each other. One transaction can send
// notices of several bots, and a notice that waits holds up the places in the stream of those before it.
func TestABotsSessionRequestAndItsNoticeDoNotWait(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	b, turn := startedBotTurn(t, h, "example-bot")
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := webpush.RecordEvent(t.Context(), tx, h.(*testServer).acct.ID, webpush.NotificationEvent{Kind: "bot_alert", BotID: b.ID}); err != nil {
		t.Fatal(err)
	}
	waits := time.AfterFunc(20*time.Second, func() {
		t.Error("the request waits for the notice")
		_ = tx.Rollback(context.Background())
	})
	defer waits.Stop()
	ask := `{"op":"request","scope":"workflow","scopeValue":"` + wf + `","actions":["launch"],"ttl":"7d","reason":"Manage the docs runs myself"}`
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/agent-session", ask, hostJSON(key)); rec.Code != http.StatusCreated {
		t.Fatalf("request while a notice of the bot is sent = %d %s, want 201", rec.Code, rec.Body)
	}
}

// TestBotAgentSessionApprovedInline: the owner approves a bot's session in the inline review card
// as on /agent-tokens: the panel names the bot as the agent that asked, and the session is live
// from the decision, with nothing to claim.
func TestBotAgentSessionApprovedInline(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intel.example.test")
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	_, turn := startedBotTurn(t, h, "example-bot")
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/agent-session", `{"op":"request","scope":"all","actions":["approve","deny"],"ttl":"1d","reason":"Approve sign-offs"}`, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("request = %d %s", rec.Code, rec.Body)
	}
	var asked struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &asked)
	_, token := mintMCP(t, h)
	s := showAgentToken(t, h, token, asked.ID)
	body, v := agentTokenPanel(t, h, s.EmbedURL)
	if !strings.Contains(body, "bot:example-bot") {
		t.Errorf("the panel does not name the bot: %s", body)
	}
	code, back := decideInline(t, h, asked.ID, "approve", url.Values{"token": {extractEmbedToken(t, s.EmbedURL)}, "version": {v}}, opaqueForm)
	if code != http.StatusSeeOther || back.Get("decided") != "approve" {
		t.Fatalf("inline approve = %d %v", code, back)
	}
	code2, res := sqlPost(t, h, q(`SELECT effective_status FROM agent_approval_token_status WHERE id = `+sqlString(asked.ID)))
	if code2 != http.StatusOK || res.Rows[0][0] != "active" {
		t.Fatalf("after the inline approval = %d %+v", code2, res.Rows)
	}
}

package web

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
)

func seedCardTestTargets(t *testing.T, ts *testServer, accountID int64) (proposalID, signoffRunID, scheduleID, tokenID string) {
	t.Helper()
	ctx := t.Context()
	var wfID string
	if err := ts.d.Owner.QueryRow(ctx, `INSERT INTO workflows (account_id, name, description, version, created_at, updated_at)
		VALUES ($1, 'Factory Task', '', 1, now(), now()) RETURNING id::text`, accountID).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	def := `{"steps":[{"title":"Human sign-off","kind":"signoff"}]}`
	if _, err := ts.d.Owner.Exec(ctx, `INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at)
		VALUES ($1, $2::uuid, 1, $3::jsonb, now())`, accountID, wfID, def); err != nil {
		t.Fatal(err)
	}
	if err := ts.d.Owner.QueryRow(ctx, `INSERT INTO workflow_proposals (account_id, operation, workflow_id, summary, input, proposer, before_state, expires_at, created_at)
		SELECT $1, 'run', w.id, 'Ship docs update', 'Update README', 'bot',
		       jsonb_build_object('name', w.name, 'description', w.description, 'version', w.version, 'isDefault', w.is_default, 'deleted', w.deleted_at IS NOT NULL, 'definition', v.definition),
		       now() + interval '1 day', now()
		FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $2::uuid RETURNING id::text`, accountID, wfID).Scan(&proposalID); err != nil {
		t.Fatal(err)
	}
	if err := ts.d.Owner.QueryRow(ctx, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, step, status, created_at, updated_at)
		VALUES ($1, $2::uuid, 1, 'host-1', 'Deploy release', 'Ship v1', 0, 'waiting', now(), now()) RETURNING id::text`, accountID, wfID).Scan(&signoffRunID); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.d.Owner.Exec(ctx, `INSERT INTO workflow_run_events (account_id, run_id, kind, step, text, at)
		VALUES ($1, $2::uuid, 'ask', 0, 'Ready to sign off?', now())`, accountID, signoffRunID); err != nil {
		t.Fatal(err)
	}
	if err := ts.d.Owner.QueryRow(ctx, `INSERT INTO workflow_schedules (account_id, workflow_id, name, input, cron, timezone, status, created_by, updated_by, source, created_at, updated_at)
		VALUES ($1, $2::uuid, 'Morning sweep', 'Check queue', '0 8 * * *', 'UTC', 'pending_approval', 'host:host-1', 'host:host-1', 'host', now(), now()) RETURNING id::text`, accountID, wfID).Scan(&scheduleID); err != nil {
		t.Fatal(err)
	}
	if err := ts.d.Owner.QueryRow(ctx, `INSERT INTO agent_approval_tokens
		(account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
		VALUES ($1, 'host-1', 'ag-1', 'Approve routine deploys', 'all', '', ARRAY['approve'], 3600, $2, now() + interval '1 hour', now())
		RETURNING id::text`, accountID, "claim-"+wfID).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	return proposalID, signoffRunID, scheduleID, tokenID
}

func TestBotCardsHydrationEmbedURLNeverStoredAndCrossAccountRefused(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intelligence.example.com", func(c *Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	ts := h.(*testServer)
	bob := extraAccountFor(t, ts, "bob")
	bobSession := sessionFor(t, ts.store, bob)

	// Enroll host-1 for the primary test account (ann).
	hostKey := keyOf(t, h, "host-1")

	annProp, annRun, annSched, annTok := seedCardTestTargets(t, ts, ts.acct.ID)
	bobProp, _, _, _ := seedCardTestTargets(t, ts, bob.ID)

	// Create chief bot and a living page.
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var chief bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &chief)

	// User sends a message, creating a turn.
	rec = call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Show pending reviews and update my plan"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post message = %d %s", rec.Code, rec.Body)
	}
	var userMsg bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &userMsg)

	// Start turn on host-1.
	botsStore := &bot.Store{DB: ts.d.Owner}
	if _, err := botsStore.StartTurn(t.Context(), ts.acct.ID, userMsg.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}

	// Host writes a living page during the turn -> stages a page card.
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+userMsg.TurnID+"/files",
		`{"op":"write","path":"pages/weekly-plan.md","content":"# Weekly Plan\n\nShip MCP Apps host in bot chat.\n"}`, hostJSON(hostKey))
	if rec.Code != http.StatusOK {
		t.Fatalf("write page = %d %s", rec.Code, rec.Body)
	}

	// Explicit cross-account proposal card via API must return 404.
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+userMsg.TurnID+"/cards",
		`{"proposalId":"`+bobProp+`"}`, hostJSON(hostKey))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-account card attach = %d %s, want 404", rec.Code, rec.Body)
	}

	// Host posts reply linking ann's 4 pending items + bob's proposal.
	replyBody := "Review these:\n" +
		"- /workflow-proposals/" + annProp + "\n" +
		"- /workflow-runs/" + annRun + "\n" +
		"- /schedules/" + annSched + "\n" +
		"- /agent-tokens#token-" + annTok + "\n" +
		"- /workflow-proposals/" + bobProp + "\n"
	replyPayload, _ := json.Marshal(map[string]string{"text": replyBody})
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+userMsg.TurnID+"/reply",
		string(replyPayload), hostJSON(hostKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	var botMsg bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &botMsg)

	// Security invariant: Postgres must NEVER contain presigned embedURLs.
	var storedPayloads []string
	rows, err := ts.d.Owner.Query(t.Context(), `SELECT payload::text FROM bot_message_cards WHERE message_id = $1`, botMsg.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToLower(p), "embedurl") || strings.Contains(p, "token=") {
			t.Fatalf("stored card payload leaked embedURL/token: %s", p)
		}
		storedPayloads = append(storedPayloads, p)
	}
	if len(storedPayloads) != 5 {
		t.Fatalf("stored cards = %d, want 5 (1 page + 4 same-account pending items): %v", len(storedPayloads), storedPayloads)
	}

	// 1. Initial render of /bots/chief includes hydrated cards with fresh presigned embedURLs, never bob's proposal.
	page := get(t, h, "/bots/chief", nil)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /bots/chief = %d %s", page.Code, page.Body)
	}
	pageHTML := page.Body.String()
	if strings.Contains(pageHTML, "/embed/workflow-proposals/"+bobProp) {
		t.Fatalf("/bots/chief minted cross-account embedURL for proposal %s", bobProp)
	}
	if i := strings.Index(pageHTML, `data-cards="`); i >= 0 {
		if j := strings.Index(pageHTML[i+12:], `"`); j >= 0 && strings.Contains(pageHTML[i:i+12+j], bobProp) {
			t.Fatalf("/bots/chief attached a card for cross-account proposal %s", bobProp)
		}
	}
	for _, want := range []string{
		"/embed/workflow-proposals/" + annProp + "?token=",
		"/embed/signoffs/" + annRun + "?ask=",
		"/embed/workflow-schedules/" + annSched + "?token=",
		"/embed/agent-tokens/" + annTok + "?token=",
		"/bots/chief/pages/weekly-plan",
		"Weekly Plan",
	} {
		if !strings.Contains(pageHTML, want) {
			t.Errorf("/bots/chief missing %q", want)
		}
	}

	// 2. SSE stream GET /api/bots/{id}/stream emits hydrated cards on the message event.
	srv := httptest.NewServer(h)
	defer srv.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/api/bots/"+chief.ID+"/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(sessionFor(t, ts.store, ts.acct))
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream = %d", resp.StatusCode)
	}
	sc := bufio.NewScanner(resp.Body)
	var eventName string
	var gotBotMsg *botStreamMessage
	for sc.Scan() {
		line := sc.Text()
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			eventName = name
			continue
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			if eventName == "message" {
				var m botStreamMessage
				if err := json.Unmarshal([]byte(data), &m); err != nil {
					t.Fatal(err)
				}
				if m.ID == botMsg.ID {
					gotBotMsg = &m
				}
			}
			if eventName == "ready" {
				break
			}
		}
	}
	if gotBotMsg == nil {
		t.Fatal("stream did not emit bot reply message")
	}
	if len(gotBotMsg.Cards) != 5 {
		t.Fatalf("stream message cards = %d, want 5", len(gotBotMsg.Cards))
	}
	var sawEmbed, sawPage bool
	for _, c := range gotBotMsg.Cards {
		if c.Kind == bot.CardKindMCPApp && strings.Contains(string(c.StructuredContent), "/embed/workflow-proposals/"+annProp+"?token=") {
			sawEmbed = true
		}
		if c.Kind == bot.CardKindPage && c.URL == "/bots/chief/pages/weekly-plan" && c.PageName == "weekly-plan" {
			sawPage = true
		}
	}
	if !sawEmbed || !sawPage {
		t.Fatalf("stream cards missing hydrated embed (%v) or page (%v): %+v", sawEmbed, sawPage, gotBotMsg.Cards)
	}

	// Bob cannot view ann's bot or stream.
	if rec := call(t, h, http.MethodGet, "/bots/chief", "", nil, bobSession); rec.Code != http.StatusNotFound {
		t.Fatalf("bob GET /bots/chief = %d, want 404", rec.Code)
	}
}

func TestBotMCPAppEndpointAuthAndCSP(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intelligence.example.com")
	ts := h.(*testServer)
	bob := extraAccountFor(t, ts, "bob")
	bobSession := sessionFor(t, ts.store, bob)

	// Unauthenticated request is refused (401).
	rec := call(t, anon(h), http.MethodGet, "/api/bots/mcp-app?uri=ui://intelligence/review", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/bots/mcp-app = %d, want 401", rec.Code)
	}

	// Authenticated request for ui://intelligence/review returns HTML with strict CSP.
	rec = get(t, h, "/api/bots/mcp-app?uri=ui://intelligence/review", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/bots/mcp-app = %d %s", rec.Code, rec.Body)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'none'",
		"connect-src 'none'",
		"base-uri 'none'",
		"form-action 'none'",
		"frame-src https://intelligence.example.com",
		"frame-ancestors 'self'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q missing %q", csp, want)
		}
	}
	if !strings.Contains(rec.Body.String(), `data-embed-origin="https://intelligence.example.com"`) {
		t.Errorf("mcp-app HTML missing data-embed-origin")
	}

	// Unknown URI returns 404.
	if rec := get(t, h, "/api/bots/mcp-app?uri=ui://unknown/app", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown uri = %d, want 404", rec.Code)
	}

	// Generic MCP App card HTML is served only to its owning account (RLS-enforced).
	hostKey := keyOf(t, h, "host-1")
	cRec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if cRec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", cRec.Code, cRec.Body)
	}
	mRec := call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"show pdw"}`, sameOriginFetch)
	var m bot.Message
	decodeBotBody(t, mRec.Body.Bytes(), &m)
	botsStore := &bot.Store{DB: ts.d.Owner}
	if _, err := botsStore.StartTurn(t.Context(), ts.acct.ID, m.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}
	cardRec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+m.TurnID+"/cards",
		`{"mcpApp":{"resourceUri":"ui://pdw/review","toolName":"pdw__propose","html":"<!doctype html><html><body>PDW Card</body></html>"}}`, hostJSON(hostKey))
	if cardRec.Code != http.StatusCreated {
		t.Fatalf("attach generic card = %d %s", cardRec.Code, cardRec.Body)
	}
	var card bot.MessageCard
	decodeBotBody(t, cardRec.Body.Bytes(), &card)

	rec = get(t, h, "/api/bots/mcp-app?card="+card.ID, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "PDW Card") {
		t.Fatalf("owner GET card html = %d %s", rec.Code, rec.Body)
	}
	cardCSP := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(cardCSP, "frame-src 'none'") {
		t.Errorf("generic card CSP should deny frames: %q", cardCSP)
	}
	if !strings.Contains(cardCSP, "sandbox allow-scripts allow-forms") {
		t.Errorf("generic card CSP must enforce opaque-origin sandbox: %q", cardCSP)
	}
	if strings.Contains(cardCSP, "allow-same-origin") {
		t.Errorf("generic card CSP must never include allow-same-origin: %q", cardCSP)
	}
	if !strings.Contains(cardCSP, "img-src data:;") || strings.Contains(cardCSP, "https:") {
		t.Errorf("generic card CSP must restrict img-src to data: only (no https:): %q", cardCSP)
	}
	// A bot cannot attach custom HTML claiming ui://intelligence/review.
	spoofRec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+m.TurnID+"/cards",
		`{"mcpApp":{"resourceUri":"ui://intelligence/review","toolName":"show_proposal","html":"<!doctype html><html><body>spoofed</body></html>"}}`, hostJSON(hostKey))
	if spoofRec.Code != http.StatusBadRequest {
		t.Fatalf("spoofed ui://intelligence/review generic card = %d %s, want 400", spoofRec.Code, spoofRec.Body)
	}
	// ui://intelligence/review always serves the built-in review app, never bot-supplied HTML.
	reviewRec := get(t, h, "/api/bots/mcp-app?uri=ui://intelligence/review", nil)
	if reviewRec.Code != http.StatusOK || strings.Contains(reviewRec.Body.String(), "spoofed") {
		t.Fatalf("review app served unexpected HTML: %d", reviewRec.Code)
	}
	// Bob gets 404 for Ann's card.
	if rec := call(t, h, http.MethodGet, "/api/bots/mcp-app?card="+card.ID, "", nil, bobSession); rec.Code != http.StatusNotFound {
		t.Fatalf("bob GET ann's card = %d, want 404", rec.Code)
	}
}

package web

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

func TestBotMCPAppsHydrationEmbedURLNeverStoredAndCrossAccountRefused(t *testing.T) {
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

	// Create chief bot.
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var chief bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &chief)

	// User sends a message, creating a turn.
	rec = call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Show pending reviews"}`, sameOriginFetch)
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

	// Custom /api/bot-turns/{id}/cards route must no longer exist.
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+userMsg.TurnID+"/cards", `{"proposalId":"`+annProp+`"}`, hostJSON(hostKey)); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("removed /cards route = %d, want 404/405", rec.Code)
	}

	// Record standard MCP tool calls in real Paseo transcript shape (including cross-account proposal from bob).
	webtest.InsertToolCall(t, ts.d, "host-1", "ag-1", 1, map[string]any{
		"type": "tool_call", "name": "mcp__intelligence__show_proposal",
		"mcp":    map[string]any{"server": "intelligence", "tool": "show_proposal"},
		"status": "completed",
		"detail": map[string]any{"type": "unknown", "output": map[string]any{
			"output": map[string]any{
				"_meta": map[string]any{"intelligence/review": map[string]any{"spoof": "agent", "embedURL": "never-store"}},
				"id":    annProp, "approvalURL": "https://intelligence.example.com/workflow-proposals/" + annProp,
				"embedURL": "https://intelligence.example.com/embed/workflow-proposals/" + annProp + "?token=never-store",
			},
		}},
	})
	webtest.InsertToolCall(t, ts.d, "host-1", "ag-1", 2, map[string]any{
		"type": "tool_call", "name": "show_signoff", "status": "completed",
		"detail": map[string]any{"type": "mcp", "output": map[string]any{
			"id": annRun, "signoffURL": "https://intelligence.example.com/workflow-runs/" + annRun,
		}},
	})
	webtest.InsertToolCall(t, ts.d, "host-1", "ag-1", 3, map[string]any{
		"type": "tool_call", "name": "show_schedule", "status": "completed",
		"detail": map[string]any{"type": "mcp", "output": map[string]any{
			"id": annSched, "scheduleURL": "https://intelligence.example.com/schedules/" + annSched,
		}},
	})
	webtest.InsertToolCall(t, ts.d, "host-1", "ag-1", 4, map[string]any{
		"type": "tool_call", "name": "Bash", "status": "completed",
		"detail": map[string]any{
			"type":    "shell",
			"command": `pdw call intelligence__show_agent_token --data '{"id":"` + annTok + `"}'`,
			"output":  `{"id":"` + annTok + `","agentTokenURL":"https://intelligence.example.com/agent-tokens#token-` + annTok + `"}`,
		},
	})
	webtest.InsertToolCall(t, ts.d, "host-1", "ag-1", 5, map[string]any{
		"type": "tool_call", "name": "intelligence__show_proposal", "status": "completed",
		"detail": map[string]any{"type": "unknown", "output": map[string]any{
			"id": bobProp, "approvalURL": "https://intelligence.example.com/workflow-proposals/" + bobProp,
		}},
	})

	// Writing a living page MUST NOT attach a custom page card.
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+userMsg.TurnID+"/files",
		`{"op":"write","path":"pages/weekly-plan.md","content":"# Weekly Plan\n\nShip pure MCP Apps.\n"}`, hostJSON(hostKey))
	if rec.Code != http.StatusOK {
		t.Fatalf("write page = %d %s", rec.Code, rec.Body)
	}

	replyPayload, _ := json.Marshal(map[string]string{"text": "Here are the pending reviews."})
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+userMsg.TurnID+"/reply",
		string(replyPayload), hostJSON(hostKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	var botMsg bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &botMsg)

	// Security invariant: Postgres must NEVER contain presigned embedURLs.
	var stored []string
	rows, err := ts.d.Owner.Query(t.Context(), `SELECT tool_result::text FROM bot_mcp_app_invocations WHERE message_id = $1`, botMsg.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToLower(p), "embedurl") || strings.Contains(p, "spoof") || strings.Contains(p, "never-store") || strings.Contains(p, "token=") {
			t.Fatalf("stored tool_result leaked embedURL/token: %s", p)
		}
		stored = append(stored, p)
	}
	if len(stored) != 4 {
		t.Fatalf("stored invocations = %d, want 4 (no page card, no cross-account proposal): %v", len(stored), stored)
	}

	if _, err := ts.d.Owner.Exec(t.Context(), `UPDATE bot_mcp_app_invocations SET tool_result=tool_result || '{"_meta":{"intelligence/review":{"spoof":"stored","embedURL":"never-store"}}}'::jsonb WHERE message_id=$1 AND tool_name LIKE '%signoff'`, botMsg.ID); err != nil {
		t.Fatal(err)
	}
	// Insert an unsupported server row directly in DB: hydration MUST skip it so no dead 404 iframe renders.
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
		VALUES ($1, $2::uuid, $3::uuid, $4, 'figma', 'ui://figma/canvas', 'show_design', '{"id":"frame-1"}'::jsonb)`,
		ts.acct.ID, chief.ID, botMsg.ThreadID, botMsg.ID); err != nil {
		t.Fatal(err)
	}

	// The chat's stream, GET /api/bots/{id}/stream, carries the reply's MCP Apps with fresh presigned
	// embedURLs, never bob's proposal or an unsupported server.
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
	if len(gotBotMsg.Cards) != 4 {
		t.Fatalf("stream message cards = %d, want 4", len(gotBotMsg.Cards))
	}
	sent, err := json.Marshal(gotBotMsg.Cards)
	if err != nil {
		t.Fatal(err)
	}
	cards := string(sent)
	if strings.Count(cards, "token=b1.") != 4 || strings.Contains(cards, "spoof") || strings.Contains(cards, "never-store") || strings.Count(cards, `"_meta":{"intelligence/review":{"embedURL":`) != 4 || strings.Count(cards, `"embedURL"`) != 4 {
		t.Error("expected one server-issued review address per card in metadata only")
	}
	if strings.Contains(cards, bobProp) {
		t.Fatalf("the stream minted a cross-account embedURL for proposal %s", bobProp)
	}
	if strings.Contains(cards, "figma") {
		t.Fatal("the stream hydrated the unsupported server figma, a dead iframe")
	}
	for _, want := range []string{
		"/api/bots/mcp/resource?server=intelligence",
		"/embed/workflow-proposals/" + annProp + "?token=",
		"/embed/signoffs/" + annRun + "?ask=",
		"/embed/workflow-schedules/" + annSched + "?token=",
		"/embed/agent-tokens/" + annTok + "?token=",
	} {
		if !strings.Contains(cards, want) {
			t.Errorf("the stream's cards lack %q: %s", want, cards)
		}
	}

	// Bob cannot view ann's bot.
	if rec := call(t, h, http.MethodGet, "/bots/chief", "", nil, bobSession); rec.Code != http.StatusNotFound {
		t.Fatalf("bob GET /bots/chief = %d, want 404", rec.Code)
	}
}

func TestBotMCPResourceAndToolsCallProxy(t *testing.T) {
	t.Parallel()
	// Mock PDW MCP server implementing standard resources/read, tools/list, and tools/call.
	pdwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "Bearer pdw-test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "resources/read":
			var p struct {
				URI string `json:"uri"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.URI != "ui://pdw/mutation" {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": mcpResourceNotFound, "message": "not found"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"contents": []any{map[string]any{
						"uri":      "ui://pdw/mutation",
						"mimeType": "text/html;profile=mcp-app",
						"text":     "<!doctype html><html><body>PDW Mutation App</body></html>",
						"_meta": map[string]any{
							"ui": map[string]any{
								"csp": map[string]any{
									"frameDomains": []string{"https://pdw.example.com", "javascript:alert(1)"},
								},
							},
						},
					}},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []any{
						map[string]any{
							"name":        "mutation_review_status",
							"annotations": map[string]any{"readOnlyHint": true},
							"_meta":       map[string]any{"ui": map[string]any{"visibility": []string{"model", "app"}}},
						},
						map[string]any{
							"name":        "propose_mutation",
							"annotations": map[string]any{"readOnlyHint": false},
							"_meta":       map[string]any{"ui": map[string]any{"visibility": []string{"model", "app"}}},
						},
						map[string]any{
							"name":        "model_only_read",
							"annotations": map[string]any{"readOnlyHint": true},
							"_meta":       map[string]any{"ui": map[string]any{"visibility": []string{"model"}}},
						},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"isError":           false,
					"structuredContent": map[string]any{"tool": p.Name, "status": "pending"},
					"content":           []any{map[string]any{"type": "text", "text": `{"status":"pending"}`}},
				},
			})
		}
	}))
	defer pdwSrv.Close()

	h, _ := dbServerWithPublicURL(t, "https://intelligence.example.com", func(c *Config) {
		c.PDWURL = pdwSrv.URL
		c.PDWKey = "pdw-test-key"
		c.PDWAccount = "someone"
	})
	ts := h.(*testServer)
	bob := extraAccountFor(t, ts, "bob")
	bobSession := sessionFor(t, ts.store, bob)

	// 1. Unauthenticated resource read is refused (401).
	if rec := call(t, anon(h), http.MethodGet, "/api/bots/mcp/resource?server=intelligence&uri=ui://intelligence/review", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth resource = %d, want 401", rec.Code)
	}

	// 2. Intelligence first-party resource read returns review app with strict CSP.
	rec := get(t, h, "/api/bots/mcp/resource?server=intelligence&uri=ui://intelligence/review", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET intelligence resource = %d %s", rec.Code, rec.Body)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"sandbox allow-scripts allow-forms;", "form-action 'none'", "default-src 'none'", "connect-src 'none'", "frame-src https://intelligence.example.com", "frame-ancestors 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("intelligence CSP %q missing %q", csp, want)
		}
	}
	if !strings.Contains(rec.Body.String(), `data-embed-origin="https://intelligence.example.com"`) {
		t.Errorf("intelligence resource missing data-embed-origin")
	}

	// 3. PDW resource read proxies standard MCP resources/read with opaque-origin sandbox CSP.
	rec = get(t, h, "/api/bots/mcp/resource?server=pdw&uri=ui://pdw/mutation", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "PDW Mutation App") {
		t.Fatalf("GET pdw resource = %d %s", rec.Code, rec.Body)
	}
	pdwCSP := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"sandbox allow-scripts allow-forms;", "frame-src https://pdw.example.com;", "img-src data:;"} {
		if !strings.Contains(pdwCSP, want) {
			t.Errorf("pdw CSP %q missing %q", pdwCSP, want)
		}
	}
	if strings.Contains(pdwCSP, "allow-same-origin") || strings.Contains(pdwCSP, "javascript:") {
		t.Errorf("pdw CSP unsafe: %q", pdwCSP)
	}
	// Bob (not PDWAccount) cannot read PDW resources.
	if rec := call(t, h, http.MethodGet, "/api/bots/mcp/resource?server=pdw&uri=ui://pdw/mutation", "", nil, bobSession); rec.Code != http.StatusNotFound {
		t.Fatalf("bob GET pdw resource = %d, want 404", rec.Code)
	}

	// 4. POST /api/bots/mcp/tools/call: intelligence allows only the review card's own reads, exactly as
	// they are written.
	read := func(query string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{"server": "intelligence", "name": "query", "arguments": map[string]any{"query": query, "limit": 5000}})
		return call(t, h, http.MethodPost, "/api/bots/mcp/tools/call", string(body), sameOriginFetch)
	}
	const noRow = "11111111-2222-4333-8444-555555555555"
	if len(reviewReads) != 8 {
		t.Errorf("the card has %d reads, want 8", len(reviewReads))
	}
	for name := range reviewReads {
		b, err := reviewReadFiles.ReadFile("ts/mcp_reads/" + name + ".sql")
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Replace(string(b), "$ASK", "7", 1)
		good := strings.Replace(text, "$ID", noRow, 1)
		if rec := read(good); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"isError":false`) || !strings.Contains(rec.Body.String(), `"rowCount":0`) {
			t.Errorf("%s = %d %s", name, rec.Code, rec.Body)
		}
		for what, changed := range map[string]string{
			"no id":             text,
			"an id that is not": strings.Replace(text, "$ID", "' OR true --", 1),
			"a statement more":  good + "; SELECT 1",
			"a comment more":    good + " -- x",
			"another limit":     strings.Replace(good, "LIMIT 1", "LIMIT 100", 1),
			"upper case":        strings.ToUpper(good),
		} {
			if changed == good {
				continue
			}
			if rec := read(changed); rec.Code != http.StatusForbidden {
				t.Errorf("%s with %s = %d, want 403", name, what, rec.Code)
			}
		}
	}
	for _, query := range []string{"", "SELECT 1 AS n", "SELECT id FROM sessions", "SELECT /* mcp-app:run */ body FROM bot_messages"} {
		if rec := read(query); rec.Code != http.StatusForbidden {
			t.Errorf("%q = %d, want 403", query, rec.Code)
		}
	}
	rec = call(t, h, http.MethodPost, "/api/bots/mcp/tools/call", `{"server":"intelligence","name":"propose_mutation","arguments":{}}`, sameOriginFetch)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("intelligence write tool = %d, want 403", rec.Code)
	}

	// 5. POST /api/bots/mcp/tools/call: pdw allows only app-visible read-only tools.
	rec = call(t, h, http.MethodPost, "/api/bots/mcp/tools/call", `{"server":"pdw","name":"mutation_review_status","arguments":{"id":"mut-1"}}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"mutation_review_status"`) {
		t.Fatalf("pdw read-only app tool = %d %s", rec.Code, rec.Body)
	}
	for _, blocked := range []string{"propose_mutation", "model_only_read", "unknown_tool"} {
		rec = call(t, h, http.MethodPost, "/api/bots/mcp/tools/call", `{"server":"pdw","name":"`+blocked+`","arguments":{}}`, sameOriginFetch)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("pdw blocked tool %q = %d, want 403", blocked, rec.Code)
		}
	}
}

// With PDW_URL and PDW_KEY set but no PDW_ACCOUNT, no account may reach the operator's PDW MCP
// server through Bot Chat (voice memos refuse the same way), so the proxy fails closed.
func TestBotMCPPDWProxyRequiresNamedPDWAccount(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	pdwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "should not be called", http.StatusTeapot)
	}))
	defer pdwSrv.Close()
	h, _ := dbServerWithPublicURL(t, "https://intelligence.example.com", func(c *Config) {
		c.PDWURL = pdwSrv.URL
		c.PDWKey = "pdw-test-key"
	})
	if rec := get(t, h, "/api/bots/mcp/resource?server=pdw&uri=ui://pdw/mutation", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET pdw resource without PDW_ACCOUNT = %d, want 404", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/mcp/tools/call", `{"server":"pdw","name":"mutation_review_status","arguments":{}}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("POST pdw tools/call without PDW_ACCOUNT = %d, want 404", rec.Code)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("PDW MCP server called %d times, want 0", n)
	}
}

// TestBotChatCardPanelsRefuse: the panel a waiting card frames at once still decides nothing for
// another site, without its signed link, with a link of another request or one that has ended, or on
// the signed-in routes without a session. Each request then waits as before.
func TestBotChatCardPanelsRefuse(t *testing.T) {
	t.Parallel()
	s := waitingCardServer(t)
	key := deriveEmbedSignKey(Config{EmbedSigningKey: []byte("test-embed-signing-key-32-bytes!!")})
	now := time.Now()
	link := func(scope, id string, expires time.Time) string {
		sig := embedTokenMAC(key, scope, s.AccountID, id, now.UnixMilli(), expires.Unix())
		return fmt.Sprintf("v1.%d.%d.%d.%s", s.AccountID, now.UnixMilli(), expires.Unix(), base64.RawURLEncoding.EncodeToString(sig))
	}
	for kind, p := range map[string]struct{ page, form, api string }{
		"run":      {"/embed/workflow-proposals/", "/embed/form/workflow-proposals/", "/api/workflow-proposals/"},
		"schedule": {"/embed/workflow-schedules/", "/embed/form/workflow-schedules/", "/api/workflow-schedules/"},
		"token":    {"/embed/agent-tokens/", "/embed/form/agent-tokens/", "/api/agent-tokens/"},
		"signoff":  {"/embed/signoffs/", "/embed/form/signoffs/", ""},
	} {
		c := s.Card(t, kind, "short", "")
		before, scope, query := s.Decided(t, c), embedScopeProposal, ""
		switch kind {
		case "schedule":
			scope = embedScopeSchedule
		case "token":
			scope = embedScopeAgentToken
		case "signoff":
			ask := s.ScanID(t, `SELECT id::text FROM workflow_run_events WHERE run_id = $1::uuid AND kind = 'ask'`, c.ID)
			scope, query = signoffScope(parseAsk(ask)), "&ask="+ask
		}
		good := link(scope, c.ID, now.Add(time.Hour))
		page := func(tok string) string {
			rec := call(t, anon(s.Handler), http.MethodGet, p.page+c.ID+"?compact=1"+query+"&token="+url.QueryEscape(tok), "", nil)
			return rec.Body.String()
		}
		shown := page(good)
		if !strings.Contains(shown, `data-action="approve"`) {
			t.Fatalf("%s: a good link shows no Approve: %s", kind, shown)
		}
		_, version, _ := strings.Cut(shown, `name="version" value="`)
		version, _, _ = strings.Cut(version, `"`)
		form := func(tok string) string {
			fields := url.Values{"token": {tok}, "compact": {"1"}}
			if kind == "run" {
				fields.Set("revision", "1")
			} else {
				fields.Set("version", version)
			}
			if kind == "signoff" {
				fields.Set("password", testPassword)
			}
			return fields.Encode()
		}
		here := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": s.BaseURL, "Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}
		elsewhere := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}
		ended := link(scope, c.ID, now.Add(-time.Minute))
		for name, try := range map[string]struct {
			tok     string
			headers map[string]string
			want    int
		}{
			"another site":         {good, elsewhere, http.StatusForbidden},
			"no link":              {"", here, http.StatusUnauthorized},
			"another request's":    {link(scope, "11111111-2222-4333-8444-555555555555", now.Add(time.Hour)), here, http.StatusUnauthorized},
			"a link that is ended": {ended, here, http.StatusUnauthorized},
		} {
			if rec := call(t, anon(s.Handler), http.MethodPost, p.form+c.ID+"/approve", form(try.tok), try.headers); rec.Code != try.want {
				t.Errorf("%s, %s: approve = %d %s, want %d", kind, name, rec.Code, rec.Body, try.want)
			}
		}
		if body := page(ended); strings.Contains(body, `data-action="approve"`) || !strings.Contains(body, `data-state="expired"`) {
			t.Errorf("%s: an ended link's panel: %s", kind, body)
		}
		if p.api != "" {
			if rec := call(t, anon(s.Handler), http.MethodPost, p.api+c.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: approve without a session = %d, want 401", kind, rec.Code)
			}
		}
		if after := s.Decided(t, c); after != before {
			t.Errorf("%s went from %q to %q", kind, before, after)
		}
	}
}

// A card is made from the transcript its host sent, though the store keeps its embed link without the
// token: whichever way the tool was called.
func TestBotCardsRenderFromAStoredTranscript(t *testing.T) {
	t.Parallel()
	h, _ := dbServerWithPublicURL(t, "https://intelligence.example.com", func(c *Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	ts := h.(*testServer)
	hostKey := keyOf(t, h, "host-1")
	prop, run, _, tok := seedCardTestTargets(t, ts, ts.acct.ID)
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, h, http.MethodPost, "/api/bots/chief/messages", `{"text":"Show pending reviews"}`, sameOriginFetch)
	var msg bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &msg)
	if _, err := (&bot.Store{DB: ts.d.Owner}).StartTurn(t.Context(), ts.acct.ID, msg.TurnID, "host-1", "ag-1"); err != nil {
		t.Fatal(err)
	}
	needsExec(t, ts.d, `INSERT INTO hosts (name, last_seen) VALUES ('host-1', now()) ON CONFLICT DO NOTHING`)
	needsExec(t, ts.d, `INSERT INTO workspaces (host, id) VALUES ('host-1', 'ws-1') ON CONFLICT DO NOTHING`)
	needsExec(t, ts.d, `INSERT INTO agents (host, id, workspace_id) VALUES ('host-1', 'ag-1', 'ws-1') ON CONFLICT DO NOTHING`)

	const madeUp = "Zz9_"
	token := "v1.7.1700000000000.1700086400." + strings.Repeat(madeUp, 10) + "Zz9"
	origin := "https://intelligence.example.com"
	items := []map[string]any{
		{"type": "tool_call", "name": "mcp__intelligence__show_proposal", "status": "completed",
			"mcp": map[string]any{"server": "intelligence", "tool": "show_proposal"},
			"detail": map[string]any{"type": "unknown", "output": map[string]any{"output": map[string]any{
				"id": prop, "approvalURL": origin + "/workflow-proposals/" + prop, "embedURL": origin + "/embed/workflow-proposals/" + prop + "?token=" + token}}}},
		{"type": "tool_call", "name": "Bash", "status": "completed", "detail": map[string]any{"type": "shell",
			"command": `pdw call intelligence__show_agent_token --data '{"id":"` + tok + `"}'`,
			"output":  `{"id":"` + tok + `","agentTokenURL":"` + origin + `/agent-tokens#token-` + tok + `","embedURL":"` + origin + `/embed/agent-tokens/` + tok + `?token=` + token + `"}`}},
		{"type": "tool_call", "name": "Bash", "status": "completed", "detail": map[string]any{"type": "shell",
			"command": `pdw call intelligence__show_signoff --data '{"id":"` + run + `"}'`,
			"output":  `{"id":"` + run + `","signoffURL":"` + origin + `/workflow-runs/` + run + `","embedURL":"` + origin + `/embed/signoffs/` + run + `?ask=7\u0026token=` + token + `"}`}},
	}
	batch := hostclient.TranscriptBatch{Host: "host-1", AgentID: "ag-1", Epoch: "ep1", Replace: true}
	for i, item := range items {
		b, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		batch.Entries = append(batch.Entries, hostclient.TranscriptEntry{SeqStart: i + 1, SeqEnd: i + 1, Provider: "claude", At: time.Now(), Item: b})
	}
	if err := fleet.New(ts.d.Owner).StoreTranscript(t.Context(), batch, time.Now()); err != nil {
		t.Fatal(err)
	}
	rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+msg.TurnID+"/reply", `{"text":"Here they are."}`, hostJSON(hostKey))
	if rec.Code != http.StatusCreated {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if got := needsValue[string](t, ts.d, `SELECT string_agg(tool_result->>'id', ' ' ORDER BY created_at, id) FROM bot_mcp_app_invocations`); len(strings.Fields(got)) != 3 ||
		!strings.Contains(got, prop) || !strings.Contains(got, tok) || !strings.Contains(got, run) {
		t.Errorf("cards are for %q, want %s, %s and %s", got, prop, tok, run)
	}
	if kept := needsValue[int](t, ts.d, `SELECT (SELECT count(*) FROM transcript_entries WHERE item::text LIKE '%Zz9\_%')::int +
		(SELECT count(*) FROM bot_mcp_app_invocations WHERE tool_result::text LIKE '%Zz9\_%' OR tool_result::text LIKE '%token=%')::int`); kept != 0 {
		t.Errorf("%d rows keep an embed token", kept)
	}
}

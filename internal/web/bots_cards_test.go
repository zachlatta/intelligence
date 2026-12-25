package web

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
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

func insertTestToolCall(t *testing.T, ts *testServer, host, agentID string, seq int, item any) {
	t.Helper()
	b, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen) VALUES ($1, now()) ON CONFLICT DO NOTHING`, host); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ($1, $2, 'e1', now()) ON CONFLICT DO NOTHING`, host, agentID); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.d.Owner.Exec(t.Context(), `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item) VALUES ($1, $2, $3, $3, $4::jsonb)`,
		host, agentID, seq, string(b)); err != nil {
		t.Fatal(err)
	}
}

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
	insertTestToolCall(t, ts, "host-1", "ag-1", 1, map[string]any{
		"type": "tool_call", "name": "mcp__intelligence__show_proposal",
		"mcp":    map[string]any{"server": "intelligence", "tool": "show_proposal"},
		"status": "completed",
		"detail": map[string]any{"type": "unknown", "output": map[string]any{
			"output": map[string]any{
				"id": annProp, "approvalURL": "https://intelligence.example.com/workflow-proposals/" + annProp,
				"embedURL": "https://intelligence.example.com/embed/workflow-proposals/" + annProp + "?token=never-store",
			},
		}},
	})
	insertTestToolCall(t, ts, "host-1", "ag-1", 2, map[string]any{
		"type": "tool_call", "name": "show_signoff", "status": "completed",
		"detail": map[string]any{"type": "mcp", "output": map[string]any{
			"id": annRun, "signoffURL": "https://intelligence.example.com/workflow-runs/" + annRun,
		}},
	})
	insertTestToolCall(t, ts, "host-1", "ag-1", 3, map[string]any{
		"type": "tool_call", "name": "show_schedule", "status": "completed",
		"detail": map[string]any{"type": "mcp", "output": map[string]any{
			"id": annSched, "scheduleURL": "https://intelligence.example.com/schedules/" + annSched,
		}},
	})
	insertTestToolCall(t, ts, "host-1", "ag-1", 4, map[string]any{
		"type": "tool_call", "name": "Bash", "status": "completed",
		"detail": map[string]any{
			"type":    "shell",
			"command": `pdw call intelligence__show_agent_token --data '{"id":"` + annTok + `"}'`,
			"output":  `{"id":"` + annTok + `","agentTokenURL":"https://intelligence.example.com/agent-tokens#token-` + annTok + `"}`,
		},
	})
	insertTestToolCall(t, ts, "host-1", "ag-1", 5, map[string]any{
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
		if strings.Contains(strings.ToLower(p), "embedurl") || strings.Contains(p, "never-store") || strings.Contains(p, "token=") {
			t.Fatalf("stored tool_result leaked embedURL/token: %s", p)
		}
		stored = append(stored, p)
	}
	if len(stored) != 4 {
		t.Fatalf("stored invocations = %d, want 4 (no page card, no cross-account proposal): %v", len(stored), stored)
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
	for _, want := range []string{"default-src 'none'", "connect-src 'none'", "frame-src https://intelligence.example.com", "frame-ancestors 'self'"} {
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

	// 4. POST /api/bots/mcp/tools/call: intelligence allows only read-only query.
	rec = call(t, h, http.MethodPost, "/api/bots/mcp/tools/call", `{"server":"intelligence","name":"query","arguments":{"query":"SELECT 1 AS n"}}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rowCount":1`) {
		t.Fatalf("intelligence query = %d %s", rec.Code, rec.Body)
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

const botChatMCPAppBrowserEnv = "BOT_CHAT_MCP_APP_BROWSER"

func botChatMCPAppBrowserRequired(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "", "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

type uvPlaywrightRunner struct {
	uvBin   string
	env     []string
	require bool
}

func (r uvPlaywrightRunner) bin() (string, error) {
	uvBin := r.uvBin
	if uvBin == "" {
		uvBin = "uv"
	}
	return exec.LookPath(uvBin)
}

func (r uvPlaywrightRunner) cmdEnv() []string {
	if r.env != nil {
		return r.env
	}
	return os.Environ()
}

// check verifies uv and an offline-cached Playwright package are available without
// downloading anything from PyPI or fetching Python.
func (r uvPlaywrightRunner) check(ctx context.Context) (skipped bool, reason string, err error) {
	uvPath, err := r.bin()
	if err != nil {
		if r.require {
			return false, "", fmt.Errorf("uv not available (%s set): %w", botChatMCPAppBrowserEnv, err)
		}
		return true, "uv not available", nil
	}
	probe := exec.CommandContext(ctx, uvPath, "run", "--offline", "--no-python-downloads", "--with", "playwright", "python", "-c", "import playwright")
	probe.Env = r.cmdEnv()
	out, err := probe.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if r.require {
			return false, msg, fmt.Errorf("playwright not cached offline for uv (%s set; provision with 'uv run --with playwright playwright install chromium'): %w\n%s",
				botChatMCPAppBrowserEnv, err, msg)
		}
		return true, fmt.Sprintf("playwright not cached offline for uv: %s", msg), nil
	}
	return false, "", nil
}

// runDriver runs script under uv offline with Playwright. Exit 77 skips unless require is set;
// any other non-zero exit always fails so broken approvals or drivers are never hidden.
func (r uvPlaywrightRunner) runDriver(ctx context.Context, script string, args ...string) (skipped bool, output string, err error) {
	uvPath, err := r.bin()
	if err != nil {
		if r.require {
			return false, "", fmt.Errorf("uv not available (%s set): %w", botChatMCPAppBrowserEnv, err)
		}
		return true, "uv not available", nil
	}
	cmdArgs := append([]string{"run", "--offline", "--no-python-downloads", "--with", "playwright", "python", script}, args...)
	cmd := exec.CommandContext(ctx, uvPath, cmdArgs...)
	cmd.Env = r.cmdEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			msg := strings.TrimSpace(string(out))
			if r.require {
				return false, string(out), fmt.Errorf("playwright/chromium unavailable (%s set; provision with 'uv run --with playwright playwright install chromium'): %s",
					botChatMCPAppBrowserEnv, msg)
			}
			return true, fmt.Sprintf("playwright/chromium unavailable: %s", msg), nil
		}
		return false, string(out), fmt.Errorf("bot chat MCP app browser test failed: %w\n%s", err, out)
	}
	return false, string(out), nil
}

func (r uvPlaywrightRunner) run(ctx context.Context, script string, args ...string) (skipped bool, output string, err error) {
	if skipped, reason, err := r.check(ctx); err != nil || skipped {
		return skipped, reason, err
	}
	return r.runDriver(ctx, script, args...)
}

// TestBotChatMCPAppApprovalBrowser runs testdata/bot_chat_mcp_app_browser.py in headless Chromium
// against a local test server to verify same-origin and cross-origin inline MCP App approval in
// Bot Chat. It always runs uv offline so clean or disconnected environments skip without
// downloading dependencies. Set BOT_CHAT_MCP_APP_BROWSER=1 to require it to run and fail if uv,
// cached Playwright, or Chromium is missing (provision once with
// "uv run --with playwright playwright install chromium").
func TestBotChatMCPAppApprovalBrowser(t *testing.T) {
	t.Parallel()
	runner := uvPlaywrightRunner{require: botChatMCPAppBrowserRequired(os.Getenv(botChatMCPAppBrowserEnv))}
	if skipped, reason, err := runner.check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	baseIP := "http://" + addr
	_, port, _ := net.SplitHostPort(addr)
	baseHost := "http://localhost:" + port

	h, d := dbServerWithPublicURL(t, baseIP, func(c *Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	ts := h.(*testServer)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	hostKey := keyOf(t, h, "host-1")
	botsStore := &bot.Store{DB: d.Owner}

	seedBotWithAgentToken := func(slug string) string {
		_, _, _, tokID := seedCardTestTargets(t, ts, ts.acct.ID)
		rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create bot %s = %d %s", slug, rec.Code, rec.Body)
		}
		rec = call(t, h, http.MethodPost, "/api/bots/"+slug+"/messages", `{"text":"Show token request"}`, sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("post msg %s = %d %s", slug, rec.Code, rec.Body)
		}
		var userMsg bot.Message
		decodeBotBody(t, rec.Body.Bytes(), &userMsg)
		agentID := "ag-" + slug
		if _, err := botsStore.StartTurn(t.Context(), ts.acct.ID, userMsg.TurnID, "host-1", agentID); err != nil {
			t.Fatal(err)
		}
		insertTestToolCall(t, ts, "host-1", agentID, 1, map[string]any{
			"type": "tool_call", "name": "mcp__intelligence__show_agent_token",
			"mcp":    map[string]any{"server": "intelligence", "tool": "show_agent_token"},
			"status": "completed",
			"detail": map[string]any{
				"type": "unknown",
				"output": map[string]any{
					"output": map[string]any{
						"id":            tokID,
						"agentTokenURL": baseIP + "/agent-tokens#token-" + tokID,
					},
				},
			},
		})
		rec = call(t, anon(h), http.MethodPost, "/api/bot-turns/"+userMsg.TurnID+"/reply", `{"text":"Please review this agent token request."}`, hostJSON(hostKey))
		if rec.Code != http.StatusCreated {
			t.Fatalf("reply %s = %d %s", slug, rec.Code, rec.Body)
		}
		return tokID
	}

	tokSame := seedBotWithAgentToken("chief-same")
	tokCross := seedBotWithAgentToken("chief-cross")

	skipped, out, err := runner.runDriver(t.Context(),
		filepath.Join("testdata", "bot_chat_mcp_app_browser.py"), baseIP, baseHost, "someone", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Logf("bot chat MCP app browser approval passed (same-origin and cross-origin): %s", strings.TrimSpace(out))
	for name, tokID := range map[string]string{"same-origin": tokSame, "cross-origin": tokCross} {
		var status string
		if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM agent_approval_tokens WHERE id = $1`, tokID).Scan(&status); err != nil || status != "approved" {
			t.Errorf("%s token %s status = %q %v, want approved", name, tokID, status, err)
		}
	}
}

// TestBotChatApprovalCardsBrowser verifies all 4 approval card types (proposal, schedule, sign-off,
// agent token) in Bot Chat at 412x915 and desktop: <=400px height before decision, side-by-side
// Not now / Approve with Approve the only filled button, no full IDs / Z times / raw JSON outside
// Details, live folding within 5s when decided elsewhere, 1-tap Revoke, password step-up error
// recovery, and /workflow-proposals unaffected.
func TestBotChatApprovalCardsBrowser(t *testing.T) {
	t.Parallel()
	runner := uvPlaywrightRunner{require: botChatMCPAppBrowserRequired(os.Getenv(botChatMCPAppBrowserEnv))}
	if skipped, reason, err := runner.check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	h, d := dbServerWithPublicURL(t, baseURL, func(c *Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	ts := h.(*testServer)
	watched := watchServer(t, anon(h))
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: watched}}
	srv.Start()
	t.Cleanup(srv.Close)

	hostKey := keyOf(t, h, "host-1")
	report := wfReport()
	if ack := openStream(t, h, "host-1").call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &report}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	_, runID, schedID, tokID := seedCardTestTargets(t, ts, ts.acct.ID)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET orchestrator_id = 'ag-signoff' WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	// Create a valid workflow and run proposal via the real APIs so Approve starts a run cleanly.
	wfRec := call(t, h, http.MethodPost, "/api/workflows",
		`{"name":"Docs Sync","description":"Sync docs","definition":{"trigger":"task","host":"host-1","project":{"mode":"fixed","directory":"/w/docs"},"orchestrator":{"provider":"claude","model":"claude-opus-5-5","instructions":"Run the docs sync."},"steps":[{"id":"signoff","title":"Human sign-off","kind":"signoff","instructions":"Review and sign off."}]}}`, sameOriginFetch)
	if wfRec.Code != http.StatusCreated {
		t.Fatalf("create workflow = %d %s", wfRec.Code, wfRec.Body)
	}
	var wfResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(wfRec.Body.Bytes(), &wfResp); err != nil || wfResp.ID == "" {
		t.Fatalf("decode workflow id: %v %s", err, wfRec.Body)
	}
	propRec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"run","workflowId":"`+wfResp.ID+`","summary":"Ship docs update","input":"Update README","host":"host-1"}`, hostJSON(hostKey))
	if propRec.Code != http.StatusCreated {
		t.Fatalf("create run proposal = %d %s", propRec.Code, propRec.Body)
	}
	var propResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(propRec.Body.Bytes(), &propResp); err != nil || propResp.ID == "" {
		t.Fatalf("decode proposal id: %v %s", err, propRec.Body)
	}
	propID := propResp.ID
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"cards-bot","name":"Cards Bot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)

	type cardSeed struct {
		body, tool, result string
	}
	seeds := []cardSeed{
		{"Proposal card", "show_proposal", `{"id":"` + propID + `","approvalURL":"` + baseURL + `/workflow-proposals/` + propID + `"}`},
		{"Schedule card", "show_schedule", `{"id":"` + schedID + `","scheduleURL":"` + baseURL + `/schedules/` + schedID + `"}`},
		{"Signoff card", "show_signoff", `{"id":"` + runID + `","signoffURL":"` + baseURL + `/workflow-runs/` + runID + `"}`},
		{"Token card", "show_agent_token", `{"id":"` + tokID + `","agentTokenURL":"` + baseURL + `/agent-tokens#token-` + tokID + `"}`},
	}
	for i, s := range seeds {
		if _, err := d.Owner.Exec(t.Context(), `WITH m AS (
				INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
				VALUES ($1, $2, $3, 'bot', 'bot', 'seed', $4, now() - $5 * interval '1 minute') RETURNING *
			)
			INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
			SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', $6, $7::jsonb FROM m`,
			ts.acct.ID, b.ID, b.DefaultThreadID, s.body, len(seeds)-i, s.tool, s.result); err != nil {
			t.Fatal(err)
		}
	}

	// Give the plain schedule the same name as its workflow so the card has only its few facts (Computer, Limit, Input).
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_schedules SET name = 'Factory Task' WHERE id = $1`, schedID); err != nil {
		t.Fatal(err)
	}
	// Seed whole-request-bot with the 5 requests with more than a few facts, shown whole at 412x915:
	// 1) long prompt, 2) prompt with dependency, 3) bot change whose summary omits a change,
	// 4) permission with many workflows, 5) long sign-off question.
	rgRec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"whole-request-bot","name":"Whole Request Bot","role":"Initial bot role.","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if rgRec.Code != http.StatusCreated {
		t.Fatalf("create whole-request-bot = %d %s", rgRec.Code, rgRec.Body)
	}
	var rgBot bot.Bot
	decodeBotBody(t, rgRec.Body.Bytes(), &rgBot)

	longPrompt := strings.Repeat("Check every billing edge case and verify the report before sending. ", 30) + "FINAL_PROMPT_LINE_99"
	longPropRec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"run","workflowId":"`+wfResp.ID+`","summary":"Long prompt run","input":"`+longPrompt+`","host":"host-1"}`, hostJSON(hostKey))
	if longPropRec.Code != http.StatusCreated {
		t.Fatalf("create long prompt proposal = %d %s", longPropRec.Code, longPropRec.Body)
	}
	var longPropResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(longPropRec.Body.Bytes(), &longPropResp)

	depPropRec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"run","workflowId":"`+wfResp.ID+`","summary":"Dependent run","input":"DEP_PROMPT_BODY","host":"host-1","dependsOn":["`+propID+`"]}`, hostJSON(hostKey))
	if depPropRec.Code != http.StatusCreated {
		t.Fatalf("create dep proposal = %d %s", depPropRec.Code, depPropRec.Body)
	}
	var depPropResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(depPropRec.Body.Bytes(), &depPropResp)

	botUpdRec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"bot_update","botSlug":"whole-request-bot","summary":"Update bot description","bot":{"name":"Whole Request Bot","role":"UNMENTIONED_ROLE_CHANGE","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}}`, hostJSON(hostKey))
	if botUpdRec.Code != http.StatusCreated {
		t.Fatalf("create bot_update proposal = %d %s", botUpdRec.Code, botUpdRec.Body)
	}
	var botUpdResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(botUpdRec.Body.Bytes(), &botUpdResp)

	var wfIDs []string
	for _, name := range []string{"Workflow One Alpha", "Workflow Two Beta", "Workflow Three Gamma", "Workflow Four Delta"} {
		var id string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflows (account_id, name, description, version, created_at, updated_at)
			VALUES ($1, $2, '', 1, now(), now()) RETURNING id::text`, ts.acct.ID, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at)
			VALUES ($1, $2::uuid, 1, '{"project":{"mode":"fixed","directory":"/w/docs"},"steps":[{"title":"Step"}]}'::jsonb, now())`, ts.acct.ID, id); err != nil {
			t.Fatal(err)
		}
		wfIDs = append(wfIDs, id)
	}
	var manyWfTokID string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO agent_approval_tokens
		(account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_workflow_ids, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
		VALUES ($1, 'host-1', 'ag-2', 'Run scheduled checks across four workflows', 'workflows', '', $2, ARRAY['approve','launch'], 3600, 'claim-many-wf', now() + interval '1 hour', now())
		RETURNING id::text`, ts.acct.ID, wfIDs).Scan(&manyWfTokID); err != nil {
		t.Fatal(err)
	}

	var longSignoffRunID string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, orchestrator_id, title, input, step, status, created_at, updated_at)
		VALUES ($1, $2::uuid, 1, 'host-1', 'ag-signoff-2', 'Release verification', 'Verify release', 0, 'waiting', now(), now()) RETURNING id::text`, ts.acct.ID, wfResp.ID).Scan(&longSignoffRunID); err != nil {
		t.Fatal(err)
	}
	longAsk := strings.Repeat("Please review all migration steps, rollback checks, and release notes carefully before approving. ", 8) + "FINAL_SIGNOFF_CLAUSE_88"
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, kind, step, text, at)
		VALUES ($1, $2::uuid, 'ask', 0, $3, now())`, ts.acct.ID, longSignoffRunID, longAsk); err != nil {
		t.Fatal(err)
	}

	rgSeeds := []cardSeed{
		{"Long prompt card", "show_proposal", `{"id":"` + longPropResp.ID + `","approvalURL":"` + baseURL + `/workflow-proposals/` + longPropResp.ID + `"}`},
		{"Dep prompt card", "show_proposal", `{"id":"` + depPropResp.ID + `","approvalURL":"` + baseURL + `/workflow-proposals/` + depPropResp.ID + `"}`},
		{"Bot update card", "show_proposal", `{"id":"` + botUpdResp.ID + `","approvalURL":"` + baseURL + `/workflow-proposals/` + botUpdResp.ID + `"}`},
		{"Many workflows token card", "show_agent_token", `{"id":"` + manyWfTokID + `","agentTokenURL":"` + baseURL + `/agent-tokens#token-` + manyWfTokID + `"}`},
		{"Long signoff card", "show_signoff", `{"id":"` + longSignoffRunID + `","signoffURL":"` + baseURL + `/workflow-runs/` + longSignoffRunID + `"}`},
	}
	for i, s := range rgSeeds {
		if _, err := d.Owner.Exec(t.Context(), `WITH m AS (
				INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
				VALUES ($1, $2, $3, 'bot', 'bot', 'seed', $4, now() - $5 * interval '1 minute') RETURNING *
			)
			INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
			SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', $6, $7::jsonb FROM m`,
			ts.acct.ID, rgBot.ID, rgBot.DefaultThreadID, s.body, len(rgSeeds)-i, s.tool, s.result); err != nil {
			t.Fatal(err)
		}
	}

	// Seed signoff-states-bot for M2 browser tests (approved+advanced/succeeded, approved+failed,
	// approved+canceled, replied-only, canceled-only).
	soRec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"signoff-states-bot","name":"Signoff States Bot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if soRec.Code != http.StatusCreated {
		t.Fatalf("create signoff-states-bot = %d %s", soRec.Code, soRec.Body)
	}
	var soBot bot.Bot
	decodeBotBody(t, soRec.Body.Bytes(), &soBot)
	seedSignoffCase := func(title, status string, step int, events []string, idx int) {
		var rID string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, orchestrator_id, title, input, step, status, created_at, updated_at, finished_at)
			VALUES ($1, $2::uuid, 1, 'host-1', 'ag-so', $3, 'Run input', $4, $5, now() - interval '2 hours', now() - interval '10 minutes', CASE WHEN $5 IN ('succeeded','failed','canceled') THEN now() - interval '10 minutes' END)
			RETURNING id::text`, ts.acct.ID, wfResp.ID, title, step, status).Scan(&rID); err != nil {
			t.Fatal(err)
		}
		var askEvID int64
		for j, kind := range events {
			var evID int64
			if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, kind, step, text, at)
				VALUES ($1, $2::uuid, $3, 0, $4, now() - ($5 * interval '15 minutes')) RETURNING id`,
				ts.acct.ID, rID, kind, "event "+kind, len(events)-j+1).Scan(&evID); err != nil {
				t.Fatal(err)
			}
			if kind == "ask" {
				askEvID = evID
			}
		}
		resJSON := fmt.Sprintf(`{"id":%q,"askEventId":%d,"signoffURL":%q}`, rID, askEvID, baseURL+"/workflow-runs/"+rID)
		if _, err := d.Owner.Exec(t.Context(), `WITH m AS (
				INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
				VALUES ($1, $2, $3, 'bot', 'bot', 'seed', $4, now() - $5 * interval '1 minute') RETURNING *
			)
			INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
			SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', 'show_signoff', $6::jsonb FROM m`,
			ts.acct.ID, soBot.ID, soBot.DefaultThreadID, title, 10-idx, resJSON); err != nil {
			t.Fatal(err)
		}
	}
	seedSignoffCase("Approved then succeeded", "succeeded", 1, []string{"ask", "reply", "signoff_approved"}, 0)
	seedSignoffCase("Approved then failed", "failed", 1, []string{"ask", "reply", "signoff_approved"}, 1)
	seedSignoffCase("Approved then canceled", "canceled", 0, []string{"ask", "reply", "signoff_approved", "cancel"}, 2)
	seedSignoffCase("Replied without approving", "running", 0, []string{"ask", "reply"}, 3)
	seedSignoffCase("Canceled without approving", "canceled", 0, []string{"ask", "cancel"}, 4)

	args := []string{baseURL, "someone", testPassword, tokID, propID, schedID, runID, longPropResp.ID, depPropResp.ID}
	if shotDir := os.Getenv("APPROVAL_CARDS_SHOT_OUT"); shotDir != "" {
		args = append(args, shotDir)
	}
	skipped, out, err := runner.runWatched(t.Context(), watched, filepath.Join("testdata", "bot_chat_approval_cards_browser.py"), args...)
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Log(strings.TrimSpace(out))
}

// TestBotChatSecretSignoffBrowser runs testdata/bot_chat_secret_signoff_browser.py: the cards of one
// bot turn, captured from its transcript as in real use (a sign-off asking for secrets among them),
// in light and dark at 390 px and on a desktop. Every card and panel has the Bots page's own colours,
// nothing scrolls sideways, and the sign-off's secrets are given in the chat.
func TestBotChatSecretSignoffBrowser(t *testing.T) {
	t.Parallel()
	runner := uvPlaywrightRunner{require: botChatMCPAppBrowserRequired(os.Getenv(botChatMCPAppBrowserEnv))}
	if skipped, reason, err := runner.check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	h, d := dbServerWithPublicURL(t, baseURL, func(c *Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
		c.SecretBox = testSecretBox(t)
	})
	ts := h.(*testServer)
	watched := watchServer(t, anon(h))
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: watched}}
	srv.Start()
	t.Cleanup(srv.Close)

	hostKey, runID := setupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask."})
	if code, msg := moveAny(t, h, hostKey, runID, map[string]any{"move": "ask", "note": "Release the docs site?", "secrets": []map[string]any{
		{"name": "Deploy token", "purpose": "Publishes the docs site"}, {"name": "Signing key", "multiline": true},
	}}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	propID, _, schedID, tokID := seedCardTestTargets(t, ts, ts.acct.ID)
	for _, slug := range []string{"release-bot", "other-bot"} {
		if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
		}
	}
	rec := call(t, h, http.MethodPost, "/api/bots/release-bot/messages", `{"text":"What waits on me?"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post message = %d %s", rec.Code, rec.Body)
	}
	var asked bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &asked)
	if _, err := (&bot.Store{DB: d.Owner}).StartTurn(t.Context(), ts.acct.ID, asked.TurnID, "host-1", "ag-release"); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct{ tool, id, urlField, path string }{
		{"propose_mutation", propID, "approvalURL", "/workflow-proposals/" + propID},
		{"show_schedule", schedID, "scheduleURL", "/schedules/" + schedID},
		{"show_agent_token", tokID, "agentTokenURL", "/agent-tokens#token-" + tokID},
		{"show_signoff", runID, "signoffURL", "/workflow-runs/" + runID},
	} {
		insertTestToolCall(t, ts, "host-1", "ag-release", i+1, map[string]any{
			"type": "tool_call", "name": "mcp__intelligence__" + c.tool, "status": "completed",
			"mcp":    map[string]any{"server": "intelligence", "tool": c.tool},
			"detail": map[string]any{"type": "unknown", "output": map[string]any{"output": map[string]any{"id": c.id, c.urlField: baseURL + c.path}}},
		})
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+asked.TurnID+"/reply", `{"text":"These four wait on you."}`, hostJSON(hostKey)); rec.Code != http.StatusCreated {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}

	skipped, out, err := runner.runWatched(t.Context(), watched, filepath.Join("testdata", "bot_chat_secret_signoff_browser.py"),
		baseURL, "someone", testPassword, slotToken, slotPEM, os.Getenv("APPROVAL_CARDS_SHOT_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Log(strings.TrimSpace(out))
	if ev := signoffEvents(t, h, runID); ev != "ask,reply,signoff_approved" {
		t.Errorf("events = %s", ev)
	}
	for i, want := range []string{slotToken, slotPEM} {
		if _, got, msg := fetchSecretAs(t, h, hostKey, runID, secretIDs(t, d, runID)[i]); got != want {
			t.Errorf("secret %d stored as %q (%s), want %q", i, got, msg, want)
		}
	}
	var said string
	if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT string_agg(m::text, ' ') FROM bot_messages m) || (SELECT string_agg(i::text, ' ') FROM bot_mcp_app_invocations i) ||
		(SELECT string_agg(e::text, ' ') FROM transcript_entries e) || (SELECT string_agg(a::text, ' ') FROM signoff_inline_attempts a)`).Scan(&said); err != nil {
		t.Fatal(err)
	}
	assertNoLeak(t, d, runID, map[string]string{"the chat, its cards, transcript and attempts": said}, slotToken, "NEVER_LEAK_PEM", testPassword)
}

func TestBotChatMCPAppBrowserRunner(t *testing.T) {
	t.Parallel()

	t.Run("env_flag_parsing", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			in   string
			want bool
		}{
			{"", false},
			{"  ", false},
			{"0", false},
			{"false", false},
			{"FALSE", false},
			{"no", false},
			{"off", false},
			{"1", true},
			{"true", true},
			{"yes", true},
		} {
			if got := botChatMCPAppBrowserRequired(tc.in); got != tc.want {
				t.Errorf("botChatMCPAppBrowserRequired(%q) = %v, want %v", tc.in, got, tc.want)
			}
		}
	})

	t.Run("clean_home_uv_missing_playwright", func(t *testing.T) {
		t.Parallel()
		if _, err := exec.LookPath("uv"); err != nil {
			t.Skip("uv not available")
		}
		tmp := t.TempDir()
		env := []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + filepath.Join(tmp, "home"),
			"XDG_CACHE_HOME=" + filepath.Join(tmp, "xdg-cache"),
			"UV_CACHE_DIR=" + filepath.Join(tmp, "uv-cache"),
			"PLAYWRIGHT_BROWSERS_PATH=" + filepath.Join(tmp, "ms-playwright"),
		}

		// Ordinary run: skips cleanly without downloading when Playwright is not cached offline.
		skipped, out, err := (uvPlaywrightRunner{env: env}).run(t.Context(), filepath.Join("testdata", "bot_chat_mcp_app_browser.py"))
		if err != nil {
			t.Fatalf("optional clean-home run returned error: %v (out=%q)", err, out)
		}
		if !skipped {
			t.Fatalf("optional clean-home run skipped = false, want true (out=%q)", out)
		}

		// Explicitly requested run: fails meaningfully instead of skipping silently.
		skipped, out, err = (uvPlaywrightRunner{env: env, require: true}).run(t.Context(), filepath.Join("testdata", "bot_chat_mcp_app_browser.py"))
		if skipped {
			t.Fatalf("required clean-home run skipped = true, want false (out=%q)", out)
		}
		if err == nil {
			t.Fatalf("required clean-home run err = nil, want non-nil")
		}
	})

	t.Run("missing_uv", func(t *testing.T) {
		t.Parallel()
		missing := filepath.Join(t.TempDir(), "no-such-uv")
		skipped, _, err := (uvPlaywrightRunner{uvBin: missing}).run(t.Context(), "driver.py")
		if err != nil || !skipped {
			t.Fatalf("optional missing uv: skipped=%v err=%v, want skipped=true err=nil", skipped, err)
		}
		skipped, _, err = (uvPlaywrightRunner{uvBin: missing, require: true}).run(t.Context(), "driver.py")
		if skipped || err == nil {
			t.Fatalf("required missing uv: skipped=%v err=%v, want skipped=false err!=nil", skipped, err)
		}
	})

	writeStubUV := func(t *testing.T, driverExit int) (string, string) {
		t.Helper()
		dir := t.TempDir()
		logFile := filepath.Join(dir, "uv.log")
		uvBin := filepath.Join(dir, "uv")
		script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
has_offline=0
has_no_py=0
is_probe=0
for arg in "$@"; do
  case "$arg" in
    --offline) has_offline=1 ;;
    --no-python-downloads) has_no_py=1 ;;
    "import playwright") is_probe=1 ;;
  esac
done
if [ "$has_offline" -ne 1 ] || [ "$has_no_py" -ne 1 ]; then
  echo "missing offline flags: $*" >&2
  exit 99
fi
if [ "$is_probe" -eq 1 ]; then
  exit 0
fi
if [ %d -eq 0 ]; then
  echo "ok"
  exit 0
fi
echo "driver exit %d" >&2
exit %d
`, logFile, driverExit, driverExit, driverExit)
		// Hold ForkLock while the stub is open for writing so a process another parallel test
		// forks meanwhile cannot inherit the descriptor and make running it fail with
		// "text file busy" (as in deploy/devbox/unlock_test.go's copyExe).
		syscall.ForkLock.RLock()
		err := os.WriteFile(uvBin, []byte(script), 0o755)
		syscall.ForkLock.RUnlock()
		if err != nil {
			t.Fatal(err)
		}
		return uvBin, logFile
	}

	t.Run("working_browser_path", func(t *testing.T) {
		t.Parallel()
		uvBin, logFile := writeStubUV(t, 0)
		skipped, out, err := (uvPlaywrightRunner{uvBin: uvBin, require: true}).run(
			t.Context(), filepath.Join("testdata", "bot_chat_mcp_app_browser.py"),
			"http://127.0.0.1:12345", "http://localhost:12345", "someone", "test-pass",
		)
		if err != nil || skipped {
			t.Fatalf("working browser path: skipped=%v err=%v out=%q", skipped, err, out)
		}
		if strings.TrimSpace(out) != "ok" {
			t.Fatalf("working browser path output = %q, want ok", out)
		}
		logged, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected probe + driver invocations (2 lines), got %d:\n%s", len(lines), logged)
		}
		if !strings.Contains(lines[1], "bot_chat_mcp_app_browser.py") || !strings.Contains(lines[1], "http://localhost:12345") {
			t.Fatalf("driver invocation missing expected args: %q", lines[1])
		}
	})

	t.Run("chromium_unavailable_exit_77", func(t *testing.T) {
		t.Parallel()
		uvBin, _ := writeStubUV(t, 77)
		skipped, _, err := (uvPlaywrightRunner{uvBin: uvBin}).run(t.Context(), "driver.py")
		if err != nil || !skipped {
			t.Fatalf("optional exit 77: skipped=%v err=%v, want skipped=true err=nil", skipped, err)
		}
		skipped, _, err = (uvPlaywrightRunner{uvBin: uvBin, require: true}).run(t.Context(), "driver.py")
		if skipped || err == nil {
			t.Fatalf("required exit 77: skipped=%v err=%v, want skipped=false err!=nil", skipped, err)
		}
	})

	t.Run("broken_driver_or_approval_fails_even_when_optional", func(t *testing.T) {
		t.Parallel()
		uvBin, _ := writeStubUV(t, 1)
		for _, require := range []bool{false, true} {
			skipped, _, err := (uvPlaywrightRunner{uvBin: uvBin, require: require}).run(t.Context(), "driver.py")
			if skipped || err == nil {
				t.Fatalf("require=%v exit 1: skipped=%v err=%v, want skipped=false err!=nil", require, skipped, err)
			}
		}
	})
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

// waitingCard is one request seeded in a bot's chat for TestBotChatWaitingCardsBrowser: which kind,
// with little to read or more than fits its box, and what the browser is to do with it.
type waitingCard struct {
	Kind   string   `json:"kind"` // run, dependent_run, workflow_change, bot_change, token, schedule or signoff
	Size   string   `json:"size"` // short or long
	ID     string   `json:"id"`
	Decide string   `json:"decide"` // approve or reject
	Says   []string `json:"says"`   // words the card shows before any tap
	Risk   string   `json:"risk"`   // a warning it shows, "" for none
}

// waitingCardSeeder files requests as agents do and shows them in bots' chats. Every name in it is invented.
type waitingCardSeeder struct {
	h                http.Handler
	d                dbtest.DB
	accountID        int64
	baseURL, hostKey string
	n                int
}

func (s *waitingCardSeeder) post(t *testing.T, h http.Handler, path string, body any, headers map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	rec := call(t, h, http.MethodPost, path, string(raw), headers)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST %s = %d %s", path, rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.ID == "" {
		t.Fatalf("POST %s: no id: %v %s", path, err, rec.Body)
	}
	return out.ID
}

func (s *waitingCardSeeder) propose(t *testing.T, body map[string]any) string {
	t.Helper()
	return s.post(t, anon(s.h), "/api/workflow-proposals", body, hostJSON(s.hostKey))
}

func (s *waitingCardSeeder) bot(t *testing.T, slug, role string) bot.Bot {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"slug": slug, "name": slug, "role": role, "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"})
	rec := call(t, s.h, http.MethodPost, "/api/bots", string(raw), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot %s = %d %s", slug, rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)
	return b
}

func (s *waitingCardSeeder) state(name, instructions string) map[string]any {
	return map[string]any{"name": name, "description": "Waters the example garden", "definition": map[string]any{
		"trigger": "task", "host": "host-1", "project": map[string]any{"mode": "fixed", "directory": "/w/garden"},
		"orchestrator": map[string]any{"provider": "claude", "model": "claude-opus-5-5", "instructions": instructions},
		"steps":        []any{map[string]any{"id": "signoff", "title": "Human sign-off", "kind": "signoff", "instructions": "Review and sign off."}},
	}}
}

func (s *waitingCardSeeder) workflow(t *testing.T, name string) string {
	t.Helper()
	return s.post(t, s.h, "/api/workflows", s.state(name, "Water the beds."), sameOriginFetch)
}

func (s *waitingCardSeeder) scanID(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var id string
	if err := s.d.Owner.QueryRow(t.Context(), sql, args...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// longText is more than any card's box holds, with last at its end.
func longText(last string) string {
	var b strings.Builder
	for i := range 30 {
		fmt.Fprintf(&b, "Bed %d: check the soil, then water it if the top is dry.\n", i+1)
	}
	return b.String() + last
}

// card files one request of kind and returns it, not yet in any chat.
func (s *waitingCardSeeder) card(t *testing.T, kind, size, decide string) waitingCard {
	t.Helper()
	s.n++
	tag := fmt.Sprintf("%s %s %d", strings.ReplaceAll(kind, "_", " "), size, s.n)
	c := waitingCard{Kind: kind, Size: size, Decide: decide}
	last := fmt.Sprintf("LAST-LINE-%d", s.n)
	text := "Water bed " + last
	if size == "long" {
		text = longText(last)
	}
	c.Says = []string{last}
	switch kind {
	case "run", "dependent_run":
		wf := s.workflow(t, "Garden "+tag)
		body := map[string]any{"operation": "run", "workflowId": wf, "summary": "Water " + tag, "input": text, "host": "host-1"}
		c.Says = append(c.Says, "Water "+tag, "/w/garden", "host-1")
		if kind == "dependent_run" {
			body["dependsOn"] = []string{s.propose(t, map[string]any{"operation": "run", "workflowId": wf, "summary": "First " + tag, "input": "Dig", "host": "host-1"})}
			c.Says = append(c.Says, "after another run or request")
		}
		c.ID = s.propose(t, body)
	case "workflow_change":
		wf := s.workflow(t, "Garden "+tag)
		c.ID = s.propose(t, map[string]any{"operation": "update", "workflowId": wf, "baseVersion": 1, "summary": "Change " + tag, "reason": "Asked for " + tag, "workflow": s.state("Garden "+tag, text)})
		c.Says = append(c.Says, "Change "+tag, "Asked for "+tag)
	case "bot_change":
		slug := fmt.Sprintf("gardener-%d", s.n)
		s.bot(t, slug, "Waters the beds.")
		c.ID = s.propose(t, map[string]any{"operation": "bot_update", "botSlug": slug, "summary": "Change " + tag, "reason": "Asked for " + tag,
			"bot": map[string]any{"name": slug, "role": "Waters the beds.\n" + text, "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"}})
		c.Says = append(c.Says, "Change "+tag, "Asked for "+tag)
	case "token":
		scope, scopeValue, actions := "all", "", []string{"approve"}
		var ids []string
		c.Says = []string{"Approve " + tag, "Every run in your account"}
		c.Risk = "Wide scope"
		if size == "long" {
			names := []string{"Seeds " + tag, "Hedges " + tag, "Pond " + tag, "Compost " + tag, "Paths " + tag, "Greenhouse " + tag, "Tools " + tag, "Orchard " + last}
			scope, actions, c.Risk = "workflows", []string{"approve", "deny", "input", "launch"}, ""
			for _, n := range names {
				ids = append(ids, s.workflow(t, n))
			}
			c.Says = append([]string{"Approve " + tag}, names...)
		}
		c.ID = s.scanID(t, `INSERT INTO agent_approval_tokens (account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value,
				requested_workflow_ids, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
			VALUES ($1, 'host-1', 'ag-1', $2, $3, $4, coalesce($5::text[]::uuid[], '{}'), $6, 3600, $7, now() + interval '1 hour', now()) RETURNING id::text`,
			s.accountID, "Approve "+tag, scope, scopeValue, ids, actions, "claim-"+tag)
	case "schedule":
		wf := s.workflow(t, "Garden "+tag)
		c.ID = s.scanID(t, `INSERT INTO workflow_schedules (account_id, workflow_id, name, input, cron, timezone, status, created_by, updated_by, source, created_at, updated_at)
			VALUES ($1, $2::uuid, $3, $4, '0 8 * * *', 'UTC', 'pending_approval', 'host:host-1', 'host:host-1', 'host', now(), now()) RETURNING id::text`, s.accountID, wf, "Garden "+tag, text)
		c.Says = append(c.Says, "daily at 08:00 (UTC)", "No end date")
	case "signoff":
		wf := s.workflow(t, "Garden "+tag)
		c.ID = s.scanID(t, `INSERT INTO workflow_runs (account_id, workflow_id, version, host, orchestrator_id, title, input, step, status, created_at, updated_at)
			VALUES ($1, $2::uuid, 1, 'host-1', $3, $4, 'Water', 0, 'waiting', now(), now()) RETURNING id::text`, s.accountID, wf, fmt.Sprintf("ag-garden-%d", s.n), "Release "+tag)
		if _, err := s.d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, kind, step, text, at) VALUES ($1, $2::uuid, 'ask', 0, $3, now())`, s.accountID, c.ID, text); err != nil {
			t.Fatal(err)
		}
		c.Says = append(c.Says, "Release "+tag, "Human sign-off")
	default:
		t.Fatalf("no such kind %q", kind)
	}
	return c
}

// show puts cards in b's chat, one message each, the last the newest.
func (s *waitingCardSeeder) show(t *testing.T, b bot.Bot, cards []waitingCard) {
	t.Helper()
	for i, c := range cards {
		tool, field, path := "show_proposal", "approvalURL", "/workflow-proposals/"
		switch c.Kind {
		case "token":
			tool, field, path = "show_agent_token", "agentTokenURL", "/agent-tokens#token-"
		case "schedule":
			tool, field, path = "show_schedule", "scheduleURL", "/schedules/"
		case "signoff":
			tool, field, path = "show_signoff", "signoffURL", "/workflow-runs/"
		}
		result, _ := json.Marshal(map[string]string{"id": c.ID, field: s.baseURL + path + c.ID})
		if _, err := s.d.Owner.Exec(t.Context(), `WITH m AS (
				INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, author, body, created_at)
				VALUES ($1, $2, $3, 'bot', 'bot', 'seed', $4, now() - $5 * interval '1 minute') RETURNING *
			)
			INSERT INTO bot_mcp_app_invocations (account_id, bot_id, thread_id, message_id, server, resource_uri, tool_name, tool_result)
			SELECT account_id, bot_id, thread_id, id, 'intelligence', 'ui://intelligence/review', $6, $7::jsonb FROM m`,
			s.accountID, b.ID, b.DefaultThreadID, "This waits on you: "+strings.ReplaceAll(c.Kind, "_", " ")+".", len(cards)-i, tool, string(result)); err != nil {
			t.Fatal(err)
		}
	}
}

// decided is what the database says became of a card's request.
func (s *waitingCardSeeder) decided(t *testing.T, c waitingCard) string {
	t.Helper()
	switch c.Kind {
	case "token":
		return s.scanID(t, `SELECT status FROM agent_approval_tokens WHERE id = $1`, c.ID)
	case "schedule":
		return s.scanID(t, `SELECT status FROM workflow_schedules WHERE id = $1`, c.ID)
	case "signoff":
		return s.scanID(t, `SELECT string_agg(kind, ',' ORDER BY id) FROM workflow_run_events WHERE run_id = $1::uuid`, c.ID)
	}
	return s.scanID(t, `SELECT effective_status FROM workflow_proposal_status WHERE id = $1`, c.ID)
}

var waitingCardKinds = []string{"run", "dependent_run", "workflow_change", "bot_change", "token", "schedule", "signoff"}

// waitingCardServer is a server a browser can open, with host-1 enrolled and reporting.
func waitingCardServer(t *testing.T) *waitingCardSeeder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	h, d := dbServerWithPublicURL(t, baseURL, func(c *Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)
	hostKey := keyOf(t, h, "host-1")
	report := wfReport()
	if ack := openStream(t, h, "host-1").call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &report}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	return &waitingCardSeeder{h: h, d: d, accountID: h.(*testServer).acct.ID, baseURL: baseURL, hostKey: hostKey}
}

// TestBotChatWaitingCardsBrowser approves and rejects every kind of approval card in a bot's chat,
// short and long, on a phone and on a desktop, with one tap and none before it, and reads each
// decision from the database (testdata/bot_chat_waiting_cards_browser.py says what else it checks).
func TestBotChatWaitingCardsBrowser(t *testing.T) {
	t.Parallel()
	runner := uvPlaywrightRunner{require: botChatMCPAppBrowserRequired(os.Getenv(botChatMCPAppBrowserEnv))}
	if skipped, reason, err := runner.check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	s := waitingCardServer(t)
	type chat struct {
		Slug  string        `json:"slug"`
		View  string        `json:"view,omitempty"`
		Cards []waitingCard `json:"cards"`
	}
	var chats []chat
	for _, view := range []string{"phone", "desktop"} {
		for _, decide := range []string{"approve", "reject"} {
			c := chat{Slug: view + "-" + decide, View: view}
			for _, kind := range waitingCardKinds {
				for _, size := range []string{"short", "long"} {
					c.Cards = append(c.Cards, s.card(t, kind, size, decide))
				}
			}
			s.show(t, s.bot(t, c.Slug, "Shows cards."), c.Cards)
			chats = append(chats, c)
		}
	}
	broken := chat{Slug: "broken-panel", Cards: []waitingCard{s.card(t, "run", "short", "approve")}}
	s.show(t, s.bot(t, broken.Slug, "Shows a card."), broken.Cards)

	// Too many lines change for the card to show them.
	s.bot(t, "large-garden", strings.Repeat("a\n", 900)+"end")
	tooLarge := waitingCard{Kind: "bot_change", ID: s.propose(t, map[string]any{"operation": "bot_update", "botSlug": "large-garden", "summary": "Change everything",
		"bot": map[string]any{"name": "large-garden", "role": strings.Repeat("b\n", 900) + "end", "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"}})}
	s.show(t, s.bot(t, "large-request", "Shows a card."), []waitingCard{tooLarge})

	var many []waitingCard
	for len(many) < 24 {
		many = append(many, s.card(t, []string{"run", "workflow_change", "schedule"}[len(many)%3], "short", ""))
	}
	s.show(t, s.bot(t, "long-chat", "Shows many cards."), many)

	plan, err := json.Marshal(map[string]any{"chats": chats, "broken": broken, "large": "large-request", "long": "long-chat", "longCount": len(many)})
	if err != nil {
		t.Fatal(err)
	}
	planFile := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planFile, plan, 0o600); err != nil {
		t.Fatal(err)
	}
	skipped, out, err := runner.runDriver(t.Context(), filepath.Join("testdata", "bot_chat_waiting_cards_browser.py"), s.baseURL, "someone", testPassword, planFile)
	if skipped {
		t.Skip(out)
	}
	if err != nil {
		t.Error(err) // with what the driver printed; what the database says still helps
	} else {
		t.Log(strings.TrimSpace(out))
	}

	// Not now on a schedule or a sign-off only puts the card off: the request still waits.
	want := map[string]map[string]string{
		"approve": {"token": "approved", "schedule": "active", "signoff": "ask,reply,signoff_approved", "": "applied"},
		"reject":  {"token": "denied", "schedule": "pending_approval", "signoff": "ask", "": "rejected"},
	}
	for _, c := range append(chats, broken) {
		for _, card := range c.Cards {
			w, ok := want[card.Decide][card.Kind]
			if !ok {
				w = want[card.Decide][""]
			}
			if got := s.decided(t, card); got != w {
				t.Errorf("%s: %s %s: the database says %q, want %q", c.Slug, card.Kind, card.Size, got, w)
			}
		}
	}
	for _, card := range append(many, tooLarge) {
		if got := s.decided(t, card); got != "pending" && got != "pending_approval" {
			t.Errorf("a card nobody decided: %s is %q", card.Kind, got)
		}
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
		sig := embedTokenMAC(key, scope, s.accountID, id, now.UnixMilli(), expires.Unix())
		return fmt.Sprintf("v1.%d.%d.%d.%s", s.accountID, now.UnixMilli(), expires.Unix(), base64.RawURLEncoding.EncodeToString(sig))
	}
	for kind, p := range map[string]struct{ page, form, api string }{
		"run":      {"/embed/workflow-proposals/", "/embed/form/workflow-proposals/", "/api/workflow-proposals/"},
		"schedule": {"/embed/workflow-schedules/", "/embed/form/workflow-schedules/", "/api/workflow-schedules/"},
		"token":    {"/embed/agent-tokens/", "/embed/form/agent-tokens/", "/api/agent-tokens/"},
		"signoff":  {"/embed/signoffs/", "/embed/form/signoffs/", ""},
	} {
		c := s.card(t, kind, "short", "")
		before, scope, query := s.decided(t, c), embedScopeProposal, ""
		switch kind {
		case "schedule":
			scope = embedScopeSchedule
		case "token":
			scope = embedScopeAgentToken
		case "signoff":
			ask := s.scanID(t, `SELECT id::text FROM workflow_run_events WHERE run_id = $1::uuid AND kind = 'ask'`, c.ID)
			scope, query = signoffScope(parseAsk(ask)), "&ask="+ask
		}
		good := link(scope, c.ID, now.Add(time.Hour))
		page := func(tok string) string {
			rec := call(t, anon(s.h), http.MethodGet, p.page+c.ID+"?compact=1"+query+"&token="+url.QueryEscape(tok), "", nil)
			return rec.Body.String()
		}
		shown := page(good)
		if !strings.Contains(shown, `data-action="approve"`) {
			t.Fatalf("%s: a good link shows no Approve: %s", kind, shown)
		}
		_, version, _ := strings.Cut(shown, `name="version" value="`)
		version, _, _ = strings.Cut(version, `"`)
		form := func(tok string) string {
			return url.Values{"token": {tok}, "version": {version}, "password": {testPassword}, "compact": {"1"}}.Encode()
		}
		here := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": s.baseURL, "Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"}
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
			if rec := call(t, anon(s.h), http.MethodPost, p.form+c.ID+"/approve", form(try.tok), try.headers); rec.Code != try.want {
				t.Errorf("%s, %s: approve = %d %s, want %d", kind, name, rec.Code, rec.Body, try.want)
			}
		}
		if body := page(ended); strings.Contains(body, `data-action="approve"`) || !strings.Contains(body, `data-state="expired"`) {
			t.Errorf("%s: an ended link's panel: %s", kind, body)
		}
		if p.api != "" {
			if rec := call(t, anon(s.h), http.MethodPost, p.api+c.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: approve without a session = %d, want 401", kind, rec.Code)
			}
		}
		if after := s.decided(t, c); after != before {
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

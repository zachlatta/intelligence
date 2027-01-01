package browsertest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func dbServerWithPublicURL(t *testing.T, url string, configure func(*web.Config)) (*testServer, dbtest.DB) {
	t.Helper()
	d := dbtest.New(t)
	return newServer(t, d, func(c *web.Config) { c.PublicURL = url; configure(c) }), d
}

func cardServer(t *testing.T) *webtest.WaitingCards {
	t.Helper()
	return webtest.NewWaitingCards(t, func(url string) http.Handler {
		h, _ := dbServerWithPublicURL(t, url, func(c *web.Config) {
			c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
			c.SecretBox = webtest.SecretBox(t)
		})
		return h
	})
}

// onFreshCards runs a driver on a card server that play makes, as playBotsPart runs a part: once more, on a new
// one, when it failed and the browser dropped a request because the computer's network changed. On a machine
// where containers start and end all the time that is often.
func onFreshCards(t *testing.T, play func() (skipped bool, out string, err error)) (skipped bool, out string, err error) {
	t.Helper()
	run := playBotsPart(t.Log, func() botsPartRun {
		skipped, out, err = play()
		switch {
		case err != nil:
			return botsPartRun{out: out, failure: err.Error(), networkChanged: strings.Contains(out, "net::ERR_NETWORK_CHANGED")}
		case skipped:
			return botsPartRun{skipped: out}
		}
		return botsPartRun{out: out}
	})
	if run.failure != "" {
		return false, out, errors.New(run.failure)
	}
	return skipped, out, err
}

var waitingCardKinds = []string{"run", "dependent_run", "workflow_change", "bot_change", "token", "schedule", "signoff"}

// TestBotChatMCPAppApprovalBrowser runs testdata/bot_chat_mcp_app_browser.py in headless Chromium
// against a local test server to verify same-origin and cross-origin inline MCP App approval in
// Bot Chat. It always runs uv offline so clean or disconnected environments skip without
// downloading dependencies. Set BOT_CHAT_MCP_APP_BROWSER=1 to require it to run and fail if uv,
// cached Playwright, or Chromium is missing (provision once with
// "uv run --with playwright playwright install chromium").
func TestBotChatMCPAppApprovalBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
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

	h, d := dbServerWithPublicURL(t, baseIP, func(c *web.Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	ts := h
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: webtest.Anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	hostKey := webtest.KeyOf(t, h, "host-1")
	botsStore := &bot.Store{DB: d.Owner}

	seedBotWithAgentToken := func(slug string) string {
		_, _, _, tokID := webtest.SeedCardTestTargets(t, ts, ts.Account.ID)
		rec := webtest.Call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, webtest.SameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create bot %s = %d %s", slug, rec.Code, rec.Body)
		}
		rec = webtest.Call(t, h, http.MethodPost, "/api/bots/"+slug+"/messages", `{"text":"Show token request"}`, webtest.SameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("post msg %s = %d %s", slug, rec.Code, rec.Body)
		}
		var userMsg bot.Message
		webtest.Decode(t, rec.Body.Bytes(), &userMsg)
		agentID := "ag-" + slug
		if _, err := botsStore.StartTurn(t.Context(), ts.Account.ID, userMsg.TurnID, "host-1", agentID); err != nil {
			t.Fatal(err)
		}
		webtest.InsertToolCall(t, d, "host-1", agentID, 1, map[string]any{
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
		rec = webtest.Call(t, webtest.Anon(h), http.MethodPost, "/api/bot-turns/"+userMsg.TurnID+"/reply", `{"text":"Please review this agent token request."}`, webtest.HostJSON(hostKey))
		if rec.Code != http.StatusCreated {
			t.Fatalf("reply %s = %d %s", slug, rec.Code, rec.Body)
		}
		return tokID
	}

	tokSame := seedBotWithAgentToken("chief-same")
	tokCross := seedBotWithAgentToken("chief-cross")

	skipped, out, err := runner.RunDriver(t.Context(),
		filepath.Join("testdata", "bot_chat_mcp_app_browser.py"), baseIP, baseHost, "someone", webtest.Password)
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Logf("bot chat MCP app browser approval passed: %s", strings.TrimSpace(out))
	for tokID, want := range map[string]string{tokSame: "approved", tokCross: "pending"} {
		var status string
		if err := d.Owner.QueryRow(t.Context(), `SELECT status FROM agent_approval_tokens WHERE id = $1`, tokID).Scan(&status); err != nil || status != want {
			t.Errorf("token %s status = %q %v, want %s", tokID, status, err, want)
		}
	}
}

func seedApprovalCardsServer(t *testing.T) (watched *webtest.WatchedServer, args []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	h, d := dbServerWithPublicURL(t, baseURL, func(c *web.Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	ts := h
	watched = webtest.WatchServer(t, webtest.Anon(h))
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: watched}}
	srv.Start()
	t.Cleanup(srv.Close)

	hostKey := webtest.KeyOf(t, h, "host-1")
	report := webtest.WorkflowReport()
	if ack := webtest.OpenStream(t, h, "host-1").Call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &report}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	_, runID, schedID, tokID := webtest.SeedCardTestTargets(t, ts, ts.Account.ID)
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET orchestrator_id = 'ag-signoff' WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	// Create a valid workflow and run proposal via the real APIs so Approve starts a run cleanly.
	wfRec := webtest.Call(t, h, http.MethodPost, "/api/workflows",
		`{"name":"Docs Sync","description":"Sync docs","definition":{"trigger":"task","host":"host-1","project":{"mode":"fixed","directory":"/w/docs"},"orchestrator":{"provider":"claude","model":"claude-opus-5-5","instructions":"Run the docs sync."},"steps":[{"id":"signoff","title":"Human sign-off","kind":"signoff","instructions":"Review and sign off."}]}}`, webtest.SameOriginFetch)
	if wfRec.Code != http.StatusCreated {
		t.Fatalf("create workflow = %d %s", wfRec.Code, wfRec.Body)
	}
	var wfResp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(wfRec.Body.Bytes(), &wfResp); err != nil || wfResp.ID == "" {
		t.Fatalf("decode workflow id: %v %s", err, wfRec.Body)
	}
	propRec := webtest.Call(t, webtest.Anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"run","workflowId":"`+wfResp.ID+`","summary":"Ship docs update","input":"Update README","host":"host-1"}`, webtest.HostJSON(hostKey))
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
	rec := webtest.Call(t, h, http.MethodPost, "/api/bots", `{"slug":"cards-bot","name":"Cards Bot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	webtest.Decode(t, rec.Body.Bytes(), &b)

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
			ts.Account.ID, b.ID, b.DefaultThreadID, s.body, len(seeds)-i, s.tool, s.result); err != nil {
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
	rgRec := webtest.Call(t, h, http.MethodPost, "/api/bots", `{"slug":"whole-request-bot","name":"Whole Request Bot","role":"Initial bot role.","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, webtest.SameOriginFetch)
	if rgRec.Code != http.StatusCreated {
		t.Fatalf("create whole-request-bot = %d %s", rgRec.Code, rgRec.Body)
	}
	var rgBot bot.Bot
	webtest.Decode(t, rgRec.Body.Bytes(), &rgBot)

	longPrompt := strings.Repeat("Check every billing edge case and verify the report before sending. ", 30) + "FINAL_PROMPT_LINE_99"
	longPropRec := webtest.Call(t, webtest.Anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"run","workflowId":"`+wfResp.ID+`","summary":"Long prompt run","input":"`+longPrompt+`","host":"host-1"}`, webtest.HostJSON(hostKey))
	if longPropRec.Code != http.StatusCreated {
		t.Fatalf("create long prompt proposal = %d %s", longPropRec.Code, longPropRec.Body)
	}
	var longPropResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(longPropRec.Body.Bytes(), &longPropResp)

	depPropRec := webtest.Call(t, webtest.Anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"run","workflowId":"`+wfResp.ID+`","summary":"Dependent run","input":"DEP_PROMPT_BODY","host":"host-1","dependsOn":["`+propID+`"]}`, webtest.HostJSON(hostKey))
	if depPropRec.Code != http.StatusCreated {
		t.Fatalf("create dep proposal = %d %s", depPropRec.Code, depPropRec.Body)
	}
	var depPropResp struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(depPropRec.Body.Bytes(), &depPropResp)

	botUpdRec := webtest.Call(t, webtest.Anon(h), http.MethodPost, "/api/workflow-proposals",
		`{"operation":"bot_update","botSlug":"whole-request-bot","summary":"Update bot description","bot":{"name":"Whole Request Bot","role":"UNMENTIONED_ROLE_CHANGE","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}}`, webtest.HostJSON(hostKey))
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
			VALUES ($1, $2, '', 1, now(), now()) RETURNING id::text`, ts.Account.ID, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_versions (account_id, workflow_id, version, definition, created_at)
			VALUES ($1, $2::uuid, 1, '{"project":{"mode":"fixed","directory":"/w/docs"},"steps":[{"title":"Step"}]}'::jsonb, now())`, ts.Account.ID, id); err != nil {
			t.Fatal(err)
		}
		wfIDs = append(wfIDs, id)
	}
	var manyWfTokID string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO agent_approval_tokens
		(account_id, requested_host, requested_agent_id, reason, requested_scope, requested_scope_value, requested_workflow_ids, requested_actions, requested_ttl_seconds, claim_hash, request_expires_at, created_at)
		VALUES ($1, 'host-1', 'ag-2', 'Run scheduled checks across four workflows', 'workflows', '', $2, ARRAY['approve','launch'], 3600, 'claim-many-wf', now() + interval '1 hour', now())
		RETURNING id::text`, ts.Account.ID, wfIDs).Scan(&manyWfTokID); err != nil {
		t.Fatal(err)
	}

	var longSignoffRunID string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, orchestrator_id, title, input, step, status, created_at, updated_at)
		VALUES ($1, $2::uuid, 1, 'host-1', 'ag-signoff-2', 'Release verification', 'Verify release', 0, 'waiting', now(), now()) RETURNING id::text`, ts.Account.ID, wfResp.ID).Scan(&longSignoffRunID); err != nil {
		t.Fatal(err)
	}
	longAsk := strings.Repeat("Please review all migration steps, rollback checks, and release notes carefully before approving. ", 8) + "FINAL_SIGNOFF_CLAUSE_88"
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, kind, step, text, at)
		VALUES ($1, $2::uuid, 'ask', 0, $3, now())`, ts.Account.ID, longSignoffRunID, longAsk); err != nil {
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
			ts.Account.ID, rgBot.ID, rgBot.DefaultThreadID, s.body, len(rgSeeds)-i, s.tool, s.result); err != nil {
			t.Fatal(err)
		}
	}

	// Seed signoff-states-bot for M2 browser tests (approved+advanced/succeeded, approved+failed,
	// approved+canceled, replied-only, canceled-only).
	soRec := webtest.Call(t, h, http.MethodPost, "/api/bots", `{"slug":"signoff-states-bot","name":"Signoff States Bot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, webtest.SameOriginFetch)
	if soRec.Code != http.StatusCreated {
		t.Fatalf("create signoff-states-bot = %d %s", soRec.Code, soRec.Body)
	}
	var soBot bot.Bot
	webtest.Decode(t, soRec.Body.Bytes(), &soBot)
	seedSignoffCase := func(title, status string, step int, events []string, idx int) {
		var rID string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, orchestrator_id, title, input, step, status, created_at, updated_at, finished_at)
			VALUES ($1, $2::uuid, 1, 'host-1', 'ag-so', $3, 'Run input', $4, $5, now() - interval '2 hours', now() - interval '10 minutes', CASE WHEN $5 IN ('succeeded','failed','canceled') THEN now() - interval '10 minutes' END)
			RETURNING id::text`, ts.Account.ID, wfResp.ID, title, step, status).Scan(&rID); err != nil {
			t.Fatal(err)
		}
		var askEvID int64
		for j, kind := range events {
			var evID int64
			if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_run_events (account_id, run_id, kind, step, text, at)
				VALUES ($1, $2::uuid, $3, 0, $4, now() - ($5 * interval '15 minutes')) RETURNING id`,
				ts.Account.ID, rID, kind, "event "+kind, len(events)-j+1).Scan(&evID); err != nil {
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
			ts.Account.ID, soBot.ID, soBot.DefaultThreadID, title, 10-idx, resJSON); err != nil {
			t.Fatal(err)
		}
	}
	seedSignoffCase("Approved then succeeded", "succeeded", 1, []string{"ask", "reply", "signoff_approved"}, 0)
	seedSignoffCase("Approved then failed", "failed", 1, []string{"ask", "reply", "signoff_approved"}, 1)
	seedSignoffCase("Approved then canceled", "canceled", 0, []string{"ask", "reply", "signoff_approved", "cancel"}, 2)
	seedSignoffCase("Replied without approving", "running", 0, []string{"ask", "reply"}, 3)
	seedSignoffCase("Canceled without approving", "canceled", 0, []string{"ask", "cancel"}, 4)

	args = []string{baseURL, "someone", webtest.Password, tokID, propID, schedID, runID, longPropResp.ID, depPropResp.ID, os.Getenv("APPROVAL_CARDS_SHOT_OUT")}
	return watched, args
}

func TestWholeCardReads(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	skipped, out, err := runner.Run(t.Context(), filepath.Join("testdata", "whole_card_reads_test.py"))
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Log(out)
}

// TestBotChatApprovalCardsBrowser verifies all 4 approval card types (proposal, schedule, sign-off,
// agent token) in Bot Chat at 412x915 and desktop: <=400px height before decision, side-by-side
// Not now / Approve with Approve the only filled button, no full IDs / Z times / raw JSON outside
// Details, live folding within 5s when decided elsewhere, confirmed Revoke, session sign-off,
// and /workflow-proposals unaffected.
func TestBotChatApprovalCardsBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	for _, section := range []string{"cards", "whole"} {
		t.Run(section, func(t *testing.T) {
			t.Parallel()
			watched, args := seedApprovalCardsServer(t)
			skipped, out, err := runner.RunWatched(t.Context(), watched, filepath.Join("testdata", "bot_chat_approval_cards_browser.py"), append(args, section)...)
			if err != nil {
				t.Fatal(err)
			}
			if skipped {
				t.Skip(out)
			}
			t.Log(strings.TrimSpace(out))
		})
	}
}

func seedSecretSignoffServer(t *testing.T) (baseURL string, h *testServer, d dbtest.DB, watched *webtest.WatchedServer, hostKey, runID string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL = "http://" + ln.Addr().String()
	h, d = dbServerWithPublicURL(t, baseURL, func(c *web.Config) {
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
		c.SecretBox = webtest.SecretBox(t)
	})
	ts := h
	watched = webtest.WatchServer(t, webtest.Anon(h))
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: watched}}
	srv.Start()
	t.Cleanup(srv.Close)

	hostKey, runID = webtest.SetupRunningWorkflowWith(t, h, d, workflow.Step{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign-off", Instructions: "Ask."})
	if code, msg := webtest.MoveAny(t, h, hostKey, runID, map[string]any{"move": "ask", "note": "Release the docs site?", "secrets": []map[string]any{
		{"name": "Deploy token", "purpose": "Publishes the docs site"}, {"name": "Signing key", "multiline": true},
	}}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	propID, _, schedID, tokID := webtest.SeedCardTestTargets(t, ts, ts.Account.ID)
	for _, slug := range []string{"release-bot", "other-bot"} {
		if rec := webtest.Call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, webtest.SameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create bot = %d %s", rec.Code, rec.Body)
		}
	}
	rec := webtest.Call(t, h, http.MethodPost, "/api/bots/release-bot/messages", `{"text":"What waits on me?"}`, webtest.SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post message = %d %s", rec.Code, rec.Body)
	}
	var asked bot.Message
	webtest.Decode(t, rec.Body.Bytes(), &asked)
	if _, err := (&bot.Store{DB: d.Owner}).StartTurn(t.Context(), ts.Account.ID, asked.TurnID, "host-1", "ag-release"); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct{ tool, id, urlField, path string }{
		{"propose_mutation", propID, "approvalURL", "/workflow-proposals/" + propID},
		{"show_schedule", schedID, "scheduleURL", "/schedules/" + schedID},
		{"show_agent_token", tokID, "agentTokenURL", "/agent-tokens#token-" + tokID},
		{"show_signoff", runID, "signoffURL", "/workflow-runs/" + runID},
	} {
		webtest.InsertToolCall(t, d, "host-1", "ag-release", i+1, map[string]any{
			"type": "tool_call", "name": "mcp__intelligence__" + c.tool, "status": "completed",
			"mcp":    map[string]any{"server": "intelligence", "tool": c.tool},
			"detail": map[string]any{"type": "unknown", "output": map[string]any{"output": map[string]any{"id": c.id, c.urlField: baseURL + c.path}}},
		})
	}
	if rec := webtest.Call(t, webtest.Anon(h), http.MethodPost, "/api/bot-turns/"+asked.TurnID+"/reply", `{"text":"These four wait on you."}`, webtest.HostJSON(hostKey)); rec.Code != http.StatusCreated {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}

	return baseURL, h, d, watched, hostKey, runID
}

// TestBotChatSecretSignoffBrowser runs testdata/bot_chat_secret_signoff_browser.py: the cards of one
// bot turn, captured from its transcript as in real use (a sign-off asking for secrets among them),
// in light and dark at 390 and 412 px and on a desktop. Every card and panel has the Bots page's own colours,
// nothing scrolls sideways, and the sign-off's secrets are given in the chat.
func TestBotChatSecretSignoffBrowser(t *testing.T) {
	t.Parallel()
	const slotToken = "tok_NEVER_LEAK_INLINE"
	const slotPEM = "-----BEGIN KEY-----\nNEVER_LEAK_PEM\n-----END KEY-----"
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	for _, section := range []string{"look", "interactive", "phone-light", "phone-dark", "desktop-light", "desktop-dark"} {
		t.Run(section, func(t *testing.T) {
			t.Parallel()
			baseURL, h, d, watched, hostKey, runID := seedSecretSignoffServer(t)
			skipped, out, err := runner.RunWatched(t.Context(), watched, filepath.Join("testdata", "bot_chat_secret_signoff_browser.py"),
				baseURL, "someone", webtest.Password, slotToken, slotPEM, os.Getenv("APPROVAL_CARDS_SHOT_OUT"), section)
			if err != nil {
				t.Fatal(err)
			}
			if skipped {
				t.Skip(out)
			}
			t.Log(strings.TrimSpace(out))
			if section == "look" {
				return
			}
			if ev := webtest.SignoffEvents(t, h, runID); ev != "ask,reply,signoff_approved" {
				t.Errorf("events = %s", ev)
			}
			var stored, refused int
			if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE status='stored' AND ciphertext IS NOT NULL),
 (SELECT count(*) FROM audit WHERE action='request.password_try' AND run_id=$1 AND result='refused')
 FROM workflow_run_secrets WHERE run_id=$1`, runID).Scan(&stored, &refused); err != nil || stored != 2 || refused != 1 {
				t.Fatalf("stored=%d refused=%d err=%v", stored, refused, err)
			}
			for i, want := range []string{slotToken, slotPEM} {
				if _, got, msg := webtest.FetchSecretAs(t, h, hostKey, runID, webtest.SecretIDs(t, d, runID)[i]); got != want {
					t.Errorf("secret %d stored as %q (%s), want %q", i, got, msg, want)
				}
			}
			var said string
			if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT string_agg(m::text, ' ') FROM bot_messages m) || (SELECT string_agg(i::text, ' ') FROM bot_mcp_app_invocations i) ||
				(SELECT string_agg(e::text, ' ') FROM transcript_entries e) || (SELECT string_agg(a::text, ' ') FROM audit a)`).Scan(&said); err != nil {
				t.Fatal(err)
			}
			webtest.AssertNoLeak(t, d, runID, map[string]string{"the chat, its cards, transcript and attempts": said}, slotToken, "NEVER_LEAK_PEM", webtest.Password)
		})
	}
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
			if got := webtest.BrowserRequired(tc.in); got != tc.want {
				t.Errorf("webtest.BrowserRequired(%q) = %v, want %v", tc.in, got, tc.want)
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
		skipped, out, err := (webtest.PlaywrightRunner{Env: env}).Run(t.Context(), filepath.Join("testdata", "bot_chat_mcp_app_browser.py"))
		if err != nil {
			t.Fatalf("optional clean-home run returned error: %v (out=%q)", err, out)
		}
		if !skipped {
			t.Fatalf("optional clean-home run skipped = false, want true (out=%q)", out)
		}

		// Explicitly requested run: fails meaningfully instead of skipping silently.
		skipped, out, err = (webtest.PlaywrightRunner{Env: env, Require: true}).Run(t.Context(), filepath.Join("testdata", "bot_chat_mcp_app_browser.py"))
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
		skipped, _, err := (webtest.PlaywrightRunner{UVBin: missing}).Run(t.Context(), "driver.py")
		if err != nil || !skipped {
			t.Fatalf("optional missing uv: skipped=%v err=%v, want skipped=true err=nil", skipped, err)
		}
		skipped, _, err = (webtest.PlaywrightRunner{UVBin: missing, Require: true}).Run(t.Context(), "driver.py")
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
		skipped, out, err := (webtest.PlaywrightRunner{UVBin: uvBin, Require: true}).Run(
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
		skipped, _, err := (webtest.PlaywrightRunner{UVBin: uvBin}).Run(t.Context(), "driver.py")
		if err != nil || !skipped {
			t.Fatalf("optional exit 77: skipped=%v err=%v, want skipped=true err=nil", skipped, err)
		}
		skipped, _, err = (webtest.PlaywrightRunner{UVBin: uvBin, Require: true}).Run(t.Context(), "driver.py")
		if skipped || err == nil {
			t.Fatalf("required exit 77: skipped=%v err=%v, want skipped=false err!=nil", skipped, err)
		}
	})

	t.Run("broken_driver_or_approval_fails_even_when_optional", func(t *testing.T) {
		t.Parallel()
		uvBin, _ := writeStubUV(t, 1)
		for _, require := range []bool{false, true} {
			skipped, _, err := (webtest.PlaywrightRunner{UVBin: uvBin, Require: require}).Run(t.Context(), "driver.py")
			if skipped || err == nil {
				t.Fatalf("require=%v exit 1: skipped=%v err=%v, want skipped=false err!=nil", require, skipped, err)
			}
		}
	})
}

// TestBotChatWaitingCardsBrowser approves and rejects every kind of approval card in a bot's chat,
// short and long, on a phone and on a desktop, with one tap and none before it, and reads each
// decision from the database (testdata/bot_chat_waiting_cards_browser.py says what else it checks).
// Each view/decision matrix slice and the edge-case bundle runs in parallel on its own isolated server
// and database so the browser run finishes in ~30-40s instead of ~140s serially.
func TestBotChatWaitingCardsBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	type chat struct {
		Slug  string                `json:"slug"`
		View  string                `json:"view,omitempty"`
		Cards []webtest.WaitingCard `json:"cards"`
	}
	// A sign-off may be put off. Turning down a new schedule deletes it after confirmation.
	want := map[string]map[string]string{
		"approve": {"token": "approved", "schedule": "active", "signoff": "ask,reply,signoff_approved", "": "applied"},
		"reject":  {"token": "denied", "schedule": "deleted", "signoff": "ask", "": "rejected"},
	}
	runPlan := func(t *testing.T, s *webtest.WaitingCards, payload map[string]any) {
		t.Helper()
		plan, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		planFile := filepath.Join(t.TempDir(), "plan.json")
		if err := os.WriteFile(planFile, plan, 0o600); err != nil {
			t.Fatal(err)
		}
		skipped, out, err := runner.RunDriver(t.Context(), filepath.Join("testdata", "bot_chat_waiting_cards_browser.py"), s.BaseURL, "someone", webtest.Password, planFile)
		if skipped {
			t.Skip(out)
		}
		if err != nil {
			t.Error(err) // with what the driver printed; what the database says still helps
		} else {
			t.Log(strings.TrimSpace(out))
		}
	}
	checkDecided := func(t *testing.T, s *webtest.WaitingCards, c chat) {
		t.Helper()
		for _, card := range c.Cards {
			w, ok := want[card.Decide][card.Kind]
			if !ok {
				w = want[card.Decide][""]
			}
			if got := s.Decided(t, card); got != w {
				t.Errorf("%s: %s %s: the database says %q, want %q", c.Slug, card.Kind, card.Size, got, w)
			}
		}
	}

	for _, view := range []string{"phone", "desktop"} {
		for _, decide := range []string{"approve", "reject"} {
			name := view + "-" + decide
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := cardServer(t)
				c := chat{Slug: name, View: view}
				for _, kind := range waitingCardKinds {
					for _, size := range []string{"short", "long"} {
						c.Cards = append(c.Cards, s.Card(t, kind, size, decide))
					}
				}
				s.Show(t, s.Bot(t, c.Slug, "Shows cards."), c.Cards)
				runPlan(t, s, map[string]any{"chats": []chat{c}})
				checkDecided(t, s, c)
			})
		}
	}

	t.Run("edge-cases", func(t *testing.T) {
		t.Parallel()
		s := cardServer(t)
		broken := chat{Slug: "broken-panel", Cards: []webtest.WaitingCard{s.Card(t, "run", "short", "approve")}}
		s.Show(t, s.Bot(t, broken.Slug, "Shows a card."), broken.Cards)

		// Too many lines change for the card to show them.
		s.Bot(t, "large-garden", strings.Repeat("a\n", 900)+"end")
		tooLarge := webtest.WaitingCard{Kind: "bot_change", ID: s.Propose(t, map[string]any{"operation": "bot_update", "botSlug": "large-garden", "summary": "Change everything",
			"bot": map[string]any{"name": "large-garden", "role": strings.Repeat("b\n", 900) + "end", "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"}})}
		s.Show(t, s.Bot(t, "large-request", "Shows a card."), []webtest.WaitingCard{tooLarge})

		var many []webtest.WaitingCard
		for len(many) < 24 {
			many = append(many, s.Card(t, []string{"run", "workflow_change", "schedule"}[len(many)%3], "short", ""))
		}
		s.Show(t, s.Bot(t, "long-chat", "Shows many cards."), many)

		runPlan(t, s, map[string]any{"broken": broken, "large": "large-request", "largeID": tooLarge.ID, "long": "long-chat", "longCount": len(many)})
		checkDecided(t, s, broken)
		for _, card := range append(many, tooLarge) {
			if got := s.Decided(t, card); got != "pending" && got != "pending_approval" {
				t.Errorf("a card nobody decided: %s is %q", card.Kind, got)
			}
		}
	})
}

func TestBotLongRequestBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	type long struct {
		webtest.WaitingCard
		Place string `json:"place"`
		View  string `json:"view"`
		Slug  string `json:"slug"`
	}
	var s *webtest.WaitingCards
	var plan []long
	skipped, out, err := onFreshCards(t, func() (bool, string, error) {
		s, plan = cardServer(t), nil
		names := []string{"Fern", "Clover", "Juniper", "Willow", "Maple", "Cedar", "Laurel", "Hazel", "Rose", "Lily", "Iris", "Birch", "Sage", "Dahlia", "Basil", "Olive"}
		for _, place := range []string{"chat", "needs"} { // Needs you has the newest first, and is read once the chats are done
			for _, view := range []string{"phone", "laptop"} {
				for _, kind := range []string{"run", "bot_change"} {
					for _, decide := range []string{"approve", "reject"} {
						name := names[len(plan)]
						slug := strings.ToLower(name)
						last := "LAST-LINE-" + slug
						var text strings.Builder
						for i := range 200 {
							if kind == "bot_change" {
								fmt.Fprintf(&text, "Bed %d\n", i+1)
							} else {
								fmt.Fprintf(&text, "%d. Water bed %d of the example garden, and write down how dry it was.\n", i+1, i+1)
							}
						}
						text.WriteString(last)
						card := webtest.WaitingCard{Kind: kind, Size: "long", Decide: decide, Says: []string{last}}
						body := map[string]any{"operation": "run", "summary": "Check the soil and water the dry beds.", "input": text.String(), "host": "host-1"}
						if kind == "run" {
							body["workflowId"] = s.Workflow(t, name+" Garden")
						} else {
							s.Bot(t, "garden-"+slug, "Waters the beds.")
							body = map[string]any{"operation": "bot_update", "botSlug": "garden-" + slug, "summary": "Check the soil and water the dry beds.", "reason": "The beds dry out in the afternoon.",
								"bot": map[string]any{"name": "garden-" + slug, "role": text.String(), "provider": "claude", "model": "claude-opus-5-5", "bgProvider": "claude", "bgModel": "claude-haiku-5-5"}}
						}
						card.ID = s.Propose(t, body)
						if place == "chat" {
							s.Show(t, s.Bot(t, slug, "Checks the garden."), []webtest.WaitingCard{card})
						}
						plan = append(plan, long{card, place, view, slug})
					}
				}
			}
		}
		planFile := filepath.Join(t.TempDir(), "plan.json")
		rawPlan, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(planFile, rawPlan, 0o600); err != nil {
			t.Fatal(err)
		}
		return runner.RunDriver(t.Context(), filepath.Join("testdata", "bot_long_request_browser.py"), s.BaseURL, "someone", webtest.Password, planFile)
	})
	if err != nil {
		t.Error(err) // what the database says still helps
	} else if skipped {
		t.Skip(out)
	}
	t.Log(strings.TrimSpace(out))
	for _, c := range plan {
		if got, want := s.Decided(t, c.WaitingCard), map[string]string{"approve": "applied", "reject": "rejected"}[c.Decide]; got != want {
			t.Errorf("%s: the database says %q, want %q", c.Slug, got, want)
		}
	}
}

func TestBotChatSessionSignoffBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	for _, view := range []string{"phone-light", "phone-dark", "desktop-light", "desktop-dark"} {
		t.Run(view, func(t *testing.T) {
			t.Parallel()
			type decision struct{ ID, Kind, Slug, Action string }
			var s *webtest.WaitingCards
			var plan []decision
			skipped, out, err := onFreshCards(t, func() (bool, string, error) {
				s, plan = cardServer(t), nil
				webtest.ExtraAccount(t, s.DB, "visitor")
				for _, chat := range []bool{true, false} {
					for _, item := range []decision{
						{Kind: "ordinary", Slug: "gardener", Action: "approve"},
						{Kind: "required", Slug: "editor", Action: "approve"},
						{Kind: "parked", Slug: "publisher", Action: "approve"},
						{Kind: "ordinary", Slug: "writer", Action: "reply"},
						{Kind: "required", Slug: "reviewer", Action: "reply"},
						{Kind: "parked", Slug: "reader", Action: "reply"},
					} {
						card := s.Signoff(t, item.Kind)
						item.ID = card.ID
						if chat {
							s.Show(t, s.Bot(t, item.Slug, "Reviews the garden guide."), []webtest.WaitingCard{card})
						} else {
							item.Slug = ""
						}
						plan = append(plan, item)
					}
				}
				data, err := json.Marshal(plan)
				if err != nil {
					t.Fatal(err)
				}
				return runner.Run(t.Context(), filepath.Join("testdata", "bot_panel_session_browser.py"), s.BaseURL, "someone", webtest.Password, view, string(data), "signoff")
			})
			if err != nil {
				t.Fatal(err)
			}
			if skipped {
				t.Skip(out)
			}
			t.Log(strings.TrimSpace(out))
			for _, c := range plan {
				want := "ask,reply"
				if c.Action == "approve" {
					want += ",signoff_approved"
				}
				if got := webtest.SignoffEvents(t, s.Handler, c.ID); got != want {
					t.Errorf("got %s, want %s", got, want)
				}
				if got := s.SQL(t, "SELECT count(*)::text FROM audit WHERE action='request.password_try' AND run_id=$1", c.ID); got != "1" {
					t.Errorf("%s %s: %s attempts, want one", c.Kind, c.Action, got)
				}
			}
		})
	}
}

// TestBotsQuestionBrowser runs testdata/bots_question_browser.py on a phone and a desktop: runs ask, a bot
// shows each question's card, and the owner answers from it. Then it reads back what the runs got.
func TestBotsQuestionBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	const secret = "tok_NEVER_LEAK_QUESTION"
	// What each run gets in the end: its replies in order, or for two tabs either one. The others get nothing.
	first, second, page := webtest.QuestionChoices[0]["text"], webtest.QuestionChoices[1]["text"], "Answered on the page."
	answers := map[string][]string{"choice": {first}, "moves": {first}, "guard": {first}, "typed": {"Only the west bed."},
		"secret": {`Stored 1 secret(s) in Intelligence: "Garden portal"`}, "needs": {second}, "tabs": {first, second},
		"page": {page}, "again": {page}, "swap": {page + ";" + page}}
	for _, view := range []string{"phone", "desktop"} {
		t.Run(view, func(t *testing.T) {
			t.Parallel()
			var s *webtest.WaitingCards
			var runs, asks map[string]string
			skipped, out, err := onFreshCards(t, func() (bool, string, error) {
				s = webtest.NewWaitingCards(t, func(url string) http.Handler {
					h, _ := dbServerWithPublicURL(t, url, func(c *web.Config) {
						c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
						c.SecretBox = webtest.SecretBox(t)
					})
					return h
				})
				webtest.ExtraAccount(t, s.DB, "visitor")
				runs, asks = map[string]string{}, map[string]string{}
				for _, name := range []string{"needs", "swap", "moves", "guard", "choice", "typed", "secret", "long", "error", "tabs", "page", "again", "canceled", "novalue", "wrongvalue", "elsewhere", "signedout"} {
					var move map[string]any
					switch name {
					case "typed":
						move = map[string]any{"choices": nil}
					case "guard":
						move = map[string]any{"note": "Please provide a password, or pick another way."}
					case "long":
						var six []map[string]string
						for _, key := range []string{"A", "B", "C", "D", "E", "F"} {
							six = append(six, map[string]string{"key": key, "text": key + ": prune the old roses, then plant the new ones along the wall in spring"})
						}
						move = map[string]any{"choices": six, "note": strings.Repeat("Look at the bed by the wall, and say what is to be done there.\n\n", 12) + "Which way?"}
					case "secret", "error":
						move = map[string]any{"choices": nil, "blockedBy": nil, "secrets": []map[string]string{{"name": "Garden portal", "purpose": "Reads the plan"}}}
					}
					c := s.Question(t, move)
					runs[name] = c.ID
					asks[name] = s.SQL(t, `SELECT max(id)::text FROM workflow_run_events WHERE run_id = $1 AND kind = 'ask'`, c.ID)
					if name != "needs" && name != "swap" {
						s.Show(t, s.Bot(t, "q-"+name, "Plans the garden."), []webtest.WaitingCard{c})
					}
				}
				plan, err := json.Marshal(map[string]any{"runs": runs, "choices": webtest.QuestionChoices, "secret": secret, "hostKey": s.HostKey})
				if err != nil {
					t.Fatal(err)
				}
				skipped, out, err := runner.Run(t.Context(), filepath.Join("testdata", "bots_question_browser.py"), s.BaseURL, "someone", webtest.Password, view, string(plan))
				// A try that the network cut short runs again, and may have fewer answers. A wrong answer, one more, an approval or a
				// leak in it fails the test all the same.
				for name, run := range runs {
					got := s.SQL(t, `SELECT coalesce(string_agg(text, ';' ORDER BY id), '') FROM workflow_run_events WHERE run_id = $1 AND kind = 'reply'`, run)
					whole := slices.Contains(answers[name], got) || got == "" && answers[name] == nil
					part := (skipped || err != nil) && (got == "" || slices.ContainsFunc(answers[name], func(want string) bool { return strings.HasPrefix(want, got+";") }))
					if !whole && !part {
						t.Errorf("%s got %q, want one of %q", name, got, answers[name])
					}
				}
				if got := s.SQL(t, `SELECT count(*)::text FROM workflow_run_events WHERE kind = 'signoff_approved'`); got != "0" {
					t.Errorf("%s sign-offs from answers", got)
				}
				webtest.AssertNoLeak(t, s.DB, runs["secret"], map[string]string{
					"attempts": s.SQL(t, `SELECT coalesce(string_agg(a::text, ' '), '') FROM audit a`),
					"messages": s.SQL(t, `SELECT string_agg(m::text, ' ') FROM bot_messages m`),
					"output":   out,
				}, secret)
				return skipped, out, err
			})
			if err != nil {
				t.Error(err) // what the database says still helps
			} else if skipped {
				t.Skip(out)
			}
			t.Log(strings.TrimSpace(out))

			// One reply, its words, who sent it and the ask it answered, and the run no longer waits.
			const inBots = `SELECT coalesce(string_agg(e.text || '|' || (e.caller->>'kind') || '|' || (e.caller->>'via') || '|' || (e.caller->>'session_id' IS NOT NULL)
				|| '|' || (SELECT string_agg((a.data->>'ask_event_id') || ':' || (a.data->>'outcome'), ',') FROM audit a WHERE a.action = 'request.password_try' AND a.run_id = e.run_id)
				|| '|' || (r.status <> 'waiting'), ';'), '') FROM workflow_run_events e JOIN workflow_runs r ON r.id = e.run_id WHERE e.run_id = $1 AND e.kind = 'reply'`
			for _, name := range []string{"choice", "moves", "guard", "typed", "secret"} {
				if got, want := s.SQL(t, inBots, runs[name]), answers[name][0]+"|browser|bots_chat|true|"+asks[name]+":replied|true"; got != want {
					t.Errorf("%s: %q, want %q", name, got, want)
				}
			}
		})
	}
}

// approveFromElsewhere is a page on another origin. It submits the approve form of the panel whose
// address is in its fragment.
const approveFromElsewhere = `<!doctype html><title>Garden</title><body><script>
const panel = new URL(decodeURIComponent(location.hash.slice(1)));
const form = document.createElement("form");
form.method = "POST";
form.action = new URL(panel.pathname.replace("/embed/", "/embed/form/") + "/approve", panel).href;
const fields = {token: panel.searchParams.get("token"), version: new URLSearchParams(location.search).get("version"), theme: "light", compact: "1"};
for (const [name, value] of Object.entries(fields)) {
	const input = document.createElement("input");
	Object.assign(input, {type: "hidden", name, value});
	form.append(input);
}
document.body.append(form);
form.submit();
</script>`

func TestBotSignoffSandboxIsolationBrowser(t *testing.T) {
	t.Parallel()
	s := cardServer(t)
	var elsewhereHits atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhereHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(approveFromElsewhere))
	}))
	t.Cleanup(elsewhere.Close)
	card := s.Signoff(t, "required")
	s.Show(t, s.Bot(t, "gardener", "Reviews the garden guide."), []webtest.WaitingCard{card})
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	skipped, out, err := runner.Run(t.Context(), filepath.Join("testdata", "bot_panel_session_browser.py"),
		s.BaseURL, "someone", webtest.Password, card.ID, "gardener", "isolation", elsewhere.URL)
	if hits := elsewhereHits.Load(); hits != 0 {
		t.Errorf("the second origin received %d requests, want 0", hits)
	}
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Log(strings.TrimSpace(out))
	if got := webtest.SignoffEvents(t, s.Handler, card.ID); got != "ask,reply,signoff_approved" {
		t.Fatalf("events after click = %s", got)
	}
	if got := s.SQL(t, `SELECT string_agg(data->>'outcome', ',') FROM audit WHERE action='request.password_try' AND run_id=$1`, card.ID); got != "approved" {
		t.Fatalf("attempts after click = %s", got)
	}
	if got := s.SQL(t, `SELECT count(*)::text FROM bot_messages WHERE body LIKE '%b1.%' OR body LIKE '%/embed/signoffs/%'`); got != "0" {
		t.Fatalf("messages holding a panel address = %s", got)
	}
	t.Log("Postgres after click: one signoff_approved event and one approved attempt; second origin received 0 requests")
}

func TestBotChatPanelSessionBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	if skipped, reason, err := runner.Check(t.Context()); err != nil {
		t.Fatal(err)
	} else if skipped {
		t.Skip(reason)
	}
	s := cardServer(t)
	c := s.Card(t, "signoff", "short", "")
	s.Show(t, s.Bot(t, "inbox", "Reviews the garden."), []webtest.WaitingCard{c})
	ids := s.BotGroup(t)
	s.Show(t, s.Bot(t, "team", "Reviews garden changes."), []webtest.WaitingCard{{Kind: "bot_change", ID: ids[0]}})
	model := s.ModelScheduleOf(t)
	s.Show(t, s.Bot(t, "timing", "Reviews a model."), []webtest.WaitingCard{{Kind: "schedule", ID: model}})
	change := s.Card(t, "workflow_change", "short", "")
	s.Show(t, s.Bot(t, "editor", "Reviews a change."), []webtest.WaitingCard{change})
	skipped, out, err := runner.RunDriver(t.Context(), filepath.Join("testdata", "bot_panel_session_browser.py"), s.BaseURL, "someone", webtest.Password, ids[0], ids[1])
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Log(strings.TrimSpace(out))
	if got := s.Decided(t, change); got != "undone" {
		t.Errorf("approved then undone: %s", got)
	}
	if s.SQL(t, "SELECT (pending_model IS NULL)::text FROM workflow_schedules WHERE id=$1", model) != "true" {
		t.Error("model still waits")
	}
	for i, want := range []string{"applied", "pending"} {
		if got := s.Decided(t, webtest.WaitingCard{ID: ids[i]}); got != want {
			t.Errorf("group member %d: got %s, want %s", i, got, want)
		}
	}
	if got := s.Decided(t, c); got != "ask" {
		t.Errorf("an ended session decided: %s", got)
	}
}

// TestBotsPanelProofBrowser runs testdata/bots_panel_proof_browser.py on a desktop and a phone: a panel
// decides in the chat of the signed-in browser, once for a double tap, and its address decides nothing
// in a program, another browser or another site's page.
func TestBotsPanelProofBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	for _, size := range []string{"desktop", "phone"} {
		t.Run(size, func(t *testing.T) {
			var s *webtest.WaitingCards
			var kept, tapped webtest.WaitingCard
			skipped, out, err := onFreshCards(t, func() (bool, string, error) {
				s = cardServer(t)
				kept, tapped = s.Card(t, "run", "short", ""), s.Card(t, "workflow_change", "short", "")
				s.Show(t, s.Bot(t, "inbox", "Reviews the garden."), []webtest.WaitingCard{kept})
				s.Show(t, s.Bot(t, "other", "Reviews changes."), []webtest.WaitingCard{tapped})
				return runner.RunDriver(t.Context(), filepath.Join("testdata", "bots_panel_proof_browser.py"), s.BaseURL, "someone", webtest.Password, size, kept.ID, tapped.ID)
			})
			if err != nil {
				t.Fatal(err)
			}
			if skipped {
				t.Skip(out)
			}
			t.Log(strings.TrimSpace(out))
			if got := s.Decided(t, kept); got != "pending" {
				t.Errorf("the request that nobody decided is %s", got)
			}
			if got := s.Decided(t, tapped); got != "applied" {
				t.Errorf("the request that was approved is %s", got)
			}
		})
	}
}

func TestBotChatWithoutPanelProofBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	s := webtest.NewWaitingCards(t, func(url string) http.Handler {
		h, _ := dbServerWithPublicURL(t, url, func(c *web.Config) { c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!") })
		app := h.Handler
		h.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/embed/") {
				r.Header.Del("Cookie") // The chat is signed in, but its nested frame gets no cookies.
			}
			app.ServeHTTP(w, r)
		})
		return h
	})
	ids := s.BotGroup(t)
	s.Show(t, s.Bot(t, "team", "Reviews changes."), []webtest.WaitingCard{{Kind: "bot_change", ID: ids[0]}})
	for _, kind := range []string{"run", "schedule", "token", "signoff"} {
		s.Show(t, s.Bot(t, kind, "Reviews requests."), []webtest.WaitingCard{s.Card(t, kind, "short", "")})
	}
	skipped, out, err := runner.Run(t.Context(), filepath.Join("testdata", "bot_panel_session_browser.py"), s.BaseURL, "someone", webtest.Password, ids[0], ids[1], "without-proof")
	if err != nil {
		t.Fatal(err)
	}
	if skipped {
		t.Skip(out)
	}
	t.Log(strings.TrimSpace(out))
}

func TestBotChatGroupBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	for _, mode := range []string{"chat", "needs", "partial", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			var s *webtest.WaitingCards
			var ids [2]string
			skipped, out, err := onFreshCards(t, func() (bool, string, error) {
				s = cardServer(t)
				if mode == "duplicate" {
					s.Bot(t, "gardener", "Waters the beds.")
					ids = [2]string{s.ChangeRole(t, "gardener"), s.ChangeRole(t, "gardener")}
				} else {
					ids = s.BotGroup(t)
				}
				s.Show(t, s.Bot(t, "team", "Reviews the garden."), []webtest.WaitingCard{{Kind: "bot_change", ID: ids[0]}})
				return runner.Run(t.Context(), filepath.Join("testdata", "bot_panel_session_browser.py"), s.BaseURL, "someone", webtest.Password, ids[0], ids[1], mode)
			})
			if err != nil {
				t.Fatal(err)
			}
			if skipped {
				t.Skip(out)
			}
			t.Log(strings.TrimSpace(out))
			if mode == "duplicate" || mode == "partial" {
				if s.SQL(t, "SELECT decided_at::text FROM workflow_proposals WHERE id=$1", ids[0]) != "" || s.Decided(t, webtest.WaitingCard{ID: ids[1]}) != "applied" {
					t.Fatal("only the second request should be approved")
				}
				return
			}
			if strings.Contains(out, "undo="+ids[0]) {
				ids[0], ids[1] = ids[1], ids[0]
			}
			s.CheckGroupUndo(t, ids)
		})
	}
}

func TestBotsLiveReviewBrowser(t *testing.T) {
	t.Parallel()
	runner := webtest.PlaywrightRunner{Require: webtest.BrowserRequired(os.Getenv(webtest.BrowserEnv))}
	for _, mode := range []string{"movement", "edit", "renew", "press", "password", "removed", "lead", "reply", "choice", "refused",
		"token_approve", "token_deny", "group_approve", "group_reject", "reply_clear", "reply_spaces"} {
		t.Run(mode, func(t *testing.T) {
			var s *webtest.WaitingCards
			var first, other webtest.WaitingCard
			skipped, out, err := onFreshCards(t, func() (bool, string, error) {
				s, first, other = cardServer(t), webtest.WaitingCard{}, webtest.WaitingCard{}
				switch mode {
				case "movement":
					other = s.Card(t, "workflow_change", "short", "")
					first = s.Card(t, "workflow_change", "short", "")
				case "edit":
					first = s.Card(t, "run", "short", "")
				case "token_approve", "token_deny":
					first = s.Card(t, "token", "long", "")
				case "renew", "press", "lead", "choice", "group_approve", "group_reject":
					ids := s.BotGroup(t)
					first, other = webtest.WaitingCard{Kind: "bot_change", ID: ids[0]}, webtest.WaitingCard{Kind: "bot_change", ID: ids[1]}
				case "password", "reply", "refused", "reply_clear", "reply_spaces":
					first = s.Card(t, "signoff", "short", "")
					if mode == "password" || mode == "reply" {
						webtest.Exec(t, s.DB, `INSERT INTO workflow_run_secrets (account_id,run_id,ask_event_id,name)
						SELECT account_id,run_id,id,'Garden portal' FROM workflow_run_events WHERE run_id=$1 AND kind='ask'`, first.ID)
					}
				case "removed":
					first = s.Card(t, "schedule", "short", "")
				}
				s.Show(t, s.Bot(t, "inbox", "Reviews requests."), []webtest.WaitingCard{first})
				args := []string{s.BaseURL, "someone", webtest.Password, first.ID, other.ID, mode}
				if mode == "lead" { // files a request that joins the group while it is reviewed
					s.Bot(t, "grouped-later", "Waters the beds.")
					request, _ := json.Marshal(map[string]any{"headers": webtest.HostJSON(s.HostKey), "body": webtest.RoleChange("grouped-later")})
					args = append(args, string(request))
				}
				return runner.Run(t.Context(), filepath.Join("testdata", "bot_panel_session_browser.py"), args...)
			})
			if err != nil {
				t.Fatal(err)
			}
			if skipped {
				t.Skip(out)
			}
			for line := range strings.Lines(out) {
				if !strings.Contains(line, "token=") {
					t.Log(strings.TrimSpace(line))
				}
			}
			want := map[string]string{"movement": "applied", "edit": "applied", "renew": "pending", "press": "pending", "password": "ask", "removed": "deleted",
				"lead": "pending", "reply": "ask", "choice": "pending", "refused": "ask",
				"token_approve": "approved", "token_deny": "denied", "group_approve": "pending", "group_reject": "pending",
				"reply_clear": "ask,reply,signoff_approved", "reply_spaces": "ask,reply,signoff_approved"}
			if got := s.Decided(t, first); got != want[mode] {
				t.Fatalf("first request is %s, want %s", got, want[mode])
			}
			if first.Kind == "token" && s.SQL(t, "SELECT decision_note FROM agent_approval_tokens WHERE id=$1", first.ID) != "Seeds only" {
				t.Fatal("decision note missing")
			}
			if other.ID != "" {
				expected := "applied"
				if mode == "movement" {
					expected = "pending"
				} else if mode == "group_reject" {
					expected = "rejected"
				}
				if got := s.Decided(t, other); got != expected {
					t.Fatalf("second request is %s, want %s", got, expected)
				}
			}
		})
	}
}

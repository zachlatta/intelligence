package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestBotOwnerRulesAPI(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	acct := ts.acct.ID
	hostKey := keyOf(t, h, "host-1")

	// Anonymous gets 401.
	if rec := call(t, anon(h), http.MethodGet, "/api/bots/owner-rules", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon GET = %d, want 401", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/owner-rules", `{"content":"nope"}`, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon PUT = %d, want 401", rec.Code)
	}

	// Owner GET on unset rules returns empty content, rev 0.
	rec := call(t, h, http.MethodGet, "/api/bots/owner-rules", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET unset = %d: %s", rec.Code, rec.Body)
	}
	var got bot.OwnerRules
	decodeBotBody(t, rec.Body.Bytes(), &got)
	if got.Content != "" || got.Revision != 0 {
		t.Fatalf("unset rules = %+v", got)
	}

	// Owner PUT creates revision 1.
	rec = call(t, h, http.MethodPut, "/api/bots/owner-rules", `{"content":"- Never book flights without owner confirmation.","expectSha256":"new"}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT v1 = %d: %s", rec.Code, rec.Body)
	}
	decodeBotBody(t, rec.Body.Bytes(), &got)
	if got.Revision != 1 || got.SHA256 == "" || !strings.Contains(got.Content, "Never book flights") {
		t.Fatalf("v1 = %+v", got)
	}

	// Stale expectSha256 returns 409.
	if rec := call(t, h, http.MethodPut, "/api/bots/owner-rules", `{"content":"stale write","expectSha256":"bad-sha"}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("PUT stale = %d, want 409", rec.Code)
	}

	// Agent token WITH bot_edit can GET, but MUST get 403 Forbidden on PUT.
	editTok := botToken(t, h, acct, "bot_edit")
	if rec := call(t, anon(h), http.MethodGet, "/api/bots/owner-rules", "", tokenJSON(editTok)); rec.Code != http.StatusOK {
		t.Fatalf("GET with bot_edit token = %d: %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/owner-rules", `{"content":"- Injected by agent.","expectSha256":"`+got.SHA256+`"}`, tokenJSON(editTok)); rec.Code != http.StatusForbidden {
		t.Fatalf("PUT with bot_edit token = %d, want 403", rec.Code)
	}

	// Agent token without bot_edit can also GET, and gets 403 on PUT.
	launchTok := botToken(t, h, acct, "launch")
	if rec := call(t, anon(h), http.MethodGet, "/api/bots/owner-rules", "", tokenJSON(launchTok)); rec.Code != http.StatusOK {
		t.Fatalf("GET with launch token = %d: %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/owner-rules", `{"content":"nope"}`, tokenJSON(launchTok)); rec.Code != http.StatusForbidden {
		t.Fatalf("PUT with launch token = %d, want 403", rec.Code)
	}

	// A token for one repository only is refused both, each recorded as what it tried.
	scoped := map[string]string{"Authorization": "Bearer " + scopedBotToken(t, h, acct, "repo", "example.com/acme/widgets", "bot_edit"), "Content-Type": "application/json", workflow.AgentHeader: "agent-helper"}
	for _, try := range []struct{ method, body, action string }{
		{http.MethodGet, "", bot.ActionBotOwnerRulesRead},
		{http.MethodPut, `{"content":"nope"}`, bot.ActionBotOwnerRulesEdit},
	} {
		if rec := call(t, anon(h), try.method, "/api/bots/owner-rules", try.body, scoped); rec.Code != http.StatusForbidden {
			t.Fatalf("%s with a repo-scoped token = %d, want 403", try.method, rec.Code)
		}
		code, res := sqlPost(t, h, q("SELECT action, allowed FROM agent_approval_token_uses ORDER BY id DESC LIMIT 1"))
		if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != try.action || res.Rows[0][1] != false {
			t.Errorf("refused %s recorded as %v, want %s", try.method, res.Rows, try.action)
		}
	}

	// Host key can GET, and gets 403 on PUT.
	if rec := call(t, anon(h), http.MethodGet, "/api/bots/owner-rules", "", map[string]string{"Authorization": "Bearer " + hostKey}); rec.Code != http.StatusOK {
		t.Fatalf("GET with host key = %d: %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/owner-rules", `{"content":"nope"}`, hostJSON(hostKey)); rec.Code != http.StatusForbidden {
		t.Fatalf("PUT with host key = %d, want 403", rec.Code)
	}

	// Owner PUT with matching expectSha256 updates to revision 2.
	rec = call(t, h, http.MethodPut, "/api/bots/owner-rules", `{"content":"- Updated by owner.","expectSha256":"`+got.SHA256+`"}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT v2 = %d: %s", rec.Code, rec.Body)
	}
	var v2 bot.OwnerRules
	decodeBotBody(t, rec.Body.Bytes(), &v2)
	if v2.Revision != 2 || v2.Content != "- Updated by owner." {
		t.Fatalf("v2 = %+v", v2)
	}

	// The CLI, against this server: a host's key reads the rules, and only the owner's session sets them.
	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	for name, content := range map[string]string{"key": hostKey, "session": ts.cookie.Value, "token": editTok} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": filepath.Join(dir, "key"), "HOME": dir, "PASEO_AGENT_ID": "agent-helper"}
	cli := func(args ...string) (int, string) {
		t.Helper()
		var out bytes.Buffer
		code := cli.BotCLI(t.Context(), append([]string{"owner-rules"}, args...), func(k string) string { return env[k] }, strings.NewReader(""), &out, &out, srv.Client())
		return code, out.String()
	}
	for _, as := range []string{"token", "key"} {
		if code, out := cli("set", "--content", "- By an agent.", "--session-file", filepath.Join(dir, as)); code == 0 {
			t.Errorf("owner-rules set with an agent's %s = %s", as, out)
		}
	}
	if code, out := cli("set", "--content", "- By the CLI.", "--expect", v2.SHA256, "--session-file", filepath.Join(dir, "session")); code != 0 {
		t.Fatalf("owner-rules set = %d %s", code, out)
	}
	for _, args := range [][]string{{"get"}, {"get", "--token-file", filepath.Join(dir, "token")}} {
		if code, out := cli(args...); code != 0 || out != "- By the CLI.\n" {
			t.Errorf("owner-rules %v = %d %q", args, code, out)
		}
	}

	// Per-bot legacyPrompt setting defaults false and can be toggled via PUT /api/bots/{id}.
	createBody := `{"slug":"example-bot","name":"Example Bot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`
	rec = call(t, h, http.MethodPost, "/api/bots", createBody, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d: %s", rec.Code, rec.Body)
	}
	var created bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &created)
	if created.LegacyPrompt {
		t.Fatal("legacyPrompt should default to false")
	}
	rec = call(t, h, http.MethodPut, "/api/bots/example-bot", `{"legacyPrompt":true}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("update legacyPrompt = %d: %s", rec.Code, rec.Body)
	}
	var updated bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &updated)
	if !updated.LegacyPrompt {
		t.Fatal("legacyPrompt should be true after PUT")
	}

	// It takes a bot off the owner's rules, so no agent token changes it: not on, not off, not at creation.
	denied := func(when, method, path, body string) {
		t.Helper()
		if rec := call(t, anon(h), method, path, body, tokenJSON(botToken(t, h, acct, "create", "bot_edit"))); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "owner") {
			t.Errorf("a token %s = %d %s, want 403", when, rec.Code, rec.Body)
		}
	}
	denied("turning legacyPrompt off", http.MethodPut, "/api/bots/example-bot", `{"legacyPrompt":false}`)
	denied("creating a bot with legacyPrompt", http.MethodPost, "/api/bots", strings.Replace(strings.Replace(createBody, "example-bot", "third-bot", 1), "{", `{"legacyPrompt":true,`, 1))
	if rec := call(t, anon(h), http.MethodPut, "/api/bots/example-bot", `{"legacyPrompt":true,"role":"Helps."}`, tokenJSON(editTok)); rec.Code != http.StatusOK {
		t.Errorf("a token's update that leaves legacyPrompt as it is = %d %s", rec.Code, rec.Body)
	}

	// A proposal changes it too, alone, and creates a bot with it.
	isLegacy := func(slug string) any {
		t.Helper()
		code, res := sqlPost(t, h, q("SELECT legacy_prompt FROM bot_status WHERE slug = '"+slug+"'"))
		if code != http.StatusOK || len(res.Rows) != 1 {
			t.Fatalf("legacy_prompt of %s = %d %v", slug, code, res.Rows)
		}
		return res.Rows[0][0]
	}
	approver := botToken(t, h, acct, workflow.AgentTokenProposalApprove, workflow.AgentTokenProposalApprovePrivileged)
	knownApprover(t, d)
	approve := func(proposal string) {
		t.Helper()
		as := hostJSON(hostKey)
		as[workflow.AgentHeader] = knownFiler // not the one that approves it
		rec := call(t, h, http.MethodPost, "/api/workflow-proposals", proposal, as)
		if rec.Code/100 != 2 {
			t.Fatalf("propose = %d %s", rec.Code, rec.Body)
		}
		var p struct{ ID string }
		decodeBotBody(t, rec.Body.Bytes(), &p)
		if page := call(t, h, http.MethodGet, "/workflow-proposals/"+p.ID, "", nil).Body.String(); !strings.Contains(page, "Legacy prompt") {
			t.Error("the proposal's review does not name the legacy prompt")
		}
		denied := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+p.ID+"/approve", `{}`, tokenJSON(approver))
		if denied.Code != http.StatusForbidden || !strings.Contains(denied.Body.String(), "legacyPrompt") {
			t.Errorf("a token approving a legacyPrompt change = %d %s, want 403", denied.Code, denied.Body)
		}
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch); rec.Code/100 != 2 {
			t.Fatalf("approve = %d %s", rec.Code, rec.Body)
		}
	}
	// What the bot is told: the old prompt until the owner approves the new one, then that and their rules.
	rep := wfReport()
	rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5"}, {ID: "claude-haiku-5-5"}}}})
	sendReport(t, h, rep)
	allowBotTurns(t, d, "host-1")
	firstTurn := func(text string) (args hostclient.BotTurnStartArgs) {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/bots/example-bot/messages", `{"text":"`+text+`"}`, sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("message = %d %s", rec.Code, rec.Body)
		}
		var m bot.Message
		decodeBotBody(t, rec.Body.Bytes(), &m)
		if err := ts.srv.botEngine.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		var raw []byte
		if err := d.Owner.QueryRow(t.Context(), `SELECT args FROM commands WHERE kind = $1 AND args->>'turnId' = $2`, hostclient.BotTurnStartKind, m.TurnID).Scan(&raw); err != nil {
			t.Fatalf("the turn did not start: %v", err)
		}
		decodeBotBody(t, raw, &args)
		if rec := call(t, h, http.MethodPost, "/api/bots/example-bot/turns/"+m.TurnID+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
			t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
		}
		return args
	}
	if args := firstTurn("Before"); strings.Contains(args.Prompt, "About the owner") || strings.Contains(args.Prompt, "fleet-wide") {
		t.Errorf("a bot on the legacy prompt got the new one:\n%s", args.Prompt)
	}
	approve(`{"operation":"bot_update","botSlug":"example-bot","summary":"Use the new prompt","bot":{"legacyPrompt":false}}`)
	if got := isLegacy("example-bot"); got != false {
		t.Errorf("after the update proposal legacy_prompt = %v", got)
	}
	if args := firstTurn("After"); !strings.Contains(args.Prompt, "## About the owner\n\n- By the CLI.") || !strings.Contains(args.Prompt, "fleet-wide") {
		t.Errorf("after the owner approved the new prompt, the bot's lacks the rules:\n%s", args.Prompt)
	}
	denied("turning legacyPrompt on", http.MethodPut, "/api/bots/example-bot", `{"legacyPrompt":true}`)
	if got := isLegacy("example-bot"); got != false {
		t.Errorf("after a refused token legacy_prompt = %v", got)
	}
	approve(`{"operation":"bot_create","summary":"Another bot","bot":{"slug":"second-bot","name":"Second Bot","provider":"claude","model":"claude-opus-5-5","legacyPrompt":true}}`)
	if got := isLegacy("second-bot"); got != true {
		t.Errorf("after the create proposal legacy_prompt = %v", got)
	}
}

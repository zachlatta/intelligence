package botsweb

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
	acct := ts.Account.ID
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
		code, res := sqlPost(t, h, q("SELECT permission, (result = 'done') FROM audit WHERE action = 'grant.use' ORDER BY id DESC LIMIT 1"))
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
	for name, content := range map[string]string{"key": hostKey, "session": ts.Cookie.Value, "token": editTok} {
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

	// What the owner wrote is in what a bot is told.
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"example-bot","name":"Example Bot","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create bot = %d: %s", rec.Code, rec.Body)
	}
	rep := wfReport()
	rep.Paseo.Providers = withStartingOrchestrator([]hostclient.Provider{{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5"}, {ID: "claude-haiku-5-5"}}}})
	sendReport(t, h, rep)
	allowBotTurns(t, d, "host-1")
	rec = call(t, h, http.MethodPost, "/api/bots/example-bot/messages", `{"text":"Hello"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("message = %d %s", rec.Code, rec.Body)
	}
	var m bot.Message
	decodeBotBody(t, rec.Body.Bytes(), &m)
	if err := ts.App.BotEngine().Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	var raw []byte
	if err := d.Owner.QueryRow(t.Context(), `SELECT args FROM commands WHERE kind = $1 AND args->>'turnId' = $2`, hostclient.BotTurnStartKind, m.TurnID).Scan(&raw); err != nil {
		t.Fatalf("the turn did not start: %v", err)
	}
	var args hostclient.BotTurnStartArgs
	decodeBotBody(t, raw, &args)
	if !strings.Contains(args.Prompt, "## About the owner\n\n- By the CLI.") || !strings.Contains(args.Prompt, "fleet-wide") {
		t.Errorf("the bot's prompt lacks the rules:\n%s", args.Prompt)
	}
}

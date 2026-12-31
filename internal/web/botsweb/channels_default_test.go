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
)

// Each way to make a bot lets it into Channels: the API as the page uses it, an agent's token, the command line and an
// approved proposal. Only the owner may make one that is not, or turn it off.
func TestEveryWayToMakeABotLetsItIntoChannels(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	token := botToken(t, h, h.(*testServer).Fixture.Account.ID, "create", "bot_edit")
	letIn := func(slug string) bool {
		t.Helper()
		return needsValue[bool](t, d, `SELECT comms_wakes_enabled FROM bots WHERE slug = $1`, slug)
	}
	body := func(slug, more string) string {
		return `{"slug":"` + slug + `","name":"Example","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"` + more + `}`
	}
	create := func(as http.Handler, headers map[string]string, slug, more string, want int) {
		t.Helper()
		rec := call(t, as, http.MethodPost, "/api/bots", body(slug, more), headers)
		if rec.Code != want {
			t.Fatalf("make %s = %d %s, want %d", slug, rec.Code, rec.Body, want)
		}
		if want != http.StatusCreated {
			return
		}
		var b bot.Bot
		decodeBotBody(t, rec.Body.Bytes(), &b)
		if b.CommsWakesEnabled != letIn(slug) {
			t.Errorf("%s is answered with %v", slug, b.CommsWakesEnabled)
		}
	}

	create(h, sameOriginFetch, "by-api", "", http.StatusCreated)
	create(h, sameOriginFetch, "by-page", `,"commsWakesEnabled":true`, http.StatusCreated)
	create(anon(h), tokenJSON(token), "by-token", "", http.StatusCreated)
	create(h, sameOriginFetch, "without", `,"commsWakesEnabled":false`, http.StatusCreated)

	srv := httptest.NewServer(anon(h))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	for name, content := range map[string]string{"key": key, "token": token} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"HOST_SERVER": srv.URL, "HOST_KEY_FILE": filepath.Join(dir, "key"), "HOME": dir, "PASEO_AGENT_ID": "agent-helper"}
	var out bytes.Buffer
	if code := cli.BotCLI(t.Context(), []string{"create", "--slug", "by-command", "--name", "Example", "--provider", "claude", "--model", "m", "--bg-provider", "claude", "--bg-model", "m",
		"--token-file", filepath.Join(dir, "token")}, func(k string) string { return env[k] }, strings.NewReader(""), &out, &out, srv.Client()); code != 0 {
		t.Fatalf("bot create = %d %s", code, out.String())
	}

	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", `{"operation":"bot_create","summary":"A bot","bot":`+body("by-proposal", "")+`}`, hostJSON(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var p struct{ ID string }
	decodeBotBody(t, rec.Body.Bytes(), &p)
	if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}

	for slug, want := range map[string]bool{"by-api": true, "by-page": true, "by-token": true, "by-command": true, "by-proposal": true, "without": false} {
		if got := letIn(slug); got != want {
			t.Errorf("%s is let into Channels: %v, want %v", slug, got, want)
		}
	}
	if rec := call(t, h, http.MethodPut, "/api/bots/by-api", `{"commsWakesEnabled":false}`, sameOriginFetch); rec.Code != http.StatusOK || letIn("by-api") {
		t.Errorf("the owner turns it off = %d %s", rec.Code, rec.Body)
	}

	// Nobody else says anything of it.
	_, mcp := mintMCP(t, h)
	for _, value := range []string{"true", "false"} {
		more := `,"commsWakesEnabled":` + value
		create(anon(h), tokenJSON(token), "refused", more, http.StatusForbidden)
		for _, slug := range []string{"without", "by-page"} {
			if rec := call(t, anon(h), http.MethodPut, "/api/bots/"+slug, `{"commsWakesEnabled":`+value+`}`, tokenJSON(token)); rec.Code != http.StatusForbidden {
				t.Errorf("a token sets %s to %s = %d %s, want 403", slug, value, rec.Code, rec.Body)
			}
		}
		for _, proposal := range []string{
			`{"operation":"bot_create","summary":"A bot","bot":` + body("refused", more) + `}`,
			`{"operation":"bot_update","botSlug":"without","summary":"A change","bot":{"commsWakesEnabled":` + value + `}}`,
		} {
			if rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", proposal, hostJSON(key)); rec.Code != http.StatusForbidden {
				t.Errorf("proposal %s = %d %s, want 403", proposal, rec.Code, rec.Body)
			}
		}
		mcpRefused(t, h, mcp, "propose_mutation", map[string]any{"operation": "bot_create", "summary": "A bot",
			"bot": map[string]any{"slug": "refused", "name": "Example", "commsWakesEnabled": value == "true"}}, "commsWakesEnabled")
	}
	if n := needsValue[int](t, d, `SELECT count(*) FROM bots WHERE slug = 'refused'`); n != 0 || letIn("without") || !letIn("by-page") {
		t.Errorf("what was refused changed something: %d bots made, without let in %v, by-page %v", n, letIn("without"), letIn("by-page"))
	}
}

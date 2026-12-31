package browsertest

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestMCPAgentTokenBrowser runs testdata/mcp_agent_token_browser.py in headless Chromium against
// synthetic requests: an MCP Apps host renders show_agent_token's card, which frames the panel
// without login or cookies, both with allow-same-origin and in T3 Code's opaque-origin sandbox
// behind a PDW-style tool-name prefix. The panel opens with every action asked checked and no
// password field; a fetch of its form changes nothing; the owner narrows and approves, and denies; a
// decision made on /agent-tokens, an ended request and a server without an embed origin show as
// such. Skipped unless MCP_APP_BROWSER_OUT is set (What's New captures its screenshots).
func TestMCPAgentTokenBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MCP_APP_BROWSER_OUT")
	if out == "" {
		t.Skip("MCP_APP_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	d := dbtest.New(t)
	h := newServer(t, d, func(c *web.Config) {
		c.PublicURL = baseURL
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
	})
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: webtest.Anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	webtest.SendReport(t, h, webtest.WorkflowReport())
	key := webtest.KeyOf(t, h, "host-1")
	wf := webtest.ScheduleWorkflow(t, h)
	type agentTokenRequested struct {
		ID          string `json:"id"`
		ClaimSecret string `json:"claimSecret"`
	}
	asAgent := func(agent, body string) agentTokenRequested {
		rec := webtest.Call(t, h, http.MethodPost, "/api/agent-tokens", body, map[string]string{
			"Authorization":      "Bearer " + key,
			"Content-Type":       "application/json",
			workflow.AgentHeader: agent,
		})
		var req agentTokenRequested
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &req) != nil {
			t.Fatalf("request = %d %s", rec.Code, rec.Body)
		}
		return req
	}
	approve := asAgent("agent-docs", `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","input"],"ttl":"8h","reason":"Approve the docs sign-offs while I am away"}`)
	deny := asAgent("agent-broad", `{"scope":"all","actions":["approve","deny","input"],"ttl":"24h","reason":"Handle everything"}`)
	elsewhere := asAgent("agent-docs", `{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve","deny"],"ttl":"2h"}`)
	ended := asAgent("agent-late", `{"scope":"all","actions":["input"],"ttl":"1h"}`)
	webtest.Exec(t, d, `UPDATE agent_approval_tokens SET request_expires_at = now() - interval '1 minute' WHERE id = $1`, ended.ID)
	fallback := asAgent("agent-docs", `{"scope":"all","actions":["approve"],"ttl":"1h"}`)
	_, token := webtest.MintMCP(t, h)

	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_agent_token_browser.py"), baseURL, token, "someone", webtest.Password,
		approve.ID, deny.ID, elsewhere.ID, ended.ID, fallback.ID, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP agent token browser check failed: %v\n%s", err, b)
	}
	for id, want := range map[string]string{
		approve.ID:   "approved workflow input 3600 mcp_card",
		deny.ID:      "denied   0 mcp_card",
		elsewhere.ID: "approved workflow deny 7200 browser",
		ended.ID:     "pending   0 ",
		fallback.ID:  "pending   0 ",
	} {
		var status, scope, actions, via string
		var ttl int
		if err := d.Owner.QueryRow(t.Context(), `SELECT status, coalesce(scope, ''),
			array_to_string(coalesce(actions, '{}'), ','), coalesce(ttl_seconds, 0), decided_via
			FROM agent_approval_tokens WHERE id = $1`, id).Scan(&status, &scope, &actions, &ttl, &via); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join([]string{status, scope, actions, strconv.Itoa(ttl), via}, " "); got != want {
			t.Errorf("request %s = %q, want %q", id, got, want)
		}
	}
	claimRec := webtest.Call(t, h, http.MethodPost, "/api/agent-tokens/"+approve.ID+"/claim",
		`{"claimSecret":`+strconv.Quote(approve.ClaimSecret)+`}`, webtest.HostJSON(key))
	if claimRec.Code != http.StatusOK {
		t.Errorf("claim after inline approval = %d", claimRec.Code)
	}
}

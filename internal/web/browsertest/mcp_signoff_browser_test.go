package browsertest

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/web"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestMCPSignoffBrowser runs testdata/mcp_signoff_browser.py in headless Chromium against synthetic
// runs waiting on a sign-off: an MCP Apps host renders show_signoff's card at 390 and 760 px, in T3
// Code's opaque-origin sandbox behind a host that knows only prefixed tool names (as PDW lists them),
// and in a same-origin sandbox. Only the owner's password decides: the MCP result alone changes
// nothing; the owner replies without approving one, approves another, and a parked V2 sign-off shows
// as such. Skipped unless MCP_APP_BROWSER_OUT is set (What's New captures its screenshots).
func TestMCPSignoffBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MCP_APP_BROWSER_OUT")
	if out == "" {
		t.Skip("MCP_APP_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	const slotToken = "tok_NEVER_LEAK_INLINE"
	const slotPEM = "-----BEGIN KEY-----\nNEVER_LEAK_PEM\n-----END KEY-----"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	d := dbtest.New(t)
	h := newServer(t, d, func(c *web.Config) {
		c.PublicURL = baseURL
		c.EmbedSigningKey = []byte("test-embed-signing-key-32-bytes!!")
		c.SecretBox = webtest.SecretBox(t)
	})
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: webtest.Anon(h)}}
	srv.Start()
	t.Cleanup(srv.Close)

	host := webtest.SendReport(t, h, webtest.WorkflowReport())
	key := webtest.KeyOf(t, h, "host-1")
	asked := func(required bool, input, agent, note string, secrets ...map[string]any) string {
		wf := webtest.V1SignoffWorkflow(t, h, "/w/"+agent, required)
		run := webtest.LaunchedRun(t, h, host, wf, input, agent)
		if code, msg := webtest.MoveAny(t, h, key, run, map[string]string{"move": "next", "summary": "Built"}); code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		if code, msg := webtest.MoveAny(t, h, key, run, map[string]any{"move": "ask", "note": note, "secrets": secrets}); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
		webtest.Succeed(t, host, host.Command(), `{}`)
		return run
	}
	ordinary := asked(false, "Tidy the docs index", "orch-a", "Approve the docs change? It renames two pages and fixes their links.")
	required := asked(true, "Rotate the docs search key", "orch-b", "Sign off the key rotation?")
	parked := asked(false, "Add the billing table", "orch-c", "Please sign off the new billing table.")
	// Parked as a V2 run's sign-off leaves it (TestMCPShowSignoffParkedV2 plays it for real).
	webtest.Exec(t, d, `UPDATE workflow_runs SET status = 'parked_signoff', runtime = 'container' WHERE id = $1`, parked)
	secret := asked(true, "Publish the docs site", "orch-d", "Publish it? I need the deploy token and the signing key.",
		map[string]any{"name": "Deploy token", "purpose": "Publishes the docs site", "username": "deployer"}, map[string]any{"name": "Signing key", "multiline": true})
	_, token := webtest.MintMCP(t, h)

	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python",
		filepath.Join("testdata", "mcp_signoff_browser.py"), baseURL, token, webtest.Password, ordinary, required, parked, out, secret, slotToken, slotPEM)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("MCP sign-off browser check failed: %v\n%s", err, b)
	}
	if ev := webtest.SignoffEvents(t, h, ordinary); ev != "ask,reply" {
		t.Errorf("ordinary run events = %s", ev)
	}
	if ev := webtest.SignoffEvents(t, h, required); ev != "ask,reply,signoff_approved" {
		t.Errorf("required run events = %s", ev)
	}
	if ev := webtest.SignoffEvents(t, h, secret); ev != "ask,reply,signoff_approved" {
		t.Errorf("run asking for secrets: events = %s", ev)
	}
	for i, want := range []string{slotToken, slotPEM} {
		if _, got, msg := webtest.FetchSecretAs(t, h, key, secret, webtest.SecretIDs(t, d, secret)[i]); got != want {
			t.Errorf("secret %d stored as %q (%s), want %q", i, got, msg, want)
		}
	}
	webtest.AssertNoLeak(t, d, secret, nil, slotToken, "NEVER_LEAK_PEM", webtest.Password)
}

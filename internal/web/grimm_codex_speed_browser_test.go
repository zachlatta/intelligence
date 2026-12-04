package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// TestGrimmCodexSpeedBrowser serves a throwaway host with Claude and Codex and a started session
// whose Codex manager runs at ultrafast, and runs testdata/grimm_codex_speed_browser.py against
// it in headless Chromium: the new-session form hides Speed for Claude, shows it (Default, Fast,
// Ultrafast) once a Codex manager is picked, and the session header names the speed. It writes
// frames to GRIMM_CODEX_SPEED_BROWSER_OUT (What's New captures them) and is skipped unless that is
// set, or when Playwright or Chromium is missing.
func TestGrimmCodexSpeedBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GRIMM_CODEX_SPEED_BROWSER_OUT")
	if out == "" {
		t.Skip("GRIMM_CODEX_SPEED_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	mgrHost := grimmRig(t, h) // host-1
	d := h.(*testServer).d
	rep := wfReport()
	rep.Paseo.Providers = []hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Thinking: []string{"low", "medium", "high"}, DefaultThinking: "medium"}}},
		{Name: "codex", Available: true, Models: []hostclient.Model{{ID: "gpt-6.2-sol", Label: "GPT-6.2 Sol", Thinking: []string{"medium", "high", "xhigh"}, DefaultThinking: "high"}}},
	}
	if ack := mgrHost.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rec := call(t, h, "POST", "/api/grimm/sessions",
		`{"host":"host-1","repo":"/w/app","title":"Speed up the CSV importer","managerProvider":"codex","managerModel":"gpt-6.2-sol","managerThinking":"xhigh","managerServiceTier":"ultrafast"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, mgrHost, mgrHost.command(), `{"workspaceId":"w-app"}`)
	var acct int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, created.ID).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_managers (session_id, account_id, epoch, host, agent_id, provider, model, thinking, service_tier, status)
		 VALUES ($1, $2, 1, 'host-1', 'mgr-a', 'codex', 'gpt-6.2-sol', 'xhigh', 'ultrafast', 'live')
		 ON CONFLICT (session_id, epoch) DO UPDATE SET agent_id = EXCLUDED.agent_id, status = EXCLUDED.status, service_tier = EXCLUDED.service_tier`,
		created.ID, acct); err != nil {
		t.Fatalf("seed: %v", err)
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	script := filepath.Join("testdata", "grimm_codex_speed_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, created.ID, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("codex speed browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}

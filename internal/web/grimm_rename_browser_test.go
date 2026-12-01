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
)

// TestGrimmRenameBrowser serves a throwaway started Grimm session and runs
// testdata/grimm_rename_browser.py against it in headless Chromium: the ⋯ menu's Rename session…
// opens the rename popover with the current name, Escape cancels, Enter saves, the header and tab
// title change at once, and the new name is still there after a reload; then the start page's
// Active sessions list renames the row in place on desktop and phone. It writes numbered frames
// to GRIMM_RENAME_BROWSER_OUT (What's New captures them) and is skipped unless that is set, or when
// Playwright or Chromium is missing.
func TestGrimmRenameBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GRIMM_RENAME_BROWSER_OUT")
	if out == "" {
		t.Skip("GRIMM_RENAME_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	mgrHost := grimmRig(t, h) // host-1
	d := h.(*testServer).d
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","title":"app","maxWorkers":8}`, sameOriginFetch)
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
	for _, stmt := range []string{
		`INSERT INTO grimm_managers (session_id, account_id, epoch, host, agent_id, provider, model, status)
		 VALUES ($1, $2, 1, 'host-1', 'mgr-a', 'claude', 'claude-opus-5-5', 'live')
		 ON CONFLICT (session_id, epoch) DO UPDATE SET agent_id = EXCLUDED.agent_id, status = EXCLUDED.status`,
		`INSERT INTO grimm_workers (session_id, account_id, name, role, provider, model, host, agent_id, status, task)
		 VALUES ($1, $2, 'nova', 'builder', 'claude', 'claude-opus-5-5', 'host-1', 'ag-nova', 'running', 'Write the CSV parser')`,
	} {
		if _, err := d.Owner.Exec(t.Context(), stmt, created.ID, acct); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	script := filepath.Join("testdata", "grimm_rename_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+created.ID, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("rename browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
	var title string
	if err := d.Owner.QueryRow(t.Context(), `SELECT title FROM grimm_sessions WHERE id = $1`, created.ID).Scan(&title); err != nil {
		t.Fatal(err)
	}
	// The phone pass of the start page list renamed it back last.
	if title != "CSV to Markdown CLI" {
		t.Errorf("stored title = %q", title)
	}
}

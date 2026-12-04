package web

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestGrimmMarkdownTableBrowser serves a throwaway Grimm session whose manager replied with a
// wide Markdown table and a narrow one, and runs testdata/grimm_md_table_browser.py against it in
// headless Chromium at 390x844 and 1280x860: the wide table scrolls sideways inside its own
// wrapper with readable, padded columns while the page and the message stay inside the viewport.
// It writes PNG frames to GRIMM_MD_TABLE_BROWSER_OUT and is skipped unless that is set, or when
// Playwright or Chromium is missing.
func TestGrimmMarkdownTableBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GRIMM_MD_TABLE_BROWSER_OUT")
	if out == "" {
		t.Skip("GRIMM_MD_TABLE_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, _ := dbServer(t)
	id, _ := readySession(t, h)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+id+"/messages", `{"text":"Compare the hosts"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("message: %d %s", rec.Code, rec.Body)
	}
	d := h.(*testServer).d
	var mgr string
	if err := d.Owner.QueryRow(t.Context(), `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, id).Scan(&mgr); err != nil || mgr == "" {
		t.Fatalf("manager: %q %v", mgr, err)
	}
	reply := strings.Join([]string{
		"Here is how the hosts compare:",
		"",
		"| Host | Region | Status | CPU load | Memory | Last deploy | Notes |",
		"| --- | --- | --- | --- | --- | --- | --- |",
		"| build-alpha | us-east | healthy | 42% | 61% | 2026-12-02 14:05 | Runs the nightly integration suite and the image builds |",
		"| build-beta | eu-west | degraded | 91% | 88% | 2026-12-01 09:40 | Disk is filling up with old container layers; prune scheduled |",
		"| build-gamma | ap-south | healthy | 12% | 30% | 2026-11-30 22:15 | Idle most of the day |",
		"| build-delta | us-west | healthy | 5% | 20% | 2026-11-29 08:00 | Logs at https://logs.example.com/builds/build-delta/2026/11/29/integration-suite/run-000123456789/output.txt?download=1 |",
		"| build-epsilon | eu-north | healthy | 7% | 22% | 2026-11-28 17:30 | Set `INTELLIGENCE_BUILD_EPSILON_REMOTE_CACHE_DIRECTORY_OVERRIDE_PATH` then retry |",
		"| build-zeta | us-east | healthy | 9% | 25% | 2026-11-27 11:10 | Supercalifragilisticexpialidociouslyunbreakablelongwordwithoutanyspacesatall |",
		"",
		"And the short one:",
		"",
		"| Name | Count |",
		"| --- | --- |",
		"| ok | 3 |",
		"",
		"Want me to prune build-beta?",
	}, "\n")
	item, _ := json.Marshal(map[string]string{"type": "assistant_message", "text": reply})
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', $1, 'ep-1', now())
		ON CONFLICT (host, agent_id) DO UPDATE SET synced_at = now()`, mgr); err != nil {
		t.Fatalf("transcript: %v", err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item, at)
		VALUES ('host-1', $1, 1, 1, $2::jsonb, now() + interval '5 seconds')`, mgr, string(item)); err != nil {
		t.Fatalf("transcript entry: %v", err)
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	script := filepath.Join("testdata", "grimm_md_table_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+id, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("markdown table browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}

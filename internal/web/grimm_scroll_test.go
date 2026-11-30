package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestGrimmThreadScrollCSS(t *testing.T) {
	t.Parallel()
	css := readWebFile(t, "grimm.css")
	reThread := regexp.MustCompile(`(?s)\.g-thread\s*\{[^}]*\}`)
	m := reThread.FindString(css)
	if m == "" {
		t.Fatal("grimm.css missing .g-thread rule")
	}
	if strings.Contains(m, "scroll-behavior") && strings.Contains(m, "smooth") {
		t.Errorf(".g-thread must not use scroll-behavior: smooth: %s", m)
	}
	if strings.Contains(m, "overflow-anchor") && strings.Contains(m, "none") {
		t.Errorf(".g-thread must not disable CSS scroll anchoring with overflow-anchor: none: %s", m)
	}
	if !strings.Contains(css, ".g-thread.g-loading") {
		t.Error("grimm.css missing .g-thread.g-loading rule to hide thread until initial pin")
	}
	if !strings.Contains(css, ".g-new-pill") {
		t.Error("grimm.css missing .g-new-pill styling")
	}
}

func TestGrimmJSThreadPinPaginationAndNewPill(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_scroll.test.ts", "")
}

// TestGrimmScrollBrowser seeds a 359-row Grimm session and runs the committed Pixel-width
// headless browser verification script (internal/web/testdata/grimm_scroll_browser.py).
// Skips only when uv or Playwright/Chromium is unavailable in the environment.
func TestGrimmScrollBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_SCROLL_BROWSER_SCRIPT")
	if script == "" {
		t.Skip("set GRIMM_SCROLL_BROWSER_SCRIPT to run the headless browser scroll check")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, d := dbServer(t)
	id, _ := readySession(t, h)
	var acct int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, id).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	// Seed 359 thread rows (a realistic long-session size) with alternating human and notice/assistant rows.
	base := time.Now().Add(-10 * time.Hour)
	if _, err := d.Owner.Exec(t.Context(),
		`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, delivered_at, created_at)
		 SELECT $1, $2, 'thread',
		        CASE WHEN i % 2 = 0 THEN 'intelligence' ELSE 'human' END,
		        '',
		        CASE WHEN i % 2 = 0 THEN 'notice' ELSE 'human' END,
		        CASE WHEN i % 2 = 0
		             THEN format('Row %s: assistant/system reply mentioning **athena** and summarizing progress.', lpad(i::text, 3, '0'))
		             ELSE format('Row %s: checking Pixel scroll behavior and pagination with enough text to wrap across multiple lines on a 412px screen.', lpad(i::text, 3, '0'))
		        END,
		        $3 + (i * interval '1 minute'),
		        $3 + (i * interval '1 minute')
		 FROM generate_series(1, 359) AS i`,
		id, acct, base); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
	// The browser script deep-links to the tenth row, far above the first page.
	var deepMsgID int64
	if err := d.Owner.QueryRow(t.Context(),
		`SELECT id FROM grimm_messages WHERE session_id = $1 AND channel = 'thread' AND created_at = $2 + interval '10 minutes'`,
		id, base).Scan(&deepMsgID); err != nil {
		t.Fatalf("find deep-link row: %v", err)
	}
	deepItemID := fmt.Sprintf("m%d", deepMsgID)

	// Wrap handler to expose a test-only POST /_test/push-msg endpoint that inserts a new thread message and wakes SSE.
	mux := http.NewServeMux()
	mux.HandleFunc("POST /_test/push-msg", func(w http.ResponseWriter, r *http.Request) {
		text := r.URL.Query().Get("text")
		if text == "" {
			text = "Live incoming message"
		}
		if _, err := d.Owner.Exec(r.Context(),
			`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, delivered_at)
			 VALUES ($1, $2, 'thread', 'intelligence', '', 'notice', $3, now())`,
			id, acct, text); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, _ = d.Owner.Exec(r.Context(), `SELECT pg_notify('fleet', $1)`, "grimm:"+id)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", h)

	srv := serve(t, mux)
	c := h.(*testServer).cookie
	outDir := os.Getenv("GRIMM_SCROLL_BROWSER_OUT")
	if outDir == "" {
		outDir = t.TempDir()
	}
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+id, c.Name, c.Value, outDir, srv.URL+"/_test/push-msg", deepItemID)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("browser scroll check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}

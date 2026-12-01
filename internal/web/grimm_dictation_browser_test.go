package web

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// TestGrimmDictationBrowser serves a throwaway Grimm session with dictation on and runs
// testdata/grimm_dictation_browser.py against it in headless Chromium, with a fake microphone and
// a fake AssemblyAI stream: the words show live in the box above the large bar, the bar fills the
// composer with Cancel, the timer and meter, Edit and Send (over a draft too), Send shows the
// finishing spinner and sends it all, and a dropped stream leaves Retry and Cancel with the text
// kept, on a desktop and a phone viewport. It writes numbered PNGs to GRIMM_DICTATION_BROWSER_OUT
// (What's New captures them) and is skipped unless that is set, or when Playwright or Chromium is
// missing.
func TestGrimmDictationBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("GRIMM_DICTATION_BROWSER_OUT")
	if out == "" {
		t.Skip("GRIMM_DICTATION_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.AssemblyAIKey = "k" })
	id, _ := readySession(t, h)
	srv := serve(t, h)
	script := filepath.Join("testdata", "grimm_dictation_browser.py")
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+id, h.cookie.Name, h.cookie.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("dictation browser check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}

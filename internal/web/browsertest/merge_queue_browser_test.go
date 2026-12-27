package browsertest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestMergeQueueBrowser runs testdata/merge_queue_browser.py against /queue in headless Chromium, at
// desktop and phone sizes, for a plan, for a release that is being tested, stopped and failed, and for
// releases turned off after one landed and on before the first, each on its own throwaway database. It
// saves screenshots in MERGE_QUEUE_BROWSER_OUT, and is skipped unless that is set.
func TestMergeQueueBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MERGE_QUEUE_BROWSER_OUT")
	if out == "" {
		t.Skip("MERGE_QUEUE_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	for name, phase := range map[string]string{"planned": "planned", "testing": "checking", "stopped": "stopped", "failed": "blocked", "off": "closed", "on": "planned"} {
		for _, viewport := range []string{"desktop", "phone"} {
			t.Run(name+"/"+viewport, func(t *testing.T) {
				t.Parallel()
				h, d := dbServer(t)
				change := webtest.SeedReleases(t, d, h.Account.ID, phase)
				if mode := map[string]string{"off": "off", "on": "land"}[name]; mode != "" {
					if _, err := d.Owner.Exec(t.Context(), "UPDATE repo_queue_settings SET mode=$1, file_mode='land'", mode); err != nil {
						t.Fatal(err)
					}
				}
				srv := webtest.Serve(t, h)
				cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", filepath.Join("testdata", "merge_queue_browser.py"),
					srv.URL, h.Cookie.Name, h.Cookie.Value, out, viewport, name, change)
				b, err := cmd.CombinedOutput()
				if err != nil {
					var exitErr *exec.ExitError
					if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
						t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
					}
					t.Fatalf("merge queue browser check failed: %v\n%s", err, b)
				}
				stopped := webtest.Value[bool](t, d, `SELECT stopped FROM repo_queue_settings`)
				if want := name == "testing" || name == "stopped" || name == "failed"; stopped != want {
					t.Fatalf("the queue is stopped: %v, want %v", stopped, want)
				}
				if name == "testing" {
					if by := webtest.Value[string](t, d, `SELECT stopped_reason FROM repo_queue_settings`); by != "checks look wrong" {
						t.Fatalf("stopped because %q", by)
					}
				}
			})
		}
	}
}

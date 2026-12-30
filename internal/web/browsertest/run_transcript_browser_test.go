package browsertest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestRunTranscriptBrowser drives a V2 run's page (testdata/run_transcript_browser.py) as a desktop and a phone:
// what its container's agents say arrives without a reload and is there after the run ends, its links lead to
// the agents, and a run with nothing saved says why. RUN_TRANSCRIPT_BROWSER_OUT keeps the screenshots.
func TestRunTranscriptBrowser(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	for _, view := range []string{"desktop", "phone"} {
		t.Run(view, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			demo := webtest.SeedContainerRun(t, d, h)
			srv := webtest.Serve(t, h)
			out := t.TempDir()
			shots := os.Getenv("RUN_TRANSCRIPT_BROWSER_OUT")
			if shots == "" {
				shots = out
			}
			script := filepath.Join("testdata", "run_transcript_browser.py")
			cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL, h.Cookie.Name, h.Cookie.Value,
				view, out, shots, demo.Live, demo.Before, demo.Orchestrator, demo.Builder, demo.Reviewer)
			type result struct {
				out []byte
				err error
			}
			done := make(chan result, 1)
			go func() { b, err := cmd.CombinedOutput(); done <- result{b, err} }()
			// The page asks for each next thing to happen by making a file.
			steps := map[string]func(){
				"speak": func() {
					demo.Say(demo.Builder, webtest.DemoTool("Bash", "completed", map[string]any{"type": "shell", "command": "go test ./internal/payments/ -count=1", "output": "ok  \texample/shop/internal/payments\t0.4s", "exitCode": 0}),
						webtest.DemoText("assistant_message", "Every payment test passes."))
				},
				"end": func() {
					demo.Say(demo.Orchestrator, webtest.DemoText("assistant_message", "Landed. These are my last words."))
					demo.End()
				},
			}
			for {
				select {
				case r := <-done:
					if r.err != nil {
						var exitErr *exec.ExitError
						if errors.As(r.err, &exitErr) && exitErr.ExitCode() == 77 {
							t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(r.out)))
						}
						t.Fatalf("%v\n%s", r.err, r.out)
					}
					t.Log(string(r.out))
					return
				case <-time.After(50 * time.Millisecond):
					for name, step := range steps {
						if _, err := os.Stat(filepath.Join(out, name)); err == nil {
							step()
							delete(steps, name)
						}
					}
				}
			}
		})
	}
}

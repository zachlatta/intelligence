package browsertest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/web/webtest"
)

// TestRunPageBrowser seeds throwaway runs (one working on its build step, one waiting on a
// sign-off), serves the app and runs RUN_PAGE_SCRIPT (a Python browser driver) against their
// pages, for the What's New demo and reviews: RUN_PAGE_SCRIPT=driver.py RUN_PAGE_OUT=dir go test
// -run TestRunPageBrowser ./internal/web/browsertest. The script gets the URL, the session cookie's name and
// value, the output directory, and the two runs' ids. While it runs, the live run's builder keeps
// writing to its transcript.
func TestRunPageBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("RUN_PAGE_SCRIPT")
	if script == "" {
		t.Skip("RUN_PAGE_SCRIPT not set")
	}
	d := dbtest.New(t)
	h := newServer(t, d)
	demo := webtest.SeedRunPageDemo(t, d, h)
	srv := webtest.Serve(t, h)
	out := os.Getenv("RUN_PAGE_OUT")
	if out == "" {
		out = t.TempDir()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		steps := []func(at time.Time) error{
			func(at time.Time) error {
				return demo.Replace(ctx, "build-live", at, webtest.DemoTool("Bash", "completed", map[string]any{"type": "shell", "command": "go test ./internal/payments/...", "output": "ok  \texample/shop/internal/payments\t0.412s", "exitCode": 0}))
			},
			func(at time.Time) error {
				return demo.Add(ctx, "build-live", at, webtest.DemoText("assistant_message", "All payment tests pass. Next: the customer-facing message when every retry fails."))
			},
			func(at time.Time) error {
				return demo.Add(ctx, "build-live", at, webtest.DemoTool("Read", "completed", map[string]any{"type": "read", "filePath": "web/checkout/errors.ts", "offset": 1, "limit": 40, "content": "export const messages = {\n  card_declined: \"Your card was declined.\",\n};"}))
			},
			func(at time.Time) error {
				return demo.Add(ctx, "build-live", at, webtest.DemoTool("Edit", "running", map[string]any{"type": "edit", "filePath": "web/checkout/errors.ts", "unifiedDiff": "@@ -1,3 +1,4 @@\n export const messages = {\n   card_declined: \"Your card was declined.\",\n+  charge_retrying: \"We couldn't charge your card yet; we'll try again in a moment.\",\n };"}))
			},
			func(at time.Time) error {
				return demo.Replace(ctx, "build-live", at, webtest.DemoTool("Edit", "completed", map[string]any{"type": "edit", "filePath": "web/checkout/errors.ts", "unifiedDiff": "@@ -1,3 +1,4 @@\n export const messages = {\n   card_declined: \"Your card was declined.\",\n+  charge_retrying: \"We couldn't charge your card yet; we'll try again in a moment.\",\n };"}))
			},
			func(at time.Time) error {
				return demo.Add(ctx, "build-live", at, webtest.DemoTool("Bash", "running", map[string]any{"type": "shell", "command": "bun test web/checkout", "output": ""}))
			},
			func(at time.Time) error {
				return demo.Replace(ctx, "build-live", at, webtest.DemoTool("Bash", "completed", map[string]any{"type": "shell", "command": "bun test web/checkout", "output": " 12 pass\n 0 fail", "exitCode": 0}))
			},
			func(at time.Time) error {
				return demo.Add(ctx, "orch-live", at, webtest.DemoText("assistant_message", "The builder is done: retries with backoff, a clear message, and every test passes. Moving to **Independent review**."))
			},
			func(at time.Time) error { // the move, as the engine makes it: an event, the run's step, and the wake
				if _, err := d.Owner.Exec(ctx, `INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, to_step, text)
					SELECT id, account_id, $2, 'next', 1, 2, 'Built and tested: retries with backoff, 15 tests pass.' FROM workflow_runs WHERE id = $1`, demo.Live, at); err != nil {
					return err
				}
				if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET step = 2, current_activity = 'Reviewing the diff', activity_updated_at = $2 WHERE id = $1`, demo.Live, at); err != nil {
					return err
				}
				_, err := d.Owner.Exec(ctx, fleet.NotifySQL, fleet.WorkflowRunTopic(demo.Live))
				return err
			},
		}
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2500 * time.Millisecond):
			}
			if i >= len(steps) {
				continue
			}
			if err := steps[i](time.Now()); err != nil && ctx.Err() == nil {
				t.Errorf("demo step %d: %v", i, err)
				return
			}
		}
	}()
	cmd := exec.CommandContext(ctx, "python3", script, srv.URL, h.Cookie.Name, h.Cookie.Value, out, demo.Live, demo.Ask)
	b, err := cmd.CombinedOutput()
	fmt.Println(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("browser capture failed: %v", err)
	}
}

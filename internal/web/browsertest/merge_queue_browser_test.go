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
	"github.com/zachlatta/intelligence/internal/workflow"
)

// queueStatus is what the server would say of releases in each state the browser test shows.
func queueStatus(name string) workflow.ReleaseStatus {
	notices := []string{
		workflow.NoticeNoWall,
		"Whether the release App can get past the branch's rules: not known.",
	}
	confirm := workflow.ReleaseNeed{Code: "confirm", Text: "You have not turned landing on.", Who: "owner"}
	switch name {
	case "testing", "on":
		return workflow.ReleaseStatus{Gate: workflow.ReleasesLand, Binding: "binding-1", Notices: notices}
	case "confirm":
		return workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Binding: "binding-1", Needs: []workflow.ReleaseNeed{confirm}, Notices: notices}
	case "missing":
		return workflow.ReleaseStatus{Gate: workflow.ReleasesOff, Notices: notices, Needs: []workflow.ReleaseNeed{
			{Code: "server_setup", Text: "The server's release settings are missing: `RELEASE_REPO`, `RELEASE_REPO_ID`, `RELEASE_BRANCH`, `RELEASE_TRUSTED_PROXIES`.", Who: "setup"},
			{Code: "no_host", Text: "No release host is online with this version.", Who: "setup"},
			{Code: "file_mode", Text: "`.intelligence/queue.txt` on the main branch does not say `mode land`.", Who: "setup"},
			{Code: "check_login", Text: "The release login has not been checked in the last 10 minutes.", Who: "owner"},
			confirm,
		}}
	case "stopped", "clear": // a cleared one leaves the gate off
		return workflow.ReleaseStatus{Gate: workflow.ReleasesDraining, Binding: "binding-1", Notices: notices}
	case "stuck":
		return workflow.ReleaseStatus{Gate: workflow.ReleasesDraining, Binding: "binding-1", Needs: []workflow.ReleaseNeed{confirm},
			Notices: append(notices, "One push was already sent. It cannot be called back.")}
	}
	return workflow.ReleaseStatus{Gate: workflow.ReleasesOff}
}

// TestMergeQueueBrowser runs testdata/merge_queue_browser.py against /queue in headless Chromium, at
// desktop and phone sizes, for a plan, for a release that is being tested, stopped and failed, and for
// releases turned off after one landed and on before the first, for land with parts missing, land that
// waits for the owner's password, a release whose push nobody answered for and a stopped one that the owner
// clears, before and after, each on its own throwaway database. The browser answers the calls that would need a broker or a host. It saves screenshots in
// MERGE_QUEUE_BROWSER_OUT, and is skipped unless that is set.
func TestMergeQueueBrowser(t *testing.T) {
	t.Parallel()
	out := os.Getenv("MERGE_QUEUE_BROWSER_OUT")
	if out == "" {
		t.Skip("MERGE_QUEUE_BROWSER_OUT not set")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	for name, phase := range map[string]string{"planned": "planned", "testing": "checking", "stopped": "stopped", "failed": "blocked", "off": "closed", "on": "planned",
		"missing": "planned", "confirm": "planned", "stuck": "uncertain", "clear": "stopped", "cleared": "stopped"} {
		for _, viewport := range []string{"desktop", "phone"} {
			t.Run(name+"/"+viewport, func(t *testing.T) {
				t.Parallel()
				h, d := dbServer(t)
				change := webtest.SeedReleases(t, d, h.Account.ID, phase)
				if mode := map[string]string{"off": "off", "on": "land", "missing": "land", "stuck": "off"}[name]; mode != "" {
					if _, err := d.Owner.Exec(t.Context(), "UPDATE repo_queue_settings SET mode=$1, file_mode='land'", mode); err != nil {
						t.Fatal(err)
					}
				}
				if name == "on" {
					webtest.Exec(t, d, `UPDATE repo_queue_settings SET unwalled_host_allowlist='{"builder":["runner-1"]}'`)
				}
				if name == "stuck" {
					webtest.Exec(t, d, "UPDATE repo_merge_trains SET release_until = now() - interval '20 minutes'")
				}
				if name == "clear" || name == "cleared" {
					webtest.SeedStoppedLease(t, d, "pass", "fail", time.Minute)
				}
				if name == "cleared" {
					webtest.SeedCleared(t, d, true)
				}
				webtest.SeedReleaseStatus(t, d, queueStatus(name))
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
				if want := name == "testing" || name == "stopped" || name == "failed" || name == "clear" || name == "cleared"; stopped != want {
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

package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Where a run nobody named a machine for waits when none has room: on its workflow's own only when that
// has the run's repository, whatever else keeps it from starting there now, else on the first that does.

// startIn asks for a run of wf in repo, naming no machine.
func (f *placementFleet) startIn(t *testing.T, wf, repo string) (code int, body string) {
	t.Helper()
	req, err := json.Marshal(map[string]string{"workflowId": wf, "input": "Fix it", "repo": repo})
	if err != nil {
		t.Fatal(err)
	}
	rec := call(t, f.h, http.MethodPost, "/api/workflow-runs", string(req), sameOriginFetch)
	var out struct {
		ID string `json:"id"`
	}
	if rec.Code == http.StatusCreated && json.Unmarshal(rec.Body.Bytes(), &out) == nil {
		return rec.Code, out.ID
	}
	return rec.Code, rec.Body.String()
}

// waitsIn is a run of wf in repo that must wait on host.
func (f *placementFleet) waitsIn(t *testing.T, wf, repo, host string) (run string) {
	t.Helper()
	code, run := f.startIn(t, wf, repo)
	if code != http.StatusCreated {
		t.Fatalf("start = %d %s, want it queued on %s", code, run, host)
	}
	f.on(t, run, host, true)
	if got := runField(t, f.h, run, "repo"); got != repo {
		t.Errorf("run works in %v, want %s", got, repo)
	}
	return run
}

func TestARunWaitsForAFullMachineWithItsRepository(t *testing.T) {
	t.Parallel()
	for check, dynamic := range map[string]bool{"static": false, "dynamic": true} {
		t.Run(check, func(t *testing.T) {
			t.Parallel()
			limits := workflow.DefaultLimits()
			limits.DynamicAdmission = dynamic
			f := newPlacementFleet(t, func(c *Config) { c.QueueLimits = &limits }) // host-c alone has /w/other
			idle := busy{5, 0.2}
			f.loads(t, idle, idle, full)
			run := f.waitsIn(t, f.matched(t, "host-a"), "/w/other", "host-c")
			if why := fmt.Sprint(runField(t, f.h, run, "queue_reason")); !strings.HasPrefix(why, "host-c is near capacity") {
				t.Errorf("queue_reason = %q, want host-c's load", why)
			}
			f.loads(t, idle, idle, full) // a pass of the queue, which records who decides
			f.on(t, run, "host-c", true)
			if got := oneRow(t, f.h, `SELECT string_agg(DISTINCT decided_by, ' ') FROM admission_checks WHERE run_id = '`+run+`'`)[0]; got != check {
				t.Errorf("decided by %v, want %s", got, check)
			}
			f.loads(t, idle, idle, idle)
			f.on(t, run, "host-c", false)
		})
	}
}

// The workflow's own machine need not be one that the run may start on now, only have its repository.
// host-a, first by name, has it too, so a run that left its own would wait there.
func TestARunWaitsOnItsOwnMachineThatHasItsRepository(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]string{
		"full":                         ``,
		"disconnected":                 `UPDATE hosts SET stream_id = NULL, connected = false WHERE name = 'host-b'`,
		"draining":                     `UPDATE hosts SET lifecycle = 'draining' WHERE name = 'host-b'`,
		"without the model's provider": `UPDATE hosts SET providers = '[{"name":"claude","available":true,"models":[{"id":"example"}]}]' WHERE name = 'host-b'`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t) // host-a and host-b have /w/app
			f.loads(t, full, full, busy{5, 0.2})
			if set != "" {
				ownerExec(t, f.d, set)
			}
			f.waitsIn(t, f.matched(t, "host-b"), "/w/app", "host-b")
		})
	}
}

func TestARepositoryNoMachineHasIsStillRefused(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t)
	f.loads(t, full, full, full)
	code, body := f.startIn(t, f.matched(t, "host-a"), "/w/nowhere")
	if code != http.StatusBadRequest || !strings.Contains(body, "requested repository /w/nowhere is not reported on host host-a; it reports: /w/app") {
		t.Errorf("start = %d %s, want it refused with what host-a reports", code, body)
	}
}

// A "Repo:" line chooses the machine as well: one with room that lacks the repository would lose the choice.
func TestARepoLineWaitsOnAMachineWithTheRepository(t *testing.T) {
	t.Parallel()
	for name, own := range map[string]busy{"its own is full": full, "its own has room": {5, 0.2}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t) // host-c alone has /w/other
			f.loads(t, own, full, full)
			run := startRun(t, f.h, f.matched(t, "host-a"), "Repo: /w/other\n\nFix it")
			f.on(t, run, "host-c", true)
			if sel, repo := runField(t, f.h, run, "project_selected"), runField(t, f.h, run, "repo"); sel != true || repo != "/w/other" {
				t.Errorf("project selected %v, repo %v, want /w/other", sel, repo)
			}
		})
	}
}

// A workflow set to a burst devbox that may do the work but lacks the repository: a machine with it.
// One the box sends home keeps its home when that has the repository, though it takes no work now.
func TestABurstDevboxsRunWaitsOnAMachineWithItsRepository(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		allowed bool
		want    string
	}{"the box may do it": {true, "host-b"}, "the box sends it home": {false, "host-a"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newPlacementFleet(t)
			f.roots["host-a"], f.roots["host-b"], f.roots["host-c"] = "/w/other", "/w/other", "/w/app"
			f.loads(t, full, full, full)
			wf := f.matched(t, "host-c")
			if tc.allowed {
				allowOnBoxes(t, f.d, wf, "host-a", "/w/other")
				allowOnBoxes(t, f.d, wf, "host-b", "/w/other")
			}
			ownerExec(t, f.d, `UPDATE hosts SET ephemeral = name = 'host-c', lifecycle = CASE name WHEN 'host-a' THEN 'draining' ELSE 'ready' END`)
			f.waitsIn(t, wf, "/w/other", tc.want)
		})
	}
}

package web

import (
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// assigned is the host the account's SQL and the run's own page say run is assigned to, which agree.
func (f *placementFleet) assigned(t *testing.T, run string) string {
	t.Helper()
	code, r := sqlPost(t, f.h, q(`SELECT assigned_host FROM workflow_run_assigned_hosts WHERE run_id = '`+run+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("assigned host of %s: %d %+v", run, code, r)
	}
	host := r.Rows[0][0].(string)
	page := call(t, f.h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()
	m := regexp.MustCompile(`<span>on <b class="mono"[^>]*>([^<]*)</b></span>`).FindStringSubmatch(page)
	if m == nil || m[1] != host {
		t.Fatalf("the run's page says it is on %q, SQL says %q", m, host)
	}
	return host
}

func (f *placementFleet) moveTo(t *testing.T, run, host string) {
	t.Helper()
	if w := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/host", `{"host":"`+host+`"}`, sameOriginFetch); w.Code != http.StatusOK {
		t.Fatalf("move to %s: %d %s", host, w.Code, w.Body)
	}
}

// A run any machine may take is assigned to auto, whichever host's queue it waits in, until one takes
// it. Only a run that someone named a machine for is assigned to it before that.
func TestARunIsAssignedToAutoUntilAMachineTakesIt(t *testing.T) {
	t.Parallel()
	f := roomFleet(t) // the workflow is on host-b
	f.loads(t, full, full, full)
	open := startRun(t, f.h, f.wf, "Fix the login page")
	f.clock.Add(time.Second) // the queue goes by age
	named := startNamed(t, f.h, f.wf, "Fix the signup page", "host-b")
	f.on(t, open, "host-b", true)
	f.on(t, named, "host-b", true)
	if a, b := f.assigned(t, open), f.assigned(t, named); a != "auto" || b != "host-b" {
		t.Fatalf("assigned to %s and %s, want auto and host-b", a, b)
	}
	page := call(t, f.h, http.MethodGet, "/workflow-runs/"+open, "", nil).Body.String()
	if want := "1st in line for auto"; !strings.Contains(page, want) {
		t.Errorf("the run's page lacks %q", want)
	}
	finder := startRun(t, f.h, f.matched(t, "host-b"), "Fix the search box")
	page = call(t, f.h, http.MethodGet, "/workflow-runs/"+finder, "", nil).Body.String()
	if want := `Waits in the queue for room on <span class="mono">auto</span>`; !strings.Contains(page, want) {
		t.Errorf("the page of a run whose project is not chosen lacks %q", want)
	}
	if w := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+finder+"/cancel", "{}", sameOriginFetch); w.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}

	// The list, its search and the queue banners say the same.
	list := call(t, f.h, http.MethodGet, "/workflows", "", nil).Body.String()
	for _, want := range []string{`>1 run queued on <span class="mono">auto</span>`, `>1 run queued on <span class="mono">host-b</span>`, "1st in line for auto", "2nd in line for host-b"} {
		if !strings.Contains(strings.ReplaceAll(list, "<b>", ">"), want) {
			t.Errorf("/workflows lacks %q", want)
		}
	}
	for query, want := range map[string]string{"login+host-b": "", "login+auto": open, "signup+host-b": named} {
		body := call(t, f.h, http.MethodGet, "/workflows?q="+query, "", nil).Body.String()
		_, rows, _ := strings.Cut(body, `<div id="runs">`)
		if strings.Contains(rows, "/workflow-runs/") != (want != "") || !strings.Contains(rows, want) {
			t.Errorf("search %q does not find what the list shows (want %q)", query, want)
		}
	}

	// Named, set back to auto, and named again, with no host change of its own.
	for _, to := range []string{"host-b", "auto", "host-b", "auto"} {
		f.moveTo(t, open, to)
		if got := f.assigned(t, open); got != to {
			t.Fatalf("moved to %s, but assigned to %s", to, got)
		}
	}

	// Canceled before a machine took it, it never had one.
	other := startRun(t, f.h, f.wf, "Fix the logout page")
	if w := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+other+"/cancel", "{}", sameOriginFetch); w.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	if got := f.assigned(t, other); got != "auto" {
		t.Errorf("canceled in the queue, assigned to %s", got)
	}

	// A machine takes it, and it is on that one from then on.
	f.together(t, full, full, busy{10, 0.2})
	f.on(t, open, "host-c", false)
	if a, b := f.assigned(t, open), f.assigned(t, named); a != "host-c" || b != "host-b" {
		t.Fatalf("assigned to %s and %s, want host-c and host-b", a, b)
	}
	if w := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+open+"/cancel", "{}", sameOriginFetch); w.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	if got := f.assigned(t, open); got != "host-c" {
		t.Errorf("canceled on host-c, assigned to %s", got)
	}
}

// Runs for any machine can wait in several hosts' queues: the Workflows page counts them as one line.
func TestRunsForAnyMachineAreOneQueue(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	f.loads(t, full, full, full)
	first := startRun(t, f.h, f.wf, "Fix the login page")
	second := startRun(t, f.h, f.wf, "Fix the signup page")
	ownerExec(t, f.d, `UPDATE workflow_runs SET host = 'host-a', created_at = created_at + interval '1 minute' WHERE id = $1`, second)
	list := call(t, f.h, http.MethodGet, "/workflows", "", nil).Body.String()
	if n := strings.Count(list, "queue-head"); n != 1 {
		t.Errorf("%d queue banners, want one", n)
	}
	if !strings.Contains(list, `<b>2 runs queued on <span class="mono">auto</span>.</b> Next: <a href="/workflow-runs/`+first) {
		t.Error("the banner does not count both runs with the oldest next")
	}
}

// A run that waits on another for a dependency is assigned to auto too, also where others name it.
func TestADependentRunIsAssignedToAuto(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	f.loads(t, full, full, full)
	first := startRun(t, f.h, f.wf, "Fix the login page")
	w := call(t, f.h, http.MethodPost, "/api/workflow-runs", `{"workflowId":"`+f.wf+`","input":"Then the signup page","dependsOn":["`+first+`"]}`, sameOriginFetch)
	if w.Code != http.StatusCreated {
		t.Fatalf("start a dependent run: %d %s", w.Code, w.Body)
	}
	code, r := sqlPost(t, f.h, q(`SELECT id::text FROM workflow_runs WHERE status = '`+workflow.WaitingDependency+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("dependent run: %d %+v", code, r)
	}
	dependent := r.Rows[0][0].(string)
	if got := f.assigned(t, dependent); got != "auto" {
		t.Errorf("waits on a dependency, assigned to %s", got)
	}
	page := call(t, f.h, http.MethodGet, "/workflow-runs/"+dependent, "", nil).Body.String()
	_, waits, _ := strings.Cut(page, "Waiting on:</strong>")
	waits, _, _ = strings.Cut(waits, "</ul>")
	if !strings.Contains(waits, "· auto") || strings.Contains(waits, "host-b") {
		t.Errorf("the run it waits on is listed as %q, want on auto", waits)
	}
}

// The workflow map's own two queries put a run any machine may take on auto, as a node and upstream.
func TestTheWorkflowMapPutsAnOpenRunOnAuto(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	f.loads(t, full, full, full)
	open := startRun(t, f.h, f.wf, "Fix the login page")
	f.clock.Add(time.Second) // the queue goes by age
	named := startNamed(t, f.h, f.wf, "Fix the signup page", "host-b")
	for _, on := range []string{open, named} {
		if w := call(t, f.h, http.MethodPost, "/api/workflow-runs", `{"workflowId":"`+f.wf+`","input":"Then the next page","dependsOn":["`+on+`"]}`, sameOriginFetch); w.Code != http.StatusCreated {
			t.Fatalf("start a dependent run: %d %s", w.Code, w.Body)
		}
	}
	model, err := os.ReadFile("ts/workflow_dag/model.ts")
	if err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"NODES_SQL": "id", "EDGES_SQL": "from_id"} {
		m := regexp.MustCompile(name + ` = "([^"]+)"`).FindSubmatch(model)
		if m == nil {
			t.Fatalf("no %s in model.ts", name)
		}
		host := map[string]string{"NODES_SQL": "host", "EDGES_SQL": "from_host"}[name]
		got := map[any]any{}
		for _, r := range graphRows(t, f.h, string(m[1])) {
			got[r[id]] = r[host]
		}
		if got[open] != "auto" || got[named] != "host-b" {
			t.Errorf("%s: %v and %v, want auto and host-b", name, got[open], got[named])
		}
	}
}

// A run's snapshot in the workflow API has both hosts, and one that is only named or opened has changed.
func TestARunSnapshotHasItsAssignedHost(t *testing.T) {
	t.Parallel()
	s := runSummaryFromRow(runRow{Host: "host-1", AssignedHost: "auto"})
	if s.Host != "host-1" || s.AssignedHost != "auto" {
		t.Errorf("host %q, assigned %q", s.Host, s.AssignedHost)
	}
	named := s
	named.AssignedHost = "host-1"
	if !runSnapshotChanged(s, named) || runSnapshotChanged(s, s) {
		t.Error("naming a run's machine is no change of its snapshot")
	}
}

package web

import (
	"fmt"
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

// inLine is run's place and the host it waits for, which the runs list, its own page and the workflow map
// must all give alike.
func (f *placementFleet) inLine(t *testing.T, run string) string {
	t.Helper()
	place := regexp.MustCompile(`\d+(?:st|nd|rd|th) in line for [a-z0-9-]+`)
	list := call(t, f.h, http.MethodGet, "/workflows", "", nil).Body.String()
	_, rows, _ := strings.Cut(list, `<div id="runs">`)
	_, row, _ := strings.Cut(rows, "/workflow-runs/"+run)
	row, _, _ = strings.Cut(row, "</tr>")
	got := place.FindString(row)
	if page := place.FindString(call(t, f.h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()); page != got {
		t.Errorf("the list says %q, the run's page %q", got, page)
	}
	model, err := os.ReadFile("ts/workflow_dag/model.ts")
	if err != nil {
		t.Fatal(err)
	}
	nodes := graphRows(t, f.h, string(regexp.MustCompile(`NODES_SQL = "([^"]+)"`).FindSubmatch(model)[1]))
	n := graphNodeByID(nodes, run)
	if at := ordinal(int(n["queue_position"].(float64))) + " in line for " + fmt.Sprint(n["host"]); at != got {
		t.Errorf("the list says %q, the workflow map %q", got, at)
	}
	return got
}

func (f *placementFleet) wantLine(t *testing.T, want map[string]string) {
	t.Helper()
	for run, place := range want {
		if got := f.inLine(t, run); got != place {
			t.Errorf("%v is %q, want %q", runField(t, f.h, run, "title"), got, place)
		}
	}
}

// wantHead checks the queue banner of host: how many runs wait for it, and which of them goes first.
func (f *placementFleet) wantHead(t *testing.T, host string, runs int, next string) {
	t.Helper()
	list := call(t, f.h, http.MethodGet, "/workflows", "", nil).Body.String()
	m := regexp.MustCompile(`queue-head" data-host="` + host + `"><b>(\d+) runs? queued.*?/workflow-runs/([0-9a-f-]+)`).FindStringSubmatch(list)
	if m == nil || m[1] != fmt.Sprint(runs) || m[2] != next {
		t.Errorf("banner of %s = %q, want %d runs with %s next", host, m, runs, next)
	}
}

// v2 queues a V2 run for any container host, or for the one it is named for.
func (f *placementFleet) v2(t *testing.T, title, named string) string {
	t.Helper()
	var id string
	if err := f.d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, host_auto, title, input, status, runtime, created_at, updated_at)
		SELECT account_id, id, version, '', $2 = '', $3, $3, 'queued', 'container', $4, $4 FROM workflows WHERE id = $1 RETURNING id::text`,
		f.wf, named, title, f.clock.Now()).Scan(&id); err != nil {
		t.Fatal(err)
	}
	ownerExec(t, f.d, `INSERT INTO run_placements (run_id, account_id, affinity, req_cpus, req_mem, req_disk, queued_at)
		SELECT id, account_id, $2, 1, 1, 0, created_at FROM workflow_runs WHERE id = $1`, id, named)
	f.clock.Add(time.Second)
	return id
}

// Runs any machine may take wait in one line, by priority and then age, whichever hosts' queues they are
// in. A run for one machine has its place among all that wait there.
func TestRunsForAnyMachineHaveOnePlaceEach(t *testing.T) {
	t.Parallel()
	f := roomFleet(t)
	f.loads(t, full, full, full)
	start := func(title, host string) string {
		run := f.startOn(t, f.wf, title, host)
		f.clock.Add(time.Second)
		return run
	}
	older := start("Older on host-a", "")
	ownerExec(t, f.d, `UPDATE workflow_runs SET host = 'host-a' WHERE id = $1`, older)
	container := f.v2(t, "V2 for any", "")
	urgent := start("Urgent on host-b", "")
	named := start("Named host-b", "host-b")
	f.wantLine(t, map[string]string{older: "1st in line for auto", container: "2nd in line for auto", urgent: "3rd in line for auto", named: "2nd in line for host-b"})
	f.wantHead(t, "auto", 3, older)

	// Priority goes before age, also across hosts.
	ownerExec(t, f.d, `UPDATE workflow_runs SET priority = 'immediate' WHERE id = $1`, urgent)
	f.wantLine(t, map[string]string{urgent: "1st in line for auto", older: "2nd in line for auto", container: "3rd in line for auto", named: "2nd in line for host-b"})
	f.wantHead(t, "auto", 3, urgent)
	f.wantHead(t, "host-b", 1, named)
	if list := call(t, f.h, http.MethodGet, "/workflows", "", nil).Body.String(); !strings.Contains(list, "(2nd in line, behind runs any machine may take)") {
		t.Error("the banner of host-b does not say why its next run is 2nd in line")
	}

	// Named, a run leaves the line of auto and keeps its place on its machine; set back, it is in it again.
	// (An immediate run would start there, whatever the load: one that landed goes first too, with room.)
	ownerExec(t, f.d, `UPDATE workflow_runs SET priority = 'normal' WHERE id = $1`, urgent)
	ownerExec(t, f.d, `INSERT INTO workflow_run_events (run_id, account_id, kind, text, at) SELECT id, account_id, 'landed', '', $2 FROM workflow_runs WHERE id = $1`, urgent, f.clock.Now())
	f.moveTo(t, urgent, "host-b")
	f.wantLine(t, map[string]string{urgent: "1st in line for host-b", named: "2nd in line for host-b", older: "1st in line for auto", container: "2nd in line for auto"})
	f.wantHead(t, "host-b", 2, urgent)
	f.wantHead(t, "auto", 2, older)
	f.moveTo(t, urgent, "auto")
	f.wantLine(t, map[string]string{urgent: "1st in line for auto", older: "2nd in line for auto", named: "2nd in line for host-b"})

	// Each machine has its own line, and a V2 run named for one is in that.
	other := start("Named host-c", "host-c")
	pinned := f.v2(t, "V2 for host-c", "host-c")
	f.wantLine(t, map[string]string{other: "1st in line for host-c", pinned: "2nd in line for host-c", container: "3rd in line for auto", named: "2nd in line for host-b"})
	f.wantHead(t, "host-c", 2, other)
}

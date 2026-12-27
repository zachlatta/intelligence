package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// placementFleet is three connected hosts on a fake clock: host-a and host-b report /w/app,
// host-c reports only /w/other. Its workflow works in /w/app on host-a.
type placementFleet struct {
	h       http.Handler
	d       dbtest.DB
	clock   *fakeClock
	streams map[string]*rawHost
	roots   map[string]string
	wf      string
}

func newPlacementFleet(t *testing.T, opts ...func(*Config)) *placementFleet {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now, c.QueueInterval = clock.Now, time.Hour
		for _, o := range opts {
			o(c)
		}
	})
	f := &placementFleet{h: h, d: d, clock: clock, streams: map[string]*rawHost{},
		roots: map[string]string{"host-a": "/w/app", "host-b": "/w/app", "host-c": "/w/other"}}
	for _, host := range []string{"host-a", "host-b", "host-c"} {
		f.streams[host] = sendReport(t, h, hostReport(host, f.roots[host]))
	}
	def := workflow.Starting
	def.Host = "host-a"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	f.wf = createWorkflow(t, h, def)
	return f
}

// load sends host's newest minute: cpu busy %, and mem the share of memory used. Each minute the
// host sends is also a pass of the queue.
func (f *placementFleet) load(t *testing.T, host string, cpu, mem float64) {
	t.Helper()
	b := f.streams[host]
	rep := hostReport(host, f.roots[host])
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	hostMinute(t, b, f.clock.Now().Add(-time.Minute), cpu, mem)
}

func (f *placementFleet) moves(t *testing.T, run string) [][]any {
	t.Helper()
	code, r := sqlPost(t, f.h, q(`SELECT from_host, to_host, kind FROM workflow_run_host_moves WHERE run_id = '`+run+`' ORDER BY id`))
	if code != http.StatusOK {
		t.Fatalf("moves: %d %+v", code, r)
	}
	return r.Rows
}

// A run for host "auto" starts on a connected host with the repository and room, not on the
// workflow's own host when that one is full, and never on a host without the repository however
// idle. Queued, it moves to the first such host that has room.
func TestAutoPlacementPicksTheHostWithRoom(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t)
	f.load(t, "host-a", 97, 0.5) // full
	f.load(t, "host-b", 10, 0.2) // room
	f.load(t, "host-c", 1, 0.05) // idle, but without /w/app

	code, run := startRunOn(t, f.h, f.wf, "Fix the login page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, run)
	}
	if host, chosen := runHost(t, f.h, run); host != "host-b" || !chosen {
		t.Fatalf("auto run on %s (chosen %v), want host-b", host, chosen)
	}
	if s := runField(t, f.h, run, "status"); s == "queued" {
		t.Fatalf("auto run queued on host-b with room: %v", runField(t, f.h, run, "queue_reason"))
	}
	if auto := runField(t, f.h, run, "host_auto"); auto != true {
		t.Fatalf("host_auto = %v", auto)
	}
	if ws := f.streams["host-b"].command(); ws.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("host-b got %s, want the run's workspace", ws.Kind)
	}

	// Every host with the repository is full: the run waits, on one that has it.
	f.load(t, "host-b", 97, 0.5)
	code, second := startRunOn(t, f.h, f.wf, "Fix the signup page", "auto")
	if code != http.StatusCreated {
		t.Fatalf("POST host auto = %d %s", code, second)
	}
	if s := runField(t, f.h, second, "status"); s != "queued" {
		t.Fatalf("second auto run = %v, want queued", s)
	}
	if host, _ := runHost(t, f.h, second); host != "host-a" {
		t.Fatalf("queued auto run on %s, want host-a (the workflow's, which has the repository)", host)
	}
	f.load(t, "host-c", 1, 0.05) // a queue pass: host-c is idle but has no /w/app
	if host, _ := runHost(t, f.h, second); host == "host-c" {
		t.Fatal("auto run placed on host-c, which has not reported /w/app")
	}
	if s := runField(t, f.h, second, "status"); s != "queued" {
		t.Fatalf("second auto run = %v with no host with room, want queued", s)
	}

	// host-b has room again: the queue places the run there and starts it.
	f.load(t, "host-b", 10, 0.2)
	if host, chosen := runHost(t, f.h, second); host != "host-b" || !chosen {
		t.Fatalf("queued auto run on %s (chosen %v) once host-b had room, want host-b", host, chosen)
	}
	if s := runField(t, f.h, second, "status"); s == "queued" {
		t.Fatalf("placed auto run still queued: %v", runField(t, f.h, second, "queue_reason"))
	}
	if m := f.moves(t, second); len(m) != 1 || m[0][0] != "host-a" || m[0][1] != "host-b" || m[0][2] != "auto" {
		t.Fatalf("moves = %+v", m)
	}
	code, r := sqlPost(t, f.h, q(`SELECT count(*) FROM workflow_runs`))
	if code != http.StatusOK || r.Rows[0][0] != float64(2) {
		t.Fatalf("runs = %+v, want the two", r)
	}

	// No connected host of the account's has the repository: refused, nothing made.
	d := workflow.Starting
	d.Host = "host-a"
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/nowhere"}
	nowhere := createWorkflow(t, f.h, d)
	if code, body := startRunOn(t, f.h, nowhere, "x", "auto"); code != http.StatusBadRequest || !strings.Contains(body, "/w/nowhere") {
		t.Fatalf("auto run of /w/nowhere = %d %s, want 400 naming the repository", code, body)
	}
}

// A queued run whose maker is not known to have left its host open (host_named NULL: the server
// version before that column made it) moves to another host with the repository and room after the
// re-place wait, once. Before the wait, and after it has been re-placed, it stays.
func TestALongQueuedRunIsRePlacedOnce(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t)
	f.load(t, "host-a", 97, 0.5)
	f.load(t, "host-b", 97, 0.5)
	f.load(t, "host-c", 1, 0.05)

	first := startRun(t, f.h, f.wf, "Fix the login page")
	f.clock.Add(time.Second)
	second := startRun(t, f.h, f.wf, "Fix the signup page")
	for _, run := range []string{first, second} {
		if s := runField(t, f.h, run, "status"); s != "queued" {
			t.Fatalf("run on full host-a = %v, want queued", s)
		}
	}
	ownerExec(t, f.d, `UPDATE workflow_runs SET host_named = NULL`)

	f.load(t, "host-b", 10, 0.2) // room on host-b, but neither has waited long
	for _, run := range []string{first, second} {
		if host, _ := runHost(t, f.h, run); host != "host-a" {
			t.Fatalf("a run that has not waited long moved to %s", host)
		}
	}

	// The first was re-placed once already (it came to host-a that way): it is not moved again.
	if _, err := f.d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET replaced_at = $2 WHERE id = $1", first, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(workflow.DefaultLimits().ReplaceAfter + time.Minute)
	f.load(t, "host-a", 97, 0.5)
	f.load(t, "host-c", 1, 0.05)
	f.load(t, "host-b", 10, 0.2)

	if host, chosen := runHost(t, f.h, second); host != "host-b" || !chosen {
		t.Fatalf("long-queued run on %s (chosen %v), want re-placed on host-b", host, chosen)
	}
	if s := runField(t, f.h, second, "status"); s == "queued" {
		t.Fatalf("re-placed run still queued: %v", runField(t, f.h, second, "queue_reason"))
	}
	if runField(t, f.h, second, "replaced_at") == nil {
		t.Fatal("re-placed run has no replaced_at")
	}
	if m := f.moves(t, second); len(m) != 1 || m[0][0] != "host-a" || m[0][1] != "host-b" || m[0][2] != "replace" {
		t.Fatalf("moves = %+v", m)
	}
	if host, _ := runHost(t, f.h, first); host != "host-a" {
		t.Fatalf("a run re-placed once moved again, to %s", host)
	}
	f.load(t, "host-b", 10, 0.2)
	if m := f.moves(t, first); len(m) != 0 {
		t.Fatalf("a run re-placed once moved again: %+v", m)
	}
	if m := f.moves(t, second); len(m) != 1 {
		t.Fatalf("re-placed run moved again: %+v", m)
	}
}

// moveHost is the move route: a signed-in browser (or an API caller) moves a queued run.
func moveHost(t *testing.T, h http.Handler, run, host string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"host": host})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/host", string(body), sameOriginFetch)
	return rec.Code, rec.Body.String()
}

// Moving a queued run changes its host in place: the same run, the same approved proposal, and
// it leaves the old host's queue in the same transaction. Nothing is made twice.
func TestAMoveLeavesExactlyOneRun(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t)
	f.load(t, "host-a", 97, 0.5)
	f.load(t, "host-b", 97, 0.5)
	f.load(t, "host-c", 1, 0.05)

	body, _ := json.Marshal(map[string]string{"operation": "run", "workflowId": f.wf, "input": "Fix the login page", "summary": "login is broken"})
	rec := call(t, anon(f.h), http.MethodPost, "/api/workflow-proposals", string(body), map[string]string{"Authorization": "Bearer " + keyOf(t, f.h, "host-a")})
	if rec.Code != http.StatusCreated {
		t.Fatalf("propose = %d %s", rec.Code, rec.Body)
	}
	var p struct{ ID string }
	json.Unmarshal(rec.Body.Bytes(), &p)
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-proposals/"+p.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	code, r := sqlPost(t, f.h, q(`SELECT started_run_id::text FROM workflow_proposals WHERE id = '`+p.ID+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("proposal: %d %+v", code, r)
	}
	run := r.Rows[0][0].(string)
	if s := runField(t, f.h, run, "status"); s != "queued" {
		t.Fatalf("approved run = %v, want queued on full host-a", s)
	}

	// Refused: a host without the repository, a host not the account's, and nothing to move to: the
	// run is already kept on host-a, which nobody had named for it before.
	if code, body := moveHost(t, f.h, run, "host-a"); code != http.StatusOK || !strings.Contains(body, "kept on host-a") {
		t.Fatalf("keep on its own host = %d %s", code, body)
	}
	if code, body := moveHost(t, f.h, run, "host-c"); code != http.StatusBadRequest || !strings.Contains(body, "/w/app") {
		t.Fatalf("move to host-c = %d %s, want 400 naming /w/app", code, body)
	}
	if code, body := moveHost(t, f.h, run, "nowhere"); code != http.StatusBadRequest {
		t.Fatalf("move to nowhere = %d %s, want 400", code, body)
	}
	if code, body := moveHost(t, f.h, run, "host-a"); code != http.StatusConflict {
		t.Fatalf("move to its own host = %d %s, want 409", code, body)
	}

	if code, body := moveHost(t, f.h, run, "host-b"); code != http.StatusOK {
		t.Fatalf("move to host-b = %d %s", code, body)
	}
	if host, chosen := runHost(t, f.h, run); host != "host-b" || !chosen {
		t.Fatalf("moved run on %s (chosen %v), want host-b", host, chosen)
	}
	code, r = sqlPost(t, f.h, q(`SELECT count(*) FROM workflow_runs`))
	if code != http.StatusOK || r.Rows[0][0] != float64(1) {
		t.Fatalf("runs after the move = %+v, want exactly one", r)
	}
	code, r = sqlPost(t, f.h, q(`SELECT run_id::text, host FROM workflow_run_queue`))
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != run || r.Rows[0][1] != "host-b" {
		t.Fatalf("queue after the move = %d %+v, want the run on host-b only", code, r)
	}
	code, r = sqlPost(t, f.h, q(`SELECT started_run_id::text, status FROM workflow_proposals WHERE id = '`+p.ID+`'`))
	if code != http.StatusOK || r.Rows[0][0] != run || r.Rows[0][1] != "applied" {
		t.Fatalf("proposal after the move = %+v, want the same run, applied", r)
	}
	if m := f.moves(t, run); len(m) != 1 || m[0][0] != "host-a" || m[0][1] != "host-b" || m[0][2] != "move" {
		t.Fatalf("moves = %+v", m)
	}

	// Moved to "auto", it goes where there is room: host-a once it has some.
	if code, body := moveHost(t, f.h, run, "auto"); code != http.StatusOK {
		t.Fatalf("move to auto = %d %s", code, body)
	}
	f.load(t, "host-a", 10, 0.2)
	if host, _ := runHost(t, f.h, run); host != "host-a" {
		t.Fatalf("auto run on %s once host-a had room, want host-a", host)
	}
	if s := runField(t, f.h, run, "status"); s == "queued" {
		t.Fatal("auto run still queued with room on host-a")
	}

	// A run that has started is never moved.
	if code, body := moveHost(t, f.h, run, "host-b"); code != http.StatusConflict {
		t.Fatalf("move of a started run = %d %s, want 409", code, body)
	}
	code, r = sqlPost(t, f.h, q(`SELECT count(*) FROM workflow_runs`))
	if code != http.StatusOK || r.Rows[0][0] != float64(1) {
		t.Fatalf("runs = %+v, want exactly one", r)
	}
}

// startDependent posts a run of wf after upstream (on any finish), with host and repo.
func startDependent(t *testing.T, h http.Handler, wf, input, host, repo, upstream string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"workflowId": wf, "input": input, "host": host, "repo": repo,
		"dependsOn": []string{upstream}, "dependencyCondition": "on_any_finish"})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST dependent run = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	return out.ID
}

// An auto run that waits on a dependency, made while the only host with its repository was away,
// is placed on that host when released, not failed on the workflow's host, which lacks it.
func TestAnAutoDependentRunIsReleasedOntoAHostWithItsRepository(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t, manualHeartbeats)
	f.roots["host-a"] = "/w/other" // only host-b has /w/app
	f.load(t, "host-a", 10, 0.2)
	f.load(t, "host-b", 10, 0.2)
	upstream := startRun(t, f.h, f.wf, "Set things up")

	f.clock.Add(2 * time.Minute) // host-b is away: only host-a and host-c report in
	f.load(t, "host-a", 10, 0.2)
	f.load(t, "host-c", 10, 0.2)
	run := startDependent(t, f.h, f.wf, "Then fix the login page", "auto", "", upstream)
	if s := runField(t, f.h, run, "status"); s != "waiting_dependency" {
		t.Fatalf("dependent run = %v, want waiting_dependency", s)
	}

	f.load(t, "host-b", 10, 0.2) // back
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+upstream+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel upstream = %d %s", rec.Code, rec.Body)
	}
	f.load(t, "host-b", 10, 0.2) // a queue pass: dependencies reconcile
	if s := runField(t, f.h, run, "status"); s == "failed" || s == "waiting_dependency" {
		t.Fatalf("released auto run = %v (%v), want started on host-b", s, runField(t, f.h, run, "error"))
	}
	if host, _ := runHost(t, f.h, run); host != "host-b" {
		t.Fatalf("released auto run on %s, want host-b, the only host with /w/app", host)
	}
}

// A run waiting on dependencies that names its repository cannot move to a host without it,
// even before its project is selected.
func TestAMoveOfAWaitingRunNeedsItsRequestedRepository(t *testing.T) {
	t.Parallel()
	f := newPlacementFleet(t)
	f.load(t, "host-a", 97, 0.5)
	match := workflow.Starting
	match.Host = "host-a"
	wf := createWorkflow(t, f.h, match)
	upstream := startRun(t, f.h, f.wf, "Set things up")
	run := startDependent(t, f.h, wf, "Fix the login page", "", "/w/app", upstream)
	if s := runField(t, f.h, run, "status"); s != "waiting_dependency" {
		t.Fatalf("dependent run = %v, want waiting_dependency", s)
	}
	if code, body := moveHost(t, f.h, run, "host-c"); code != http.StatusBadRequest || !strings.Contains(body, "/w/app") {
		t.Fatalf("move to host-c = %d %s, want 400 naming /w/app", code, body)
	}
	if host, _ := runHost(t, f.h, run); host != "host-a" {
		t.Fatalf("refused move left the run on %s", host)
	}
	if code, body := moveHost(t, f.h, run, "host-b"); code != http.StatusOK {
		t.Fatalf("move to host-b = %d %s", code, body)
	}
}

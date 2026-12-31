package hostsweb

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// hostRuns records one succeeded run of wf on host in repo for each peak, as memory history.
func hostRuns(t *testing.T, d dbtest.DB, wf, host, repo string, peaks ...int64) {
	t.Helper()
	for i, peak := range peaks {
		var id string
		if err := d.Owner.QueryRow(t.Context(), `INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status,
			created_at, updated_at, finished_at, repo, project_selected)
			SELECT w.account_id, w.id, w.version, $2, 'past job', 'past job', 'succeeded', now()-interval '2 hours', now(),
				now()-interval '1 hour', $3, true
			FROM workflows w WHERE w.id = $1 RETURNING id::text`, wf, host, repo).Scan(&id); err != nil {
			t.Fatal(err)
		}
		agent := fmt.Sprintf("past-%s-%s-%s-%d", host, repo, wf, i)
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
			VALUES ($1, $2, $3, '{}', '{}', now())`, id, host, agent); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max)
			VALUES ($1, $2, date_trunc('minute',now()-interval '90 minutes'), $3)`, host, agent, peak); err != nil {
			t.Fatal(err)
		}
	}
}

// A new host has no history for a repository whose runs peak at 1.4 GiB on another host, at
// another path. Its first run takes that host's estimate, ahead of the workflow's estimate on the
// new host and the 4 GiB fallback, and says where it came from; once the new host has history of
// its own, that wins.
func TestFirstRunOnANewHostTakesTheRepositorysEstimateFromAnotherHost(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	rep := wfReport()
	rep.Name = "host-b"
	b := sendReport(t, h, rep)
	for _, name := range []string{"host-a", "host-c"} {
		past := wfReport()
		past.Name = name
		sendReport(t, h, past)
	}

	def := workflow.Starting
	def.Host = "host-b"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/srv/host-b/repos/acme/app"}
	wf := createWorkflow(t, h, def)

	light := int64(1434 << 20) // 1.4 GiB
	hostRuns(t, d, wf, "host-a", "/srv/host-a/work/app", light, light, light)
	hostRuns(t, d, wf, "host-a", "/srv/host-a/work/other", 6*gib) // another repository
	hostRuns(t, d, wf, "host-c", "/srv/host-c/app-fork", 7*gib)   // another repository's name
	hostRuns(t, d, wf, "host-b", "/srv/host-b/repos/acme/tool", 6*gib)

	// host-b would queue the run: it has 3 GiB free and another run going.
	memMinute(t, b, time.Now().UTC().Truncate(time.Minute), 16*gib, 3*gib)
	other := workflow.Starting
	other.Host = "host-b"
	other.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/srv/host-b/repos/acme/busy"}
	busy := startRun(t, h, createWorkflow(t, h, other), "other work")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='running', estimated_memory_bytes=1 WHERE id=$1`, busy); err != nil {
		t.Fatal(err)
	}

	id := startRun(t, h, wf, "first run on host-b")
	if got := runField(t, h, id, "estimated_memory_bytes"); got != float64(light) {
		t.Fatalf("estimate = %.2f GiB, want host-a's 1.40 GiB", got.(float64)/float64(gib))
	}
	if got := runField(t, h, id, "estimated_memory_source"); got != "from host-a history" {
		t.Fatalf("source = %v", got)
	}
	if got := runField(t, h, id, "status"); got != "queued" {
		t.Fatalf("status = %v, want queued for memory", got)
	}
	if reason := runField(t, h, id, "queue_reason").(string); !strings.Contains(reason, "needs ~1.4 GiB for /srv/host-b/repos/acme/app (from host-a history);") {
		t.Fatalf("queue reason hides the estimate's source: %q", reason)
	}

	heavy := startRun(t, h, wf, "a second run")
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='canceled', finished_at=now() WHERE id IN ($1, $2)`, id, heavy); err != nil {
		t.Fatal(err)
	}
	hostRuns(t, d, wf, "host-b", "/srv/host-b/repos/acme/app", 3*gib)
	own := startRun(t, h, wf, "host-b has history now")
	if got := runField(t, h, own, "estimated_memory_bytes"); got != float64(3*gib) {
		t.Fatalf("estimate = %.2f GiB, want host-b's own 3.00 GiB", got.(float64)/float64(gib))
	}
	if got := runField(t, h, own, "estimated_memory_source"); got != "from this host's history" {
		t.Fatalf("source = %v", got)
	}
}

// Another host's history matches the repository by its directory name, ignoring case, a trailing
// slash and ".git"; among several hosts, the one with the most runs wins over a larger estimate,
// and a tie on runs takes the larger estimate.
func TestAnotherHostsEstimateMatchesTheDirectoryNameAndPrefersTheHostWithMostRuns(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	for _, name := range []string{"host-a", "host-b", "host-c"} {
		rep := wfReport()
		rep.Name = name
		sendReport(t, h, rep)
	}
	def := workflow.Starting
	def.Host = "host-b"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/srv/host-b/repos/acme/app"}
	wf := createWorkflow(t, h, def)

	hostRuns(t, d, wf, "host-a", "/srv/host-a/work/App.git/", 5*gib)
	hostRuns(t, d, wf, "host-c", "/srv/host-c/app", 2*gib, 2*gib)

	id := startRun(t, h, wf, "first run on host-b")
	if got := runField(t, h, id, "estimated_memory_source"); got != "from host-c history" {
		t.Fatalf("source = %v, want host-c's (more runs)", got)
	}
	if got := runField(t, h, id, "estimated_memory_bytes"); got != float64(2*gib) {
		t.Fatalf("estimate = %.2f GiB, want 2.00 GiB", got.(float64)/float64(gib))
	}

	// host-a's /clones/APP ties host-c on runs: the larger estimate wins.
	hostRuns(t, d, wf, "host-a", "/srv/host-a/clones/APP", 5*gib, 5*gib)
	again := startRun(t, h, wf, "host-a ties on runs now")
	if got := runField(t, h, again, "estimated_memory_source"); got != "from host-a history" {
		t.Fatalf("source = %v, want host-a's (APP matches app; a tie on runs takes the larger estimate)", got)
	}
}

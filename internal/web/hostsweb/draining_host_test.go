package hostsweb

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestDrainingHostRefusesNewRunsAndRetries verifies that a non-intermittent host marked
// hosts.draining = true (such as an ephemeral burst devbox nearing teardown) reports
// availability = 'draining' (available = false) and refuses new workflow runs and start retries.
func TestDrainingHostRefusesNewRunsAndRetries(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute).Add(-time.Minute), 10, 0.2)

	// Mark host-1 as ephemeral and draining while keeping intermittent = false.
	ownerExec(t, d, `UPDATE hosts SET intermittent = false, ephemeral = true, lifecycle = 'draining', features = array_append(features, 'start_retry_keys') WHERE name = 'host-1'`)

	avail, available := hostAvailability(t, h, "host-1")
	if avail != "draining" || available {
		t.Fatalf("host_status = %q / available=%v; want draining / false", avail, available)
	}

	wf := fixedWorkflow(t, h)
	allowOnBoxes(t, d, wf, "host-1", "/w/app")
	run := startRun(t, h, wf, "Do work on draining host")
	if s := runField(t, h, run, "status"); s != "queued" {
		t.Fatalf("a run for a draining host should queue, got status %v", s)
	}
	reason, _ := runField(t, h, run, "queue_reason").(string)
	if !strings.Contains(strings.ToLower(reason), "draining") {
		t.Fatalf("queue_reason = %q, want draining reason", reason)
	}

	// Immediate-priority runs and Start now must also be refused while draining.
	immediate := workflow.Starting
	immediate.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	immediate.Priority = workflow.PriorityImmediate
	urgentWF := createWorkflow(t, h, immediate)
	allowOnBoxes(t, d, urgentWF, "host-1", "/w/app")
	urgent := startRun(t, h, urgentWF, "Urgent work")
	if s := runField(t, h, urgent, "status"); s != "queued" {
		t.Fatalf("an immediate run for a draining host should queue too, got %v", s)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/start", `{}`, sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(strings.ToLower(rec.Body.String()), "draining") {
		t.Fatalf("start now on a draining host = %d %s, want 409 mentioning draining", rec.Code, rec.Body)
	}

	// Clearing draining allows queued runs to start.
	ownerExec(t, d, `UPDATE hosts SET lifecycle = 'ready' WHERE name = 'host-1'`)
	hostMinute(t, b, time.Now().UTC().Truncate(time.Minute), 10, 0.2)
	for _, id := range []string{urgent, run} {
		if s := runField(t, h, id, "status"); s == "queued" {
			t.Errorf("run %s should start once host-1 is no longer draining: %v", id, s)
		}
	}
}

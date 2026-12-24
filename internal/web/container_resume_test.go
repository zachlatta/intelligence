package web

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// stall marks l's run stalled, as the container watchdog would.
func (l *livenessRun) stall(t *testing.T) {
	t.Helper()
	if _, err := l.f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'stalled', error = 'Stalled: test' WHERE id = $1`, l.id); err != nil {
		t.Fatal(err)
	}
}

func (l *livenessRun) resume(t *testing.T) (int, string) {
	t.Helper()
	rec := call(t, l.f.h, http.MethodPost, "/api/workflow-runs/"+l.id+"/resume", `{}`, sameOriginFetch)
	return rec.Code, rec.Body.String()
}

// messages counts the send_message commands queued for the orchestrator in l's container.
func (l *livenessRun) messages(t *testing.T) int {
	t.Helper()
	var n int
	if err := l.f.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM commands WHERE kind = 'send_message'
		AND args->>'runContainer' = $1::text AND args->>'agentId' = 'orch-c'`, l.id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Resume of a stalled container run whose container is up and idle asks the orchestrator in the
// run's own container to continue, as Resume does for a V1 run's orchestrator.
func TestResumeContinuesAContainerRunsOrchestrator(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	f.clock.Add(time.Minute)
	l.sample(t, 1, true, http.StatusOK)
	l.stall(t)
	if code, body := l.resume(t); code != http.StatusNoContent {
		t.Fatalf("resume: %d %s", code, body)
	}
	status, _, errText, _ := l.state(t)
	if status != "running" || errText != "" || l.messages(t) != 1 {
		t.Fatalf("status %s, error %q, messages %d", status, errText, l.messages(t))
	}
	var resumes, continuations int
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'resume'),
		(SELECT count(*) FROM workflow_run_continuations WHERE run_id = $1)`, l.id).Scan(&resumes, &continuations); err != nil {
		t.Fatal(err)
	}
	if resumes != 1 || continuations != 1 {
		t.Fatalf("resume events %d, continuations %d", resumes, continuations)
	}
	// It is running again: a second Resume is refused.
	if code, _ := l.resume(t); code != http.StatusConflict {
		t.Fatalf("second resume: %d", code)
	}
}

// A stalled container run whose agents are working again (a gateway call) is running: Resume
// says so without another message.
func TestResumeOfAWorkingContainerRunSendsNothing(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	f.clock.Add(time.Minute)
	l.sample(t, 1, true, http.StatusOK)
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO gateway_requests (account_id, run_id, host, provider, status, started_at, duration_ms)
		SELECT account_id, id, 'host-1', 'anthropic', 200, $2, 9000 FROM workflow_runs WHERE id = $1`, l.id, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	l.stall(t)
	if code, body := l.resume(t); code != http.StatusNoContent {
		t.Fatalf("resume: %d %s", code, body)
	}
	if status, _, _, _ := l.state(t); status != "running" || l.messages(t) != 0 {
		t.Fatalf("status %s, messages %d", status, l.messages(t))
	}
}

// A stalled container run whose container stopped goes back to its pool: the scheduler places it
// again and its next container restores the last checkpoint, where a new orchestrator goes on from
// the current step (as when its host is lost). It keeps the size it booked.
func TestResumeRestartsAContainerRunWhoseContainerStopped(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO run_placements (run_id, account_id, req_cpus, req_mem, req_disk, host, queued_at, placed_at)
		SELECT id, account_id, 2.5, 6442450944, 32212254720, 'host-1', $2, $2 FROM workflow_runs WHERE id = $1`, l.id, f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.clock.Add(time.Minute)
	l.sample(t, 0, false, http.StatusOK)
	l.stall(t)
	if code, body := l.resume(t); code != http.StatusNoContent {
		t.Fatalf("resume: %d %s", code, body)
	}
	var status, host, booked string
	var placed *string
	var restarts int
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT r.status, r.host, p.host, concat_ws('|', p.req_cpus, p.req_mem, p.req_disk),
		(SELECT count(*) FROM workflow_run_events e WHERE e.run_id = r.id AND e.kind = 'resume' AND e.text LIKE '%container%')
		FROM workflow_runs r JOIN run_placements p ON p.run_id = r.id WHERE r.id = $1`, l.id).Scan(&status, &host, &placed, &booked, &restarts); err != nil {
		t.Fatal(err)
	}
	if status != "queued" || host != "" || placed != nil || restarts != 1 || l.messages(t) != 0 {
		t.Fatalf("status %s, host %q, placement host %v, restart events %d, messages %d", status, host, placed, restarts, l.messages(t))
	}
	if booked != "2.5|6442450944|32212254720" {
		t.Fatalf("the restart books %s", booked)
	}
}

// A container run that is down with no placement to restart from (it never had one) is refused,
// and so is one whose container is still starting.
func TestResumeRefusesAContainerRunItCannotReach(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	l := newLivenessRun(t, f)
	f.clock.Add(time.Minute)
	l.sample(t, 0, false, http.StatusOK)
	l.stall(t)
	if code, body := l.resume(t); code != http.StatusConflict || !strings.Contains(body, "container") {
		t.Fatalf("resume without a placement: %d %s", code, body)
	}
	l.phase(t, "starting", http.StatusOK)
	f.clock.Add(time.Minute)
	l.sample(t, 1, true, http.StatusOK)
	if code, body := l.resume(t); code != http.StatusConflict || !strings.Contains(body, "starting") {
		t.Fatalf("resume of a starting container: %d %s", code, body)
	}
	if status, _, _, _ := l.state(t); status != "stalled" {
		t.Fatalf("status %s", status)
	}
}

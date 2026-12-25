package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// V1 and V2 coexist: every run is on the paseo runtime unless a V2 row says container, and the V1
// loops that drive runs through a host's Paseo daemon leave container rows alone. Each test below
// runs the same loop over a paseo run (the control: the loop acts) and a forged container run
// (the loop must not touch it).

// forgeContainer marks run as a V2 container run, as a V2 runtime would make it.
func forgeContainer(t *testing.T, f *stallFixture, run string) {
	t.Helper()
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET runtime = 'container' WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
}

// runState is what a V1 loop would change on run.
func runState(t *testing.T, f *stallFixture, run string) string {
	t.Helper()
	var s string
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT concat_ws('|', status, step, start_retries, start_retry_at, start_retry_queued,
		pending_command, launch_command, stall_checked_at, idle_since, resume_queued_at, error, updated_at)
		FROM workflow_runs WHERE id = $1`, run).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// launched is a fixed-project run whose orchestrator (agent orch-<name>) started in workspace w-<name>.
func launched(t *testing.T, f *stallFixture, b *rawHost, name string) string {
	t.Helper()
	run := startRun(t, f.h, fixedWorkflow(t, f.h), "runtime "+name)
	succeed(t, b, b.command(), `{"workspaceId":"w-`+name+`","agentId":"orch-`+name+`"}`)
	return run
}

// Runs snapshot their definition's runtime. A V2 (container) workflow needs a repository URL to
// clone, and with the server's V2 runtime off (the default) its runs are refused, never started on
// V1, including a container definition that reached the database some other way.
func TestRunsSnapshotTheirDefinitionsRuntimeAndContainerNeedsTheV2Runtime(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	f.reset(t)
	h := f.h
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	unset := startRun(t, h, createWorkflow(t, h, def), "no runtime named")
	def.Runtime = workflow.RuntimePaseo
	named := startRun(t, h, createWorkflow(t, h, def), "paseo named")
	code, r := sqlPost(t, h, q(`SELECT runtime FROM workflow_runs WHERE id IN ('`+unset+`', '`+named+`') ORDER BY runtime`))
	if code != http.StatusOK || len(r.Rows) != 2 || r.Rows[0][0] != "paseo" || r.Rows[1][0] != "paseo" {
		t.Fatalf("runtimes: %d %+v", code, r)
	}

	def.Runtime = workflow.RuntimeContainer
	rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "V2", def), sameOriginFetch)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "https URL") {
		t.Fatalf("container workflow on a host directory: %d %s", rec.Code, rec.Body)
	}
	v2 := def
	v2.Project.Directory = "https://github.com/acme/app"
	rec = call(t, h, http.MethodPost, "/api/workflow-runs", `{"workflowId":"`+createWorkflow(t, h, v2)+`","input":"v2"}`, sameOriginFetch)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "WORKFLOW_CONTAINER_RUNTIME") {
		t.Fatalf("container run with the V2 runtime off: %d %s", rec.Code, rec.Body)
	}

	// A container definition that reached the database some other way still starts no V1 run.
	def.Runtime = ""
	wf := createWorkflow(t, h, def)
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_versions SET definition = definition || '{"runtime":"container"}' WHERE workflow_id = $1`, wf); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": "forged"})
	rec = call(t, h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "WORKFLOW_CONTAINER_RUNTIME") {
		t.Fatalf("container run: %d %s", rec.Code, rec.Body)
	}
	if n := countRows(t, f.d, `SELECT count(*) FROM workflow_runs WHERE workflow_id = $1`, wf); n != 0 {
		t.Fatalf("a forged container definition started %d runs", n)
	}
}

func TestStartRetriesIgnoreContainerRuns(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	paseo := startRun(t, f.h, fixedWorkflow(t, f.h), "paseo start")
	pc := b.command()
	container := startRun(t, f.h, fixedWorkflow(t, f.h), "container start")
	cc := b.command()
	forgeContainer(t, f, container)
	// Both launches failed on the host, with the result missed (no host update reached the engine).
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE commands SET status = 'failed', error = 'paseo: daemon gone', finished_at = $2
		WHERE id IN ($1, $3)`, pc.ID, f.clock.Now(), cc.ID); err != nil {
		t.Fatal(err)
	}
	beforeP, beforeC := runState(t, f, paseo), runState(t, f, container)
	f.clock.Add(time.Second)
	if err := workflow.NewEngine(f.d.Owner, f.clock.Now).RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if runState(t, f, paseo) == beforeP {
		t.Fatalf("control: RetryStarts left the paseo run alone: %s", beforeP)
	}
	if got := runState(t, f, container); got != beforeC {
		t.Fatalf("RetryStarts moved a container run:\n%s\n%s", beforeC, got)
	}
}

func TestStallWatchdogAndResumeIgnoreContainerRuns(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	paseo := launched(t, f, b, "p")
	container := launched(t, f, b, "c")
	forgeContainer(t, f, container)
	rep := wfReport()
	rep.Paseo.Agents = []hostclient.Agent{{ID: "orch-p", WorkspaceID: "w-p", Status: "idle"}, {ID: "orch-c", WorkspaceID: "w-c", Status: "idle"}}
	engine := workflow.NewEngine(f.d.Owner, f.clock.Now)
	for i := 0; i < 2; i++ {
		if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
			t.Fatal(ack.Error)
		}
		if err := engine.ReconcileStalls(t.Context()); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(3 * time.Minute)
	}
	var checkedP, checkedC bool
	var continuationsC int
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT
		(SELECT stall_checked_at IS NOT NULL FROM workflow_runs WHERE id = $1),
		(SELECT stall_checked_at IS NOT NULL FROM workflow_runs WHERE id = $2),
		(SELECT count(*) FROM workflow_run_continuations WHERE run_id = $2)`, paseo, container).Scan(&checkedP, &checkedC, &continuationsC); err != nil {
		t.Fatal(err)
	}
	if !checkedP {
		t.Fatal("control: the watchdog never checked the paseo run")
	}
	if checkedC || continuationsC != 0 {
		t.Fatalf("the watchdog checked a container run: checked %v, continuations %d", checkedC, continuationsC)
	}

	// Resume does not treat a container run as a Paseo one: this forged run has no container and no
	// placement to restart one from, so it is refused (container_resume_test.go has the V2 paths).
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'stalled' WHERE id = $1`, container); err != nil {
		t.Fatal(err)
	}
	rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+container+"/resume", `{}`, sameOriginFetch)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "container") {
		t.Fatalf("resume container run: %d %s", rec.Code, rec.Body)
	}
}

func TestLoginRecoveryIgnoresContainerRuns(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	paseo := launched(t, f, b, "p")
	container := launched(t, f, b, "c")
	forgeContainer(t, f, container)
	for agent, run := range map[string]string{"gone-p": paseo, "gone-c": container} {
		if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO agent_interruptions (host, agent_id, seq, at, provider, reason, run_id, detected_at)
			VALUES ('host-1', $1, 1, $2, 'claude', 'login_expired', $3, $2)`, agent, f.clock.Now(), run); err != nil {
			t.Fatal(err)
		}
	}
	if err := workflow.NewEngine(f.d.Owner, f.clock.Now).RecoverInterruptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	status := func(agent string) string {
		t.Helper()
		var s string
		if err := f.d.Owner.QueryRow(t.Context(), `SELECT status FROM agent_interruptions WHERE agent_id = $1`, agent).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := status("gone-p"); got != "gone" {
		t.Fatalf("control: paseo run's interruption is %s", got)
	}
	if got := status("gone-c"); got != "waiting" {
		t.Fatalf("login recovery acted for a container run: %s", got)
	}
}

func TestAgentCaptureIgnoresContainerRuns(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	paseo := launched(t, f, b, "p")
	container := launched(t, f, b, "c")
	forgeContainer(t, f, container)
	if _, err := f.d.Owner.Exec(t.Context(), `DELETE FROM workflow_run_agents`); err != nil {
		t.Fatal(err)
	}
	rep := wfReport()
	rep.Paseo.Workspaces = append(rep.Paseo.Workspaces,
		hostclient.Workspace{ID: "w-p", Name: "p", Kind: "worktree", Status: "running", Directory: "/w/app-p", ProjectRoot: "/w/app"},
		hostclient.Workspace{ID: "w-c", Name: "c", Kind: "worktree", Status: "running", Directory: "/w/app-c", ProjectRoot: "/w/app"})
	rep.Paseo.Agents = []hostclient.Agent{{ID: "orch-p", WorkspaceID: "w-p", Status: "running"}, {ID: "orch-c", WorkspaceID: "w-c", Status: "running"}}
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	var p, c int
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT
		(SELECT count(*) FROM workflow_run_agents WHERE run_id = $1),
		(SELECT count(*) FROM workflow_run_agents WHERE run_id = $2)`, paseo, container).Scan(&p, &c); err != nil {
		t.Fatal(err)
	}
	if p == 0 {
		t.Fatal("control: no agents captured for the paseo run")
	}
	if c != 0 {
		t.Fatalf("captured %d agents for a container run", c)
	}
}

func TestQueueResumesAnsweredRunsOfBothRuntimes(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	paseo := launched(t, f, b, "p")
	container := launched(t, f, b, "c")
	forgeContainer(t, f, container)
	// Both were parked, answered while the host was full, and wait at the front of the queue.
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'queued', queue_reason = 'waiting for room',
		resume_queued_at = $1, resume_prompt = 'carry on' WHERE id IN ($2, $3)`, f.clock.Now(), paseo, container); err != nil {
		t.Fatal(err)
	}
	if err := workflow.NewEngine(f.d.Owner, f.clock.Now).StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := readRun(t, f.h, paseo)["status"]; got != "running" {
		t.Fatalf("control: paseo run is %v", got)
	}
	// The V2 run's message goes to the orchestrator in its container (container_wake_test.go).
	if got := readRun(t, f.h, container)["status"]; got != "running" {
		t.Fatalf("container run is %v", got)
	}
	if n := countRows(t, f.d, `SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'runContainer' = $1`, container); n != 1 {
		t.Fatalf("%d messages into the run's container, want 1", n)
	}
}

// While the server has the V2 runtime off, a V2 run whose dependencies are done keeps waiting:
// nothing would launch its container (workflow_v2_parity_test.go releases them with it on).
func TestDependencyReleaseIgnoresContainerRuns(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	paseo := launched(t, f, b, "p")
	container := launched(t, f, b, "c")
	forgeContainer(t, f, container)
	// Both wait on dependencies that are all satisfied (none left), so the release would admit them.
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = $1 WHERE id IN ($2, $3)`, workflow.WaitingDependency, paseo, container); err != nil {
		t.Fatal(err)
	}
	if err := workflow.NewEngine(f.d.Owner, f.clock.Now).ReconcileDependencies(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := readRun(t, f.h, paseo)["status"]; got == workflow.WaitingDependency {
		t.Fatal("control: the paseo run was not released")
	}
	if got := readRun(t, f.h, container)["status"]; got != workflow.WaitingDependency {
		t.Fatalf("released a container run: %v", got)
	}
}

func TestEmailFollowUpsContinueOnlyPaseoRuns(t *testing.T) {
	t.Parallel()
	f := newStallFixture(t)
	b := f.reset(t)
	paseo := launched(t, f, b, "p")
	container := launched(t, f, b, "c")
	forgeContainer(t, f, container)
	if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'succeeded', finished_at = $1 WHERE id IN ($2, $3)`, f.clock.Now(), paseo, container); err != nil {
		t.Fatal(err)
	}
	var account int64
	if err := f.d.Owner.QueryRow(t.Context(), `SELECT account_id FROM workflow_runs WHERE id = $1`, paseo).Scan(&account); err != nil {
		t.Fatal(err)
	}
	engine := workflow.NewEngine(f.d.Owner, f.clock.Now)
	continued := func(previous string) bool {
		t.Helper()
		var ok bool
		if err := pgx.BeginFunc(t.Context(), f.d.Owner, func(tx pgx.Tx) error {
			var err error
			_, ok, err = engine.ContinueEmailTx(t.Context(), tx, account, previous, "And the other one?", time.Time{})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !continued(paseo) {
		t.Fatal("control: the paseo run was not continued")
	}
	if continued(container) {
		t.Fatal("an email follow-up continued a container run's Paseo orchestrator")
	}
}

// A container run's model-quota wait is resumed only into its ready container (a run with none,
// as here, is left waiting); TestV2ModelQuotaWaitResumesTheContainersOrchestrator resumes one.
func TestModelQuotaResumeNeedsAContainerRunsReadyContainer(t *testing.T) {
	t.Parallel()
	h, d, _, e, b, wfID, _ := setupModelQuotaFixture(t)
	run := startRun(t, h, wfID, "Fix the widget")
	succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := d.Owner.Exec(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE workflow_runs SET runtime = 'container' WHERE id = $1`, run)
	// Quota is back: a paseo run would be resumed with a message to its Paseo orchestrator.
	exec(`UPDATE usage_readings SET used_pct = 10, last_observed = now() WHERE provider = 'claude' AND account = 'one'`)
	state := func() (open bool, messages int) {
		t.Helper()
		if err := d.Owner.QueryRow(t.Context(), `SELECT
			EXISTS (SELECT 1 FROM workflow_model_waits WHERE run_id = $1 AND resolved_at IS NULL),
			(SELECT count(*) FROM commands WHERE kind = $2)`, run, hostclient.SendMessageKind).Scan(&open, &messages); err != nil {
			t.Fatal(err)
		}
		return open, messages
	}
	if open, messages := state(); !open {
		t.Fatal("setup: no open model wait")
	} else if err := e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	} else if o, m := state(); !o || m != messages {
		t.Fatalf("model-quota resume acted on a container run: open %v, messages %d -> %d", o, messages, m)
	}
	exec(`UPDATE workflow_runs SET runtime = 'paseo' WHERE id = $1`, run)
	if err := e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
	if open, _ := state(); open {
		t.Fatal("control: the paseo run's model wait was not resumed")
	}
}

package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// Full lifecycle: ask -> release host hold & park agents -> other run starts ->
// answer while host is full -> re-enter at front of queue (ahead of normal queued runs) ->
// running run finishes -> answered run resumes cleanly from where it stopped.
func TestWaitingRunReleasesCapacityAndResumesAtFrontOfQueue(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h) // no history: 4 GiB each

	// 16 GiB host with 8 GiB free: one 4 GiB run fits (75% peak), a second does not (100% peak).
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)

	// Start run A; it fits and launches.
	runA := startRun(t, h, wf, "run A")
	cmdA := b.command()
	succeed(t, b, cmdA, `{"workspaceId":"w-a","agentId":"orch-a"}`)

	// Advance a minute so run A is no longer "starting", with 4 GiB resident memory.
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-a', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	// Host now has 4 GiB free (12 GiB used, 4 GiB of which is orch-a).
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)

	// Start run B; host is full so B queues.
	clock.Add(time.Second)
	runB := startRun(t, h, wf, "run B")
	if got := runField(t, h, runB, "status"); got != "queued" {
		t.Fatalf("run B status = %v, want queued while A is running", got)
	}

	// Run A asks Zach a question.
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runA, map[string]string{"move": "ask", "note": "Which color?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	if got := runField(t, h, runA, "status"); got != "waiting" {
		t.Fatalf("run A status = %v, want waiting", got)
	}

	// While park_agents is still in-flight, A's memory is NOT falsely subtracted, so B stays queued.
	if got := runField(t, h, runB, "status"); got != "queued" {
		t.Fatalf("run B status = %v, want queued until park_agents succeeds", got)
	}
	parkCmd := b.command()
	if parkCmd.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("expected park_agents, got %q", parkCmd.Kind)
	}
	// Once park_agents succeeds and reports parkedAgents, A's hold is released and B starts immediately!
	succeed(t, b, parkCmd, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1,"parkedAgents":["orch-a"]}`)
	if got := runField(t, h, runB, "status"); got != "starting" {
		t.Fatalf("run B status = %v, want starting after A parked (queue_reason=%v)", got, runField(t, h, runB, "queue_reason"))
	}
	startBCmd := b.command()
	if startBCmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("expected create_workspace for B, got %q", startBCmd.Kind)
	}
	succeed(t, b, startBCmd, `{"workspaceId":"w-b","agentId":"orch-b"}`)

	// Check UI while A is waiting: run page and workflows page say not holding the queue.
	runAPage := get(t, h, "/workflow-runs/"+runA, nil).Body.String()
	if !strings.Contains(runAPage, "Waiting on you — not holding the queue") {
		t.Fatalf("waiting run page lacks 'Waiting on you — not holding the queue'")
	}
	wfPage := get(t, h, "/workflows", nil).Body.String()
	if !strings.Contains(wfPage, "not holding the queue") {
		t.Fatalf("workflows page lacks 'not holding the queue'")
	}

	// Next minute: orch-a is parked (0 resident), orch-b is running (4 GiB resident), 4 GiB free.
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-b', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)

	// Start run C (normal queued run) while B is running and host is full.
	clock.Add(time.Second)
	runC := startRun(t, h, wf, "run C")
	if got := runField(t, h, runC, "status"); got != "queued" {
		t.Fatalf("run C status = %v, want queued while B is running", got)
	}

	// Zach answers run A while host is full (B is still running).
	clock.Add(time.Second)
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/reply", `{"text":"Blue please"}`, sameOriginFetch)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}

	// Run A must re-enter the queue at position 1 (front of queue, ahead of C at position 2).
	if got := runField(t, h, runA, "status"); got != "queued" {
		t.Fatalf("answered run A status = %v, want queued while host is full", got)
	}
	code, qres := sqlPost(t, h, q(`SELECT q.run_id::text, q.position, (r.resume_queued_at IS NOT NULL) FROM workflow_run_queue q JOIN workflow_runs r ON r.id = q.run_id WHERE q.host = 'host-1' ORDER BY q.position`))
	if code != http.StatusOK || len(qres.Rows) != 2 {
		t.Fatalf("workflow_run_queue = %d %+v", code, qres)
	}
	if qres.Rows[0][0] != runA || qres.Rows[0][1] != float64(1) || qres.Rows[0][2] != true {
		t.Fatalf("position 1 = %+v, want runA (%s) with resume_queued=true", qres.Rows[0], runA)
	}
	if qres.Rows[1][0] != runC || qres.Rows[1][1] != float64(2) || qres.Rows[1][2] != false {
		t.Fatalf("position 2 = %+v, want runC (%s) with resume_queued=false", qres.Rows[1], runC)
	}

	// Check UI while A is answered & first in queue.
	runAPage = get(t, h, "/workflow-runs/"+runA, nil).Body.String()
	if !strings.Contains(runAPage, "Answered — first in queue") {
		t.Fatalf("answered queued run page lacks 'Answered — first in queue'")
	}
	wfPage = get(t, h, "/workflows", nil).Body.String()
	if !strings.Contains(wfPage, "answered — first in queue") {
		t.Fatalf("workflows page lacks 'answered — first in queue'")
	}

	// Run B finishes; memory frees up.
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runB, map[string]string{"move": "done", "summary": "Finished B"}); code != http.StatusOK {
		t.Fatalf("done B: %d %s", code, msg)
	}
	// Drain archive_workspace for B.
	archB := b.command()
	if archB.Kind != hostclient.ArchiveWorkspaceKind {
		t.Fatalf("expected archive_workspace for B, got %q", archB.Kind)
	}
	succeed(t, b, archB, `{"workspaceId":"w-b"}`)

	// Next minute: B is gone, 8 GiB free -> enough for one 4 GiB run.
	// Run A (front of queue) MUST resume ahead of run C!
	clock.Add(time.Minute)
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)

	if got := runField(t, h, runA, "status"); got != "running" {
		t.Fatalf("run A status = %v, want running after B finished (queue_reason=%v)", got, runField(t, h, runA, "queue_reason"))
	}
	if got := runField(t, h, runC, "status"); got != "queued" {
		t.Fatalf("run C status = %v, want still queued behind resumed run A", got)
	}

	// Host should receive send_message for orch-a with Zach's reply!
	resumeCmd := b.command()
	if resumeCmd.Kind != hostclient.SendMessageKind {
		t.Fatalf("resume command kind = %q, want send_message", resumeCmd.Kind)
	}
	var args hostclient.AgentArgs
	if err := json.Unmarshal(resumeCmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if args.AgentID != "orch-a" || !strings.Contains(args.Text, "Blue please") {
		t.Fatalf("resume args = %+v, want agent orch-a with reply text", args)
	}
}

// When the host has room when Zach answers, the waiting run resumes immediately without queueing.
func TestWaitingRunResumesImmediatelyWhenHostHasRoom(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	memMinute(t, b, clock.Now(), 16*gib, 12*gib)

	runA := startRun(t, h, wf, "run A")
	succeed(t, b, b.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runA, map[string]string{"move": "ask", "note": "Proceed?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	parkCmd := b.command()
	if parkCmd.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("expected park_agents, got %q", parkCmd.Kind)
	}
	succeed(t, b, parkCmd, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1}`)

	// Host still has 12 GiB free; answer immediately resumes without queueing.
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/reply", `{"text":"Yes, go ahead"}`, sameOriginFetch)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	if got := runField(t, h, runA, "status"); got != "running" {
		t.Fatalf("status = %v, want running", got)
	}
	cmd := b.command()
	if cmd.Kind != hostclient.SendMessageKind {
		t.Fatalf("command kind = %q, want send_message", cmd.Kind)
	}
	var args hostclient.AgentArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if args.AgentID != "orch-a" || !strings.Contains(args.Text, "Yes, go ahead") {
		t.Fatalf("args = %+v", args)
	}
}

// Secret ask -> release -> answer via /secrets while host is full -> front of queue -> resume with fetch instructions.
func TestSecretAskReleasesAndResumesAtFrontOfQueue(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
		c.SecretBox = testSecretBox(t)
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)

	runA := startRun(t, h, wf, "secret run")
	succeed(t, b, b.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-a', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)

	clock.Add(time.Second)
	runB := startRun(t, h, wf, "normal run B")
	if got := runField(t, h, runB, "status"); got != "queued" {
		t.Fatalf("runB = %v, want queued", got)
	}

	// Secret ask parks A -> once parked, runB starts.
	if code, msg := moveAny(t, h, keyOf(t, h, "host-1"), runA, map[string]any{
		"move": "ask", "note": "Need deploy token",
		"secrets": []map[string]string{{"name": "Deploy token", "purpose": "Deploy"}},
	}); code != http.StatusOK {
		t.Fatalf("secret ask: %d %s", code, msg)
	}
	parkA := b.command()
	if parkA.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("expected park_agents, got %q", parkA.Kind)
	}
	succeed(t, b, parkA, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1,"parkedAgents":["orch-a"]}`)
	if got := runField(t, h, runB, "status"); got != "starting" {
		t.Fatalf("runB = %v, want starting after secret ask parked", got)
	}
	succeed(t, b, b.command(), `{"workspaceId":"w-b","agentId":"orch-b"}`)

	// Host full with B running; queue C behind B.
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-b', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)
	clock.Add(time.Second)
	runC := startRun(t, h, wf, "normal run C")

	// Submit secret for A while host is full -> A goes to position 1 ahead of C.
	var secretID string
	if err := d.Owner.QueryRow(t.Context(), `SELECT id::text FROM workflow_run_secrets WHERE run_id=$1`, runA).Scan(&secretID); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"secrets": []map[string]string{{"id": secretID, "value": "super-secret-value-123"}},
		"text":    "Use staging",
	})
	clock.Add(time.Second)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/secrets", string(body), sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /secrets = %d %s", rec.Code, rec.Body)
	}
	if got := runField(t, h, runA, "status"); got != "queued" {
		t.Fatalf("runA after secret submit = %v, want queued", got)
	}
	code, qres := sqlPost(t, h, q(`SELECT run_id::text, position FROM workflow_run_queue WHERE host='host-1' ORDER BY position`))
	if code != http.StatusOK || len(qres.Rows) != 2 || qres.Rows[0][0] != runA || qres.Rows[1][0] != runC {
		t.Fatalf("queue = %d %+v, want [runA, runC]", code, qres)
	}

	// B finishes -> A resumes ahead of C with secret fetch instructions (never the raw value).
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runB, map[string]string{"move": "done", "summary": "done"}); code != http.StatusOK {
		t.Fatalf("done B: %d %s", code, msg)
	}
	succeed(t, b, b.command(), `{"workspaceId":"w-b"}`)
	clock.Add(time.Minute)
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)

	if got := runField(t, h, runA, "status"); got != "running" {
		t.Fatalf("runA = %v, want running", got)
	}
	if got := runField(t, h, runC, "status"); got != "queued" {
		t.Fatalf("runC = %v, want queued", got)
	}
	cmd := b.command()
	var args hostclient.AgentArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if cmd.Kind != hostclient.SendMessageKind || !strings.Contains(args.Text, "intelligence secret") || strings.Contains(args.Text, "super-secret-value-123") {
		t.Fatalf("resume cmd = %s %+v", cmd.Kind, args)
	}
}

// Sign-off ask -> release -> Approve sign-off while host is full -> front of queue -> resume with approval recorded.
func TestSignoffAskReleasesAndResumesAtFrontOfQueue(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
	})
	b := sendReport(t, h, wfReport())
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Ask for approval.", RequireHumanSignoff: true},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
	}
	rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "Signoff WF", def), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatal(rec.Body)
	}
	var created struct{ ID string }
	json.Unmarshal(rec.Body.Bytes(), &created)
	wf := created.ID

	memMinute(t, b, clock.Now(), 16*gib, 8*gib)
	runA := startRun(t, h, wf, "signoff run")
	succeed(t, b, b.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-a', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)

	clock.Add(time.Second)
	runB := startRun(t, h, wf, "other run")
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runA, map[string]string{"move": "ask", "note": "Approve?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	parkA := b.command()
	if parkA.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("expected park_agents, got %q", parkA.Kind)
	}
	succeed(t, b, parkA, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1,"parkedAgents":["orch-a"]}`)
	succeed(t, b, b.command(), `{"workspaceId":"w-b","agentId":"orch-b"}`)
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-b', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)
	clock.Add(time.Second)
	runC := startRun(t, h, wf, "queued run C")

	// Approve sign-off while host is full -> A queues at position 1.
	clock.Add(time.Second)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/reply", `{"text":"LGTM","approve":true}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	if got := runField(t, h, runA, "status"); got != "queued" {
		t.Fatalf("runA = %v, want queued", got)
	}
	// Finish B -> A resumes ahead of C and can immediately advance past sign-off.
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runB, map[string]string{"move": "fail", "why": "stopped"}); code != http.StatusOK {
		t.Fatalf("fail B: %d %s", code, msg)
	}
	clock.Add(time.Minute)
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)

	if got := runField(t, h, runA, "status"); got != "running" {
		t.Fatalf("runA = %v, want running", got)
	}
	if got := runField(t, h, runC, "status"); got != "queued" {
		t.Fatalf("runC = %v, want queued", got)
	}
	// Run B's own agents are stopped, and run A's is told to go on, in either order.
	kinds := []string{b.command().Kind, b.command().Kind}
	slices.Sort(kinds)
	if !slices.Equal(kinds, []string{hostclient.SendMessageKind, hostclient.StopRunAgentsKind}) {
		t.Fatalf("commands = %v, want send_message and stop_run_agents", kinds)
	}
	// Sign-off approval was recorded so next succeeds.
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runA, map[string]string{"move": "next", "summary": "approved"}); code != http.StatusOK {
		t.Fatalf("next after resumed sign-off: %d %s", code, msg)
	}
}

// Answering while park_agents is still running serializes send_message via afterCommand AND
// propagates any sub-agents archived by park_agents into send_message's unparkAgents.
func TestAnswerWhileParkInFlightSerializesResume(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)

	runA := startRun(t, h, wf, "fast answer")
	succeed(t, b, b.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runA, map[string]string{"move": "ask", "note": "Quick?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	// Host receives park_agents and starts running it (waiting for a busy sub-agent).
	parkCmd := b.command()
	if parkCmd.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("expected park_agents, got %q", parkCmd.Kind)
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{
		ID: parkCmd.ID, Status: hostclient.CommandRunning,
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	// Zach answers BEFORE park_agents finishes!
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/reply", `{"text":"Instant reply"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	// Now park_agents finishes, having archived both orch-a and sub-1.
	succeed(t, b, parkCmd, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":2,"parkedAgents":["orch-a","sub-1"]}`)
	resumeCmd := b.command()
	if resumeCmd.Kind != hostclient.SendMessageKind {
		t.Fatalf("expected send_message, got %q", resumeCmd.Kind)
	}
	var args hostclient.AgentArgs
	if err := json.Unmarshal(resumeCmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if args.AfterCommand == nil || *args.AfterCommand != parkCmd.ID {
		t.Fatalf("AfterCommand = %v, want %q", args.AfterCommand, parkCmd.ID)
	}
	if len(args.UnparkAgents) != 1 || args.UnparkAgents[0] != "sub-1" {
		t.Fatalf("UnparkAgents = %v, want [sub-1] from in-flight park_agents result", args.UnparkAgents)
	}
}

// M1 + M2: Failed park_agents does NOT release memory; when park_agents succeeds with sub-agents
// (including one in another workspace), only parked agents' memory is released, and on resume
// send_message carries unparkAgents for the parked sub-agents.
func TestFailedParkDoesNotReleaseMemoryAndParkedSubAgentsUnparkOnResume(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)

	// Run 1: park_agents fails -> must NOT release memory for queued Run 2.
	run1 := startRun(t, h, wf, "run 1")
	succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-1', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)
	clock.Add(time.Second)
	run2 := startRun(t, h, wf, "run 2")
	if got := runField(t, h, run2, "status"); got != "queued" {
		t.Fatalf("run2 = %v, want queued", got)
	}
	if code, msg := move(t, h, keyOf(t, h, "host-1"), run1, map[string]string{"move": "ask", "note": "Need help?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	park1 := b.command()
	if park1.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("expected park_agents, got %q", park1.Kind)
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{
		ID: park1.ID, Status: hostclient.CommandFailed, Error: "unknown command kind",
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if got := runField(t, h, run2, "status"); got != "queued" {
		t.Fatalf("run2 = %v, want still queued after failed park_agents (no over-commit)", got)
	}

	// Now test M2: a run with a known sub-agent in another workspace parks both and unparks sub-1 on resume.
	memMinute(t, b, clock.Now(), 16*gib, 12*gib) // free room to start run2 and run3
	succeed(t, b, b.command(), `{"workspaceId":"w-2","agentId":"orch-2"}`)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_agents (run_id, host, agent_id, agent, workspace, captured_at)
		VALUES ($1, 'host-1', 'sub-other-ws', '{}', '{}', $2)`, run2, clock.Now()); err != nil {
		t.Fatal(err)
	}
	if code, msg := move(t, h, keyOf(t, h, "host-1"), run2, map[string]string{"move": "ask", "note": "Check worker?"}); code != http.StatusOK {
		t.Fatalf("ask 2: %d %s", code, msg)
	}
	park2 := b.command()
	var parkArgs hostclient.ParkAgentsArgs
	if err := json.Unmarshal(park2.Args, &parkArgs); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(parkArgs.AgentIDs, ","), "sub-other-ws") {
		t.Fatalf("park_agents AgentIDs = %v, want sub-other-ws included", parkArgs.AgentIDs)
	}
	succeed(t, b, park2, `{"workspaceId":"w-2","agentId":"orch-2","archivedAgents":2,"parkedAgents":["orch-2","sub-other-ws"]}`)

	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run2+"/reply", `{"text":"Carry on"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply 2: %d %s", rec.Code, rec.Body)
	}
	resume2 := b.command()
	var resumeArgs hostclient.AgentArgs
	if err := json.Unmarshal(resume2.Args, &resumeArgs); err != nil {
		t.Fatal(err)
	}
	if resume2.Kind != hostclient.SendMessageKind || len(resumeArgs.UnparkAgents) != 1 || resumeArgs.UnparkAgents[0] != "sub-other-ws" {
		t.Fatalf("resume2 = %s %+v, want unparkAgents=[sub-other-ws]", resume2.Kind, resumeArgs)
	}
}

// M3: resumeParkedModelAsks respects host capacity (queues at front when full) and serializes
// behind an in-flight park_agents command when room is available.
func TestModelQuotaAskResumeRespectsAdmissionAndParkHandshake(t *testing.T) {
	t.Parallel()
	h, d, clock, e, b, wfID, token := setupModelQuotaFixture(t)

	// Host with 16 GiB RAM, 8 GiB free (fits 1 run of 4 GiB, not 2).
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)

	// Start run A and put it in waiting state with a model-only ask + succeeded park_agents.
	runA := startRun(t, h, wfID, "Model ask run")
	succeed(t, b, b.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	if _, err := d.Owner.Exec(t.Context(), `DELETE FROM workflow_model_waits WHERE run_id=$1`, runA); err != nil {
		t.Fatal(err)
	}
	askNote := "No eligible model in " + token + ". May I launch the checker on claude/claude-opus-5-5 directly?"
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='waiting', note=$2, activity_waiting_on='Zach' WHERE id=$1`, runA, askNote); err != nil {
		t.Fatal(err)
	}

	// Start run B (fills the host) and normal queued run C behind B.
	clock.Add(time.Minute)
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)
	runB := startRun(t, h, wfID, "Busy run B")
	succeed(t, b, b.command(), `{"workspaceId":"w-b","agentId":"orch-b"}`)
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-b', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)
	clock.Add(time.Second)
	runC := startRun(t, h, wfID, "Normal queued C")
	if got := runField(t, h, runC, "status"); got != "queued" {
		t.Fatalf("runC = %v, want queued", got)
	}

	// Quota returns while host is FULL: ReconcileModelWaits must NOT bypass admission!
	// It must queue runA at position 1 (front of queue, ahead of runC).
	if _, err := d.Owner.Exec(t.Context(), `UPDATE usage_readings SET used_pct=10, last_observed=now() WHERE provider='claude' AND account='one'`); err != nil {
		t.Fatal(err)
	}
	clock.Add(time.Second)
	if err := e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := runField(t, h, runA, "status"); got != "queued" {
		t.Fatalf("runA after model quota return on full host = %v, want queued", got)
	}
	code, qres := sqlPost(t, h, q(`SELECT run_id::text, position FROM workflow_run_queue WHERE host='host-1' ORDER BY position`))
	if code != http.StatusOK || len(qres.Rows) != 2 || qres.Rows[0][0] != runA || qres.Rows[1][0] != runC {
		t.Fatalf("queue = %d %+v, want [runA, runC]", code, qres)
	}

	// Once runB finishes and room returns, runA resumes ahead of runC!
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runB, map[string]string{"move": "fail", "why": "done"}); code != http.StatusOK {
		t.Fatalf("fail B: %d %s", code, msg)
	}
	clock.Add(time.Minute)
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)
	if got := runField(t, h, runA, "status"); got != "running" {
		t.Fatalf("runA = %v, want running", got)
	}
	if got := runField(t, h, runC, "status"); got != "queued" {
		t.Fatalf("runC = %v, want queued", got)
	}
	// Run B's own agents are stopped, and run A's is told to go on, in either order.
	kinds := []string{b.command().Kind, b.command().Kind}
	slices.Sort(kinds)
	if !slices.Equal(kinds, []string{hostclient.SendMessageKind, hostclient.StopRunAgentsKind}) {
		t.Fatalf("commands = %v, want send_message and stop_run_agents", kinds)
	}
}

// M4: Follow-up MessageTx arriving while a run is waiting does NOT unpark the orchestrator;
// it is buffered and delivered alongside Zach's reply when the run resumes.
func TestWaitingRunBuffersMessageTxUntilAnswered(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)

	runA := startRun(t, h, wf, "waiting with follow-up")
	succeed(t, b, b.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runA, map[string]string{"move": "ask", "note": "Need input?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	parkCmd := b.command()
	succeed(t, b, parkCmd, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1,"parkedAgents":["orch-a"]}`)

	// A follow-up message arrives while runA is waiting.
	e := workflow.NewEngine(d.Owner, clock.Now)
	if err := pgx.BeginFunc(t.Context(), d.Owner, func(tx pgx.Tx) error {
		return e.MessageTx(t.Context(), tx, h.acct.ID, runA, "Follow-up email", "Also include Q3 totals")
	}); err != nil {
		t.Fatal(err)
	}
	// No send_message command should have been enqueued yet (run stays parked!).
	var sendCount int
	if err := d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM commands WHERE kind = 'send_message'`).Scan(&sendCount); err != nil || sendCount != 0 {
		t.Fatalf("send_message count while waiting = %d (%v), want 0", sendCount, err)
	}
	if got := runField(t, h, runA, "status"); got != "waiting" {
		t.Fatalf("status = %v, want still waiting", got)
	}

	// Zach answers -> send_message delivers BOTH Zach's reply and the buffered follow-up message!
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/reply", `{"text":"Yes, proceed"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	cmd := b.command()
	var args hostclient.AgentArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if cmd.Kind != hostclient.SendMessageKind || !strings.Contains(args.Text, "Yes, proceed") || !strings.Contains(args.Text, "Also include Q3 totals") {
		t.Fatalf("resume message missing reply or buffered follow-up: %s %+v", cmd.Kind, args)
	}
}

// Captures a What's New screenshot from a local throwaway instance when WAITING_QUEUE_DEMO_SCRIPT is set.
func TestWaitingQueueDemoScreenshot(t *testing.T) {
	t.Parallel()
	script := os.Getenv("WAITING_QUEUE_DEMO_SCRIPT")
	out := os.Getenv("WAITING_QUEUE_DEMO_OUT")
	if script == "" || out == "" {
		t.Skip("WAITING_QUEUE_DEMO_SCRIPT / WAITING_QUEUE_DEMO_OUT not set")
	}
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
	})
	b := sendReport(t, h, wfReport())
	wf := namedWorkflow(t, h, "Factory Task", "/w/app")
	memMinute(t, b, clock.Now(), 16*gib, 12*gib)

	// Run 1: asks a question -> waiting (not holding the queue).
	runAsk := startRun(t, h, wf, "Add CSV export to invoices")
	succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runAsk, map[string]string{"move": "ask", "note": "Should the CSV include archived invoices by default?"}); code != http.StatusOK {
		t.Fatalf("ask 1: %d %s", code, msg)
	}
	succeed(t, b, b.command(), `{"workspaceId":"w-1","agentId":"orch-1","archivedAgents":1}`)

	// Run 2: asks a question, then gets answered while host is full -> answered, first in queue.
	runAnswered := startRun(t, h, wf, "Update billing copy")
	succeed(t, b, b.command(), `{"workspaceId":"w-2","agentId":"orch-2"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runAnswered, map[string]string{"move": "ask", "note": "Keep annual discount note?"}); code != http.StatusOK {
		t.Fatalf("ask 2: %d %s", code, msg)
	}
	succeed(t, b, b.command(), `{"workspaceId":"w-2","agentId":"orch-2","archivedAgents":1}`)

	// Run 3: running on host-1, filling memory.
	startRun(t, h, wf, "Fix webhook retry backoff")
	succeed(t, b, b.command(), `{"workspaceId":"w-3","agentId":"orch-3"}`)
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-3', $1, $2)`,
		clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)

	// Run 4: normal queued run behind Run 3.
	clock.Add(time.Second)
	startRun(t, h, wf, "Refactor worker pool")

	// Answer Run 2 while host is full -> jumps to position 1 (answered — first in queue).
	clock.Add(time.Second)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runAnswered+"/reply", `{"text":"Yes, keep the annual note."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply: %d %s", rec.Code, rec.Body)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signedIn(h, r)
		h.ServeHTTP(w, r)
	}))
	defer ts.Close()
	cmd := exec.Command("uv", "run", "--with", "playwright", "python", script, ts.URL+"/workflows", out)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("screenshot failed: %v\n%s", err, output)
	}
}

// A report from before the run last left the queue is its last one, not what it does now, until it
// reports again. A run that was never queued after its report, and simply works on, is not affected.
func TestAReportFromBeforeTheQueueIsNotCurrent(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Truncate(time.Minute).Add(-5 * time.Minute)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.QueueInterval = time.Hour
		c.Now = clock.Now
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)
	key := keyOf(t, h, "host-1")
	must := func(run string, m map[string]string) {
		t.Helper()
		if code, msg := move(t, h, key, run, m); code != http.StatusOK {
			t.Fatalf("%v: %d %s", m, code, msg)
		}
	}
	shown := func(name, run, line, by string) {
		t.Helper()
		var got string
		var current bool
		if err := d.Owner.QueryRow(t.Context(), `SELECT a.activity_superseded_by, f.status_current
			FROM workflow_run_activity a JOIN workflow_runs_in_flight f USING (run_id) WHERE run_id = $1`, run).Scan(&got, &current); err != nil || got != by || current != (by == "") {
			t.Errorf("%s: activity_superseded_by is %q and status_current %t (%v), want %q", name, got, current, err, by)
		}
		label, lead := `class="now-label">Now<`, "<div>"
		switch by {
		case "queued":
			label, lead = `class="now-label">Last<`, "<div>Queued now. Last report: "
		case "resumed":
			label, lead = `class="now-label">Last<`, "<div>At work again. Last report: "
		}
		page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
		if !strings.Contains(page, label) || !strings.Contains(page, lead+line+"</div>") {
			t.Errorf("%s: the page does not head it with %s and %q", name, label, lead)
		}
		// in progress, and in the table of runs
		if list := get(t, h, "/workflows", nil).Body.String(); strings.Count(list, lead+line+"</div>") != 2 {
			t.Errorf("%s: the lists of runs do not both say %q", name, lead+line)
		}
	}

	memMinute(t, b, clock.Now(), 16*gib, 8*gib)
	runA := startRun(t, h, wf, "Paint the fence")
	succeed(t, b, b.command(), `{"workspaceId":"w-a","agentId":"orch-a"}`)
	clock.Add(time.Second)
	must(runA, map[string]string{"move": "status", "now": "Mixing the paint"})
	shown("at work", runA, "Mixing the paint", "")

	// It asks, another run takes its room, and its answer waits in the queue.
	must(runA, map[string]string{"move": "ask", "note": "Which color?"})
	park := b.command()
	succeed(t, b, park, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1,"parkedAgents":["orch-a"]}`)
	clock.Add(time.Second)
	runB := startRun(t, h, wf, "Lay the path")
	succeed(t, b, b.command(), `{"workspaceId":"w-b","agentId":"orch-b"}`)
	clock.Add(time.Second)
	must(runB, map[string]string{"move": "status", "now": "Laying the stones"})
	clock.Add(time.Minute)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO agent_minutes (host, agent_id, minute, mem_max) VALUES ('host-1', 'orch-b', $1, $2)`, clock.Now(), 4*gib); err != nil {
		t.Fatal(err)
	}
	memMinute(t, b, clock.Now(), 16*gib, 4*gib)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/reply", `{"text":"Blue please"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	shown("queued", runA, "Mixing the paint", "queued")
	must(runB, map[string]string{"move": "next", "summary": "The stones lie"})
	shown("a run that works on", runB, "Laying the stones", "")

	// The other run ends, and it leaves the queue.
	must(runB, map[string]string{"move": "done", "summary": "Finished"})
	succeed(t, b, b.command(), `{"workspaceId":"w-b"}`)
	clock.Add(time.Minute)
	memMinute(t, b, clock.Now(), 16*gib, 8*gib)
	if got := runField(t, h, runA, "status"); got != workflow.Running {
		t.Fatalf("status = %v (%v), want running", got, runField(t, h, runA, "queue_reason"))
	}
	shown("at work again", runA, "Mixing the paint", "resumed")
	clock.Add(time.Second)
	must(runA, map[string]string{"move": "next", "summary": "The paint is mixed"})
	shown("at its next step, with nothing new said", runA, "Mixing the paint", "resumed")
	must(runA, map[string]string{"move": "status", "now": "Painting the fence blue"})
	shown("a new report", runA, "Painting the fence blue", "")
	clock.Add(time.Minute)
	must(runA, map[string]string{"move": "next", "summary": "One coat is on"})
	shown("working on", runA, "Painting the fence blue", "")
}

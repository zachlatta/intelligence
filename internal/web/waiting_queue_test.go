package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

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

	// Asking should enqueue park_agents for A and release A's hold so B starts immediately!
	if got := runField(t, h, runB, "status"); got != "starting" {
		t.Fatalf("run B status = %v, want starting after A entered waiting (queue_reason=%v)", got, runField(t, h, runB, "queue_reason"))
	}

	// Drain commands sent to host: one park_agents for A and one create_workspace for B.
	var parkCmd, startBCmd hostclient.Command
	for range 2 {
		c := b.command()
		switch c.Kind {
		case hostclient.ParkAgentsKind:
			parkCmd = c
		case hostclient.CreateWorkspaceKind:
			startBCmd = c
		default:
			t.Fatalf("unexpected command kind %q", c.Kind)
		}
	}
	if parkCmd.ID == "" || startBCmd.ID == "" {
		t.Fatalf("expected park_agents and create_workspace, got park=%q startB=%q", parkCmd.ID, startBCmd.ID)
	}
	succeed(t, b, parkCmd, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1}`)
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

	// Secret ask releases hold -> runB starts.
	if code, msg := moveAny(t, h, keyOf(t, h, "host-1"), runA, map[string]any{
		"move": "ask", "note": "Need deploy token",
		"secrets": []map[string]string{{"name": "Deploy token", "purpose": "Deploy"}},
	}); code != http.StatusOK {
		t.Fatalf("secret ask: %d %s", code, msg)
	}
	if got := runField(t, h, runB, "status"); got != "starting" {
		t.Fatalf("runB = %v, want starting after secret ask", got)
	}
	for range 2 {
		c := b.command()
		if c.Kind == hostclient.ParkAgentsKind {
			succeed(t, b, c, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1}`)
		} else {
			succeed(t, b, c, `{"workspaceId":"w-b","agentId":"orch-b"}`)
		}
	}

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
	for range 2 {
		c := b.command()
		if c.Kind == hostclient.ParkAgentsKind {
			succeed(t, b, c, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1}`)
		} else {
			succeed(t, b, c, `{"workspaceId":"w-b","agentId":"orch-b"}`)
		}
	}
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
	cmd := b.command()
	if cmd.Kind != hostclient.SendMessageKind {
		t.Fatalf("cmd = %q, want send_message", cmd.Kind)
	}
	// Sign-off approval was recorded so next succeeds.
	if code, msg := move(t, h, keyOf(t, h, "host-1"), runA, map[string]string{"move": "next", "summary": "approved"}); code != http.StatusOK {
		t.Fatalf("next after resumed sign-off: %d %s", code, msg)
	}
}

// Answering while park_agents is still in-flight serializes send_message via afterCommand so
// parking finishes before unparking and sending the reply.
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
	// Host receives park_agents (status is now 'sent', not yet finished).
	parkCmd := b.command()
	if parkCmd.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("expected park_agents, got %q", parkCmd.Kind)
	}
	// Zach answers BEFORE park_agents finishes!
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+runA+"/reply", `{"text":"Instant reply"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	// Now park_agents finishes; send_message should then be delivered with afterCommand = parkCmd.ID.
	succeed(t, b, parkCmd, `{"workspaceId":"w-a","agentId":"orch-a","archivedAgents":1}`)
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

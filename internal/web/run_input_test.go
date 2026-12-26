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

func TestWorkflowRunInputAPI(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, fixedWorkflow(t, h), "Improve the help page")
	path := "/api/workflow-runs/" + run + "/input"
	postInput := func(body string, status int) {
		t.Helper()
		if rec := call(t, h, http.MethodPost, path, body, sameOriginFetch); rec.Code != status {
			t.Fatalf("input = %d %s, want %d", rec.Code, rec.Body, status)
		}
	}
	const first = "Please include a keyboard shortcuts section."
	const body = `{"text":"` + first + `"}`
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	postInput(`{"text":"  \n  "}`, http.StatusBadRequest)
	postInput(`{"text":"a\u0000b"}`, http.StatusBadRequest)
	postInput(`{"text":"ibk_`+strings.Repeat("x", 43)+`"}`, http.StatusBadRequest)

	ts := h.(*testServer)
	bob := extraAccountFor(t, ts, "bob")
	asBob := sessionFor(t, ts.store, bob)
	if rec := call(t, h, http.MethodPost, path, body, sameOriginFetch, asBob); rec.Code != http.StatusNotFound {
		t.Fatalf("another account's input = %d", rec.Code)
	}
	// A host key's input is an agent's, never the human's (TestHostKeyRunInputIsAnAgentsInput); a
	// bad key is refused, never read as the session.
	if rec := call(t, h, http.MethodPost, path, body, map[string]string{"Authorization": "Bearer not-" + key}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad host key input = %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, path, body, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site input = %d", rec.Code)
	}

	postInput(body, http.StatusNoContent)
	cmd := host.command()
	var args hostclient.AgentArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	if cmd.Kind != hostclient.SendMessageKind || args.AgentID != "orch-1" || !strings.Contains(args.Text, first) {
		t.Fatalf("input command = %s %+v", cmd.Kind, args)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Running || r["step"] != float64(0) || r["note"] != "" {
		t.Fatalf("input moved the run: %v", r)
	}
	failCommand(t, host, cmd, "not connected to the Paseo daemon")

	// Sending a note to a stalled run wakes the same orchestrator and carries lost input.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status='stalled', error='idle' WHERE id=$1`, run); err != nil {
		t.Fatal(err)
	}
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if strings.Count(page, `id="additional-input"`) != 1 || !strings.Contains(page, "Delivery failed") {
		t.Fatal("stalled page should show one input box and the failed delivery")
	}
	const second = "Include a print layout too."
	postInput(`{"text":"`+second+`"}`, http.StatusNoContent)
	retry := host.command()
	if text := commandText(t, retry); retry.Kind != hostclient.SendMessageKind ||
		!strings.Contains(text, args.Text) || !strings.Contains(text, second) {
		t.Fatalf("send did not carry the previous input verbatim: %s %s", retry.Kind, text)
	}
	if r := readRun(t, h, run); r["status"] != workflow.Running || r["step"] != float64(0) || r["error"] != "" {
		t.Fatalf("run did not resume in place: %v", r)
	}
	succeed(t, host, retry, `{}`)

	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Proceed?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	postInput(body, http.StatusConflict)
	if r := readRun(t, h, run); r["status"] != workflow.Waiting || r["note"] != "Proceed?" {
		t.Fatalf("input changed the pending question: %v", r)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	postInput(body, http.StatusConflict)

	code, result := sqlPost(t, h, q(`SELECT e.text, i.command_id::text, i.delivered, i.pending, i.redeliveries
		FROM workflow_run_inputs i JOIN workflow_run_events e ON e.id=i.event_id
		WHERE i.kind='input' AND i.run_id=`+sqlString(run)+` ORDER BY i.event_id`))
	if code != http.StatusOK || len(result.Rows) != 2 {
		t.Fatalf("input history = %d %+v", code, result)
	}
	if row := result.Rows[0]; row[0] != first || row[1] != cmd.ID || row[2] != true || row[3] != false || row[4] != float64(1) {
		t.Fatalf("first input history row = %v", row)
	}
	if rec := call(t, h, http.MethodPost, "/api/sql", q("SELECT text FROM workflow_run_events WHERE kind='input'"), sameOriginFetch, asBob); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"rows":[]`) {
		t.Fatalf("another account read input history: %d %s", rec.Code, rec.Body)
	}
}

func TestWorkflowRunInputCannotReachAReassignedHost(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	host := sendReport(t, h, wfReport())
	run := startRun(t, h, fixedWorkflow(t, h), "Improve the help page")
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	host.conn.CloseNow()
	if err := ts.store.RemoveHost(t.Context(), ts.acct.ID, "host-1"); err != nil {
		t.Fatal(err)
	}
	bob := extraAccountFor(t, ts, "bob")
	otherHost, _, err := dialStream(t, serve(t, h), "host-1", joinHost(t, ts.store, bob, "host-1"))
	if err != nil {
		t.Fatal(err)
	}
	report := wfReport()
	if ack := otherHost.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &report}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"Include keyboard shortcuts."}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("input to reassigned host = %d %s", rec.Code, rec.Body)
	}
}

func TestWorkflowRunInputPage(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	run := startRun(t, h, fixedWorkflow(t, h), "Improve the help page")
	pageCheck := func(present []string, absent ...string) {
		t.Helper()
		rec := get(t, h, "/workflow-runs/"+run, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("page = %d %s", rec.Code, rec.Body)
		}
		for _, want := range present {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("page misses %q", want)
			}
		}
		for _, unwanted := range absent {
			if strings.Contains(rec.Body.String(), unwanted) {
				t.Errorf("page includes %q", unwanted)
			}
		}
	}
	const composer = `id="additional-input"`
	const reply = `id="reply"`
	pageCheck([]string{composer, `data-run-action="input"`}, reply)
	succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	pageCheck([]string{composer, `data-run-action="input"`}, reply)
	if page := get(t, h, "/workflow-runs/"+run, nil).Body.String(); strings.Count(page, composer) != 1 {
		t.Fatal("running run should have one input box")
	}

	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"Include shortcuts. <script>demo()</script>"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("input = %d %s", rec.Code, rec.Body)
	}
	cmd := host.command()
	const safeText = "Include shortcuts. &lt;script&gt;demo()&lt;/script&gt;"
	pageCheck([]string{safeText, "Delivery pending"}, "<script>demo()")
	if _, err := d.Owner.Exec(t.Context(), "UPDATE commands SET expires_at=now()-interval '1 minute' WHERE id=$1", cmd.ID); err != nil {
		t.Fatal(err)
	}
	pageCheck([]string{safeText, "Delivery failed"}, "Delivery pending")
	succeed(t, host, cmd, `{}`)
	pageCheck([]string{safeText, "Delivered to orchestrator"}, "Delivery failed")

	if code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": "ask", "note": "Which shortcuts?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	pageCheck([]string{reply, "Which shortcuts?", safeText}, composer)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	pageCheck([]string{safeText, "Delivered to orchestrator"}, composer, reply)
}

func TestQueuedRunInputDeliveredOnceInOrderAndSurvivesRequeue(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := onlineClock()
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		clock.keepOnline(c)
		c.QueueInterval = time.Hour
	})
	b := sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h)

	// Make the host busy so the run queues instead of starting immediately.
	hostMinute(t, b, clock.Now().Truncate(time.Minute), 95, 0.3)
	run := startRun(t, h, wf, "Ship the queued feature")
	if status := runField(t, h, run, "status"); status != workflow.Queued {
		t.Fatalf("status = %v, want queued", status)
	}

	// Run page shows the input box while queued.
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(page, `id="additional-input"`) {
		t.Fatal("queued run page should show the additional-input box")
	}

	postInput := func(text string, want int) string {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"text": text})
		rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", string(body), sameOriginFetch)
		if rec.Code != want {
			t.Fatalf("POST /input (%q) = %d %s, want %d", text, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}

	// 1. Send two inputs while queued.
	const in1 = "First queued note: keep CLI backwards compatible."
	const in2 = "Second queued note: add unit tests for edge cases."
	postInput(in1, http.StatusNoContent)
	postInput(in2, http.StatusNoContent)

	// Run page shows them as queued for orchestrator, and workflow_run_inputs shows pending & not delivered.
	page = get(t, h, "/workflow-runs/"+run, nil).Body.String()
	for _, want := range []string{in1, in2, "Queued for orchestrator"} {
		if !strings.Contains(page, want) {
			t.Fatalf("queued run page missing %q", want)
		}
	}
	code, res := sqlPost(t, h, q(`SELECT count(*), count(*) FILTER (WHERE delivered), count(*) FILTER (WHERE pending)
		FROM workflow_run_inputs WHERE run_id=`+sqlString(run)+` AND kind='input'`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(2) || res.Rows[0][1] != float64(0) || res.Rows[0][2] != float64(2) {
		t.Fatalf("queued workflow_run_inputs = %d %+v, want [2, 0, 2]", code, res)
	}

	// 2. Free capacity so the run starts, then fail the first create_workspace attempt so it requeues.
	clock.Add(time.Minute)
	hostMinute(t, b, clock.Now().Truncate(time.Minute), 20, 0.2)
	attempt1 := b.command()
	if attempt1.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("attempt1 = %s, want create_workspace", attempt1.Kind)
	}
	failCommand(t, b, attempt1, "git worktree add failed: temporary lock")

	// Send a third input while requeued / waiting for start retry.
	const in3 = "Third note after failed start: update docs too."
	postInput(in3, http.StatusNoContent)

	// Retry launches attempt 2.
	clock.Add(20 * time.Second)
	e := workflow.NewEngine(d.Owner, clock.Now)
	if err := e.RetryStarts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := e.StartQueued(t.Context()); err != nil {
		t.Fatal(err)
	}
	attempt2 := b.command()
	if attempt2.Kind != hostclient.CreateWorkspaceKind || attempt2.ID == attempt1.ID {
		t.Fatalf("attempt2 = %+v, want fresh create_workspace", attempt2)
	}

	// Send a fourth input while attempt2 is starting (in flight).
	const in4 = "Fourth note while starting: check error messages."
	postInput(in4, http.StatusNoContent)

	// 3. Succeed create_workspace: all 4 inputs must arrive in order in one delivery, once.
	succeed(t, b, attempt2, `{"workspaceId":"w-run","agentId":"orch-q1"}`)
	msgCmd := b.command()
	if msgCmd.Kind != hostclient.SendMessageKind {
		t.Fatalf("expected send_message after orchestrator creation, got %s", msgCmd.Kind)
	}
	msgText := commandText(t, msgCmd)
	for _, want := range []string{in1, in2, in3, in4} {
		if strings.Count(msgText, want) != 1 {
			t.Fatalf("want %q once in delivered message, got count %d:\n%s", want, strings.Count(msgText, want), msgText)
		}
	}
	i1, i2, i3, i4 := strings.Index(msgText, in1), strings.Index(msgText, in2), strings.Index(msgText, in3), strings.Index(msgText, in4)
	if !(i1 < i2 && i2 < i3 && i3 < i4) {
		t.Fatalf("queued inputs out of order: indices %d, %d, %d, %d\n%s", i1, i2, i3, i4, msgText)
	}

	// 4. If that delivery fails and a subsequent input is sent, each of the 4 is redelivered ONCE in order (not duplicated 4x).
	failCommand(t, b, msgCmd, "not connected to the Paseo daemon")
	const in5 = "Fifth live note after daemon reconnect."
	postInput(in5, http.StatusNoContent)
	redeliver := b.command()
	if redeliver.Kind != hostclient.SendMessageKind {
		t.Fatalf("expected redelivery send_message, got %s", redeliver.Kind)
	}
	redeliverText := commandText(t, redeliver)
	for _, want := range []string{in1, in2, in3, in4, in5} {
		if strings.Count(redeliverText, want) != 1 {
			t.Fatalf("want %q once in redelivered message, got count %d:\n%s", want, strings.Count(redeliverText, want), redeliverText)
		}
	}
	succeed(t, b, redeliver, `{}`)

	// Once delivered, workflow_run_inputs shows all 5 delivered and a subsequent input does NOT redeliver them.
	code, res = sqlPost(t, h, q(`SELECT count(*), count(*) FILTER (WHERE delivered), count(*) FILTER (WHERE pending)
		FROM workflow_run_inputs WHERE run_id=`+sqlString(run)+` AND kind='input'`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(5) || res.Rows[0][1] != float64(5) || res.Rows[0][2] != float64(0) {
		t.Fatalf("delivered workflow_run_inputs = %d %+v, want [5, 5, 0]", code, res)
	}
	const in6 = "Sixth note: nothing earlier should repeat."
	postInput(in6, http.StatusNoContent)
	sixth := b.command()
	sixthText := commandText(t, sixth)
	if !strings.Contains(sixthText, in6) || strings.Contains(sixthText, in1) || strings.Contains(sixthText, in4) {
		t.Fatalf("already-delivered inputs repeated:\n%s", sixthText)
	}
	succeed(t, b, sixth, `{}`)

	// 5. Waiting still points to the reply box; terminal runs (succeeded, failed, canceled) still refuse.
	key := keyOf(t, h, "host-1")
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Proceed?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	if body := postInput("cannot use input while waiting", http.StatusConflict); !strings.Contains(body, "reply box") {
		t.Fatalf("waiting conflict = %q, want mention of reply box", body)
	}
	for _, termStatus := range []string{workflow.Succeeded, workflow.Failed, workflow.Canceled} {
		if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status=$2 WHERE id=$1`, run, termStatus); err != nil {
			t.Fatal(err)
		}
		postInput("too late for "+termStatus, http.StatusConflict)
	}

}

func TestFindingProjectRunInputDeliveredWhenOrchestratorStarts(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "Add dark mode toggle")
	if status := runField(t, h, run, "status"); status != workflow.FindingProject {
		t.Fatalf("status = %v, want finding_project", status)
	}
	succeed(t, host, host.command(), `{"agentId":"finder-1"}`)

	const note = "Use prefers-color-scheme as the default."
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"`+note+`"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("input while finding_project = %d %s, want 204", rec.Code, rec.Body)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("project move = %d %s", code, msg)
	}
	// Archive finder command + create_workspace command.
	var createCmd hostclient.Command
	for range 2 {
		c := host.command()
		if c.Kind == hostclient.CreateWorkspaceKind {
			createCmd = c
		} else {
			succeed(t, host, c, `{}`)
		}
	}
	if createCmd.ID == "" {
		t.Fatal("expected create_workspace command after project selection")
	}
	succeed(t, host, createCmd, `{"workspaceId":"w-run","agentId":"orch-fp"}`)
	msgCmd := host.command()
	if msgCmd.Kind != hostclient.SendMessageKind || !strings.Contains(commandText(t, msgCmd), note) {
		t.Fatalf("expected queued input delivered to orch-fp, got %s %s", msgCmd.Kind, commandText(t, msgCmd))
	}
}

// TestOnlyTheOwnersInputPreApproves: the same words pre-approve a run when the owner sent them, or approved
// them as a standing input, and not when a host's key, an MCP token, an API key, an agent approval token
// or a bot's session sent them.
func TestOnlyTheOwnersInputPreApproves(t *testing.T) {
	t.Parallel()
	body := `{"text":"` + preApprovalInput + `"}`
	type rig struct {
		h             http.Handler
		d             dbtest.DB
		key, wf, turn string
	}
	for _, tc := range []struct {
		sender string
		counts bool
		before func(t *testing.T, g rig)             // before the run starts
		send   func(t *testing.T, g rig, run string) // to the running run
	}{
		{sender: "owner in the browser", counts: true, send: func(t *testing.T, g rig, run string) {
			if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/input", body, sameOriginFetch); rec.Code != http.StatusNoContent {
				t.Fatalf("input = %d %s", rec.Code, rec.Body)
			}
		}},
		{sender: "standing input the owner approved", counts: true, before: func(t *testing.T, g rig) {
			rec := callAPI(t, g.h, http.MethodPost, "/api/workflow-standing-inputs", g.key, `{"text":"`+preApprovalInput+`","expires":"24h"}`)
			var made struct{ ID string }
			decodeBotBody(t, rec.Body.Bytes(), &made)
			if rec := call(t, g.h, http.MethodPost, "/api/workflow-standing-inputs/"+made.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
				t.Fatalf("approve = %d %s", rec.Code, rec.Body)
			}
		}},
		{sender: "standing input nobody approved", before: func(t *testing.T, g rig) {
			if rec := callAPI(t, g.h, http.MethodPost, "/api/workflow-standing-inputs", g.key, `{"text":"`+preApprovalInput+`","expires":"24h"}`); rec.Code != http.StatusCreated {
				t.Fatalf("propose = %d %s", rec.Code, rec.Body)
			}
		}},
		{sender: "host key", send: func(t *testing.T, g rig, run string) {
			if rec := callAPI(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/input", g.key, body); rec.Code != http.StatusOK {
				t.Fatalf("input = %d %s", rec.Code, rec.Body)
			}
		}},
		{sender: "MCP token", send: func(t *testing.T, g rig, run string) {
			ts := g.h.(*testServer)
			tok, err := ts.store.CreateMCPToken(t.Context(), ts.acct)
			if err != nil {
				t.Fatal(err)
			}
			mcpOK(t, g.h, tok.Token, "workflow_input", map[string]string{"runId": run, "text": preApprovalInput})
		}},
		{sender: "API key", send: func(t *testing.T, g rig, run string) {
			_, key := issueAPIKey(t, g.h, g.wf, "caller")
			if rec := callAPI(t, g.h, http.MethodPost, "/api/workflow-api/runs/"+run+"/input", key, body); rec.Code != http.StatusOK {
				t.Fatalf("input = %d %s", rec.Code, rec.Body)
			}
		}},
		{sender: "agent approval token", send: func(t *testing.T, g rig, run string) {
			_, tok := issueAgentToken(t, g.h, g.key, `{"scope":"all","actions":["input"],"ttl":"1h"}`)
			if rec := call(t, anon(g.h), http.MethodPost, "/api/agent-token/runs/"+run+"/input", body, tokenJSON(tok)); rec.Code != http.StatusOK {
				t.Fatalf("input = %d %s", rec.Code, rec.Body)
			}
		}},
		{sender: "bot session", send: func(t *testing.T, g rig, run string) {
			if rec := call(t, anon(g.h), http.MethodPost, "/api/bot-turns/"+g.turn+"/runs/"+run+"/input", body, hostJSON(g.key)); rec.Code != http.StatusOK {
				t.Fatalf("input = %d %s", rec.Code, rec.Body)
			}
		}},
		{sender: "bot session whose token is gone", send: func(t *testing.T, g rig, run string) {
			if rec := call(t, anon(g.h), http.MethodPost, "/api/bot-turns/"+g.turn+"/runs/"+run+"/input", body, hostJSON(g.key)); rec.Code != http.StatusOK {
				t.Fatalf("input = %d %s", rec.Code, rec.Body)
			}
			// What ON DELETE SET NULL leaves of the event.
			needsExec(t, g.d, `UPDATE workflow_run_events SET agent_token_id = NULL WHERE run_id = $1 AND kind = 'input'`, run)
		}},
	} {
		t.Run(tc.sender, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			host := sendReport(t, h, wfReport())
			def := workflow.Starting
			def.APITrigger = true
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			g := rig{h: h, d: d, key: keyOf(t, h, "host-1"), wf: createWorkflow(t, h, def)}
			_, g.turn, _ = setupBotWithSession(t, h, g.key, "input-bot", "Input Bot", g.wf, []string{"input"}, "7d")
			if tc.before != nil {
				tc.before(t, g)
			}
			run := startRun(t, h, g.wf, "Add a weekly restore drill")
			succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
			if tc.send != nil {
				tc.send(t, g, run)
			}
			code, msg := move(t, h, g.key, run, map[string]string{"move": "ask", "note": "Continue, or stop here?"})
			if tc.counts && (code != http.StatusBadRequest || !strings.Contains(msg, "pre-approv")) {
				t.Errorf("ask = %d %s, want it refused under the owner's pre-approval", code, msg)
			}
			if !tc.counts && code != http.StatusOK {
				t.Errorf("ask = %d %s, want it to reach the owner", code, msg)
			}
		})
	}
}

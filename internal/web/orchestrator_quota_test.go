package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

type quotaRun struct {
	t       *testing.T
	h       *testServer
	b       *rawHost
	clock   *fakeClock
	e       *workflow.Engine
	rep     hostclient.Report
	id      string
	actions int
}

func (f *quotaRun) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.h.d.Owner.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *quotaRun) report() {
	f.t.Helper()
	if ack := f.b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &f.rep}); ack.Error != "" {
		f.t.Fatal(ack.Error)
	}
}

func (f *quotaRun) pass() {
	f.t.Helper()
	f.report()
	if err := f.e.ReconcileStalls(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *quotaRun) move(agent, body string, want int) {
	f.t.Helper()
	r := call(f.t, anon(f.h), "POST", "/api/workflow-runs/"+f.id+"/moves", body, map[string]string{"Authorization": "Bearer " + keyOf(f.t, f.h, "host-1"), workflow.AgentHeader: agent})
	if r.Code != want {
		f.t.Fatalf("move %s by %s: %d %s", body, agent, r.Code, r.Body)
	}
}

func newQuotaRun(t *testing.T, pinned bool) *quotaRun {
	return quotaFixture(t, pinned, false)
}

func quotaFixture(t *testing.T, pinned, secret bool) *quotaRun {
	t.Helper()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Now().UTC().Add(-14 * time.Minute)}
	h := newStallServer(t, d, d.Owner, "v", func(c *Config) {
		c.Now = clock.Now
		if secret {
			c.SecretBox = testSecretBox(t)
		}
	})
	rep := wfReport()
	f := &quotaRun{t: t, h: h, clock: clock, e: workflow.NewEngine(d.Owner, clock.Now), rep: rep, b: stallReport(t, h, rep)}
	for _, p := range []string{"antigravity", "claude"} {
		f.exec("INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES($1,'one',now(),now())", p)
		f.exec("INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-1',$1,'one',true,now())", p)
		f.exec("INSERT INTO usage_active(host,provider,account,since,until) VALUES('host-1',$1,'one',now(),now())", p)
	}
	f.exec(`INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 VALUES ('antigravity','one','claude-gpt/5h',18000,5,now()+interval '1 hour',now(),now()),
 ('antigravity','one','claude-gpt/7d',604800,5,now()+interval '1 day',now(),now()),
 ('claude','one','7d',604800,100,now()+interval '1 day',now(),now())`)
	rec := call(t, h, "POST", "/api/model-groups", `{"name":"Review pool","members":[
 {"provider":"antigravity","model":"claude-opus-5-5","login":"one","longWindow":"claude-gpt/7d","enabled":true},
 {"provider":"claude","model":"claude-opus-5-6","login":"one","longWindow":"7d","enabled":true}]}`, sameOriginFetch)
	var g workflow.ModelGroup
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &g) != nil {
		t.Fatal(rec.Body.String())
	}
	def := groupDefinition(g.Token, false)
	if pinned {
		def.Orchestrator = workflow.Orchestrator{Provider: "antigravity", Model: "claude-opus-5-5", Instructions: "Run the steps."}
	}
	def.Steps = append(def.Steps, workflow.Step{ID: "inspect", Kind: workflow.KindGate, Title: "Inspect", Instructions: "Verify receipt."}, workflow.Step{ID: "finish", Kind: workflow.KindStep, Title: "Finish", Instructions: "Report."})
	wf := createWorkflow(t, h, def)
	if secret {
		rec := call(t, h, "POST", "/api/workflow-runs", `{"workflowId":"`+wf+`","input":"Submit one ticket","secrets":[{"name":"receipt","value":"synthetic-receipt-marker"}]}`, sameOriginFetch)
		var result struct{ ID string }
		if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatal(rec.Code)
		}
		f.id = result.ID
	} else {
		f.id = startRun(t, h, wf, "Submit one ticket")
	}
	start := f.b.command()
	initial := startedWorkspace(t, start).Agent
	if initial.Provider != "antigravity" || !strings.Contains(initial.Prompt, "Step 1 of 3") {
		t.Fatal("wrong starting route")
	}
	succeed(t, f.b, start, `{"workspaceId":"work","agentId":"first"}`)
	f.rep.Paseo.Workspaces = append(f.rep.Paseo.Workspaces, hostclient.Workspace{ID: "work", Directory: "/w/checkout", Kind: "worktree", ProjectRoot: "/w/app"})
	f.rep.Paseo.Agents = []hostclient.Agent{{ID: "first", WorkspaceID: "work", Status: "idle", Provider: "antigravity", Model: "claude-opus-5-5"}, {ID: "builder", ParentID: "first", WorkspaceID: "work", Status: "idle"}}
	f.report()
	f.perform(initial.Prompt)
	t.Log("Old orchestrator submitted one ticket and completed step 1")
	clock.Add(time.Minute)
	f.move("first", `{"move":"next","summary":"Ticket submitted, receipt saved."}`, 200)
	f.exec("INSERT INTO transcripts(host,agent_id,epoch,synced_at) VALUES('host-1','first','a',now())")
	clock.Add(2 * time.Minute)
	f.pass()
	clock.Add(2 * time.Minute)
	f.pass()
	nudge := f.b.command()
	if nudge.Kind != "send_message" {
		t.Fatal(nudge.Kind)
	}
	succeed(t, f.b, nudge, "{}")
	clock.Add(7 * time.Minute)
	f.exec(`UPDATE usage_readings SET used_pct=100,last_observed=$1 WHERE window_id='claude-gpt/5h'`, clock.Now())
	setGroupQuota(t, d, 10)
	for i, dt := range []time.Duration{-9 * time.Minute, 0} {
		at := clock.Now().Add(dt)
		f.exec(`INSERT INTO gateway_requests(account_id,host,provider,status,error_type,started_at)
 SELECT account_id,host,'antigravity',429,'intelligence_no_login',$2 FROM workflow_runs WHERE id=$1`, f.id, at)
		f.exec(`INSERT INTO transcript_entries(host,agent_id,provider,seq_start,seq_end,turn_id,at,received_at,item)
 SELECT 'host-1','first','antigravity',n,n,'turn-'||$1::int,$2::timestamptz,$2::timestamptz,
 CASE WHEN n=$1 THEN jsonb_build_object('type','user_message','text','Continue')
 ELSE jsonb_build_object('type','assistant_message','messageId','step-'||n,'text',$3::text) END
 FROM generate_series($1::int,$1::int+1) n`, i*2+1, at, "\n⚠ intelligence_no_login (code 429): every antigravity subscription login is rate-limited until "+at.Add(time.Minute).Format(time.RFC3339)+"\n")
	}
	f.exec(`UPDATE transcript_entries SET item=item||jsonb_build_object('clientMessageId',c.id,'text',c.args->>'text') FROM commands c WHERE c.id=$1 AND seq_start=3`, nudge.ID)
	return f
}

// The synthetic external service has no deduplication. Replaying step
// zero on any delivered turn increments the real counter a second time.
func (f *quotaRun) perform(prompt string) {
	if strings.Contains(prompt, "Step 1 of 3") {
		f.actions++
	}
}

func (f *quotaRun) concurrentPass() {
	f.t.Helper()
	f.report()
	errs := make(chan error, 4)
	for range 2 {
		e := workflow.NewEngine(f.h.d.Owner, f.clock.Now)
		go func() { errs <- e.ReconcileStalls(f.t.Context()) }()
		go func() { errs <- e.ReconcileModelWaits(f.t.Context()) }()
	}
	for range 4 {
		if err := <-errs; err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestOrchestratorQuotaLiveCheck(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, false)
	post := func(agent, path, body string, want int) string {
		t.Helper()
		headers := map[string]string{"Authorization": "Bearer " + keyOf(t, f.h, "host-1")}
		if agent != "" {
			headers[workflow.AgentHeader] = agent
		}
		rec := call(t, anon(f.h), "POST", "/api/workflow-runs/"+f.id+"/"+path, body, headers)
		if rec.Code != want {
			t.Errorf("%s by %q: got %d %s, want %d", path, agent, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	const done = `{"done":"The page loaded."}`
	const open = `{"open":"Inspect the page","owner":"reviewer","by":"1h"}`
	for _, phase := range []string{"waiting", "archiving", "creating", "held"} {
		f.exec(`UPDATE workflow_runs SET status='stalled',
 orchestrator_recovery=jsonb_build_object('old','first','phase',$2::text) WHERE id=$1`, f.id, phase)
		post("first", "live-checks", done, 409)
	}

	f.clock.Add(time.Second)
	f.exec(`UPDATE workflow_runs SET status='running',step=2,orchestrator_id='second',
 orchestrator_recovery='{"phase":"replaced","old":"first"}' WHERE id=$1`, f.id)
	f.exec(`INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,text)
 SELECT id,account_id,$2,'landed',1,'Change landed' FROM workflow_runs WHERE id=$1`, f.id, f.clock.Now())
	const finish = `{"move":"next","summary":"Reported","finish":{"noCode":true}}`
	requireCheck := func() {
		t.Helper()
		if msg := post("second", "moves", finish, 409); !strings.Contains(msg, "live check") {
			t.Fatalf("expected the live check to block finishing, got %s", msg)
		}
	}
	requireCheck()
	post("first", "live-checks", done, 409)
	requireCheck()
	post("builder", "live-checks", open, 409)
	post("", "live-checks", done, 409)
	requireCheck()
	post("second", "live-checks", done, 200)
	f.move("second", finish, 200)
}

func TestOrchestratorQuotaHandoff(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, false)
	f.boundaryCall("")
	t.Log("Recorded the completed step move 240ms after its event.")
	f.pass()
	f.clock.Add(2 * time.Minute)
	f.concurrentPass()
	c := f.b.command()
	if c.Kind != "archive_agent" || !strings.Contains(string(c.Args), "first") {
		t.Fatalf("after two exhausted turns got %s to existing agent, want archive_agent", c.Kind)
	}
	t.Log("Two exhausted turns. Concurrent watchdogs requested one archive.")
	// The owning bot deduplicates wakes by stall event, including across retries.
	if n := oneRow(t, f.h, "SELECT count(*) FROM workflow_run_events WHERE kind='stalled' AND run_id="+sqlString(f.id))[0]; n != float64(1) {
		t.Fatalf("got %v stall events for one quota interruption, want 1", n)
	}
	if err := f.e.Reply(t.Context(), 1, f.id, "Check the stored receipt"); err != nil {
		t.Fatal(err)
	}
	f.move("first", `{"move":"next"}`, 409)
	if rec := call(t, f.h, "POST", "/api/workflow-runs/"+f.id+"/input", `{"text":"Inspect receipt B"}`, sameOriginFetch); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	succeed(t, f.b, c, "{}")
	f.clock.Add(time.Second)
	f.pass()
	if n := oneRow(t, f.h, "SELECT count(*) FROM commands WHERE id NOT IN (SELECT command_id FROM workflow_run_continuations) AND kind IN ('create_agent','send_message')")[0]; n != float64(0) {
		t.Fatal("unconfirmed archive woke an agent")
	}
	f.rep.Paseo.Agents = f.rep.Paseo.Agents[1:]
	f.clock.Add(time.Second)
	f.concurrentPass()

	create := f.b.command()
	var a hostclient.CreateAgentArgs
	if create.Kind != "create_agent" || json.Unmarshal(create.Args, &a) != nil || a.WorkspaceID != "work" || a.Prompt != "" || a.Provider != "claude" || a.Model != "claude-opus-5-6" || a.Mode != "bypassPermissions" {
		t.Fatalf("unsafe replacement: %+v", a)
	}
	t.Log("Archive confirmed. Created a dormant eligible group agent in the original workspace.")
	succeed(t, f.b, create, `{"agentId":"second","workspaceId":"work"}`)
	f.clock.Add(time.Second)
	f.rep.Paseo.Agents = append(f.rep.Paseo.Agents, hostclient.Agent{ID: "second", WorkspaceID: "work", Status: "idle", Provider: a.Provider, Model: a.Model})
	setGroupQuota(t, f.h.d, 100)
	f.pass()
	if r := readRun(t, f.h, f.id); r["status"] != "stalled" {
		t.Error("quota changed while creating the replacement")
	}
	setGroupQuota(t, f.h.d, 10)
	f.exec("UPDATE usage_readings SET first_observed=now()-interval '2 hours',last_observed=now()-interval '1 hour' WHERE window_id='claude-gpt/5h'")
	f.pass()
	if r := readRun(t, f.h, f.id); r["status"] != "stalled" {
		t.Error("replacement activated with stale exhaustion evidence")
	}
	f.exec("UPDATE usage_readings SET last_observed=$1 WHERE window_id='claude-gpt/5h'", f.clock.Now())
	f.concurrentPass()
	r := readRun(t, f.h, f.id)
	if r["orchestrator_id"] != "second" || r["workspace_id"] != "work" || r["status"] != "running" || r["step"] != float64(1) {
		t.Fatal(r)
	}
	for _, agent := range []string{"first", "", "builder"} {
		for _, body := range []string{`{"move":"next"}`, `{"move":"back"}`, `{"move":"ask"}`, `{"move":"status"}`, `{"move":"claim"}`, `{"move":"steer"}`, `{"move":"review"}`} {
			f.move(agent, body, 409)
		}
	}
	for path, body := range map[string]string{"input": `{"text":"stale input"}`, "suggestions": `{"token":"old"}`, "answer-resolution": `{"kind":"not_needed","reason":"old answer"}`} {
		rec := call(t, anon(f.h), "POST", "/api/workflow-runs/"+f.id+"/"+path, body, map[string]string{"Authorization": "Bearer " + keyOf(t, f.h, "host-1"), workflow.AgentHeader: "first"})
		if rec.Code != 409 {
			t.Fatalf("%s returned %d %s", path, rec.Code, rec.Body.String())
		}
	}
	t.Log("Rejected old, missing and worker identities on moves and late old-agent input, suggestions and answers.")
	_, token := issueAgentToken(t, f.h, keyOf(t, f.h, "host-1"), `{"scope":"run","scopeValue":"`+f.id+`","actions":["input"]}`)
	headers := tokenJSON(token)
	headers[workflow.AgentHeader] = "first"
	if rec := call(t, f.h, "POST", "/api/agent-token/runs/"+f.id+"/input", `{"text":"late steering"}`, headers); rec.Code != 409 {
		t.Errorf("late token input returned %d", rec.Code)
	}
	msg := f.b.command()
	var turn hostclient.AgentArgs
	if msg.Kind != "send_message" || json.Unmarshal(msg.Args, &turn) != nil || turn.AgentID != "second" {
		t.Fatal(msg.Kind)
	}
	for _, s := range []string{"Run the steps.", "Step 2 of 3", "Verify receipt.", "Ticket submitted", "builder", "Inspect receipt B"} {
		if !strings.Contains(turn.Text, s) {
			t.Errorf("missing %q", s)
		}
	}
	if strings.Count(turn.Text, "Check the stored receipt") != 1 {
		t.Error("reply was lost or repeated")
	}
	if n := oneRow(t, f.h, "SELECT count(*) FROM workflow_run_input_deliveries d JOIN workflow_run_events e ON e.id=d.event_id WHERE e.kind='reply' AND d.command_id="+sqlString(msg.ID))[0]; n != float64(1) {
		t.Error("reply was not linked to the recovery message")
	}
	f.perform(turn.Text)
	succeed(t, f.b, msg, "{}")
	f.rep.Paseo.Agents = append(f.rep.Paseo.Agents, hostclient.Agent{ID: "reviewer", ParentID: "second", WorkspaceID: "work", Status: "idle"})
	f.concurrentPass()
	// A fresh reviewer reaches the ordinary validation for a non-land step.
	f.move("reviewer", `{"move":"review"}`, 400)
	f.move("reviewer", `{"move":"next"}`, 409)
	if n := oneRow(t, f.h, "SELECT count(*) FROM commands WHERE id NOT IN (SELECT command_id FROM workflow_run_continuations) AND kind IN ('archive_agent','create_agent','send_message')")[0]; n != float64(3) {
		t.Fatalf("duplicate commands: %v", n)
	}
	// A concurrent login-recovery or direct host command must not reload the archived orchestrator.
	f.exec(`INSERT INTO commands(host,kind,args,created_at,expires_at) VALUES('host-1','refresh_agent','{"agentId":"first"}',now(),now()+interval '1 minute')`)
	cmds, err := f.b.local.reg.Claim(t.Context(), "host-1", fleet.ClaimOptions{StreamID: f.b.streamID, RetryReady: true, Replay: true}, f.clock.Now())
	if err != nil || len(cmds) != 0 {
		t.Fatal("stale agent can be reactivated", len(cmds), err)
	}
	f.move("second", `{"move":"next","summary":"Verified receipt"}`, 200)
	// The replacement must still report the checkout at the finish gate.
	f.move("second", `{"move":"next","summary":"Reported"}`, 409)
	f.move("second", `{"move":"next","summary":"Reported","finish":{"noCode":true}}`, 200)
	if r := readRun(t, f.h, f.id); r["status"] != "succeeded" || r["step"] != float64(2) || f.actions != 1 {
		t.Fatal(r, f.actions)
	}
	t.Logf("Gate and final step completed. External actions = %d.", f.actions)
}

func (f *quotaRun) noWake() {
	f.t.Helper()
	if n := oneRow(f.t, f.h, "SELECT count(*) FROM commands WHERE id NOT IN (SELECT command_id FROM workflow_run_continuations) AND kind IN ('send_message','create_agent','archive_agent')")[0]; n != float64(0) {
		f.t.Fatalf("unexpected wake: %v commands", n)
	}
}

func TestOrchestratorQuotaGroupRefusal(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, true)
	for _, refusal := range []string{
		"the gemini model group of antigravity is used up on every login that could serve it, until ",
		"the model claude-opus-5-5 of antigravity is used up or rate-limited on every login that could serve it, until ",
		"no antigravity login can serve the model claude-opus-5-5 until ",
		"the claude-gpt model group of antigravity is used up on every login that could serve it, until ",
	} {
		f.exec(`UPDATE transcript_entries SET item=jsonb_set(item,'{text}',to_jsonb($1::text))
 WHERE kind='assistant_message'`, "\n⚠ intelligence_no_login (code 429): "+refusal+f.clock.Now().Add(time.Hour).Format(time.RFC3339)+"\n")
		f.pass()
		if strings.HasPrefix(refusal, "the claude-gpt model group") {
			f.phase("waiting")
		} else if status := runField(t, f.h, f.id, "status"); status != workflow.Running {
			t.Fatalf("%q caused %v", refusal, status)
		}
		f.noWake()
	}
}

func TestOrchestratorQuotaChatCannotQueueWake(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, true)
	f.pass()
	hostMinute(t, f.b, f.clock.Now().Truncate(time.Minute), 97, 0.5)
	code, _, msg := enqueue(t, f.h, "host-1", "op", `{"kind":"send_message","args":{"agentId":"first","text":"continue"}}`)
	if code != 409 || runField(t, f.h, f.id, "status") != workflow.Stalled {
		t.Fatalf("chat during quota recovery: %d %s, want a conflict and the run still stalled", code, msg)
	}
	f.noWake()
}

func TestOrchestratorQuotaWakeAdmission(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, true)
	f.pass()
	f.phase("waiting")
	f.meter(10)
	hostMinute(t, f.b, f.clock.Now().Truncate(time.Minute), 97, 0.5)
	f.pass()
	f.phase("waiting")
	f.noWake()
	if err := f.operator(); err == nil {
		t.Fatal("manual Resume bypassed a full host")
	}
	f.clock.Add(time.Minute)
	hostMinute(t, f.b, f.clock.Now().Truncate(time.Minute), 20, 0.5)
	f.pass()
	f.phase("resumed")
	if f.count("send_message") != 2 {
		t.Fatal("want only the initial continuation and one admitted wake")
	}
}

func TestOrchestratorQuotaLateContinuation(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, true)
	prior := startRun(t, f.h, fixedWorkflow(t, f.h), "Earlier question")
	succeed(t, f.b, f.b.command(), `{"workspaceId":"earlier","agentId":"earlier"}`)
	f.exec("UPDATE workflow_runs SET status='succeeded',finished_at=$2 WHERE id=$1", prior, f.clock.Now())
	f.exec("UPDATE workflow_runs SET continued_run_id=$2 WHERE id=$1", f.id, prior)
	f.pass()
	if _, err := f.e.AddInput(t.Context(), f.h.acct.ID, f.id, "Verify the receipt"); err != nil {
		t.Fatal(err)
	}
	// The run moved on before the original follow-up command reported its result.
	var id string
	if err := f.h.d.Owner.QueryRow(t.Context(), `INSERT INTO commands(host,kind,run_id,args,created_at,expires_at,status,error,finished_at)
 VALUES('host-1','continue_email',$1::text::uuid,jsonb_build_object('agentId','first','runId',$1::text),now()-interval '10 minutes',
 now()-interval '1 minute','failed','Agent not found: first',now()) RETURNING id::text`, f.id).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := f.e.CommandUpdated(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if status := runField(t, f.h, f.id, "status"); status != workflow.Stalled {
		t.Fatalf("late result displaced quota recovery: %v", status)
	}
	f.meter(10)
	f.pass()
	if msg := commandText(t, f.b.command()); strings.Count(msg, "Verify the receipt") != 1 {
		t.Fatal("continued run must receive queued input exactly once")
	}
}

func TestOrchestratorQuotaEvidence(t *testing.T) {
	t.Parallel()
	for name, sql := range map[string]string{
		"quoted":                  "UPDATE transcript_entries SET item=jsonb_set(item,'{text}',to_jsonb('Log: '||text)) WHERE seq_start=4",
		"user":                    "UPDATE transcript_entries SET item=item||'{\"type\":\"user_message\"}' WHERE seq_start=4",
		"no server prompt":        "UPDATE transcript_entries SET item=item-'clientMessageId' WHERE seq_start=3",
		"one":                     "DELETE FROM transcript_entries WHERE seq_start<=2",
		"duplicate":               "UPDATE transcript_entries SET turn_id='same'",
		"old":                     "UPDATE transcript_entries SET at=at-interval '1 hour'",
		"stale":                   "UPDATE usage_readings SET last_observed=now()-interval '1 hour',first_observed=now()-interval '2 hours' WHERE window_id='claude-gpt/5h'",
		"wrong pool":              "UPDATE usage_readings SET window_id='other/5h' WHERE window_id='claude-gpt/5h'",
		"no gateway":              "DELETE FROM gateway_requests",
		"healthy":                 "UPDATE usage_readings SET used_pct=20 WHERE window_id='claude-gpt/5h'",
		"container":               "UPDATE workflow_runs SET runtime='container'",
		"gateway for other agent": "UPDATE gateway_requests SET agent_id='other'",
		"wrong provider":          "UPDATE transcript_entries SET provider='other' WHERE seq_start=4",
		"before launch":           "UPDATE workflow_runs SET launched_at=(SELECT at FROM transcript_entries WHERE seq_start=4)",
		"stale arrival":           "UPDATE transcript_entries SET received_at=received_at+interval '2 minutes'",
		"wrong turn":              "UPDATE transcript_entries SET turn_id='other' WHERE seq_start=3",
	} {
		t.Run(name, func(t *testing.T) {
			f := newQuotaRun(t, false)
			f.exec(sql)
			f.pass()
			f.noWake()
			if run := readRun(t, f.h, f.id); run["status"] != "running" {
				t.Fatal(run)
			}
		})
	}
}

func TestOrchestratorQuotaCompetingWakes(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, false)
	f.exec("UPDATE workflow_runs SET status='stalled'")
	f.exec(`INSERT INTO workflow_model_waits(account_id,run_id,host,step,group_id,token,exclude,since,last_checked_at)
 SELECT r.account_id,r.id,r.host,r.step,g.id,g.token,ARRAY['antigravity/claude-opus-5-5'],now(),now() FROM workflow_runs r CROSS JOIN model_groups g`)
	if err := f.e.Resume(t.Context(), 1, f.id); err != nil {
		t.Fatal(err)
	}
	if err := f.e.ReconcileModelWaits(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.noWake()
	if run := readRun(t, f.h, f.id); run["status"] != "stalled" || !strings.Contains(run["error"].(string), "quota") {
		t.Fatal(run)
	}
}

func TestOrchestratorQuotaStopFailure(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, false)
	f.pass()
	f.pass()
	c := f.b.command()
	failCommand(t, f.b, c, "archive failed")
	for range 3 {
		f.clock.Add(time.Minute)
		f.pass()
	}
	if r := readRun(t, f.h, f.id); r["status"] != "stalled" || !strings.Contains(r["error"].(string), "failed") {
		t.Fatal(r)
	}
	if n := oneRow(t, f.h, "SELECT count(*) FROM commands WHERE id NOT IN (SELECT command_id FROM workflow_run_continuations) AND kind IN ('archive_agent','create_agent','send_message')")[0]; n != float64(1) {
		t.Fatal(n)
	}
}

func TestOrchestratorQuotaWait(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"pin", "reserve", "worker", "permission", "external", "excluded", "step pin", "user pin", "recovered group", "ask ahead", "prior worker", "model changed", "epoch changed"} {
		t.Run(name, func(t *testing.T) {
			f := newQuotaRun(t, name == "pin")
			switch name {
			case "step pin":
				f.exec("UPDATE workflow_versions SET definition=jsonb_set(definition,'{steps,1,instructions}',to_jsonb('Only use antigravity for this step.'::text))")
			case "user pin":
				f.exec("UPDATE workflow_runs SET input='Keep this orchestrator on antigravity.'")
			case "ask ahead":
				f.exec("UPDATE workflow_runs SET note='Need approval'")
				f.exec("INSERT INTO workflow_run_events(run_id,account_id,at,kind,step,to_step,text) SELECT id,account_id,created_at,'ask',step,2,note FROM workflow_runs")
			case "prior worker":
				f.rep.Paseo.Agents[1].WorkspaceID = "elsewhere"
				f.rep.Paseo.Agents[1].Status = "running"
			case "recovered group":
				setGroupQuota(t, f.h.d, 100)
			case "reserve":
				setGroupQuota(t, f.h.d, 99)
			case "worker":
				f.rep.Paseo.Agents[1].Status = "running"
			case "permission":
				f.rep.Paseo.Agents[1].AttentionReason = "permission"
			case "external":
				f.exec(`UPDATE transcript_entries SET item='{"type":"tool_call","status":"running"}' WHERE seq_start=1`)
			case "excluded":
				f.exec(`UPDATE workflow_model_suggestions SET exclude=ARRAY['claude/claude-opus-5-6'] WHERE role='orchestrator'`)
			}
			f.pass()
			switch name {
			case "model changed":
				f.rep.Paseo.Agents[0].Model = "another-model"
			case "epoch changed":
				f.exec("UPDATE transcripts SET epoch='b'")
			}
			f.clock.Add(2 * time.Minute)
			f.pass()
			f.noWake()
			if run := readRun(t, f.h, f.id); run["status"] != "stalled" || !strings.Contains(run["error"].(string), "quota") {
				t.Fatal(run)
			}
			if name == "ask ahead" {
				if err := f.e.Reply(t.Context(), 1, f.id, "Use the saved result"); err != nil {
					t.Fatal(err)
				}
				f.noWake()
				if r := readRun(t, f.h, f.id); r["note"] != "" || r["status"] != "stalled" {
					t.Fatal(r)
				}
				f.pass()
				if n := oneRow(t, f.h, "SELECT count(*) FROM commands WHERE kind='archive_agent'")[0]; n != float64(1) {
					t.Error("queued reply blocked safe recovery")
				}
			}
			if name == "pin" || name == "recovered group" {
				f.exec("UPDATE usage_readings SET used_pct=10,last_observed=$1 WHERE provider='antigravity'", f.clock.Now())
				f.pass()
				c := f.b.command()
				if c.Kind != "send_message" || !strings.Contains(string(c.Args), "first") {
					t.Fatal(c.Kind)
				}
				succeed(t, f.b, c, "{}")
				f.pass()
				if r := readRun(t, f.h, f.id); r["status"] != "running" || r["step"] != float64(1) {
					t.Fatal(r)
				}
			}
		})
	}
}
func TestPlanLimitRecovery(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, true)
	f.pass()
	f.phase("waiting")
	f.exec(`INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES(1,'antigravity','one','USD',25)`)
	f.meter(25)
	f.pass()
	f.phase("waiting")
	f.noWake()
	f.meter(24)
	f.pass()
	f.phase("resumed")
}

func TestPlanLimitRecoveryEntry(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, true)
	f.exec(`INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES(1,'antigravity','one','USD',30)`)
	f.meter(29)
	f.pass()
	if got := oneRow(t, f.h, "SELECT orchestrator_recovery->>'phase' FROM workflow_runs")[0]; got != nil {
		t.Fatalf("unexpected recovery: %v", got)
	}
	f.meter(30)
	f.pass()
	f.phase("waiting")
	f.meter(29)
	f.pass()
	f.phase("resumed")
}

func TestPlanLimitSwitch(t *testing.T) {
	t.Parallel()
	for _, pct := range []string{"NULL", "30"} {
		t.Run(pct, func(t *testing.T) {
			h, d, _, e, _, _, token := setupModelQuotaFixture(t)
			if _, err := d.Owner.Exec(t.Context(), `
 UPDATE usage_accounts SET slot=1 WHERE account='one';
 INSERT INTO usage_accounts(provider,account,slot,first_seen,last_seen) VALUES ('claude','two',2,now(),now());
 INSERT INTO usage_sources(host,provider,account,ok,received_at) VALUES('host-1','claude','two',true,now());
 INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 VALUES ('claude','two','7d',604800,10,now()+interval '1 day',now(),now());
 INSERT INTO model_group_members(account_id,group_id,position,provider,model,thinking,login,long_window)
 SELECT account_id,id,3,'claude','claude-opus-5-5','high','two','7d' FROM model_groups;
 INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES(1,'claude','one','USD',`+pct+`)`); err != nil {
				t.Fatal(err)
			}
			if pct != "NULL" {
				setGroupQuota(t, d, 30)
			}
			if got := oneRow(t, h, "SELECT needs_switch FROM model_group_candidates WHERE login='two'")[0]; got != true {
				t.Fatal(got)
			}
			startRun(t, h, createWorkflow(t, h, groupDefinition(token, false)), "Fix the widget")
			if err := e.StartQueued(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := oneRow(t, h, "SELECT count(*) FROM commands WHERE kind='switch_login'")[0]; got != float64(1) {
				t.Fatalf("switch commands %v, queue %v", got, oneRow(t, h, "select queue_reason from workflow_runs"))
			}
		})
	}
}

func TestPlanLimitRecoveryLease(t *testing.T) {
	t.Parallel()
	f := newQuotaRun(t, false)
	f.pass()
	f.clock.Add(2 * time.Minute)
	f.pass()
	c := f.b.command()
	if c.Kind != "archive_agent" {
		t.Fatal(c.Kind)
	}
	succeed(t, f.b, c, "{}")
	f.rep.Paseo.Agents = f.rep.Paseo.Agents[1:]
	f.clock.Add(time.Second)
	setGroupQuota(t, f.h.d, 50) // The alternate lease has better pace but cannot run Opus.
	f.exec(`UPDATE usage_sources SET auth_source='broker' WHERE provider='claude';
 INSERT INTO usage_accounts(provider,account,first_seen,last_seen) VALUES('claude','alternate',now(),now());
 INSERT INTO usage_sources(host,provider,account,ok,received_at,auth_source) VALUES('host-1','claude','alternate',true,now(),'broker');
 INSERT INTO plan_fees(account_id,provider,login,currency,limit_pct) VALUES(1,'claude','alternate','USD',30);
 INSERT INTO usage_readings(provider,account,window_id,window_seconds,used_pct,resets_at,first_observed,last_observed)
 VALUES ('claude','alternate','opus/7d',604800,30,now()+interval '1 hour',now(),now())`)
	f.pass()
	create := f.b.command()
	var a hostclient.CreateAgentArgs
	if create.Kind != "create_agent" || json.Unmarshal(create.Args, &a) != nil || a.Login != "one" {
		t.Fatalf("replacement %s on %q for %s", create.Kind, a.Login, a.Model)
	}
}

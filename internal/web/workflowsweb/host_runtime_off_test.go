package workflowsweb

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// v1Gone wants a refusal that says V1 is off and what to do instead.
func v1Gone(t *testing.T, what string, code int, body string) {
	t.Helper()
	if code != http.StatusBadRequest || !strings.Contains(body, "V1 is off on this server (WORKFLOW_HOST_RUNTIME)") || !strings.Contains(body, "runtime v2") {
		t.Errorf("%s with V1 off = %d %s", what, code, body)
	}
}

func v1Definition(instructions string) workflow.Definition {
	d := workflow.Starting
	d.Trigger = workflow.TriggerManual
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	d.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do the task", Instructions: instructions}}
	return d
}

func v2Definition() workflow.Definition {
	d := v1Definition("Do it.")
	d.Runtime, d.Project.Directory = workflow.RuntimeV2, "https://github.com/acme/app"
	return d
}

// With WORKFLOW_HOST_RUNTIME=off, whoever asks and however, no new run is on V1, and no workflow or
// schedule that would start one is saved, approved or proposed. Each refusal says what to do instead.
func TestV1OffRefusesEveryNewV1RunAndWorkflow(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	b := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	bearer := map[string]string{"Authorization": "Bearer " + key}
	post := func(path, body string) (int, string) {
		t.Helper()
		rec := call(t, h, http.MethodPost, path, body, sameOriginFetch)
		return rec.Code, rec.Body.String()
	}
	propose := func(body string) (int, string) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", body, bearer)
		return rec.Code, rec.Body.String()
	}
	filed := func(body string) string {
		t.Helper()
		code, out := propose(body)
		if code != http.StatusCreated {
			t.Fatalf("propose = %d %s", code, out)
		}
		return out[strings.Index(out, `"id":"`)+6:][:36]
	}
	wf := createWorkflow(t, h, v1Definition("Do it."))
	ended := func(move map[string]string) string {
		t.Helper()
		id := startRun(t, h, wf, "Work on the app")
		for c := b.Command(); ; c = b.Command() {
			if c.Kind == hostclient.CreateWorkspaceKind {
				succeed(t, b, c, fmt.Sprintf(`{"workspaceId":"ws-%[1]s","agentId":"orch-%[1]s"}`, id[:8]))
				break
			}
		}
		if code, msg := moveAny(t, h, key, id, map[string]any{"move": move["move"], "why": move["why"], "summary": move["summary"], "finish": map[string]any{"noCode": true}}); code != http.StatusOK {
			t.Fatalf("%v = %d %s", move, code, msg)
		}
		return id
	}
	done, failed := ended(map[string]string{"move": "done", "summary": "Done."}), ended(map[string]string{"move": "fail", "why": "No."})
	change := func(d workflow.Definition) string {
		return `"workflowId":"` + wf + `","baseVersion":1,"workflow":` + wfBody(t, "Task", d)
	}
	wasRun := filed(`{"operation":"run","summary":"Look","workflowId":"` + wf + `","input":"Look around"}`)
	wasCreate := filed(`{"operation":"create","summary":"Another","workflow":` + wfBody(t, "Another", v1Definition("Else.")) + `}`)
	decide := func(proposal, action string) (int, string) {
		t.Helper()
		return post("/api/workflow-proposals/"+proposal+"/"+action, `{}`)
	}
	decided := func(proposal, action string) string {
		t.Helper()
		if code, out := decide(proposal, action); code != http.StatusOK {
			t.Fatalf("%s = %d %s", action, code, out)
		}
		return proposal
	}
	rejected := decided(filed(`{"operation":"run","summary":"Later","workflowId":"`+wf+`","input":"Look later"}`), "reject")
	schedule := func(header map[string]string, more string) string {
		t.Helper()
		code, out, id := createSchedule(t, h, header, `{"workflowId":"`+wf+`","name":"Daily","input":"Look around.","every":"24h"`+more+`}`)
		if code != http.StatusCreated {
			t.Fatalf("schedule = %d %s", code, out)
		}
		return id
	}
	onSchedule := func(operation, id string) string {
		return `{"operation":"schedule_` + operation + `","summary":"Please","scheduleId":"` + id + `"}`
	}
	active, paused, waiting := schedule(sameOriginFetch, ""), schedule(sameOriginFetch, `,"paused":true`), schedule(bearer, "")
	wasScheduleRun, wasResume := filed(onSchedule("run", active)), filed(onSchedule("resume", paused))
	stopped := schedule(sameOriginFetch, "")
	wasPause := decided(filed(onSchedule("pause", stopped)), "approve")
	runs := countRows(t, d, `SELECT count(*) FROM workflow_runs`)
	saved := countRows(t, d, `SELECT count(*) FROM workflow_versions`)
	asked := func() int {
		return countRows(t, d, `SELECT sum(revision) FROM workflow_proposals WHERE status = 'pending'`)
	}
	firing := func() int {
		return countRows(t, d, `SELECT count(*) FROM workflow_schedules WHERE status = 'active' OR pending_host IS NOT NULL`)
	}
	wasAsked, wasFiring := asked(), firing()

	h.(*testServer).App.Workflows().HostRuntimeOff = true

	for what, ask := range map[string]func() (int, string){
		"a start":   func() (int, string) { return post("/api/workflow-runs", `{"workflowId":"`+wf+`","input":"More"}`) },
		"a retry":   func() (int, string) { return post("/api/workflow-runs/"+failed+"/retry", `{}`) },
		"a message": func() (int, string) { return post("/api/workflow-runs/"+done+"/follow-up", `{"text":"And now?"}`) },
		"approval of a run": func() (int, string) {
			return decide(wasRun, "approve")
		},
		"approval of a workflow": func() (int, string) {
			return decide(wasCreate, "approve")
		},
		"the reopening of a run's proposal": func() (int, string) { return decide(rejected, "reopen") },
		"an edit of a run's proposal": func() (int, string) {
			return post("/api/workflow-proposals/"+wasRun+"/edit", `{"input":"Look again"}`)
		},
		"a new workflow": func() (int, string) {
			return post("/api/workflows", wfBody(t, "New", v1Definition("New.")))
		},
		"an edit": func() (int, string) {
			rec := call(t, h, http.MethodPut, "/api/workflows/"+wf, wfBody(t, "Task", v1Definition("Edited.")), sameOriginFetch)
			return rec.Code, rec.Body.String()
		},
		"a proposed run": func() (int, string) {
			return propose(`{"operation":"run","summary":"Look","workflowId":"` + wf + `","input":"Look around"}`)
		},
		"a proposed workflow": func() (int, string) {
			return propose(`{"operation":"create","summary":"More","workflow":` + wfBody(t, "More", v1Definition("More.")) + `}`)
		},
		"a proposed edit": func() (int, string) {
			return propose(`{"operation":"update","summary":"Edit",` + change(v1Definition("Edited.")) + `}`)
		},
		"proposed edits": func() (int, string) {
			return propose(`{"operation":"workflow_update","summary":"Edits","workflows":[{` + change(v1Definition("Edited.")) + `}]}`)
		},
		"a schedule": func() (int, string) {
			code, body, _ := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Daily","input":"Look around.","every":"24h"}`)
			return code, body
		},
		"another host for a schedule": func() (int, string) {
			rec := call(t, anon(h), http.MethodPut, "/api/workflow-schedules/"+active, `{"host":"host-1"}`, bearer)
			return rec.Code, rec.Body.String()
		},
		"a resume": func() (int, string) { return post("/api/workflow-schedules/"+paused+"/resume", `{}`) },
		"approval of a schedule": func() (int, string) {
			return post("/api/workflow-schedules/"+waiting+"/approve", versionBody(shownVersion(t, h, waiting, "approve")))
		},
		"a proposed run of a schedule":    func() (int, string) { return propose(onSchedule("run", paused)) },
		"a proposed resume":               func() (int, string) { return propose(onSchedule("resume", stopped)) },
		"approval of a schedule's run":    func() (int, string) { return decide(wasScheduleRun, "approve") },
		"approval of a schedule's resume": func() (int, string) { return decide(wasResume, "approve") },
		"the undo of a schedule's pause":  func() (int, string) { return decide(wasPause, "undo") },
	} {
		code, body := ask()
		v1Gone(t, what, code, body)
	}
	if n := countRows(t, d, `SELECT count(*) FROM workflow_runs`); n != runs {
		t.Errorf("%d runs, want the %d from before", n, runs)
	}
	if n := countRows(t, d, `SELECT count(*) FROM workflow_versions`); n != saved {
		t.Errorf("%d versions, want the %d from before", n, saved)
	}
	if n := asked(); n != wasAsked {
		t.Errorf("%d revisions of pending proposals, want the %d from before", n, wasAsked)
	}
	if n := firing(); n != wasFiring {
		t.Errorf("%d schedules fire or are to move, want the %d from before", n, wasFiring)
	}

	// A schedule can still be paused and deleted, also when that is proposed.
	decided(filed(onSchedule("pause", active)), "approve")
	decided(filed(onSchedule("delete", waiting)), "approve")

	// The way out works: a V2 workflow is saved and proposed, this one becomes V2, and its schedules with it.
	createWorkflow(t, h, v2Definition())
	filed(`{"operation":"update","summary":"To V2",` + change(v2Definition()) + `}`)
	if rec := call(t, h, http.MethodPut, "/api/workflows/"+wf, wfBody(t, "Task", v2Definition()), sameOriginFetch); rec.Code != http.StatusOK {
		t.Errorf("move to V2 = %d %s", rec.Code, rec.Body)
	}
	if code, body := post("/api/workflow-runs", `{"workflowId":"`+wf+`","input":"More"}`); strings.Contains(body, "WORKFLOW_HOST_RUNTIME") {
		t.Errorf("a V2 start = %d %s", code, body)
	}
	if code, body := post("/api/workflow-schedules/"+paused+"/resume", `{}`); code != http.StatusNoContent {
		t.Errorf("the resume of a schedule now on V2 = %d %s", code, body)
	}
}

// A V1 workflow can still be deleted with V1 off.
func TestV1OffLetsAV1WorkflowBeDeleted(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, v1Definition("Do it."))
	h.(*testServer).App.Workflows().HostRuntimeOff = true
	if rec := call(t, h, http.MethodDelete, "/api/workflows/"+wf, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Errorf("delete = %d %s", rec.Code, rec.Body)
	}
}

// An open run whose start failed is started again with V1 off.
func TestV1OffStartsAnOpenV1RunAgain(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, wf, _, _ := depEngineFixture(t)
	ctx := t.Context()
	clock := newClock(eng.Now())
	eng.Now = clock.Now
	depHostOnline(t, d)
	ownerExec(t, d, `UPDATE hosts SET features = array_append(features, 'start_retry_keys') WHERE name = 'host-1'`)
	run, err := eng.StartRun(ctx, acct.ID, wf, "Look around", "")
	if err != nil {
		t.Fatal(err)
	}
	eng.HostRuntimeOff = true
	var first, again string
	if err := d.Owner.QueryRow(ctx, `UPDATE commands SET status = 'failed', error = 'not connected to the Paseo daemon', finished_at = now()
		WHERE id = (SELECT pending_command FROM workflow_runs WHERE id = $1) RETURNING id::text`, run).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if err := eng.CommandUpdated(ctx, first); err != nil {
		t.Fatal(err)
	}
	clock.Add(time.Minute)
	if err := eng.RetryStarts(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.Owner.QueryRow(ctx, `SELECT coalesce(pending_command::text, '') FROM workflow_runs WHERE id = $1`, run).Scan(&again); err != nil || again == "" || again == first {
		t.Fatalf("the failed start was not made again: command %q after %q (%v), %s", again, first, err, depRunError(t, d, run))
	}
	depCompleteRun(t, eng, d, "host-1", run, "Done.")
	if got := depRunStatus(t, d, run); got != workflow.Succeeded {
		t.Errorf("the run is %s, want it succeeded", got)
	}
}

// Open runs that wait when V1 goes off still start and end: one in its host's queue, and one that waits for
// another run. The run they wait for goes on to its end too.
func TestV1OffLetsWaitingV1RunsFinish(t *testing.T) {
	t.Parallel()
	eng, d, _, acct, wf, _, _ := depEngineFixture(t)
	ctx := t.Context()
	clock := newClock(eng.Now())
	eng.Now = clock.Now
	up, err := eng.StartRun(ctx, acct.ID, wf, "Upstream", "")
	if err != nil {
		t.Fatal(err)
	}
	down, err := eng.StartRunWithDependencies(ctx, acct.ID, wf, "Dependent", "", []string{up}, workflow.DependencyOnSuccess)
	if err != nil {
		t.Fatal(err)
	}
	eng.Limits.MaxConcurrentRuns = 1
	queued, err := eng.StartRun(ctx, acct.ID, wf, "Queued", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := depRunStatus(t, d, queued); got != workflow.Queued {
		t.Fatalf("the second run is %s, want queued", got)
	}
	depHostOnline(t, d)
	eng.HostRuntimeOff = true
	depCompleteRun(t, eng, d, "host-1", up, "Done.")
	eng.Limits.MaxConcurrentRuns = 0 // the host has room for both now
	tickQueue(t, eng, clock, clock.Now().Add(time.Minute))
	for _, run := range []string{queued, down} {
		depCompleteRun(t, eng, d, "host-1", run, "Done.")
		if got := depRunStatus(t, d, run); got != workflow.Succeeded {
			t.Errorf("run %s is %s, want it succeeded", run, got)
		}
	}
	if _, err := eng.StartRun(ctx, acct.ID, wf, "One more", ""); err == nil || !strings.Contains(err.Error(), "V1 is off") {
		t.Errorf("a new start = %v", err)
	}
}

// The query in docs/workflows.md, Ending V1, names what still is V1, and nothing once all of it is gone.
func TestTheDocumentedQueryOfWhatIsStillV1(t *testing.T) {
	t.Parallel()
	doc, err := os.ReadFile("../../../docs/workflows.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(doc), "\n### Ending V1\n")
	_, rest, _ = strings.Cut(rest, "```sql\n")
	query, _, ok := strings.Cut(rest, "```")
	if !ok {
		t.Fatal("docs/workflows.md has no query under Ending V1")
	}
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	still := func(want string) {
		t.Helper()
		code, res := sqlPost(t, h, q(query))
		if code != http.StatusOK {
			t.Fatalf("the query = %d %+v", code, res)
		}
		if got := fmt.Sprint(res.Rows); got != want {
			t.Errorf("still V1: %s, want %s", got, want)
		}
	}
	createWorkflow(t, h, v2Definition())
	still("[]")
	wf := createWorkflow(t, h, v1Definition("Do it.")) // the name every test workflow has
	if code, body, _ := createSchedule(t, h, sameOriginFetch, `{"workflowId":"`+wf+`","name":"Daily","input":"Look around.","every":"24h"}`); code != http.StatusCreated {
		t.Fatalf("schedule = %d %s", code, body)
	}
	old, open := startRun(t, h, wf, "Old"), startRun(t, h, wf, "Open")
	ownerExec(t, d, `UPDATE workflow_runs SET status = 'succeeded', created_at = now() - interval '8 days', finished_at = now() WHERE id = '`+old+`'`)
	still("[[Task from Intelligence true 1 1 1]]")
	if rec := call(t, h, http.MethodPut, "/api/workflows/"+wf, wfBody(t, "Task", v2Definition()), sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("move to V2 = %d %s", rec.Code, rec.Body)
	}
	still("[[Task false 0 1 1]]")
	ownerExec(t, d, `UPDATE workflow_runs SET status = 'succeeded', created_at = now() - interval '8 days', finished_at = now() WHERE id = '`+open+`'`)
	still("[]")
}

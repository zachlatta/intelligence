package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestRunSummaryIsStoredThroughTheAPIAndDisplayed(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "On the workflow runs page, make What a summary of the task rather than the first words.")
	before := readRun(t, h, run)
	if page := get(t, h, "/workflows", nil).Body.String(); !strings.Contains(page, before["title"].(string)) {
		t.Fatal("missing fallback title")
	}
	for _, invalid := range []string{"", " \n ", "two\nlines", "two\u2028lines", "two\u2029paragraphs", "hidden\u200btext", "spoof\u202etext", strings.Repeat("x", workflow.MaxTaskSummaryLen+1)} {
		if code, msg := move(t, h, key, run, map[string]string{"move": "summarize", "summary": invalid}); code != http.StatusBadRequest {
			t.Fatalf("invalid summary: %d %s", code, msg)
		}
	}
	const summary = "Summarize workflow run titles"
	for _, denied := range []struct {
		key  string
		code int
	}{
		{"", http.StatusUnauthorized},
		{keyOf(t, h, "host-2"), http.StatusNotFound},
	} {
		if code, msg := move(t, h, denied.key, run, map[string]string{"move": "summarize", "summary": summary}); code != denied.code {
			t.Fatalf("unauthorized summary: %d %s", code, msg)
		}
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "summarize", "summary": "  " + summary + "  "}); code != http.StatusOK {
		t.Fatalf("summarize: %d %s", code, msg)
	}
	code, result := sqlPost(t, h, q("SELECT task_summary FROM workflow_runs WHERE id = '"+run+"'"))
	if code != http.StatusOK || len(result.Rows) != 1 || result.Rows[0][0] != summary {
		t.Fatalf("SQL summary: %d %+v", code, result)
	}
	for _, path := range []string{"/workflows", "/workflow-runs/" + run} {
		page := get(t, h, path, nil).Body.String()
		if !strings.Contains(page, summary) {
			t.Errorf("%s missing summary", path)
		}
		if path != "/workflows" {
			cards, history, found := strings.Cut(page, "<h2>What happened</h2>")
			line := "Task summary: " + summary
			if !found || strings.Contains(cards, line) || !strings.Contains(history, line) {
				t.Error("summary event should appear only in What happened, not in the project card")
			}
			if !strings.Contains(cards, "<p>Started</p>") {
				t.Error("project card should still show the run's start event")
			}
		}
	}
	after := readRun(t, h, run)
	for _, field := range []string{"title", "status", "step", "branch", "workspace_title"} {
		if after[field] != before[field] {
			t.Errorf("summarizing changed %s", field)
		}
	}
	// Choosing the project recalculates the legacy title but must preserve the summary.
	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("project: %d %s", code, msg)
	}
	if page := get(t, h, "/workflows", nil).Body.String(); !strings.Contains(page, summary) {
		t.Fatal("project selection lost summary")
	}
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if code, _ := move(t, h, key, run, map[string]string{"move": "summarize", "summary": "Summarize canceled workflow run"}); code != http.StatusOK {
		t.Fatalf("could not label canceled run: %d", code)
	}
}

func TestSummaryLabelsEveryRunStatusWithoutMovingIt(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.QueueInterval = time.Hour })
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "Please summarize historical tasks")
	for _, status := range []string{"queued", "finding_project", "starting", "running", "waiting", "succeeded", "failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status = $2 WHERE id = $1", run, status); err != nil {
				t.Fatal(err)
			}
			query := q("SELECT (to_jsonb(r) - 'task_summary' - 'updated_at')::text FROM workflow_runs r WHERE id = '" + run + "'")
			_, before := sqlPost(t, h, query)
			summary := "Summarize " + status + " workflow tasks"
			if code, msg := move(t, h, key, run, map[string]string{"move": "summarize", "summary": summary}); code != http.StatusOK {
				t.Fatalf("summary: %d %s", code, msg)
			}
			_, after := sqlPost(t, h, query)
			if len(before.Rows) != 1 || len(after.Rows) != 1 || before.Rows[0][0] != after.Rows[0][0] {
				t.Fatal("summary changed run state beyond its label and update time")
			}
			code, events := sqlPost(t, h, q("SELECT text, step, to_step FROM workflow_run_events WHERE run_id = '"+run+"' AND kind = 'summarize' ORDER BY id DESC LIMIT 1"))
			if code != http.StatusOK || len(events.Rows) != 1 || events.Rows[0][0] != summary || events.Rows[0][1] != nil || events.Rows[0][2] != nil {
				t.Fatalf("missing label event: %d %+v", code, events)
			}
			if status == "queued" {
				code, queue := sqlPost(t, h, q("SELECT title FROM workflow_run_queue WHERE run_id = '"+run+"'"))
				if code != http.StatusOK || len(queue.Rows) != 1 || queue.Rows[0][0] != summary {
					t.Fatalf("queue should show the task summary: %d %+v", code, queue)
				}
			}
		})
	}
}

func TestRunSummaryHeadingRefresh(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "Keep the heading current")
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	live, heading, request := strings.Index(page, `<div id="live">`), strings.Index(page, "<h1>"), strings.Index(page, `<div class="request">`)
	if live < 0 || heading <= live || heading >= request || !strings.Contains(page, `src="/workflows_run.js"`) ||
		!strings.Contains(string(workflowsRunJS), `["live", "run-side", "steps", "run-secrets"]`) {
		t.Fatal("heading must be inside the refreshed live block")
	}
	if !strings.Contains(string(workflowsRunJS), "document.title = next.title") {
		t.Fatal("refresh must also update the document title")
	}
}

func TestProposalApprovalAndRetryPropagateRunSummary(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wfID := createWorkflow(t, h, workflow.Starting)
	bearer := func(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }

	// 1. Propose a run with a multi-line descriptive summary (> 80 chars, <= 280 chars).
	propBody, _ := json.Marshal(map[string]any{
		"operation":  "run",
		"workflowId": wfID,
		"summary":    "Add readable multi-line summaries to workflow runs and DAG cards\nso users never see truncated prompt prefixes",
		"input":      "Repo: /w/app\nVery long raw prompt prefix that should not shadow the readable proposal summary on /workflows or the DAG map.",
	})
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(propBody), bearer(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-proposals = %d %s", rec.Code, rec.Body)
	}
	var propResp struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &propResp); err != nil {
		t.Fatal(err)
	}
	// Approve proposal -> run should immediately carry the normalized summary.
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+propResp.ID+"/approve", `{}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve proposal = %d %s", rec.Code, rec.Body)
	}
	code, srRes := sqlPost(t, h, q("SELECT started_run_id::text FROM workflow_proposals WHERE id = '"+propResp.ID+"'"))
	if code != http.StatusOK || len(srRes.Rows) != 1 || srRes.Rows[0][0] == nil {
		t.Fatalf("started_run_id lookup = %d %+v", code, srRes)
	}
	startedRunID := srRes.Rows[0][0].(string)
	wantSummary := "Add readable multi-line summaries to workflow runs and DAG cards so users never see truncated prompt prefixes"
	code, res := sqlPost(t, h, q("SELECT task_summary FROM workflow_runs WHERE id = '"+startedRunID+"'"))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != wantSummary {
		t.Fatalf("approved run task_summary = %d %+v, want %q", code, res, wantSummary)
	}
	code, gRes := sqlPost(t, h, q("SELECT title, summary FROM workflow_graph_nodes WHERE kind = 'run' AND id = '"+startedRunID+"'"))
	if code != http.StatusOK || len(gRes.Rows) != 1 || gRes.Rows[0][0] != wantSummary || gRes.Rows[0][1] != wantSummary {
		t.Fatalf("workflow_graph_nodes = %d %+v, want %q", code, gRes, wantSummary)
	}
	for _, path := range []string{"/workflows", "/workflow-runs/" + startedRunID} {
		if page := get(t, h, path, nil).Body.String(); !strings.Contains(page, wantSummary) {
			t.Errorf("%s missing propagated proposal summary", path)
		}
	}

	// 2. Propose a dependent run and approve it -> immediately has summary while waiting_dependency.
	depSummary := "Deploy updated workflow summary UI after upstream build passes"
	depBody, _ := json.Marshal(map[string]any{
		"operation":  "run",
		"workflowId": wfID,
		"summary":    depSummary,
		"input":      "Raw downstream prompt prefix...",
		"dependsOn":  []string{startedRunID},
	})
	rec = call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(depBody), bearer(key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST dependent proposal = %d %s", rec.Code, rec.Body)
	}
	var depProp struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &depProp)
	rec = call(t, h, http.MethodPost, "/api/workflow-proposals/"+depProp.ID+"/approve", `{}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("approve dependent proposal = %d %s", rec.Code, rec.Body)
	}
	code, depSR := sqlPost(t, h, q("SELECT started_run_id::text FROM workflow_proposals WHERE id = '"+depProp.ID+"'"))
	if code != http.StatusOK || len(depSR.Rows) != 1 || depSR.Rows[0][0] == nil {
		t.Fatalf("dependent started_run_id lookup = %d %+v", code, depSR)
	}
	depRunID := depSR.Rows[0][0].(string)
	code, depRes := sqlPost(t, h, q("SELECT status, task_summary FROM workflow_runs WHERE id = '"+depRunID+"'"))
	if code != http.StatusOK || len(depRes.Rows) != 1 || depRes.Rows[0][0] != "waiting_dependency" || depRes.Rows[0][1] != depSummary {
		t.Fatalf("dependent run = %d %+v, want waiting_dependency + %q", code, depRes, depSummary)
	}
	code, depTarget := sqlPost(t, h, q("SELECT target_title FROM workflow_run_dependency_status WHERE run_id = '"+depRunID+"'"))
	if code != http.StatusOK || len(depTarget.Rows) != 1 || depTarget.Rows[0][0] != wantSummary {
		t.Fatalf("dependency target_title = %d %+v, want %q", code, depTarget, wantSummary)
	}

	// 3. Fail the first run and retry it -> retried run must preserve task_summary.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'failed', error = 'transient error' WHERE id = $1`, startedRunID); err != nil {
		t.Fatal(err)
	}
	rec = call(t, h, http.MethodPost, "/api/workflow-runs/"+startedRunID+"/retry", `{}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry run = %d %s", rec.Code, rec.Body)
	}
	var retryResp struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &retryResp); err != nil || retryResp.ID == "" {
		t.Fatalf("retry response = %s (%v)", rec.Body.String(), err)
	}
	code, retryRes := sqlPost(t, h, q("SELECT task_summary FROM workflow_runs WHERE id = '"+retryResp.ID+"'"))
	if code != http.StatusOK || len(retryRes.Rows) != 1 || retryRes.Rows[0][0] != wantSummary {
		t.Fatalf("retried run task_summary = %d %+v, want %q", code, retryRes, wantSummary)
	}
}

func TestRunCreationAcceptsOptionalSummary(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	def := workflow.Starting
	def.APITrigger = true
	wfID := createWorkflow(t, h, def)

	// Browser POST /api/workflow-runs with invalid summary -> 400.
	badBody, _ := json.Marshal(map[string]any{
		"workflowId": wfID,
		"input":      "Run with bad summary",
		"summary":    "line 1\nline 2",
	})
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(badBody), sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("browser POST invalid summary = %d %s, want 400", rec.Code, rec.Body)
	}

	// Browser POST /api/workflow-runs with valid summary -> persisted immediately.
	const browserSummary = "Audit billing webhook retries and add idempotency tests"
	okBody, _ := json.Marshal(map[string]any{
		"workflowId": wfID,
		"input":      "Raw task prompt that starts with boilerplate...",
		"summary":    browserSummary,
	})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(okBody), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("browser POST with summary = %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	code, res := sqlPost(t, h, q("SELECT task_summary FROM workflow_runs WHERE id = '"+created.ID+"'"))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != browserSummary {
		t.Fatalf("browser run task_summary = %d %+v, want %q", code, res, browserSummary)
	}

	// External API POST /api/workflow-api/runs with optional summary.
	bearer := func(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }
	keyRec := call(t, h, http.MethodPost, "/api/workflows/"+wfID+"/api-keys", `{"name":"summary-test"}`, sameOriginFetch)
	if keyRec.Code != http.StatusCreated {
		t.Fatalf("create api key = %d %s", keyRec.Code, keyRec.Body)
	}
	var apiKey struct{ Key string }
	_ = json.Unmarshal(keyRec.Body.Bytes(), &apiKey)

	const apiSummary = "Generate weekly invoice digest for finance review"
	apiBody, _ := json.Marshal(map[string]any{
		"input":          "Raw API trigger input payload",
		"summary":        apiSummary,
		"idempotencyKey": "sum-idem-1",
	})
	apiRec := call(t, anon(h), http.MethodPost, "/api/workflow-api/runs", string(apiBody), bearer(apiKey.Key))
	if apiRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-api/runs = %d %s", apiRec.Code, apiRec.Body)
	}
	var apiResp struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		TaskSummary string `json:"taskSummary"`
	}
	if err := json.Unmarshal(apiRec.Body.Bytes(), &apiResp); err != nil {
		t.Fatal(err)
	}
	if apiResp.TaskSummary != apiSummary || apiResp.Title != apiSummary {
		t.Fatalf("API run response = %+v, want summary %q", apiResp, apiSummary)
	}

	// Same idempotency key with different summary -> 409 Conflict.
	conflictBody, _ := json.Marshal(map[string]any{
		"input":          "Raw API trigger input payload",
		"summary":        "Different summary for same idempotency key",
		"idempotencyKey": "sum-idem-1",
	})
	if conflictRec := call(t, anon(h), http.MethodPost, "/api/workflow-api/runs", string(conflictBody), bearer(apiKey.Key)); conflictRec.Code != http.StatusConflict {
		t.Fatalf("conflicting summary idempotency = %d %s, want 409", conflictRec.Code, conflictRec.Body)
	}
}

func TestOrchestratorPreservesExplicitSummaryAndSummarizesWhenMissing(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	wfID := createWorkflow(t, h, def)

	// 1. Run started WITH an explicit summary: orchestrator prompt omits summarize command,
	// and a late summarize move does not overwrite the caller-supplied summary.
	const explicitSummary = "Propagate proposal summaries onto workflow runs and wrap DAG map cards"
	withSummaryBody, _ := json.Marshal(map[string]any{
		"workflowId": wfID,
		"input":      "Long raw prompt text for run with explicit summary",
		"summary":    explicitSummary,
	})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(withSummaryBody), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-runs (with summary) = %d %s", rec.Code, rec.Body)
	}
	var withRun struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &withRun)

	code, promptRes := sqlPost(t, h, q("SELECT args->'agent'->>'prompt' FROM commands WHERE args->'agent'->'labels'->>'intelligence.run' = '"+withRun.ID+"' ORDER BY created_at DESC LIMIT 1"))
	if code != http.StatusOK || len(promptRes.Rows) != 1 || promptRes.Rows[0][0] == nil {
		t.Fatalf("orchestrator prompt lookup (with summary) = %d %+v", code, promptRes)
	}
	prompt := promptRes.Rows[0][0].(string)
	if strings.Contains(prompt, "intelligence workflow summarize") {
		t.Fatalf("orchestrator prompt should omit summarize command when summary was supplied")
	}
	if !strings.Contains(prompt, "In summaries, run titles and email subjects, keep people's names as Zach said or wrote them") {
		t.Fatalf("orchestrator prompt must still carry the names rule when summary was supplied")
	}
	code, sumRes := sqlPost(t, h, q("SELECT task_summary FROM workflow_runs WHERE id = '"+withRun.ID+"'"))
	if code != http.StatusOK || len(sumRes.Rows) != 1 || sumRes.Rows[0][0] != explicitSummary {
		t.Fatalf("explicit task_summary = %d %+v, want %q", code, sumRes, explicitSummary)
	}

	// 2. Run started WITHOUT an explicit summary: orchestrator prompt includes summarize command,
	// and calling summarize saves the summary.
	withoutSummaryBody, _ := json.Marshal(map[string]any{
		"workflowId": wfID,
		"input":      "Long raw prompt text for run without explicit summary",
	})
	rec = call(t, h, http.MethodPost, "/api/workflow-runs", string(withoutSummaryBody), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-runs (without summary) = %d %s", rec.Code, rec.Body)
	}
	var withoutRun struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &withoutRun)

	code, promptRes2 := sqlPost(t, h, q("SELECT args->'agent'->>'prompt' FROM commands WHERE args->'agent'->'labels'->>'intelligence.run' = '"+withoutRun.ID+"' ORDER BY created_at DESC LIMIT 1"))
	if code != http.StatusOK || len(promptRes2.Rows) != 1 || promptRes2.Rows[0][0] == nil {
		t.Fatalf("orchestrator prompt lookup (without summary) = %d %+v", code, promptRes2)
	}
	if prompt := promptRes2.Rows[0][0].(string); !strings.Contains(prompt, "intelligence workflow summarize --run "+withoutRun.ID+" --summary") {
		t.Fatalf("orchestrator prompt missing summarize command for run without summary")
	}

	const agentSummary = "Crisp orchestrator summary for unsummarized run"
	if code, msg := move(t, h, key, withoutRun.ID, map[string]string{"move": "summarize", "summary": agentSummary}); code != http.StatusOK {
		t.Fatalf("summarize on unsummarized run = %d %s", code, msg)
	}
	code, sumRes2 := sqlPost(t, h, q("SELECT task_summary FROM workflow_runs WHERE id = '"+withoutRun.ID+"'"))
	if code != http.StatusOK || len(sumRes2.Rows) != 1 || sumRes2.Rows[0][0] != agentSummary {
		t.Fatalf("unsummarized run task_summary = %d %+v, want %q", code, sumRes2, agentSummary)
	}
}

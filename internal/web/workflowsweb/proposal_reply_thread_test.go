package workflowsweb

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// A run started from a proposal that another run filed after answering in an email thread knows
// that thread, and its last step is told to reply there: what is now live and what is left to do.
// Before this, a Factory Task proposed by a voice memo run landed and sent nothing.
func TestProposedRunRepliesInItsProposersEmailThread(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ctx := context.Background()
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	bearer := map[string]string{"Authorization": "Bearer " + key}

	def := workflow.Starting
	def.Trigger = workflow.TriggerManual
	def.Host = "host-1"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "do", Kind: workflow.KindStep, Title: "Do the work", Instructions: "work"},
		{ID: "land", Kind: workflow.KindStep, Title: "Land it", Instructions: "land"},
	}
	wfID := createWorkflow(t, h, def)

	answer := func(run, msg, thread string, checked bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"channel": "email", "messageId": msg, "threadId": thread, "checked": checked})
		if rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/answers", string(body), bearer); rec.Code/100 != 2 {
			t.Fatalf("record answer = %d %s", rec.Code, rec.Body)
		}
	}
	propose := func(proposer string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"operation": "run", "workflowId": wfID, "input": "Make taps open the right app",
			"summary": "Make taps open the right app", "runId": proposer})
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(body), bearer)
		if rec.Code != http.StatusCreated {
			t.Fatalf("propose = %d %s", rec.Code, rec.Body)
		}
		var out struct{ ID string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+out.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("approve = %d %s", rec.Code, rec.Body)
		}
		var run string
		if err := d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, out.ID).Scan(&run); err != nil {
			t.Fatal(err)
		}
		return run
	}
	startPrompt := func(run string) string {
		t.Helper()
		var args string
		if err := d.Owner.QueryRow(ctx, `SELECT args::text FROM commands WHERE kind = 'create_workspace' AND args::text LIKE '%' || $1 || '%'`, run).Scan(&args); err != nil {
			t.Fatalf("orchestrator start command for %s: %v", run, err)
		}
		return args
	}
	toLastStep := func(run string) string {
		t.Helper()
		if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-'||left(id::text, 8), workspace_id = 'ws-'||left(id::text, 8) WHERE id = $1`, run); err != nil {
			t.Fatal(err)
		}
		code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "built"})
		if code != http.StatusOK {
			t.Fatalf("next = %d %s", code, msg)
		}
		return msg
	}

	// The memo run that filed the proposal answered Zach in thread T-memo (an unchecked send first,
	// then the checked one: the checked one is the thread to use).
	memo := startRun(t, h, wfID, "Voice memo: make taps open the right app")
	answer(memo, "m-draft", "T-early", false)
	answer(memo, "m-sent", "T-memo", true)

	run := propose(memo)
	code, res := sqlPost(t, h, q("SELECT origin_run_id::text, channel, thread_id, message_id FROM workflow_run_reply_threads WHERE run_id = '"+run+"'"))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != memo || res.Rows[0][1] != "email" || res.Rows[0][2] != "T-memo" || res.Rows[0][3] != "m-sent" {
		t.Fatalf("workflow_run_reply_threads = %d %+v", code, res)
	}
	if p := startPrompt(run); !strings.Contains(p, "T-memo") || !strings.Contains(p, memo) || !strings.Contains(p, "what is now live") {
		t.Errorf("orchestrator prompt does not carry the proposer's thread:\n%s", p)
	}
	last := toLastStep(run)
	for _, want := range []string{"T-memo", "what is now live", "still has to do", "--thread-id T-memo", "--checked"} {
		if !strings.Contains(last, want) {
			t.Errorf("last step message missing %q:\n%s", want, last)
		}
	}

	// A retry of the proposed run keeps the thread, in its first prompt too: that prompt is written
	// while the retry starts, before the retry finishes.
	failed := propose(memo)
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'failed', error = 'transient', finished_at = now() WHERE id = $1`, failed); err != nil {
		t.Fatal(err)
	}
	rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+failed+"/retry", `{}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body)
	}
	var retried struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &retried)
	code, res = sqlPost(t, h, q("SELECT thread_id FROM workflow_run_reply_threads WHERE run_id = '"+retried.ID+"'"))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "T-memo" {
		t.Fatalf("retried run's reply thread = %d %+v", code, res)
	}
	if p := startPrompt(retried.ID); !strings.Contains(p, "T-memo") {
		t.Errorf("retried run's first prompt lacks the proposer's thread:\n%s", p)
	}

	// A proposer that had not recorded its answer when Zach approved (he can click Approve seconds
	// after the email arrives) still gives the run its thread once the answer is recorded.
	late := startRun(t, h, wfID, "Email: make taps open the right app")
	lateRun := propose(late)
	if p := startPrompt(lateRun); strings.Contains(p, "what is now live") {
		t.Errorf("prompt has a reply thread before any answer was recorded:\n%s", p)
	}
	answer(late, "l-sent", "T-late", true)
	if last := toLastStep(lateRun); !strings.Contains(last, "T-late") {
		t.Errorf("last step message missing the late-recorded thread:\n%s", last)
	}

	// A proposal with no proposing run (Zach's own, an MCP client's) changes nothing.
	plain := propose("")
	if p := startPrompt(plain); strings.Contains(p, "what is now live") {
		t.Errorf("run with no proposer got a reply-thread section:\n%s", p)
	}
	if last := toLastStep(plain); strings.Contains(last, "what is now live") {
		t.Errorf("run with no proposer got a reply-thread rule:\n%s", last)
	}
	code, res = sqlPost(t, h, q("SELECT count(*)::int FROM workflow_run_reply_threads WHERE run_id = '"+plain+"'"))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != float64(0) {
		t.Fatalf("reply thread for a run with no proposer = %d %+v", code, res)
	}
}

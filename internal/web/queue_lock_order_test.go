package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// queuedOnAwayHost is a server with a run queued on host-1, which is away, so that each queue pass
// writes the run's row twice in one transaction: its new memory estimate, then why it waits.
// Postgres checks a row's foreign keys again when the transaction that wrote it updates it, so the
// pass locks what the run refers to FOR KEY SHARE while it holds the host's queue lock.
func queuedOnAwayHost(t *testing.T) (h *testServer, d dbtest.DB, wf, run string) {
	t.Helper()
	d = dbtest.New(t)
	h = newServer(t, d, d.Owner, "v")
	sendReport(t, h, wfReport())
	wf = agentTokenSignoffWorkflow(t, h, "/w/app")
	ownerExec(t, d, `UPDATE hosts SET intermittent = true, stream_id = NULL, last_seen = now() - interval '1 hour' WHERE name = 'host-1'`)
	code, run := startRunOn(t, h, wf, "Fix the docs", "host-1")
	if code != http.StatusCreated {
		t.Fatalf("POST = %d %s", code, run)
	}
	ownerExec(t, d, `UPDATE workflow_runs SET estimated_memory_bytes = 1, queue_reason = '' WHERE id = $1 AND status = 'queued'`, run)
	return h, d, wf, run
}

// An agent token's action holds the token's row while it waits for the host's queue lock. A queue
// pass that holds that lock and writes a run the token started must not wait for the token.
func TestAgentTokenActionAndQueuePassDoNotDeadlock(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"input", "launch"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			h, d, wf, run := queuedOnAwayHost(t)
			id, token := issueAgentToken(t, h, keyOf(t, h, "host-1"), `{"scope":"workflow","scopeValue":"`+wf+`","actions":["input","launch"],"ttl":"1h"}`)
			ownerExec(t, d, `UPDATE workflow_runs SET agent_token_id = $2 WHERE id = $1`, run, id)
			path, body, want := "/api/agent-token/runs/"+run+"/input", `{"text":"Also fix the index."}`, http.StatusOK
			if action == "launch" {
				path, body, want = "/api/agent-token/workflows/"+wf+"/runs", `{"input":"Fix the tests"}`, http.StatusCreated
			}

			release := holdRun(t, d.Owner, run, "UPDATE")
			passed := make(chan error, 1)
			go func() { passed <- h.srv.wf.StartQueued(t.Context()) }()
			waitForLockWaiters(t, d.Owner, 1) // the pass has the queue lock and waits for the run
			acted := make(chan *httptest.ResponseRecorder, 1)
			go func() { acted <- call(t, h, http.MethodPost, path, body, launchJSON(token, "k1")) }()
			waitForLockWaiters(t, d.Owner, 2) // the action has the token and waits for the queue lock
			release()

			if err := <-passed; err != nil {
				t.Errorf("queue pass: %v", err)
			}
			if rec := <-acted; rec.Code != want {
				t.Errorf("%s = %d %s, want %d", action, rec.Code, rec.Body, want)
			}
			var reason string
			if err := d.Owner.QueryRow(t.Context(), `SELECT queue_reason FROM workflow_runs WHERE id = $1`, run).Scan(&reason); err != nil || reason == "" {
				t.Errorf("queue_reason = %q (%v): the pass did not write the run", reason, err)
			}
		})
	}
}

// Saving a workflow holds its row while it waits for the queue locks of the runs it may retry. An
// agent token's action that holds the queue lock and records its use, which names the workflow,
// must not wait for the save.
func TestAgentTokenActionAndWorkflowSaveDoNotDeadlock(t *testing.T) {
	t.Parallel()
	h, d, wf, run := queuedOnAwayHost(t)
	_, token := issueAgentToken(t, h, keyOf(t, h, "host-1"), `{"scope":"all","actions":["input"],"ttl":"1h"}`)
	body := changedWorkflowBody(t, d, wf)

	release := holdRun(t, d.Owner, run, "UPDATE")
	acted := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		acted <- call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/input", `{"text":"Also fix the index."}`, tokenJSON(token))
	}()
	waitForLockWaiters(t, d.Owner, 1) // the action has the queue lock and waits for the run
	saved := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		saved <- call(t, h, http.MethodPut, "/api/workflows/"+wf, body, sameOriginFetch)
	}()
	waitForLockWaiters(t, d.Owner, 2) // the save has the workflow and waits for the queue lock
	release()

	if rec := <-acted; rec.Code != http.StatusOK {
		t.Errorf("input = %d %s", rec.Code, rec.Body)
	}
	if rec := <-saved; rec.Code != http.StatusOK {
		t.Errorf("save = %d %s", rec.Code, rec.Body)
	}
}

// A follow-up to a run too old to continue first takes the earlier run's host queue lock to look at
// it, then starts afresh, which takes the workflow. A save has the workflow and waits for that queue
// lock, so the follow-up must have given it up by then.
func TestFollowUpAndWorkflowSaveDoNotDeadlock(t *testing.T) {
	t.Parallel()
	h, d, wf, run := queuedOnAwayHost(t)
	ownerExec(t, d, `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() - interval '2 days' WHERE id = $1`, run)
	body := changedWorkflowBody(t, d, wf)

	release := holdRun(t, d.Owner, run, "UPDATE")
	followed := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		followed <- call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/follow-up", `{"text":"And the index?"}`, sameOriginFetch)
	}()
	waitForLockWaiters(t, d.Owner, 1) // the follow-up has the queue lock and waits for the earlier run
	saved := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		saved <- call(t, h, http.MethodPut, "/api/workflows/"+wf, body, sameOriginFetch)
	}()
	waitForLockWaiters(t, d.Owner, 2) // the save has the workflow and waits for the queue lock
	release()

	if rec := <-followed; rec.Code != http.StatusCreated {
		t.Errorf("follow-up = %d %s", rec.Code, rec.Body)
	}
	if rec := <-saved; rec.Code != http.StatusOK {
		t.Errorf("save = %d %s", rec.Code, rec.Body)
	}
}

// ContinueEmailTx keeps no queue lock when it declines, whoever's transaction it is in: the email
// path goes on to start a run in the same one.
func TestDecliningToContinueARunKeepsNoQueueLock(t *testing.T) {
	t.Parallel()
	h, d, _, run := queuedOnAwayHost(t)
	ownerExec(t, d, `UPDATE workflow_runs SET status = 'succeeded', finished_at = now() - interval '2 days' WHERE id = $1`, run)
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if _, ok, err := h.srv.wf.ContinueEmailTx(t.Context(), tx, h.acct.ID, run, "And the index?", time.Time{}); err != nil || ok {
		t.Fatalf("continued = %v, %v; want it declined", ok, err)
	}
	var held int
	if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid()`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	if held != 0 {
		t.Errorf("%d advisory locks still held after declining", held)
	}
}

// changedWorkflowBody is a save of workflow wf with its first step changed.
func changedWorkflowBody(t *testing.T, d dbtest.DB, wf string) string {
	t.Helper()
	var def workflow.Definition
	var raw []byte
	if err := d.Owner.QueryRow(t.Context(), `SELECT definition FROM workflow_versions WHERE workflow_id = $1`, wf).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &def); err != nil {
		t.Fatal(err)
	}
	def.Steps[0].Instructions = "Build {{input}} again."
	return wfBody(t, "Task from Intelligence", def)
}

// A run started while its workflow is being saved waits for the save, then runs the saved version,
// however it is started.
func TestRunStartedDuringAWorkflowSaveRunsTheNewVersion(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"browser", "API key", "retry"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			h, d, wf, run := queuedOnAwayHost(t)
			ownerExec(t, d, `UPDATE workflow_versions SET definition = definition || '{"apiTrigger": true}' WHERE workflow_id = $1`, wf)
			var start func() *httptest.ResponseRecorder
			switch how {
			case "browser":
				start = func() *httptest.ResponseRecorder {
					return call(t, h, http.MethodPost, "/api/workflow-runs", `{"workflowId":"`+wf+`","input":"Fix the tests"}`, sameOriginFetch)
				}
			case "API key":
				_, key := issueAPIKey(t, h, wf, "ci")
				start = func() *httptest.ResponseRecorder {
					return callAPI(t, h, http.MethodPost, "/api/workflow-api/runs", key, `{"input":"Fix the tests"}`)
				}
			case "retry":
				ownerExec(t, d, `UPDATE workflow_runs SET status = 'failed', finished_at = now() WHERE id = $1`, run)
				start = func() *httptest.ResponseRecorder {
					return call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/retry", `{}`, sameOriginFetch)
				}
			}

			save, err := d.Owner.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = save.Rollback(context.WithoutCancel(t.Context())) }()
			for _, sql := range []string{
				`UPDATE workflows SET version = 2 WHERE id = $1`,
				`INSERT INTO workflow_versions (workflow_id, version, account_id, definition, created_at)
					SELECT workflow_id, 2, account_id, definition, now() FROM workflow_versions WHERE workflow_id = $1`,
			} {
				if _, err := save.Exec(t.Context(), sql, wf); err != nil {
					t.Fatal(err)
				}
			}
			started := make(chan *httptest.ResponseRecorder, 1)
			go func() { started <- start() }()
			waitForLockWaiters(t, d.Owner, 1)
			if err := save.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if rec := <-started; rec.Code != http.StatusCreated {
				t.Fatalf("start = %d %s", rec.Code, rec.Body)
			}
			var version int
			if err := d.Owner.QueryRow(t.Context(), `SELECT version FROM workflow_runs WHERE id <> $1`, run).Scan(&version); err != nil || version != 2 {
				t.Errorf("the run is on version %d (%v), want 2", version, err)
			}
		})
	}
}

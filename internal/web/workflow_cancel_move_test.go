package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func startCancelTestRun(t *testing.T, h http.Handler, b *rawHost) string {
	t.Helper()
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, d), "Investigate example.com issue")
	succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	return run
}

func TestWorkflowCancelAfterHumanReply(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")

	run := startCancelTestRun(t, h, b)
	// Mark answer_expected = true so that a failure would insert a workflow_run_failure_alerts row.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET answer_expected = true WHERE id = $1`, run); err != nil {
		t.Fatalf("set answer_expected: %v", err)
	}

	// Run waits on an ask.
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Should we proceed?"}); code != http.StatusOK {
		t.Fatalf("ask: %d %s", code, msg)
	}
	// Complete park_agents command queued by ask.
	park := b.command()
	if park.Kind != hostclient.ParkAgentsKind {
		t.Fatalf("expected park_agents after ask, got %s", park.Kind)
	}
	succeed(t, b, park, `{}`)

	// Human replies asking to cancel.
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"let's cancel this"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply: %d %s", rec.Code, rec.Body)
	}
	if c := b.command(); c.Kind != hostclient.SendMessageKind {
		t.Fatalf("expected send_message after reply, got %s", c.Kind)
	} else if !strings.Contains(string(c.Args), "fail or cancel") {
		t.Errorf("reply prompt does not offer cancel: %s", c.Args)
	}

	// Orchestrator calls cancel with a reason.
	reason := "Human replied asking to cancel this run"
	code, msg := move(t, h, key, run, map[string]string{"move": "cancel", "why": reason})
	if code != http.StatusOK {
		t.Fatalf("cancel after human reply = %d %s, want 200", code, msg)
	}
	if !strings.Contains(msg, "canceled") {
		t.Errorf("cancel message = %q, want mention of canceled", msg)
	}

	// Assert run status, error, finished_at, and archive_command (V1 UI cancel leaves archive_command NULL).
	code, res := sqlPost(t, h, q(`SELECT status, error, finished_at IS NOT NULL, archive_command IS NULL FROM workflow_runs WHERE id = '`+run+`'`))
	if code != http.StatusOK || len(res.Rows) != 1 {
		t.Fatalf("query workflow_runs: %d %v", code, res)
	}
	row := res.Rows[0]
	if row[0] != "canceled" {
		t.Errorf("status = %v, want canceled", row[0])
	}
	if gotErr, _ := row[1].(string); !strings.Contains(gotErr, reason) {
		t.Errorf("error = %q, want to contain %q", gotErr, reason)
	}
	if row[2] != true {
		t.Errorf("finished_at is null")
	}
	if row[3] != true {
		t.Errorf("archive_command should be NULL for V1 cancel (like UI cancel), got %v", row[3])
	}

	// No archive_workspace command queued (matches V1 UI cancel).
	code, archRes := sqlPost(t, h, q(`SELECT count(*) FROM commands WHERE kind = 'archive_workspace'`))
	if code != http.StatusOK || len(archRes.Rows) != 1 || archRes.Rows[0][0] != float64(0) {
		t.Errorf("archive_workspace count = %v, want 0", archRes.Rows)
	}

	// No failure alert row created.
	code, alertRes := sqlPost(t, h, q(`SELECT count(*) FROM workflow_run_failure_alerts WHERE run_id = '`+run+`'`))
	if code != http.StatusOK || len(alertRes.Rows) != 1 || alertRes.Rows[0][0] != float64(0) {
		t.Errorf("workflow_run_failure_alerts count = %v, want 0", alertRes.Rows)
	}

	// Event of kind 'cancel' recorded with the reason.
	code, evRes := sqlPost(t, h, q(`SELECT text FROM workflow_run_events WHERE run_id = '`+run+`' AND kind = 'cancel' ORDER BY id DESC`))
	if code != http.StatusOK || len(evRes.Rows) != 1 || evRes.Rows[0][0] != reason {
		t.Errorf("cancel events = %v, want single event with %q", evRes.Rows, reason)
	}

	// Already-terminal run refuses another cancel.
	if code, _ := move(t, h, key, run, map[string]string{"move": "cancel", "why": "again"}); code != http.StatusConflict {
		t.Errorf("cancel on already-canceled run = %d, want 409", code)
	}
}

func TestWorkflowCancelV2ArchivesLikeUICancel(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Cancel V2", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	run, _ := g.startedRun(wf, "Cancelable task")

	// Ask and reply.
	g.move(run, `{"move":"ask","note":"Continue?"}`)
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"let's cancel this"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply: %d %s", rec.Code, rec.Body)
	}
	g.deliver()

	reason := "Human asked to cancel in reply"
	if msg := g.move(run, `{"move":"cancel","why":"`+reason+`"}`); !strings.Contains(msg, "container") {
		t.Fatalf("V2 cancel message = %q, want mention of container", msg)
	}
	if status, _, _ := g.run(run); status != workflow.Canceled {
		t.Fatalf("status = %s, want canceled", status)
	}
	if roots, gw := g.liveCredentials(run); roots != 0 || gw != 0 {
		t.Fatalf("live credentials after cancel: roots=%d gw=%d", roots, gw)
	}
	if n := countCommands(t, g.h, hostclient.StopRunAgentsKind); n != 0 {
		t.Errorf("%v agent stops for a container run: its agents go with its container", n)
	}
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_remove" {
		t.Fatalf("after V2 cancel host ran %v, want run_container_remove", kinds)
	}
	var result json.RawMessage
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT c.result FROM workflow_runs r JOIN commands c ON c.id = r.archive_command
		WHERE r.id = $1 AND c.kind = 'run_container_remove' AND c.status = 'succeeded'`, run).Scan(&result); err != nil {
		t.Fatalf("V2 cancel did not archive container like UI cancel: %v", err)
	}
}

func TestWorkflowCancelRefusedWithoutRecentHumanReplyOrInput(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")

	assertRefused := func(t *testing.T, run, wantStatus string) {
		t.Helper()
		code, msg := move(t, h, key, run, map[string]string{"move": "cancel", "why": "decided to stop"})
		if code != http.StatusConflict {
			t.Fatalf("cancel = %d %q, want 409", code, msg)
		}
		if !strings.Contains(msg, "fail") || !strings.Contains(msg, "ask") {
			t.Errorf("refusal %q should mention both fail and ask", msg)
		}
		if r := readRun(t, h, run); r["status"] != wantStatus || r["error"] != "" {
			t.Errorf("run changed after refused cancel: %v, want status=%s error=''", r, wantStatus)
		}
		code, evRes := sqlPost(t, h, q(`SELECT count(*) FROM workflow_run_events WHERE run_id = '`+run+`' AND kind = 'cancel'`))
		if code != http.StatusOK || len(evRes.Rows) != 1 || evRes.Rows[0][0] != float64(0) {
			t.Errorf("refused cancel recorded cancel event: %v", evRes.Rows)
		}
	}

	t.Run("no human reply or input at all", func(t *testing.T) {
		run := startCancelTestRun(t, h, b)
		assertRefused(t, run, "running")
	})

	t.Run("waiting on ask without human reply", func(t *testing.T) {
		run := startCancelTestRun(t, h, b)
		if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Need input?"}); code != http.StatusOK {
			t.Fatalf("ask: %d %s", code, msg)
		}
		succeed(t, b, b.command(), `{}`) // park_agents
		assertRefused(t, run, "waiting")
	})

	t.Run("status move after human reply", func(t *testing.T) {
		run := startCancelTestRun(t, h, b)
		if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Keep going?"}); code != http.StatusOK {
			t.Fatalf("ask: %d %s", code, msg)
		}
		succeed(t, b, b.command(), `{}`) // park_agents
		if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"yes keep going"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("reply: %d %s", rec.Code, rec.Body)
		}
		_ = b.command() // send_message
		if code, msg := move(t, h, key, run, map[string]string{"move": "status", "now": "Working on step 1"}); code != http.StatusOK {
			t.Fatalf("status: %d %s", code, msg)
		}
		assertRefused(t, run, "running")
	})

	t.Run("next move after human reply", func(t *testing.T) {
		run := startCancelTestRun(t, h, b)
		if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Proceed?"}); code != http.StatusOK {
			t.Fatalf("ask: %d %s", code, msg)
		}
		succeed(t, b, b.command(), `{}`) // park_agents
		if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"yes"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("reply: %d %s", rec.Code, rec.Body)
		}
		_ = b.command() // send_message
		if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "done step 1"}); code != http.StatusOK {
			t.Fatalf("next: %d %s", code, msg)
		}
		assertRefused(t, run, "running")
	})

	t.Run("host agent input does not count as human", func(t *testing.T) {
		run := startCancelTestRun(t, h, b)
		rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"cancel this"}`, map[string]string{
			"Authorization": "Bearer " + key,
		})
		if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
			t.Fatalf("host input: %d %s", rec.Code, rec.Body)
		}
		_ = b.command() // send_message
		assertRefused(t, run, "running")
	})
}

func TestWorkflowCancelAfterHumanInputAndEdgeCases(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")

	t.Run("human input after status move allows cancel", func(t *testing.T) {
		run := startCancelTestRun(t, h, b)
		if code, msg := move(t, h, key, run, map[string]string{"move": "status", "now": "Checking logs"}); code != http.StatusOK {
			t.Fatalf("status: %d %s", code, msg)
		}
		if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"never mind, cancel this run"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
			t.Fatalf("input: %d %s", rec.Code, rec.Body)
		}
		_ = b.command() // send_message

		// An empty drop reason is rejected and leaves the run unchanged.
		if code, _ := move(t, h, key, run, map[string]string{"move": "cancel", "dropped_because": "   "}); code != http.StatusBadRequest {
			t.Fatalf("blank drop reason = %d, want 400", code)
		}
		if r := readRun(t, h, run); r["status"] != "running" {
			t.Fatalf("run changed on blank drop reason: %v", r)
		}

		reason := "Human sent input asking to cancel"
		if code, msg := move(t, h, key, run, map[string]string{"move": "cancel", "why": reason}); code != http.StatusOK {
			t.Fatalf("cancel after human input = %d %s, want 200", code, msg)
		}
		takeStop(t, b)
		if r := readRun(t, h, run); r["status"] != "canceled" || r["error"] != reason {
			t.Fatalf("run = %v, want status=canceled error=%q", r, reason)
		}
	})

	t.Run("terminal runs refuse cancel", func(t *testing.T) {
		// Failed run refuses cancel.
		failedRun := startCancelTestRun(t, h, b)
		if code, msg := move(t, h, key, failedRun, map[string]string{"move": "fail", "why": "broken"}); code != http.StatusOK {
			t.Fatalf("fail: %d %s", code, msg)
		}
		takeStop(t, b)
		if code, _ := move(t, h, key, failedRun, map[string]string{"move": "cancel", "why": "stop"}); code != http.StatusConflict {
			t.Errorf("cancel on failed run = %d, want 409", code)
		}

		// Succeeded run refuses cancel.
		doneRun := startCancelTestRun(t, h, b)
		if code, msg := move(t, h, key, doneRun, map[string]string{"move": "done", "summary": "all done"}); code != http.StatusOK {
			t.Fatalf("done: %d %s", code, msg)
		}
		_ = b.command() // archive_workspace
		if code, _ := move(t, h, key, doneRun, map[string]string{"move": "cancel", "why": "stop"}); code != http.StatusConflict {
			t.Errorf("cancel on succeeded run = %d, want 409", code)
		}
	})
}

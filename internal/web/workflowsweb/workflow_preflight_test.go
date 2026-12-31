package workflowsweb

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A run enters its first gate only when the worktree's preflight passed: a failing one is refused
// with its output, so the mechanical problems go back before any model review starts.
func TestAFailingPreflightKeepsARunOutOfItsFirstGate(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	wf := createWorkflow(t, h, workflow.Starting)
	run := startRun(t, h, wf, "Add a widget")
	succeed(t, b, b.Command(), `{"agentId":"finder-1"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("project: %d %s", code, msg)
	}
	succeed(t, b, commandsByKind(t, b, 2)[hostclient.CreateWorkspaceKind], `{"workspaceId":"w-run","agentId":"orch-1"}`)

	preflightMove := func(passed bool, output string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(workflow.Move{Move: "next", Summary: "built it", Preflight: &workflow.Preflight{Passed: passed, Output: output}})
		rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", string(body), map[string]string{"Authorization": "Bearer " + key})
		var out struct {
			Message string `json:"message"`
		}
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Message
	}
	report := "FAIL migrations: 1 problem\n  internal/db/migrations/20261119T0900_gadgets.sql: orders before 20261120T1000_widgets.sql\n    fix: git mv ..."
	code, msg := preflightMove(false, report)
	if code != http.StatusConflict || !strings.Contains(msg, "Preflight failed") || !strings.Contains(msg, "Meets the request") ||
		!strings.Contains(msg, "20261119T0900_gadgets.sql") {
		t.Fatalf("failing preflight: %d %s", code, msg)
	}
	if r := readRun(t, h, run); r["step"] != float64(0) {
		t.Fatalf("run moved to step %v on a failing preflight", r["step"])
	}
	code, msg = preflightMove(true, "ok   private")
	if code != http.StatusOK || !strings.Contains(msg, "Preflight passed") || !strings.Contains(msg, "Step 2 of 7: Meets the request") {
		t.Fatalf("passing preflight: %d %s", code, msg)
	}
	// only the first gate waits on it: later moves carry it, but it decides nothing there
	code, msg = preflightMove(false, report)
	if code != http.StatusOK || strings.Contains(msg, "Preflight") {
		t.Fatalf("a later gate: %d %s", code, msg)
	}
	if r := readRun(t, h, run); r["step"] != float64(2) {
		t.Fatalf("at step %v, want 2", r["step"])
	}
}

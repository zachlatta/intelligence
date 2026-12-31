package workflowsweb

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestWorkflowDependenciesWebAPIPagesAndSQL(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	rec := &noticeRecorder{}
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.HostAlerts = rec
		c.PDWAccount = "someone"
	})

	_ = sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerTask
	def.Project.Mode = workflow.ProjectFixed
	def.Project.Directory = "/w/app"
	def.Steps = []workflow.Step{{ID: "do", Kind: workflow.KindStep, Title: "Do work", Instructions: "Work."}}
	wfID := createWorkflow(t, h, def)

	// Propose run A and dependent run B via host key API.
	propABody, _ := json.Marshal(map[string]any{
		"operation":  "run",
		"workflowId": wfID,
		"input":      "Set up repo",
		"summary":    "Setup repo A",
	})
	w := call(t, anon(h), "POST", "/api/workflow-proposals", string(propABody), map[string]string{"Authorization": "Bearer " + key})
	if w.Code != http.StatusCreated {
		t.Fatalf("propose A: %d %s", w.Code, w.Body.String())
	}
	var propA struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &propA)

	propBBody, _ := json.Marshal(map[string]any{
		"operation":           "run",
		"workflowId":          wfID,
		"input":               "Run tests after setup",
		"summary":             "Dependent run B",
		"dependsOn":           []string{propA.ID},
		"dependencyCondition": "on_success",
	})
	w = call(t, anon(h), "POST", "/api/workflow-proposals", string(propBBody), map[string]string{"Authorization": "Bearer " + key})
	if w.Code != http.StatusCreated {
		t.Fatalf("propose B: %d %s", w.Code, w.Body.String())
	}
	var propB struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &propB)

	// Proposal review page and proposals list show the dependency graph.
	w = get(t, h, "/workflow-proposals/"+propB.ID, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Dependency graph") || !strings.Contains(w.Body.String(), "Setup repo A") {
		t.Fatalf("proposal B page missing dependency graph: %d\n%s", w.Code, w.Body.String())
	}
	w = get(t, h, "/workflow-proposals", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Waits on:") || !strings.Contains(w.Body.String(), "Blocks:") {
		t.Fatalf("proposals list missing dependency links: %d", w.Code)
	}

	// Approve both proposals via browser session.
	if w := call(t, h, "POST", "/api/workflow-proposals/"+propA.ID+"/approve", "{}", nil); w.Code != http.StatusOK {
		t.Fatalf("approve A: %d %s", w.Code, w.Body.String())
	}
	if w := call(t, h, "POST", "/api/workflow-proposals/"+propB.ID+"/approve", "{}", nil); w.Code != http.StatusOK {
		t.Fatalf("approve B: %d %s", w.Code, w.Body.String())
	}

	var runA, runB string
	_ = d.Owner.QueryRow(t.Context(), "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propA.ID).Scan(&runA)
	_ = d.Owner.QueryRow(t.Context(), "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propB.ID).Scan(&runB)

	// Verify run B page renders waiting_dependency banner and dependency graph.
	w = get(t, h, "/workflow-runs/"+runB, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "waiting-dependency-note") || !strings.Contains(w.Body.String(), runA) {
		t.Fatalf("run B page missing waiting_dependency UI: %d", w.Code)
	}

	// POST /api/workflow-runs/{runA}/dependencies: run A has already started, so it refuses (409)
	// rather than record an edge (here also a cycle) that could not hold A back.
	cycBody, _ := json.Marshal(map[string]any{"dependsOn": []string{runB}})
	if w := call(t, h, "POST", "/api/workflow-runs/"+runA+"/dependencies", string(cycBody), nil); w.Code != http.StatusConflict {
		t.Fatalf("expected 409 adding a dependency to started run A, got %d %s", w.Code, w.Body.String())
	}

	// Query read-only SQL view workflow_run_dependency_status via /api/sql.
	code, res := sqlPost(t, h, q("SELECT run_id::text, resolved_run_id::text, condition, state FROM workflow_run_dependency_status WHERE run_id = '"+runB+"'"))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][1] != runA || res.Rows[0][3] != "waiting" {
		t.Fatalf("/api/sql workflow_run_dependency_status: %d %+v", code, res)
	}

	// Complete run A's startup command and fail run A -> run B becomes dependency_blocked.
	var cmdID string
	_ = d.Owner.QueryRow(t.Context(), "SELECT pending_command::text FROM workflow_runs WHERE id=$1", runA).Scan(&cmdID)
	resBytes, _ := json.Marshal(hostclient.CommandResult{WorkspaceID: "ws-a", AgentID: "orch-a"})
	_, _ = d.Owner.Exec(t.Context(), "UPDATE commands SET status='succeeded', result=$2, finished_at=now() WHERE id=$1", cmdID, resBytes)
	eng := workflow.NewEngine(d.Owner, nil)
	if err := eng.CommandUpdated(t.Context(), cmdID); err != nil {
		t.Fatalf("CommandUpdated: %v", err)
	}
	failBody, _ := json.Marshal(workflow.Move{Move: "fail", Why: "setup failed"})
	if w := call(t, anon(h), "POST", "/api/workflow-runs/"+runA+"/moves", string(failBody), map[string]string{"Authorization": "Bearer " + key}); w.Code != http.StatusOK {
		t.Fatalf("fail A: %d %s", w.Code, w.Body.String())
	}

	// Run B page now shows blocked banner and Start anyway button.
	w = get(t, h, "/workflow-runs/"+runB, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "dependency-blocked-note") || !strings.Contains(w.Body.String(), `id="start-anyway"`) {
		t.Fatalf("run B page missing blocked UI / Start anyway button: %d", w.Code)
	}

	// Host key cannot call start-anyway (must be browser session).
	if w := call(t, anon(h), "POST", "/api/workflow-runs/"+runB+"/start-anyway", "{}", map[string]string{"Authorization": "Bearer " + key}); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for host key start-anyway, got %d", w.Code)
	}

	// Human browser Start anyway succeeds (204) and starts run B!
	if w := call(t, h, "POST", "/api/workflow-runs/"+runB+"/start-anyway", "{}", nil); w.Code != http.StatusNoContent {
		t.Fatalf("browser start-anyway: %d %s", w.Code, w.Body.String())
	}
	var statusB string
	_ = d.Owner.QueryRow(t.Context(), "SELECT status FROM workflow_runs WHERE id=$1", runB).Scan(&statusB)
	if statusB != workflow.StartingOrchestrator {
		t.Fatalf("runB status after start-anyway = %q, want %q", statusB, workflow.StartingOrchestrator)
	}
}

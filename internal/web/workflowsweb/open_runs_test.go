package workflowsweb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
)

// Only its host's room holds a run that an agent launches, never how many runs its repository has open or
// how few of them land.
func TestAgentsLaunchesStartHoweverManyRunsTheirRepositoryHasOpen(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v")
	sendReport(t, h, wfReport())
	wf := fixedWorkflow(t, h) // it lands on /w/app, on which one run landed lately and eight are at work
	ownerExec(t, d, `WITH made AS (
			INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, repo, project_selected, orchestrator_id, workspace_id, created_at, updated_at, finished_at)
			SELECT account_id, id, version, 'host-1', 'Open work', 'Open work', CASE n WHEN 0 THEN 'succeeded' ELSE 'running' END, '/w/app', true, 'orch-' || n, 'w-' || n, now(), now(), CASE n WHEN 0 THEN now() END
			FROM workflows, generate_series(0, 8) n WHERE id = $1 RETURNING id, account_id, status)
		INSERT INTO workflow_run_events (run_id, account_id, at, kind, text) SELECT id, account_id, now(), 'landed', '' FROM made WHERE status = 'succeeded'`, wf)
	_, token := issueAgentToken(t, h, keyOf(t, h, "host-1"), `{"scope":"workflow","scopeValue":"`+wf+`","actions":["launch"]}`)
	for i := range 3 {
		rec := call(t, anon(h), http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", `{"input":"Add a dark theme"}`, launchJSON(token, fmt.Sprintf("launch-key-%012d", i)))
		var out struct {
			RunID string `json:"runId"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.RunID == "" {
			t.Fatalf("launch = %d %s", rec.Code, rec.Body)
		}
		if got := runField(t, h, out.RunID, "status"); got != "starting" {
			t.Errorf("launch %d: %v (%v), want it started", i, got, runField(t, h, out.RunID, "queue_reason"))
		}
	}
}

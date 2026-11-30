package web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// graphRows runs one /api/sql query and returns its rows keyed by column name.
func graphRows(t *testing.T, h http.Handler, query string) []map[string]any {
	t.Helper()
	code, res := sqlPost(t, h, q(query))
	if code != http.StatusOK {
		t.Fatalf("/api/sql %q: %d %s", query, code, res.Error)
	}
	out := make([]map[string]any, len(res.Rows))
	for i, row := range res.Rows {
		m := map[string]any{}
		for j, c := range res.Columns {
			m[c.Name] = row[j]
		}
		out[i] = m
	}
	return out
}

func graphNodeByID(rows []map[string]any, id string) map[string]any {
	for _, r := range rows {
		if r["id"] == id {
			return r
		}
	}
	return nil
}

func proposeRun(t *testing.T, h http.Handler, key, wfID, summary string, dependsOn ...string) string {
	t.Helper()
	body := map[string]any{"operation": "run", "workflowId": wfID, "input": summary, "summary": summary}
	if len(dependsOn) > 0 {
		body["dependsOn"] = dependsOn
		body["dependencyCondition"] = "on_success"
	}
	raw, _ := json.Marshal(body)
	w := call(t, anon(h), "POST", "/api/workflow-proposals", string(raw), map[string]string{"Authorization": "Bearer " + key})
	if w.Code != http.StatusCreated {
		t.Fatalf("propose %q: %d %s", summary, w.Code, w.Body.String())
	}
	var p struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return p.ID
}

// The workflow graph views read every unfinished run and pending run proposal as nodes, and
// every dependency edge into one of them, through the account's read-only role.
func TestWorkflowGraphViews(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.HostAlerts = &noticeRecorder{} })
	_ = sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")

	def := workflow.Starting
	def.Host = "host-1"
	def.Trigger = workflow.TriggerTask
	def.Project.Mode = workflow.ProjectFixed
	def.Project.Directory = "/w/app"
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build it", Instructions: "Build."},
		{ID: "ship", Kind: workflow.KindStep, Title: "Ship it", Instructions: "Ship."},
	}
	wfID := createWorkflow(t, h, def)

	propA := proposeRun(t, h, key, wfID, "Set up repo A")
	propB := proposeRun(t, h, key, wfID, "Dependent B", propA)
	propD := proposeRun(t, h, key, wfID, "Standalone D")

	if w := call(t, h, "POST", "/api/workflow-proposals/"+propA+"/approve", "{}", nil); w.Code != http.StatusOK {
		t.Fatalf("approve A: %d %s", w.Code, w.Body.String())
	}
	var runA string
	_ = d.Owner.QueryRow(t.Context(), "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propA).Scan(&runA)

	const nodesQ = "SELECT id::text AS id, kind, status, state, title, workflow_name, host, step, step_count, step_title, ask_kind, grimm_sessions FROM workflow_graph_nodes ORDER BY created_at, id"
	const edgesQ = "SELECT from_kind, from_id::text AS from_id, to_kind, to_id::text AS to_id, condition, state, from_status, from_title FROM workflow_graph_edges ORDER BY to_id, from_id"

	nodes := graphRows(t, h, nodesQ)
	if n := graphNodeByID(nodes, runA); n == nil || n["kind"] != "run" || n["workflow_name"] == "" {
		t.Fatalf("run A missing from nodes: %+v", nodes)
	}
	if graphNodeByID(nodes, propA) != nil {
		t.Fatalf("started proposal A should not be a node: %+v", nodes)
	}
	for _, id := range []string{propB, propD} {
		n := graphNodeByID(nodes, id)
		if n == nil || n["kind"] != "proposal" || n["state"] != "proposal" || n["status"] != "pending" || n["host"] != "host-1" {
			t.Fatalf("pending proposal %s node = %+v", id, n)
		}
		if n["step_count"] != float64(2) {
			t.Fatalf("proposal step_count = %v, want 2", n["step_count"])
		}
	}
	edges := graphRows(t, h, edgesQ)
	if len(edges) != 1 {
		t.Fatalf("edges = %+v, want one (A -> B)", edges)
	}
	if e := edges[0]; e["from_kind"] != "run" || e["from_id"] != runA || e["to_kind"] != "proposal" || e["to_id"] != propB ||
		e["condition"] != "on_success" || e["state"] != "waiting" || e["from_title"] != "Set up repo A" {
		t.Fatalf("edge A -> B = %+v", e)
	}

	// B approved waits on A: a run node waiting on its dependency, its edge from run A.
	if w := call(t, h, "POST", "/api/workflow-proposals/"+propB+"/approve", "{}", nil); w.Code != http.StatusOK {
		t.Fatalf("approve B: %d %s", w.Code, w.Body.String())
	}
	var runB string
	_ = d.Owner.QueryRow(t.Context(), "SELECT started_run_id::text FROM workflow_proposals WHERE id=$1", propB).Scan(&runB)
	nodes = graphRows(t, h, nodesQ)
	if n := graphNodeByID(nodes, runB); n == nil || n["state"] != "waiting_dependency" {
		t.Fatalf("run B node = %+v, want waiting_dependency", n)
	}
	if graphNodeByID(nodes, propB) != nil {
		t.Fatalf("started proposal B still a node")
	}
	edges = graphRows(t, h, edgesQ)
	if len(edges) != 1 || edges[0]["to_kind"] != "run" || edges[0]["to_id"] != runB || edges[0]["from_id"] != runA {
		t.Fatalf("edges after approving B = %+v", edges)
	}

	// A fails: it leaves the nodes, B is blocked, and its edge still names A as failed and blocked.
	var cmdID string
	_ = d.Owner.QueryRow(t.Context(), "SELECT pending_command::text FROM workflow_runs WHERE id=$1", runA).Scan(&cmdID)
	resBytes, _ := json.Marshal(hostclient.CommandResult{WorkspaceID: "ws-a", AgentID: "orch-a"})
	_, _ = d.Owner.Exec(t.Context(), "UPDATE commands SET status='succeeded', result=$2, finished_at=now() WHERE id=$1", cmdID, resBytes)
	if err := workflow.NewEngine(d.Owner, nil).CommandUpdated(t.Context(), cmdID); err != nil {
		t.Fatalf("CommandUpdated: %v", err)
	}
	nodes = graphRows(t, h, nodesQ)
	if n := graphNodeByID(nodes, runA); n == nil || n["state"] != "running" || n["step"] != float64(0) || n["step_title"] != "Build it" {
		t.Fatalf("running run A node = %+v", n)
	}
	failBody, _ := json.Marshal(workflow.Move{Move: "fail", Why: "setup failed"})
	if w := call(t, anon(h), "POST", "/api/workflow-runs/"+runA+"/moves", string(failBody), map[string]string{"Authorization": "Bearer " + key}); w.Code != http.StatusOK {
		t.Fatalf("fail A: %d %s", w.Code, w.Body.String())
	}
	nodes = graphRows(t, h, nodesQ)
	if graphNodeByID(nodes, runA) != nil {
		t.Fatalf("failed run A still a node")
	}
	if n := graphNodeByID(nodes, runB); n == nil || n["state"] != "dependency_blocked" {
		t.Fatalf("run B node = %+v, want dependency_blocked", n)
	}
	edges = graphRows(t, h, edgesQ)
	if len(edges) != 1 || edges[0]["state"] != "blocked" || edges[0]["from_status"] != "failed" {
		t.Fatalf("edge after A failed = %+v", edges)
	}

	// Every unfinished status is a node, with its display state; finished runs are not.
	wantState := map[string]string{
		workflow.WaitingDependency:    "waiting_dependency",
		workflow.DependencyBlocked:    "dependency_blocked",
		workflow.FindingProject:       "starting",
		workflow.StartingOrchestrator: "starting",
		workflow.Running:              "running",
		workflow.Queued:               "queued",
		workflow.Stalled:              "stalled",
		workflow.Waiting:              "ask",
	}
	unfinished := append(slices.Clone(liveStatuses), workflow.Waiting)
	for _, st := range unfinished {
		if wantState[st] == "" {
			t.Fatalf("status %q has no expected graph state: add it to the view and this test", st)
		}
	}
	for _, st := range append(unfinished, workflow.Succeeded, workflow.Failed, workflow.Canceled) {
		if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status=$2, step=1 WHERE id=$1", runB, st); err != nil {
			t.Fatalf("set status %s: %v", st, err)
		}
		n := graphNodeByID(graphRows(t, h, nodesQ), runB)
		switch want := wantState[st]; {
		case want == "" && n != nil:
			t.Errorf("finished status %s: run is still a node", st)
		case want != "" && (n == nil || n["state"] != want):
			t.Errorf("status %s: node = %+v, want state %s", st, n, want)
		}
	}

	_, _ = d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status='waiting', step=1 WHERE id=$1", runB)
	// A Grimm session linked to the run is on its node; a released link is not.
	var acct int64
	_ = d.Owner.QueryRow(t.Context(), "SELECT account_id FROM workflow_runs WHERE id=$1", runB).Scan(&acct)
	var sess, other string
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO grimm_sessions (account_id, host, repo, title, branch) VALUES ($1, 'host-1', '/w/app', 'Graph session', 'g1') RETURNING id::text`, acct).Scan(&sess); err != nil {
		t.Fatal(err)
	}
	_ = d.Owner.QueryRow(t.Context(), `INSERT INTO grimm_sessions (account_id, host, repo, title, branch) VALUES ($1, 'host-1', '/w/app', 'Gone', 'g2') RETURNING id::text`, acct).Scan(&other)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_workflow_runs (session_id, account_id, run_id, mode, link_status) VALUES ($1, $2, $3, 'watch', 'active'), ($4, $2, $3, 'watch', 'released')`, sess, acct, runB, other); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_workflow_runs (session_id, account_id, proposal_id, mode) VALUES ($1, $2, $3, 'requested')`, sess, acct, propD); err != nil {
		t.Fatal(err)
	}
	nodes = graphRows(t, h, nodesQ)
	for _, id := range []string{runB, propD} {
		links, _ := json.Marshal(graphNodeByID(nodes, id)["grimm_sessions"])
		if !strings.Contains(string(links), sess) || !strings.Contains(string(links), "Graph session") || strings.Contains(string(links), other) {
			t.Fatalf("node %s (B %s, D %s) grimm_sessions = %s, want only %s; nodes %+v", id, runB, propD, links, sess, nodes)
		}
	}

	// A waiting run on a sign-off step reads as a sign-off (last: changing the version makes proposal D stale).
	_, _ = d.Owner.Exec(t.Context(), `UPDATE workflow_versions SET definition = jsonb_set(definition, '{steps,1,kind}', '"signoff"')
		WHERE (workflow_id, version) = (SELECT workflow_id, version FROM workflow_runs WHERE id=$1)`, runB)
	if n := graphNodeByID(graphRows(t, h, nodesQ), runB); n == nil || n["state"] != "signoff" || n["ask_kind"] != "signoff" || n["step_title"] != "Ship it" {
		t.Fatalf("sign-off node = %+v", n)
	}

	// Another account reads only its own run, none of these nodes or edges.
	headers, _, otherRun := otherAccount(t, h, d)
	headers["Content-Type"] = "application/json"
	w := call(t, anon(h), http.MethodPost, "/api/sql", q("SELECT string_agg(id::text, ',') FROM workflow_graph_nodes"), headers)
	var res sqlResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if w.Code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != otherRun {
		t.Fatalf("other account's nodes: %d %s, want only %s", w.Code, w.Body.String(), otherRun)
	}
	w = call(t, anon(h), http.MethodPost, "/api/sql", q("SELECT count(*) FROM workflow_graph_edges"), headers)
	if !strings.Contains(w.Body.String(), `"rows":[[0]]`) {
		t.Fatalf("other account's edges: %s", w.Body.String())
	}
}

package workflowsweb

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

func twoRepoReport() hostclient.Report {
	rep := wfReport()
	rep.Paseo.Projects = []hostclient.Project{
		{ID: "p-desk", Name: "desk", Kind: "git", Directory: "/w/desk"},
		{ID: "p-intel", Name: "intelligence", Kind: "git", Directory: "/w/intel"},
	}
	return rep
}

func TestExplicitRepoSkipsProjectFinderForProposalsRunsAndRetries(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, twoRepoReport())
	s := openStream(t, h, "host-1")
	wf := createWorkflow(t, h, workflow.Starting) // match-mode workflow on host-1

	// 1. Run proposal with explicit repo /w/intel + brief mentioning /w/desk -> skips finder, starts in /w/intel.
	propBody, _ := json.Marshal(map[string]any{
		"operation":  "run",
		"workflowId": wf,
		"repo":       "/w/intel",
		"summary":    "Fix explicit repo handling",
		"input":      "Brief mentions /w/desk and desk notes, but this belongs in the explicit repo.",
	})
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-proposals", string(propBody), map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1")})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-proposals = %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode proposal: %v", err)
	}

	// SQL view exposes workflow_proposal_status.repo.
	code, res := sqlPost(t, h, q(`SELECT repo FROM workflow_proposal_status WHERE id = '`+created.ID+`'`))
	if code != http.StatusOK || len(res.Rows) != 1 || res.Rows[0][0] != "/w/intel" {
		t.Fatalf("workflow_proposal_status.repo = %d %+v, want /w/intel", code, res)
	}

	// Approve proposal -> run skips project finder and queues create_workspace in /w/intel.
	appRec := call(t, h, http.MethodPost, "/api/workflow-proposals/"+created.ID+"/approve", `{}`, sameOriginFetch)
	if appRec.Code != http.StatusOK {
		t.Fatalf("approve proposal = %d %s", appRec.Code, appRec.Body.String())
	}
	code, runRes := sqlPost(t, h, q(`SELECT r.id::text, r.status, r.repo, r.project_selected, r.project_command IS NULL
		FROM workflow_proposals p JOIN workflow_runs r ON r.id = p.started_run_id WHERE p.id = '`+created.ID+`'`))
	if code != http.StatusOK || len(runRes.Rows) != 1 {
		t.Fatalf("query started run: %d %+v", code, runRes)
	}
	propRunID := runRes.Rows[0][0].(string)
	if runRes.Rows[0][1] != workflow.StartingOrchestrator || runRes.Rows[0][2] != "/w/intel" || runRes.Rows[0][3] != true || runRes.Rows[0][4] != true {
		t.Fatalf("proposal run = %+v, want starting /w/intel true true", runRes.Rows[0])
	}
	cmd := s.Command()
	if cmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("proposal run command = %s, want %s (finder must be skipped)", cmd.Kind, hostclient.CreateWorkspaceKind)
	}
	var wsArgs hostclient.CreateWorkspaceArgs
	if err := json.Unmarshal(cmd.Args, &wsArgs); err != nil {
		t.Fatalf("unmarshal create_workspace args: %v", err)
	}
	if wsArgs.Cwd != "/w/intel" || !wsArgs.Worktree {
		t.Fatalf("proposal run create_workspace cwd=%q worktree=%v, want /w/intel true", wsArgs.Cwd, wsArgs.Worktree)
	}

	// 2. Retrying that failed run preserves the proposal's explicit repo and skips finder again.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'failed', finished_at = now(), error = 'boom' WHERE id = $1`, propRunID); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	retryRec := call(t, h, http.MethodPost, "/api/workflow-runs/"+propRunID+"/retry", `{}`, sameOriginFetch)
	if retryRec.Code != http.StatusCreated {
		t.Fatalf("POST retry = %d %s", retryRec.Code, retryRec.Body.String())
	}
	code, retryRes := sqlPost(t, h, q(`SELECT id::text, status, repo, project_selected, project_command IS NULL FROM workflow_runs WHERE retried_from_run_id = '`+propRunID+`'`))
	if code != http.StatusOK || len(retryRes.Rows) != 1 {
		t.Fatalf("query retry run: %d %+v", code, retryRes)
	}
	retryRunID := retryRes.Rows[0][0].(string)
	if retryRes.Rows[0][1] != workflow.StartingOrchestrator || retryRes.Rows[0][2] != "/w/intel" || retryRes.Rows[0][3] != true || retryRes.Rows[0][4] != true {
		t.Fatalf("retry run = %+v, want starting /w/intel true true", retryRes.Rows[0])
	}
	retryCmd := s.Command()
	if retryCmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("retry command = %s, want %s", retryCmd.Kind, hostclient.CreateWorkspaceKind)
	}

	// 2b. Retrying the retry (2nd retry) of that proposal (no Repo: line in input) still preserves /w/intel and skips finder.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'failed', finished_at = now(), error = 'boom 2' WHERE id = $1`, retryRunID); err != nil {
		t.Fatalf("mark retry failed: %v", err)
	}
	retry2Rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+retryRunID+"/retry", `{}`, sameOriginFetch)
	if retry2Rec.Code != http.StatusCreated {
		t.Fatalf("POST 2nd retry = %d %s", retry2Rec.Code, retry2Rec.Body.String())
	}
	code, retry2Res := sqlPost(t, h, q(`SELECT status, repo, project_selected, project_command IS NULL FROM workflow_runs WHERE retried_from_run_id = '`+retryRunID+`'`))
	if code != http.StatusOK || len(retry2Res.Rows) != 1 {
		t.Fatalf("query 2nd retry run: %d %+v", code, retry2Res)
	}
	if retry2Res.Rows[0][0] != workflow.StartingOrchestrator || retry2Res.Rows[0][1] != "/w/intel" || retry2Res.Rows[0][2] != true || retry2Res.Rows[0][3] != true {
		t.Fatalf("2nd retry run = %+v, want starting /w/intel true true", retry2Res.Rows[0])
	}
	retry2Cmd := s.Command()
	if retry2Cmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("2nd retry command = %s, want %s", retry2Cmd.Kind, hostclient.CreateWorkspaceKind)
	}

	// 3. Direct POST /api/workflow-runs with explicit repo skips finder even when brief names /w/desk.
	directBody, _ := json.Marshal(map[string]string{
		"workflowId": wf,
		"repo":       "/w/intel",
		"input":      "Investigate /w/desk issues and update desk docs",
	})
	directRec := call(t, h, http.MethodPost, "/api/workflow-runs", string(directBody), sameOriginFetch)
	if directRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-runs with repo = %d %s", directRec.Code, directRec.Body.String())
	}
	var directOut struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(directRec.Body.Bytes(), &directOut)
	code, directRes := sqlPost(t, h, q(`SELECT status, repo, project_selected FROM workflow_runs WHERE id = '`+directOut.ID+`'`))
	if code != http.StatusOK || len(directRes.Rows) != 1 || directRes.Rows[0][0] != workflow.StartingOrchestrator || directRes.Rows[0][1] != "/w/intel" || directRes.Rows[0][2] != true {
		t.Fatalf("direct run with repo = %d %+v, want starting /w/intel true", code, directRes)
	}
	directCmd := s.Command()
	if directCmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("direct run command = %s, want %s", directCmd.Kind, hostclient.CreateWorkspaceKind)
	}

	// 3b. Retrying a direct POST /api/workflow-runs {"repo": "/w/intel"} run preserves the explicit repo and skips finder.
	if _, err := d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'failed', finished_at = now(), error = 'direct boom' WHERE id = $1`, directOut.ID); err != nil {
		t.Fatalf("mark direct run failed: %v", err)
	}
	directRetryRec := call(t, h, http.MethodPost, "/api/workflow-runs/"+directOut.ID+"/retry", `{}`, sameOriginFetch)
	if directRetryRec.Code != http.StatusCreated {
		t.Fatalf("POST retry of direct run = %d %s", directRetryRec.Code, directRetryRec.Body.String())
	}
	code, directRetryRes := sqlPost(t, h, q(`SELECT status, repo, project_selected, project_command IS NULL FROM workflow_runs WHERE retried_from_run_id = '`+directOut.ID+`'`))
	if code != http.StatusOK || len(directRetryRes.Rows) != 1 {
		t.Fatalf("query direct retry run: %d %+v", code, directRetryRes)
	}
	if directRetryRes.Rows[0][0] != workflow.StartingOrchestrator || directRetryRes.Rows[0][1] != "/w/intel" || directRetryRes.Rows[0][2] != true || directRetryRes.Rows[0][3] != true {
		t.Fatalf("direct retry run = %+v, want starting /w/intel true true", directRetryRes.Rows[0])
	}
	directRetryCmd := s.Command()
	if directRetryCmd.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("direct retry command = %s, want %s", directRetryCmd.Kind, hostclient.CreateWorkspaceKind)
	}

	// 4. Direct POST /api/workflow-runs with unreported repo returns 400.
	badBody, _ := json.Marshal(map[string]string{
		"workflowId": wf,
		"repo":       "/w/missing",
		"input":      "Do something",
	})
	badRec := call(t, h, http.MethodPost, "/api/workflow-runs", string(badBody), sameOriginFetch)
	if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), "/w/missing") {
		t.Fatalf("POST /api/workflow-runs with missing repo = %d %s, want 400 naming /w/missing", badRec.Code, badRec.Body.String())
	}

	// 5. Direct POST /api/workflow-runs without repo still uses project finder.
	noRepoRun := startRun(t, h, wf, "Check /w/desk notes")
	code, noRepoRes := sqlPost(t, h, q(`SELECT status, repo, project_selected FROM workflow_runs WHERE id = '`+noRepoRun+`'`))
	if code != http.StatusOK || len(noRepoRes.Rows) != 1 || noRepoRes.Rows[0][0] != workflow.FindingProject || noRepoRes.Rows[0][1] != "" || noRepoRes.Rows[0][2] != false {
		t.Fatalf("run without repo = %d %+v, want finding_project '' false", code, noRepoRes)
	}
	finderCmd := s.Command()
	if finderCmd.Kind != hostclient.CreateAgentKind {
		t.Fatalf("run without repo command = %s, want %s", finderCmd.Kind, hostclient.CreateAgentKind)
	}
}

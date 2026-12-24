package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/db"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// wfReport is host-1 with one repository, /w/app (its workspaces' project root).
func wfReport() hostclient.Report {
	rep := sampleReport
	rep.StartRetryKeys = true
	rep.Paseo.Workspaces = append([]hostclient.Workspace(nil), sampleReport.Paseo.Workspaces...)
	rep.Paseo.Workspaces[0].ProjectRoot = "/w/app"
	rep.Paseo.Providers = workflowCatalog()
	return rep
}

// catalogWith is rep with provider (when its catalog lacks it) offering the starting workflow's
// models, so a run whose agents use provider can start on rep's host.
func catalogWith(rep hostclient.Report, provider string) hostclient.Report {
	for _, p := range rep.Paseo.Providers {
		if p.Name == provider {
			return rep
		}
	}
	rep.Paseo.Providers = append(append([]hostclient.Provider(nil), rep.Paseo.Providers...), hostclient.Provider{Name: provider, Available: true,
		Models: []hostclient.Model{{ID: workflow.Starting.Orchestrator.Model}, {ID: workflow.Starting.Project.Model}}})
	return rep
}

// workflowCatalog is a provider catalog with every model the workflow tests' agents use: a host
// must report a run's models to start it.
func workflowCatalog() []hostclient.Provider {
	models := func(ids ...string) []hostclient.Model {
		out := make([]hostclient.Model, len(ids))
		for i, id := range ids {
			out[i] = hostclient.Model{ID: id}
		}
		return out
	}
	return []hostclient.Provider{
		{Name: "claude", Available: true, Models: models("claude-opus-5-6", "claude-opus-5-5", "opus", "claude-sonnet-5-5", "claude-sonnet-4-6", "claude-opus-4-6")},
		{Name: "antigravity", Available: true, Models: models("gemini-4-neon-medium", "gemini-4-neon-xhigh", "claude-opus-5-5-medium", "claude-opus-5-5")},
		{Name: "codex", Available: true, Models: models("gpt-6.2-sol", "gpt-5.4")},
		{Name: "copilot"},
	}
}

// wfBody is a workflow request for d, on host-1 unless d names a host.
func wfBody(t *testing.T, name string, d workflow.Definition) string {
	t.Helper()
	if d.Host == "" {
		d.Host = "host-1"
	}
	b, err := json.Marshal(map[string]any{"name": name, "description": "for a test", "definition": d})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// createWorkflow makes the starting workflow (or d) and returns its id.
func createWorkflow(t *testing.T, h http.Handler, d workflow.Definition) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "Task from Intelligence", d), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflows = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.ID == "" || out.Version != 1 {
		t.Fatalf("created = %s", rec.Body)
	}
	return out.ID
}

func startRun(t *testing.T, h http.Handler, wf, input string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": input})
	rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-runs = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Header().Get("Location") != "/workflow-runs/"+out.ID {
		t.Errorf("location = %q", rec.Header().Get("Location"))
	}
	return out.ID
}

// move is what `intelligence workflow` sends, with host's key.
func move(t *testing.T, h http.Handler, key, run string, m map[string]string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(m)
	rec := call(t, anon(h), http.MethodPost, "/api/workflow-runs/"+run+"/moves", string(body), map[string]string{"Authorization": "Bearer " + key})
	var out struct {
		Message string `json:"message"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Message == "" {
		out.Message = rec.Body.String()
	}
	return rec.Code, out.Message
}

// readRun reads the run through the account's SQL API.
func readRun(t *testing.T, h http.Handler, run string) map[string]any {
	t.Helper()
	code, r := sqlPost(t, h, q(`SELECT title, status, step, repo, branch, workspace_title, workspace_id, orchestrator_id, project_agent_id, note, error
		FROM workflow_runs WHERE id = '`+run+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("run %s: %d %+v", run, code, r)
	}
	out := map[string]any{}
	for i, c := range r.Columns {
		out[c.Name] = r.Rows[0][i]
	}
	return out
}

func succeed(t *testing.T, b *rawHost, cmd hostclient.Command, result string) {
	t.Helper()
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandSucceeded,
		Result: json.RawMessage(result)}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
}

func commandsByKind(t *testing.T, b *rawHost, n int) map[string]hostclient.Command {
	t.Helper()
	out := map[string]hostclient.Command{}
	for range n {
		c := b.command()
		out[c.Kind] = c
	}
	return out
}

func TestAWorkflowStartsItsCodexAgentsAtTheirServiceTier(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")

	bad := workflow.Starting
	bad.Orchestrator.ServiceTier = "ultrafast" // claude has no service tier
	if rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "Fast", bad), sameOriginFetch); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "service tier") {
		t.Fatalf("a service tier on claude: %d %s", rec.Code, rec.Body)
	}

	d := workflow.Starting
	d.Project.Provider, d.Project.Model, d.Project.ServiceTier = "codex", "gpt-6.2-sol", "priority"
	d.Orchestrator.Provider, d.Orchestrator.Model, d.Orchestrator.Thinking, d.Orchestrator.ServiceTier = "codex", "gpt-6.2-sol", "high", "ultrafast"
	wf := createWorkflow(t, h, d)
	run := startRun(t, h, wf, "Go fast")
	finder := b.command()
	var fa hostclient.CreateAgentArgs
	json.Unmarshal(finder.Args, &fa)
	if fa.Provider != "codex" || fa.ServiceTier != "priority" {
		t.Fatalf("project finder = %+v", fa)
	}
	succeed(t, b, finder, `{"agentId":"finder-1"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("project: %d %s", code, msg)
	}
	var wa hostclient.CreateWorkspaceArgs
	json.Unmarshal(commandsByKind(t, b, 2)[hostclient.CreateWorkspaceKind].Args, &wa)
	if wa.Agent == nil || wa.Agent.Provider != "codex" || wa.Agent.Model != "gpt-6.2-sol" || wa.Agent.Thinking != "high" ||
		wa.Agent.ServiceTier != "ultrafast" || wa.Agent.Mode != "full-access" {
		t.Fatalf("orchestrator = %+v", wa.Agent)
	}
}

func TestServiceTierChangeAppearsInProposalReview(t *testing.T) {
	t.Parallel()
	a := &workflow.WorkflowState{Definition: workflow.Definition{Orchestrator: workflow.Orchestrator{Provider: "codex"}}}
	b := &workflow.WorkflowState{Definition: workflow.Definition{Orchestrator: workflow.Orchestrator{Provider: "codex", ServiceTier: "ultrafast"}}}
	changes := proposalChanges(a, b)
	if len(changes) != 1 || changes[0].Label != "Orchestrator service tier" || changes[0].After != "ultrafast" {
		t.Fatalf("service tier review: %+v", changes)
	}
}

func TestWorkflowFindsAProjectWithoutAWorkspace(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rep := wfReport()
	b, _ := json.Marshal(rep)
	var raw map[string]any
	json.Unmarshal(b, &raw)
	raw["paseo"].(map[string]any)["projects"] = []any{
		map[string]any{"id": "p-empty", "name": "files", "kind": "git", "directory": "/w/files"},
		map[string]any{"id": "p-dir", "name": "folder", "kind": "non_git", "directory": "/w/folder"},
	}
	b, _ = json.Marshal(raw)
	// Decode into a new report: rep shares slices with sampleReport, which other tests read.
	rep = hostclient.Report{}
	json.Unmarshal(b, &rep)
	sendReport(t, h, rep)
	key := keyOf(t, h, "host-1")
	stream := openStream(t, h, "host-1")
	wf := createWorkflow(t, h, workflow.Starting)
	run := startRun(t, h, wf, "Fix files")
	finder := stream.command()
	var fa hostclient.CreateAgentArgs
	json.Unmarshal(finder.Args, &fa)
	if !strings.Contains(fa.Prompt, "- /w/files") {
		t.Fatalf("project with no workspace missing: %s", fa.Prompt)
	}
	if strings.Contains(fa.Prompt, "/w/folder") {
		t.Fatal("non-git directory offered as a repository")
	}
	if page := get(t, h, "/workflows/"+wf, nil); !strings.Contains(page.Body.String(), "/w/files") {
		t.Fatal("editor omitted project without workspace")
	}
	succeed(t, stream, finder, `{"agentId":"finder-1"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "/w/files"}); code != http.StatusOK {
		t.Fatalf("choose project: %d %s", code, msg)
	}
	stream.command() // archive finder
	var ws hostclient.CreateWorkspaceArgs
	json.Unmarshal(stream.command().Args, &ws)
	if ws.Cwd != "/w/files" || !ws.Worktree {
		t.Fatalf("workspace = %+v", ws)
	}
}

func TestAWorkflowRunFindsItsProjectThenTheOrchestratorMovesItThroughTheSteps(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	wf := createWorkflow(t, h, workflow.Starting)

	// editing makes a new version; a run uses the latest
	edited := workflow.Starting
	edited.Steps = append([]workflow.Step(nil), workflow.Starting.Steps...)
	edited.Steps[0].Instructions = "Have sub-agents do this in {{repo}}:\n\n{{input}}"
	rec := call(t, h, http.MethodPut, "/api/workflows/"+wf, wfBody(t, "Tasks", edited), sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"version":2`) {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}

	run := startRun(t, h, wf, "Show each agent's model in the tree")
	finder := b.command()
	var fa hostclient.CreateAgentArgs
	json.Unmarshal(finder.Args, &fa)
	if finder.Kind != hostclient.CreateAgentKind || fa.Title != "Find the project · Tasks: Show each agent's model in the tree" || fa.Cwd != "~" ||
		fa.Provider != "claude" || fa.Mode != "bypassPermissions" || fa.Labels["intelligence.run"] != run ||
		!strings.Contains(fa.Prompt, "- /w/app") || !strings.Contains(fa.Prompt, "intelligence workflow project --run "+run) {
		t.Fatalf("project finder = %s %+v", finder.Kind, fa)
	}
	if r := readRun(t, h, run); r["status"] != "finding_project" {
		t.Fatalf("run = %v", r)
	}
	succeed(t, b, finder, `{"agentId":"finder-1"}`)

	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "/somewhere/else"}); code != http.StatusBadRequest {
		t.Errorf("a directory that is not one of the host's repositories: %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next"}); code != http.StatusConflict {
		t.Errorf("next before the project is found: %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("project: %d %s", code, msg)
	}
	cmds := commandsByKind(t, b, 2)
	if a := cmds[hostclient.ArchiveAgentKind]; !strings.Contains(string(a.Args), "finder-1") {
		t.Errorf("the finder should be archived: %+v", cmds)
	}
	ws := cmds[hostclient.CreateWorkspaceKind]
	var wa hostclient.CreateWorkspaceArgs
	json.Unmarshal(ws.Args, &wa)
	if wa.Cwd != "/w/app" || !wa.Worktree || !strings.HasPrefix(wa.Branch, "wf-") || wa.Agent == nil ||
		wa.Agent.Provider != "antigravity" || wa.Agent.Model != "gemini-4-neon-medium" || wa.Agent.Thinking != "" || wa.Agent.Mode != "full-access" ||
		wa.Agent.Labels["intelligence.run"] != run || !strings.Contains(wa.Agent.Prompt, "Step 1 of 7: Do the work") ||
		!strings.Contains(wa.Agent.Prompt, "Have sub-agents do this in /w/app:") || !strings.Contains(wa.Agent.Prompt, "intelligence workflow next --run "+run) {
		t.Fatalf("workspace = %+v %+v", wa, wa.Agent)
	}
	if r := readRun(t, h, run); r["status"] != "starting" || r["repo"] != "/w/app" || r["project_agent_id"] != "finder-1" {
		t.Fatalf("run = %v", r)
	}
	succeed(t, b, ws, `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if r := readRun(t, h, run); r["status"] != "running" || r["step"] != float64(0) || r["orchestrator_id"] != "orch-1" || r["workspace_id"] != "w-run" {
		t.Fatalf("run = %v", r)
	}

	// another host's key moves nothing
	if code, _ := move(t, h, keyOf(t, h, "host-2"), run, map[string]string{"move": "next"}); code != http.StatusNotFound {
		t.Errorf("another host's key: %d", code)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "built it"}); code != http.StatusOK ||
		!strings.Contains(msg, "Step 2 of 7: Meets the request") || !strings.Contains(msg, "fresh sub-agent") {
		t.Fatalf("next: %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "back", "step": "meets", "why": "x"}); code != http.StatusBadRequest {
		t.Errorf("back to the current step: %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "back", "step": "build", "why": "the transcript page shows no model"}); code != http.StatusOK ||
		!strings.Contains(msg, "Step 1 of 7: Do the work") || !strings.Contains(msg, "the transcript page shows no model") {
		t.Fatalf("back: %d %s", code, msg)
	}
	for range 4 {
		if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "ok"}); code != http.StatusOK {
			t.Fatalf("next: %d %s", code, msg)
		}
	}
	if r := readRun(t, h, run); r["step"] != float64(4) {
		t.Fatalf("at step %v, want the sign-off (4)", r["step"])
	}
	note := "## Adds a view\n\nBefore and after.\n\n<script>alert(1)</script>"
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": note}); code != http.StatusOK || !strings.Contains(msg, "End your turn") {
		t.Fatalf("ask: %d %s", code, msg)
	}
	succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1","archivedAgents":1}`)
	if r := readRun(t, h, run); r["status"] != "waiting" || r["note"] != note {
		t.Fatalf("run = %v", r)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next"}); code != http.StatusConflict || !strings.Contains(msg, "Zach has not replied") {
		t.Errorf("next while waiting: %d %s", code, msg)
	}
	page := get(t, h, "/workflow-runs/"+run, nil)
	if page.Code != http.StatusOK {
		t.Fatalf("run page = %d", page.Code)
	}
	for _, want := range []string{"Show each agent&#39;s model in the tree", "<h2>Adds a view</h2>", "&lt;script&gt;", "Meets the request",
		"Zach&#39;s sign-off", "/w/app", "the transcript page shows no model", `id="reply"`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("run page misses %q", want)
		}
	}
	if strings.Contains(page.Body.String(), "<script>alert") {
		t.Error("the note's raw HTML should show as text")
	}

	rec = call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Ship it"}`, sameOriginFetch)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	msg := b.command()
	var ma hostclient.AgentArgs
	json.Unmarshal(msg.Args, &ma)
	if msg.Kind != hostclient.SendMessageKind || ma.AgentID != "orch-1" || !strings.Contains(ma.Text, "Ship it") {
		t.Fatalf("reply message = %s %+v", msg.Kind, ma)
	}
	if r := readRun(t, h, run); r["status"] != "running" || r["note"] != "" {
		t.Fatalf("run = %v", r)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "approved"}); code != http.StatusOK || !strings.Contains(msg, "Step 6 of 7: Public repo check") {
		t.Fatalf("next: %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "nothing private"}); code != http.StatusOK || !strings.Contains(msg, "Step 7 of 7: Land and deploy") {
		t.Fatalf("next: %d %s", code, msg)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next", "summary": "landed"}); code != http.StatusOK || !strings.Contains(msg, "finished") {
		t.Fatalf("last next: %d %s", code, msg)
	}
	if r := readRun(t, h, run); r["status"] != "succeeded" {
		t.Fatalf("run = %v", r)
	}
	if code, _ := move(t, h, key, run, map[string]string{"move": "next"}); code != http.StatusConflict {
		t.Errorf("a finished run moved: %d", code)
	}

	cleanup := b.command()
	if cleanup.Kind != hostclient.ArchiveWorkspaceKind {
		t.Fatalf("cleanup = %+v", cleanup)
	}
	succeed(t, b, cleanup, `{"workspaceId":"w-run","archivedAgents":3}`)
	if r := readRun(t, h, run); r["status"] != "succeeded" {
		t.Fatalf("cleanup changed run: %v", r)
	}
	if page := get(t, h, "/workflow-runs/"+run, nil); strings.Contains(page.Body.String(), `<p class="banner">Workspace archive: succeeded`) {
		t.Error("successful archive looks like an error")
	}
	if page := get(t, h, "/workflow-runs/"+run, nil); !strings.Contains(page.Body.String(), "Workspace archive: succeeded") {
		t.Fatal("run page hides archive success")
	}

	code, r := sqlPost(t, h, q(`SELECT string_agg(kind, ' ' ORDER BY id) FROM workflow_run_events WHERE run_id = '`+run+`'`))
	want := "started project workspace next back next next next next ask reply next next done"
	if code != http.StatusOK || len(r.Rows) != 1 || r.Rows[0][0] != want {
		t.Errorf("events = %v, want %q", r.Rows, want)
	}
}

func TestAFixedProjectStartsTheOrchestratorAtOnce(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	// the run, its workspace, branch and agents are all named after the same cleaned task
	run := startRun(t, h, createWorkflow(t, h, d), "Hi!\nCould you please fix the login page?")
	ws := b.command()
	var wa hostclient.CreateWorkspaceArgs
	json.Unmarshal(ws.Args, &wa)
	// the workspace and branch name the workflow and the task, and the branch the run
	hex := strings.ReplaceAll(run, "-", "")[:12]
	wantTitle := "Task from Intelligence: Fix the login page · " + hex
	wantBranch := "wf-task-from-intelligence-fix-the-login-page-" + hex
	if ws.Kind != hostclient.CreateWorkspaceKind || wa.Cwd != "/w/app" || wa.Title != wantTitle || wa.Branch != wantBranch ||
		wa.Agent == nil || wa.Agent.Title != "Orchestrator · Task from Intelligence: Fix the login page" {
		t.Fatalf("command = %s %+v %+v", ws.Kind, wa, wa.Agent)
	}
	if r := readRun(t, h, run); r["title"] != "Fix the login page" || r["status"] != "starting" || r["repo"] != "/w/app" ||
		r["branch"] != wantBranch || r["workspace_title"] != wantTitle {
		t.Fatalf("run = %v", r)
	}
	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	if !strings.Contains(page, "<h1>Fix the login page</h1>") || !strings.Contains(page, "workspace <b>"+wantTitle+"</b>") {
		t.Errorf("the run page should be headed by the task and name its workspace %q", wantTitle)
	}
}

func TestWorktreeBaseFallbackIsRecordedOnce(t *testing.T) {
	t.Parallel()
	for _, status := range []string{hostclient.CommandSucceeded, hostclient.CommandFailed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			h, _ := dbServer(t)
			b := sendReport(t, h, wfReport())
			def := workflow.Starting
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			run := startRun(t, h, createWorkflow(t, h, def), "Use the fetched base")
			cmd := b.command()
			for range 2 {
				ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{
					ID: cmd.ID, Status: status,
					Result: json.RawMessage(`{"workspaceId":"ws","agentId":"orch","worktreeBaseFallback":true}`),
				}})
				if ack.Error != "" {
					t.Fatal(ack.Error)
				}
			}
			code, result := sqlPost(t, h, q(`SELECT text FROM workflow_run_events WHERE kind = 'worktree_base_fallback' AND run_id = '`+run+`'`))
			if code != http.StatusOK || len(result.Rows) != 1 || !strings.Contains(result.Rows[0][0].(string), "origin") {
				t.Fatalf("fallback events: %d %v", code, result.Rows)
			}
			if status == hostclient.CommandSucceeded && readRun(t, h, run)["status"] != workflow.Running {
				t.Fatal("fallback prevented the workflow from starting")
			}
		})
	}
}

// TestARunFromBeforeCleanTitlesIsNamedFromItsTask: a run started before titles were the cleaned
// task (its title the input's first line) and still finding its project is named from its task.
func TestARunFromBeforeCleanTitlesIsNamedFromItsTask(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "Hi!\nCould you please fix the login page?")
	succeed(t, b, b.command(), `{"agentId":"finder-1"}`)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET title = 'Hi!' WHERE id = $1", run); err != nil {
		t.Fatal(err)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "/w/app"}); code != http.StatusOK {
		t.Fatalf("project: %d %s", code, msg)
	}
	ws := commandsByKind(t, b, 2)[hostclient.CreateWorkspaceKind]
	var wa hostclient.CreateWorkspaceArgs
	json.Unmarshal(ws.Args, &wa)
	hex := strings.ReplaceAll(run, "-", "")[:12]
	if wa.Title != "Task from Intelligence: Fix the login page · "+hex || wa.Branch != "wf-task-from-intelligence-fix-the-login-page-"+hex ||
		wa.Agent == nil || wa.Agent.Title != "Orchestrator · Task from Intelligence: Fix the login page" {
		t.Fatalf("workspace = %+v %+v", wa, wa.Agent)
	}
	if r := readRun(t, h, run); r["title"] != "Fix the login page" {
		t.Errorf("the run's title should become its task: %v", r)
	}
}

func TestNoProjectRunsTheOrchestratorInTheHomeDirectory(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "What did we pay for hosting in October?")
	b.command()
	if code, msg := move(t, h, key, run, map[string]string{"move": "project", "directory": "none"}); code != http.StatusOK {
		t.Fatalf("project none: %d %s", code, msg)
	}
	ws := b.command()
	var wa hostclient.CreateWorkspaceArgs
	json.Unmarshal(ws.Args, &wa)
	if ws.Kind != hostclient.CreateWorkspaceKind || wa.Cwd != "~" || wa.Worktree || wa.Branch != "" || wa.Agent == nil ||
		wa.Title != "Task from Intelligence: What did we pay for hosting in October · "+strings.ReplaceAll(run, "-", "")[:12] {
		t.Fatalf("command = %s %+v", ws.Kind, wa)
	}
}

func TestAFailedStartFailsTheRun(t *testing.T) {
	t.Parallel()
	h, db := dbServer(t)
	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "anything")
	c := b.command()
	if _, err := db.Owner.Exec(t.Context(), "UPDATE workflow_runs SET start_retries=3 WHERE id=$1", run); err != nil {
		t.Fatal(err)
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandFailed,
		Error: "provider claude is not available"}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if r := readRun(t, h, run); r["status"] != "failed" || !strings.Contains(r["error"].(string), "provider claude is not available") {
		t.Fatalf("run = %v", r)
	}
}

func TestCancellingARunStopsItsOrchestrator(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, d), "anything")
	succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	if c := b.command(); c.Kind != hostclient.StopRunAgentsKind || !strings.Contains(string(c.Args), "orch-1") {
		t.Errorf("command = %s %s", c.Kind, c.Args)
	}
	if code, msg := move(t, h, key, run, map[string]string{"move": "next"}); code != http.StatusConflict || !strings.Contains(msg, "canceled") {
		t.Errorf("a canceled run moved: %d %s", code, msg)
	}
}

func TestWorkflowsAreTheAccountsOwn(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	run := startRun(t, h, wf, "a secret task")
	bob := extraAccountFor(t, ts, "bob")
	asBob := sessionFor(t, ts.store, bob)
	for _, tbl := range []string{"workflows", "workflow_versions", "workflow_runs", "workflow_run_events"} {
		rec := call(t, h, http.MethodGet, "/api/sql?q=SELECT+count(*)+FROM+"+tbl, "", nil, asBob)
		if !strings.Contains(rec.Body.String(), `"rows":[[0]]`) {
			t.Errorf("bob reads someone's %s: %s", tbl, rec.Body)
		}
	}
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": "x"})
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch, asBob); rec.Code != http.StatusNotFound {
		t.Errorf("bob ran someone's workflow: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPut, "/api/workflows/"+wf, wfBody(t, "mine now", workflow.Starting), sameOriginFetch, asBob); rec.Code != http.StatusNotFound {
		t.Errorf("bob edited someone's workflow: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"x"}`, sameOriginFetch, asBob); rec.Code != http.StatusNotFound {
		t.Errorf("bob replied in someone's run: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodGet, "/workflow-runs/"+run, "", nil, asBob); rec.Code != http.StatusNotFound {
		t.Errorf("bob read someone's run page: %d", rec.Code)
	}
	// a workflow runs only on a host of its own account
	joinHost(t, ts.store, bob, "bobs-host")
	d := workflow.Starting
	d.Host = "bobs-host"
	if rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "on bob's host", d), sameOriginFetch); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "bobs-host") {
		t.Errorf("a workflow on another account's host: %d %s", rec.Code, rec.Body)
	}
}

func TestAWorkflowThatCannotRunIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	d := workflow.Starting
	d.Steps = nil
	if rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "empty", d), sameOriginFetch); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "at least one step") {
		t.Errorf("POST = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, " ", workflow.Starting), sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("no name: %d", rec.Code)
	}
	ag := workflow.Starting
	ag.Orchestrator.Provider = "antigravity"
	ag.Orchestrator.Model = "gemini-4-neon-medium"
	ag.Orchestrator.Thinking = "medium"
	if rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "antigravity with thinking", ag), sameOriginFetch); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "model ID") {
		t.Errorf("antigravity with thinking = %d %s", rec.Code, rec.Body)
	}
	ag.Orchestrator.Thinking = ""
	sendReport(t, h, wfReport())
	if rec := call(t, h, http.MethodPost, "/api/workflows", wfBody(t, "antigravity clean", ag), sameOriginFetch); rec.Code != http.StatusCreated {
		t.Errorf("antigravity without thinking = %d %s", rec.Code, rec.Body)
	}
}

func TestWorkflowPages(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	list := get(t, h, "/workflows", nil)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "starting workflow") {
		t.Fatalf("/workflows with none = %d", list.Code)
	}
	wf := createWorkflow(t, h, workflow.Starting)
	startRun(t, h, wf, "Show each agent's model")
	list = get(t, h, "/workflows", nil)
	for _, want := range []string{"Task from Intelligence", "Show each agent&#39;s model", "finding the project", `href="/workflows/` + wf + `"`, "host-1",
		// the new task box says which workflow it runs, and where
		`<label for="task-workflow">Workflow</label>`, `<option value="` + wf + `" data-host="host-1">Task from Intelligence · host-1</option>`} {
		if !strings.Contains(list.Body.String(), want) {
			t.Errorf("/workflows misses %q", want)
		}
	}
	ed := get(t, h, "/workflows/"+wf, nil)
	if ed.Code != http.StatusOK || !strings.Contains(ed.Body.String(), "Meets the request") || !strings.Contains(ed.Body.String(), `"version":1`) {
		t.Errorf("editor = %d", ed.Code)
	}
	if !strings.Contains(ed.Body.String(), `"host":"host-1"`) || !strings.Contains(ed.Body.String(), `"hosts":["host-1"]`) {
		t.Errorf("the editor should show the workflow's host and offer the account's")
	}
	// The editor offers enabled providers with an unattended mode.
	providers, _ := json.Marshal([]string{"claude", "codex", "antigravity"})
	if !strings.Contains(ed.Body.String(), `"providers":`+string(providers)) || strings.Contains(ed.Body.String(), "<option>claude</option>") {
		t.Errorf("the editor should offer enabled unattended providers %s", providers)
	}
	// a fixed project is picked from the repositories the account's hosts reported
	if !strings.Contains(ed.Body.String(), `"repos":[{"directory":"/w/app","project":"example/app","hosts":["host-1"]}]`) {
		t.Errorf("the editor should offer the hosts' repositories")
	}
	for _, p := range []string{"/workflows/bad-id", "/workflows/00000000-0000-4000-8000-000000000000", "/workflows/" + wf + "/prompts"} {
		if rec := get(t, h, p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", p, rec.Code)
		}
	}
	if strings.Contains(list.Body.String(), "/prompts") || strings.Contains(ed.Body.String(), "/prompts") {
		t.Error("workflow pages should not link to a prompts page")
	}
	if !strings.Contains(get(t, h, "/hosts", nil).Body.String(), `href="/workflows"`) {
		t.Error("the top bar should link to Workflows")
	}
}

func TestWorkflowNotesAndStepReportsShowHostedFiles(t *testing.T) {
	t.Parallel()
	image := "https://files.zachlatta.com/random-namespace/shot.png"
	report := "https://files.zachlatta.com/random-namespace/report.md"
	text := "![Screenshot](" + image + ") [Report](" + report + ")\n\n<script>unsafe()</script>"
	event := runEvent{Kind: "next", Text: text}
	w := httptest.NewRecorder()
	err := workflowsTmpl.ExecuteTemplate(w, "run", map[string]any{
		"Run":    runRow{Title: "Files", Status: workflow.Waiting, Note: text, Steps: []workflow.Step{{Title: "Review"}}},
		"Steps":  []stepView{{Step: workflow.Step{Title: "Build"}, Events: []runEvent{event}}},
		"Events": []runEvent{event}, "Now": time.Now(), "Agents": []string{}, "Version": "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	for _, want := range []string{`src="` + image + `"`, `href="` + report + `"`} {
		if n := strings.Count(w.Body.String(), want); n != 3 {
			t.Errorf("want %q in note, step report and history, got %d", want, n)
		}
	}
	if strings.Contains(w.Body.String(), "<script>unsafe()") {
		t.Fatal("file rendering allowed raw HTML")
	}
}

// TestAWorkflowSavedWithoutAHostAsksForOne: workflows saved before they named their host do not run
// until it is set in the editor.
func TestAWorkflowSavedWithoutAHostAsksForOne(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_versions SET definition = definition - 'host'"); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": "x"})
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "host") {
		t.Errorf("start = %d %s", rec.Code, rec.Body)
	}
}

func TestDefaultWorkflowIsFirstAndSelectedForTasks(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	first := createWorkflow(t, h, workflow.Starting)
	second := createWorkflow(t, h, workflow.Starting)
	checkOrder := func(want, next string, selected bool) {
		t.Helper()
		page := get(t, h, "/workflows", nil).Body.String()
		start := strings.Index(page, "<select id=\"task-workflow\">")
		if start < 0 {
			t.Fatal("task workflow picker missing")
		}
		picker := page[start : strings.Index(page[start:], "</select>")+start]
		if !strings.Contains(picker, want) || strings.Index(picker, want) > strings.Index(picker, next) {
			t.Fatalf("wrong task order: %s", picker)
		}
		if selected && !strings.Contains(picker, `value="`+want+`" selected`) {
			t.Fatalf("default not selected: %s", picker)
		}
	}
	set := func(id, body string) {
		t.Helper()
		rec := call(t, h, http.MethodPut, "/api/workflows/"+id+"/default", body, sameOriginFetch)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("set default = %d %s", rec.Code, rec.Body)
		}
	}
	checkOrder(first, second, false)
	set(second, `{"default":true}`)
	checkOrder(second, first, true)
	code, rows := sqlPost(t, h, q("SELECT id::text FROM workflows WHERE is_default"))
	if code != http.StatusOK || len(rows.Rows) != 1 || rows.Rows[0][0] != second {
		t.Fatalf("default through read-only SQL: %d %+v", code, rows)
	}
	if _, err := d.Owner.Exec(t.Context(), "UPDATE workflows SET is_default = true WHERE id = $1", first); err == nil {
		t.Fatal("database allowed two defaults")
	}
	set(first, `{"default":true}`)
	checkOrder(first, second, true)
	// The Default badge sits in the card head beside the version, not among the footer buttons.
	page := get(t, h, "/workflows", nil).Body.String()
	head := page[strings.Index(page, `<div class="card-head"><h2><a href="/workflows/`+first+`">`):]
	if head = head[:strings.Index(head, "</div>")]; !strings.Contains(head, `<span class="badge">Default</span>`) {
		t.Fatalf("default card head lacks the Default badge: %s", head)
	}
	if strings.Count(page, `<span class="badge">Default</span>`) != 1 {
		t.Fatal("Default badge shown more than once")
	}
	set(second, `{"default":false}`) // clearing another workflow leaves the default alone
	checkOrder(first, second, true)
	set(first, `{"default":false}`)
	checkOrder(first, second, false)
	code, rows = sqlPost(t, h, q("SELECT count(*) FROM workflows WHERE is_default"))
	if code != http.StatusOK || rows.Rows[0][0] != float64(0) {
		t.Fatalf("clear default: %d %+v", code, rows)
	}
	// Concurrent choices both succeed, with exactly one final default.
	results := make(chan int, 2)
	for _, id := range []string{first, second} {
		go func() {
			results <- call(t, h, http.MethodPut, "/api/workflows/"+id+"/default", `{"default":true}`, sameOriginFetch).Code
		}()
	}
	for range 2 {
		if code := <-results; code != http.StatusNoContent {
			t.Fatalf("concurrent default choice: %d", code)
		}
	}
	code, rows = sqlPost(t, h, q("SELECT count(*) FROM workflows WHERE is_default"))
	if code != http.StatusOK || rows.Rows[0][0] != float64(1) {
		t.Fatalf("concurrent choices: %d %+v", code, rows)
	}
	set(second, `{"default":true}`)
	manual := workflow.Starting
	manual.Trigger = workflow.TriggerManual
	if rec := call(t, h, http.MethodPut, "/api/workflows/"+second, wfBody(t, "By hand", manual), sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("change trigger: %d %s", rec.Code, rec.Body)
	}
	code, rows = sqlPost(t, h, q("SELECT count(*) FROM workflows WHERE is_default"))
	if code != http.StatusOK || rows.Rows[0][0] != float64(0) {
		t.Fatalf("manual trigger kept default: %d %+v", code, rows)
	}
	page = get(t, h, "/workflows", nil).Body.String()
	if !strings.Contains(page, "Make default") || !strings.Contains(page, `src="/workflows_list.js"`) || !strings.Contains(string(workflowsListJS), "/default") {
		t.Fatal("workflows UI lacks the default action")
	}
}

func TestDefaultWorkflowRespectsAccountAndRequestBoundaries(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	wf := createWorkflow(t, h, workflow.Starting)
	bob := extraAccountFor(t, ts, "bob")
	asBob := sessionFor(t, ts.store, bob)
	path := "/api/workflows/" + wf + "/default"
	for _, id := range []string{"bad-id", "00000000-0000-4000-8000-000000000000"} {
		if rec := call(t, h, http.MethodPut, "/api/workflows/"+id+"/default", `{"default":true}`, sameOriginFetch); rec.Code != http.StatusNotFound {
			t.Errorf("missing workflow: %d", rec.Code)
		}
	}
	if rec := call(t, h, http.MethodPut, path, `{"default":true}`, sameOriginFetch, asBob); rec.Code != http.StatusNotFound {
		t.Errorf("another account changed default: %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodPut, path, `{"default":true}`, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous changed default: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPut, path, `{"default":true}`, map[string]string{"Content-Type": "application/json", "Origin": "https://other.example.com"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross origin changed default: %d", rec.Code)
	}
	for _, body := range []string{`{}`, `{"default":"yes"}`, `{"default":true,"extra":1}`} {
		if rec := call(t, h, http.MethodPut, path, body, sameOriginFetch); rec.Code != http.StatusBadRequest {
			t.Errorf("bad body %s: %d", body, rec.Code)
		}
	}
	manual := workflow.Starting
	manual.Trigger = workflow.TriggerManual
	id := createWorkflow(t, h, manual)
	if rec := call(t, h, http.MethodPut, "/api/workflows/"+id+"/default", `{"default":true}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Errorf("manual workflow default: %d", rec.Code)
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.t = c.t.Add(d) }

// TestARunShowsHowLongEachStepTook: each step's visits are readable with SQL, and the run page
// shows the time spent on each step, summed over its visits, with the current step's time so far.
func TestARunShowsHowLongEachStepTook(t *testing.T) {
	t.Parallel()
	d := dbtest.New(t)
	clock := &fakeClock{t: time.Date(2026, 11, 9, 9, 0, 0, 0, time.UTC)}
	h := newServer(t, d, d.Owner, "v", func(c *Config) { c.Now = clock.Now })
	sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "Time the steps")
	clock.Add(30 * time.Second) // making the worktree is not a step
	succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)

	moveAfter := func(d time.Duration, m map[string]string) {
		t.Helper()
		clock.Add(d)
		if code, msg := move(t, h, key, run, m); code != http.StatusOK {
			t.Fatalf("%v: %d %s", m, code, msg)
		}
	}
	moveAfter(5*time.Minute, map[string]string{"move": "next", "summary": "built"})                       // build: 5m
	moveAfter(3*time.Minute, map[string]string{"move": "back", "step": "build", "why": "missing a test"}) // meets: 3m
	moveAfter(2*time.Minute+15*time.Second, map[string]string{"move": "next", "summary": "added it"})     // build again: 2m15s
	moveAfter(time.Hour+4*time.Minute, map[string]string{"move": "skip", "why": "n/a"})                   // meets again: 1h4m
	clock.Add(42 * time.Second)                                                                           // fit, so far

	code, r := sqlPost(t, h, q(`SELECT step, visit, extract(epoch FROM ended_at - started_at)::int, ended_by
		FROM workflow_run_step_visits WHERE run_id = '`+run+`' ORDER BY started_at`))
	if code != http.StatusOK {
		t.Fatalf("visits: %d %+v", code, r)
	}
	want := [][]any{{0, 1, 300, "next"}, {1, 1, 180, "back"}, {0, 2, 135, "next"}, {1, 2, 3840, "skip"}, {2, 1, nil, nil}}
	if len(r.Rows) != len(want) {
		t.Fatalf("visits = %v, want %v", r.Rows, want)
	}
	for i, row := range r.Rows {
		for j, v := range want[i] {
			if f, ok := v.(int); ok {
				v = float64(f)
			}
			if row[j] != v {
				t.Errorf("visit %d = %v, want %v", i, row, want[i])
				break
			}
		}
	}

	code, r = sqlPost(t, h, q(`SELECT step, step_id, title, visits, extract(epoch FROM time_spent)::int, current
		FROM workflow_run_step_times WHERE run_id = '`+run+`' AND step < 2 ORDER BY step`))
	if code != http.StatusOK || len(r.Rows) != 2 || r.Rows[0][1] != "build" || r.Rows[0][2] != "Do the work" || r.Rows[0][3] != float64(2) ||
		r.Rows[0][4] != float64(435) || r.Rows[0][5] != false || r.Rows[1][4] != float64(4020) {
		t.Errorf("step times = %d %v", code, r.Rows)
	}

	page := get(t, h, "/workflow-runs/"+run, nil).Body.String()
	for _, want := range []string{
		`<span class="spent" title="2 visits: 5m 0s, 2m 15s">7m 15s</span>`,
		`<span class="spent" title="2 visits: 3m 0s, 1h 4m">1h 7m</span>`,
		`<span class="spent" title="so far">42s so far</span>`,
		`<span class="meta">2 times</span>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("run page misses %q", want)
		}
	}
}

func TestFinishedWorkflowQueuesArchiveAndKeepsArchiveFailureSeparate(t *testing.T) {
	t.Parallel()
	for _, ending := range []string{"next", "skip", "done"} {
		t.Run(ending, func(t *testing.T) {
			t.Parallel()
			h, _ := dbServer(t)
			sendReport(t, h, wfReport())
			key := keyOf(t, h, "host-1")
			b := openStream(t, h, "host-1")
			def := workflow.Starting
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			def.Steps = def.Steps[:1]
			run := startRun(t, h, createWorkflow(t, h, def), "finish me")
			succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
			code, rows := sqlPost(t, h, q(`SELECT count(*) FROM commands WHERE kind = 'archive_workspace'`))
			if code != http.StatusOK || rows.Rows[0][0] != float64(0) {
				t.Fatal("archived an active run")
			}
			if code, msg := move(t, h, key, run, map[string]string{"move": ending, "why": "reason"}); code != http.StatusOK {
				t.Fatalf("finish: %d %s", code, msg)
			}
			code, rows = sqlPost(t, h, q(`SELECT c.kind, c.args->>'workspaceId', c.args->>'waitForAgent' FROM workflow_runs r JOIN commands c ON c.id = r.archive_command WHERE r.id = '`+run+`'`))
			if code != http.StatusOK || len(rows.Rows) != 1 {
				t.Fatalf("archive command missing: %d %+v", code, rows)
			}
			if rows.Rows[0][0] != "archive_workspace" || rows.Rows[0][1] != "w-run" || rows.Rows[0][2] != "orch-1" {
				t.Fatalf("archive: %+v", rows)
			}
			c := b.command()
			if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandFailed, Error: "archive refused"}}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			page := get(t, h, "/workflow-runs/"+run, nil)
			if !strings.Contains(page.Body.String(), "Workspace archive: failed") || !strings.Contains(page.Body.String(), "archive refused") {
				t.Fatalf("run page hides cleanup failure: %s", page.Body)
			}
			if r := readRun(t, h, run); r["status"] != "succeeded" {
				t.Fatalf("archive failure changed outcome: %v", r)
			}
			code, rows = sqlPost(t, h, q(`SELECT c.status, c.error FROM workflow_runs r JOIN commands c ON c.id = r.archive_command WHERE r.id = '`+run+`'`))
			if code != http.StatusOK || rows.Rows[0][0] != "failed" || rows.Rows[0][1] != "archive refused" {
				t.Fatalf("archive failure not readable: %+v", rows)
			}
			if code, _ := move(t, h, key, run, map[string]string{"move": ending}); code != http.StatusConflict {
				t.Fatal("finished run moved again")
			}
			code, rows = sqlPost(t, h, q(`SELECT count(*) FROM commands WHERE kind = 'archive_workspace'`))
			if code != http.StatusOK || rows.Rows[0][0] != float64(1) {
				t.Fatal("duplicate archive")
			}
		})
	}
}

func TestFailedOrchestratorStartArchivesItsPartialWorkspace(t *testing.T) {
	t.Parallel()
	h, db := dbServer(t)
	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "anything")
	c := b.command()
	if _, err := db.Owner.Exec(t.Context(), "UPDATE workflow_runs SET start_retries=3 WHERE id=$1", run); err != nil {
		t.Fatal(err)
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{
		ID: c.ID, Status: hostclient.CommandFailed, Error: "agent failed to start", Result: json.RawMessage(`{"workspaceId":"partial"}`),
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	cleanup := b.command()
	var args map[string]string
	json.Unmarshal(cleanup.Args, &args)
	if cleanup.Kind != hostclient.ArchiveWorkspaceKind || args["workspaceId"] != "partial" || args["waitForAgent"] != "" {
		t.Fatalf("cleanup = %+v", cleanup)
	}
	succeed(t, b, cleanup, `{"workspaceId":"partial"}`)
	if r := readRun(t, h, run); r["status"] != "failed" || !strings.Contains(r["error"].(string), "agent failed to start") {
		t.Fatalf("run = %v", r)
	}
}

func TestFailedWorkflowLeavesWorkspaceAndExplainsExternalCleanup(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	sendReport(t, h, wfReport())
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "fail me")
	succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
	code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": "fail", "why": "needs inspection"})
	if code != http.StatusOK || !strings.Contains(msg, "outside this workspace") || strings.Contains(msg, "archived automatically") {
		t.Fatalf("fail reply: %d %s", code, msg)
	}
	code, rows := sqlPost(t, h, q(`SELECT count(*) FROM commands WHERE kind = 'archive_workspace'`))
	if code != http.StatusOK || rows.Rows[0][0] != float64(0) {
		t.Fatal("failed run queued cleanup")
	}
}

func TestFinishedWorkflowRetainsAgentsTranscriptsAndDiffAfterArchiveReport(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rep := wfReport()
	sendReport(t, h, rep)
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "keep history")
	succeed(t, b, b.command(), `{"workspaceId":"w-app","agentId":"`+agentA1+`"}`)
	rep.Paseo.Agents = append([]hostclient.Agent(nil), rep.Paseo.Agents...)
	rep.Paseo.Agents[1].ParentID = agentA1
	rep.Paseo.Agents[2].ParentID = agentA1
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	tr := batch(true, "history", tentry(1, `{"type":"assistant_message","text":"Preserved workflow result"}`))
	if ack := b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &tr}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	child := tr
	child.AgentID = rep.Paseo.Agents[1].ID
	child.Entries = []hostclient.TranscriptEntry{tentry(1, `{"type":"assistant_message","text":"Preserved external child result"}`)}
	if ack := b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &child}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rep.Paseo.Agents = append(rep.Paseo.Agents[:1:1], rep.Paseo.Agents[2:]...)
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	diff := sampleDiff()
	if ack := b.call(hostclient.Frame{Type: hostclient.DiffFrame, Diff: &diff}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": "done"})
	if code != http.StatusOK || !strings.Contains(msg, "outside this workspace") {
		t.Fatalf("done: %d %s", code, msg)
	}
	succeed(t, b, b.command(), `{"workspaceId":"w-app"}`)
	rep.Paseo.Workspaces = nil
	rep.Paseo.Agents = nil
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	} // later reports must retain the history too
	page := get(t, h, "/workflow-runs/"+run, nil)
	for _, a := range wfReport().Paseo.Agents {
		if !strings.Contains(page.Body.String(), `/hosts/host-1/agents/`+a.ID) {
			t.Errorf("run lost agent %s", a.ID)
		}
	}
	page = get(t, h, "/hosts/host-1/agents/"+agentA1, nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Preserved workflow result") {
		t.Fatalf("transcript lost: %d", page.Code)
	}
	if strings.Contains(page.Body.String(), `id="archive"`) || strings.Contains(page.Body.String(), `id="chat"`) || strings.Contains(page.Body.String(), `src="/attachments.js"`) || !strings.Contains(page.Body.String(), "archived with its workflow run") {
		t.Error("history transcript is not read-only")
	}
	for _, kind := range []string{"archive_agent", "cancel_agent", "rename_agent", "send_message"} {
		args := map[string]string{"agentId": agentA1}
		if kind == "rename_agent" {
			args["title"] = "new name"
		}
		if kind == "send_message" {
			// An image reference must not bypass the archived-session guard or resolve uploads
			// before that guard runs (this reference deliberately has no stored image).
			args["text"] = "restart [attachment:00000000-0000-4000-8000-000000000001]"
		}
		body, _ := json.Marshal(map[string]any{"kind": kind, "args": args})
		rec := call(t, h, http.MethodPost, "/api/hosts/host-1/commands", string(body), sameOriginFetch)
		if rec.Code != http.StatusConflict {
			t.Errorf("historical %s accepted: %d %s", kind, rec.Code, rec.Body)
		}
	}
	if strings.Contains(get(t, h, "/hosts", nil).Body.String(), `/hosts/host-1/agents/`+agentA1+`"`) {
		t.Fatal("archived agent appears in live fleet")
	}
	childPage := get(t, h, "/hosts/host-1/agents/"+wfReport().Paseo.Agents[1].ID, nil)
	if childPage.Code != http.StatusOK || !strings.Contains(childPage.Body.String(), "Preserved external child result") {
		t.Fatal("lost child archived before workflow finished")
	}
	late := tr
	late.Replace = false
	late.Entries = []hostclient.TranscriptEntry{tentry(2, `{"type":"assistant_message","text":"Late final batch"}`)}
	if ack := b.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &late}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	code, diffs := sqlPost(t, h, q(`SELECT path FROM workspace_diff_files WHERE workspace_id = 'w-app'`))
	if code != http.StatusOK || len(diffs.Rows) != 1 || diffs.Rows[0][0] != "login.go" {
		t.Fatalf("lost run diff: %+v", diffs)
	}
	code, rows := sqlPost(t, h, q(`SELECT count(*) FROM transcript_entries WHERE text = 'Preserved workflow result'`))
	if code != http.StatusOK || rows.Rows[0][0] != float64(1) {
		t.Fatalf("SQL lost transcript: %+v", rows)
	}
	ts := h.(*testServer)
	bob := extraAccountFor(t, ts, "bob")
	asBob := sessionFor(t, ts.store, bob)
	for _, table := range []string{"workflow_run_agents", "recorded_agents", "recorded_workspaces", "recorded_workspace_status", "archived_workflow_agents", "transcript_entries", "workspace_diffs"} {
		rec := call(t, h, http.MethodGet, "/api/sql?q=SELECT+count(*)+FROM+"+table, "", nil, asBob)
		if !strings.Contains(rec.Body.String(), `"rows":[[0]]`) {
			t.Errorf("history leaked through %s: %s", table, rec.Body)
		}
	}

}

func TestEndedWorkflowStopsCapturingHistory(t *testing.T) {
	t.Parallel()
	for _, ending := range []string{"fail", "done"} {
		t.Run(ending, func(t *testing.T) {
			t.Parallel()
			h, d := dbServer(t)
			rep := wfReport()
			sendReport(t, h, rep)
			b := openStream(t, h, "host-1")
			def := workflow.Starting
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			run := startRun(t, h, createWorkflow(t, h, def), "bounded history")
			succeed(t, b, b.command(), `{"workspaceId":"w-app","agentId":"`+agentA1+`"}`)
			if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			if code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": ending, "why": "inspect"}); code != http.StatusOK {
				t.Fatalf("finish %d %s", code, msg)
			}
			if ending == "done" {
				succeed(t, b, b.command(), `{"workspaceId":"w-app"}`)
			}
			var before string
			if err := d.Owner.QueryRow(t.Context(), "SELECT max(captured_at)::text FROM workflow_run_agents WHERE run_id=$1", run).Scan(&before); err != nil {
				t.Fatal(err)
			}
			rep.Paseo.Agents = append(append([]hostclient.Agent{}, rep.Paseo.Agents...), hostclient.Agent{ID: "later-agent", WorkspaceID: "w-app", ParentID: agentA1, Title: "Later work"})
			if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			var after string
			var pinned int
			if err := d.Owner.QueryRow(t.Context(), "SELECT max(captured_at)::text,count(*) FILTER (WHERE agent_id='later-agent') FROM workflow_run_agents WHERE run_id=$1", run).Scan(&after, &pinned); err != nil {
				t.Fatal(err)
			}
			if page := get(t, h, "/workflow-runs/"+run, nil); strings.Contains(page.Body.String(), "/agents/later-agent") {
				t.Error("ended run lists later work")
			}
			if before != after || pinned != 0 {
				t.Fatalf("ended run kept capturing: before %s after %s new agents %d", before, after, pinned)
			}
		})
	}
}

func TestArchiveStatusUsesNeutralStyleUnlessFailed(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"queued", "sent", "running", "succeeded", "failed", "expired"} {
		rec := httptest.NewRecorder()
		renderWorkflows(rec, "run", map[string]any{"Run": runRow{Status: "succeeded"}, "Now": t0, "ArchiveStatus": status, "Agents": []agentRow{}})
		class := "banner note"
		if status == "failed" || status == "expired" {
			class = "banner"
		}
		if !strings.Contains(rec.Body.String(), `<p class="`+class+`">Workspace archive: `+status) {
			t.Errorf("wrong archive style for %s", status)
		}
	}
}

// patientReads gives a test's server streamWait, not the read-only role's 10 seconds, for each
// statement a page or the SQL API runs: enough on a machine so loaded that a small query takes
// that long. A query that hangs or fails still fails the test, with its error.
func patientReads(t *testing.T, d dbtest.DB) func(*Config) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(d.ReadonlyURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 4
	// a connection's own setting wins over its role's; the account's pool copies this one's
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(streamWait.Milliseconds(), 10)
	p, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return func(c *Config) { c.Readonly, c.SQLTimeout = p, streamWait }
}

// agentsCard is the Agents card of a run's page. The rest of the page links to the orchestrator
// too, whatever the card lists.
func agentsCard(t *testing.T, page string) string {
	t.Helper()
	_, card, ok := strings.Cut(page, `id="run-agents"`)
	card, _, closed := strings.Cut(card, "</section>")
	if !ok || !closed {
		t.Fatalf("the run page has no whole Agents card: %d bytes", len(page))
	}
	return card
}

func TestLegacyFinishedRunKeepsLiveAgentLinksAndBackfillsHistory(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"succeeded", "failed", "canceled"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			d := dbtest.New(t)
			h := newServer(t, d, d.Owner, "v", patientReads(t, d))
			rep := wfReport()
			rep.Paseo.Agents = append([]hostclient.Agent{}, rep.Paseo.Agents...)
			rep.Paseo.Agents[1].ParentID = agentA1
			rep.Paseo.Agents[2].ParentID = agentA1
			sendReport(t, h, rep)
			b := openStream(t, h, "host-1")
			def := workflow.Starting
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			run := startRun(t, h, createWorkflow(t, h, def), "legacy history")
			succeed(t, b, b.command(), `{"workspaceId":"w-app","agentId":"`+agentA1+`"}`)
			if _, err := d.Owner.Exec(t.Context(), "UPDATE workflow_runs SET status=$2,finished_at=now() WHERE id=$1", run, status); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Owner.Exec(t.Context(), "DELETE FROM workflow_run_agents WHERE run_id=$1", run); err != nil {
				t.Fatal(err)
			}
			rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "later-legacy-agent", WorkspaceID: "w-app", ParentID: agentA1, CreatedAt: time.Now().Add(time.Hour)})
			if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			card := agentsCard(t, okPage(t, h, "/workflow-runs/"+run))
			for _, a := range wfReport().Paseo.Agents {
				if !strings.Contains(card, "/agents/"+a.ID) {
					t.Errorf("legacy %s lost agent %s", status, a.ID)
				}
			}
			if strings.Contains(card, "/agents/later-legacy-agent") {
				t.Error("legacy fallback includes later work")
			}
			if _, err := d.Owner.Exec(t.Context(), "DELETE FROM schema_migrations WHERE version='0021_workflow_history_upgrade'"); err != nil {
				t.Fatal(err)
			}
			if err := db.Migrate(t.Context(), d.Owner); err != nil {
				t.Fatal(err)
			}
			code, rows := sqlPost(t, h, q(`SELECT count(*) FROM workflow_run_agents WHERE run_id='`+run+`'`))
			if code != http.StatusOK || rows.Rows[0][0] != float64(3) {
				t.Fatalf("legacy backfill missing or includes later work: %d %+v", code, rows)
			}
			rep.Paseo.Workspaces = nil
			rep.Paseo.Agents = nil
			if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
				t.Fatal(ack.Error)
			}
			card = agentsCard(t, okPage(t, h, "/workflow-runs/"+run))
			for _, a := range wfReport().Paseo.Agents {
				if !strings.Contains(card, "/agents/"+a.ID) {
					t.Errorf("backfilled run lost %s", a.ID)
				}
			}
		})
	}
}

// A run page the server cannot build answers with the error and logs it: a page's 500 was
// otherwise seen only by whoever loaded it.
func TestRunPageSaysAndLogsWhyItFailed(t *testing.T) {
	t.Parallel()
	logs := captureServerLog(t)
	h, d := dbServer(t)
	sendReport(t, h, wfReport())
	run := startRun(t, h, createWorkflow(t, h, workflow.Starting), "unreadable")
	tx, err := d.Owner.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck
	if _, err := tx.Exec(t.Context(), "LOCK TABLE workflow_run_secrets IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	answered := make(chan *httptest.ResponseRecorder, 1)
	var reading sync.WaitGroup
	reading.Go(func() { answered <- get(t, h, "/workflow-runs/"+run, nil) })
	defer func() { // get logs to t, so it must return before a failed test ends
		_ = tx.Rollback(context.Background())
		reading.Wait()
	}()
	// cancel the page's query once it waits on the lock, as statement_timeout would after 10s
	var rec *httptest.ResponseRecorder
	for deadline := time.Now().Add(streamWait); rec == nil; {
		if time.Now().After(deadline) {
			t.Fatal("the page never waited on the lock")
		}
		if _, err := d.Owner.Exec(t.Context(), `SELECT pg_cancel_backend(pid) FROM pg_locks WHERE NOT granted
			AND relation = 'workflow_run_secrets'::regclass
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`); err != nil {
			t.Fatal(err)
		}
		select {
		case rec = <-answered:
		case <-time.After(10 * time.Millisecond):
		}
	}
	const why = "ERROR: canceling statement due to user request (SQLSTATE 57014)"
	if got, want := pageProblem(rec), "status 500: "+why; got != want {
		t.Errorf("page problem %q, want %q", got, want)
	}
	if want := "run page " + run + ": " + why; !strings.Contains(logs(), want) {
		t.Errorf("the server did not log %q", want)
	}
}

func TestDaemonGapDoesNotMakeWorkflowAgentsReadOnly(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rep := wfReport()
	sendReport(t, h, rep)
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "gap")
	succeed(t, b, b.command(), `{"workspaceId":"w-app","agentId":"`+agentA1+`"}`)
	// First live report, then a daemon outage: metadata must survive without implying archival.
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rep.Paseo.Connected = false
	rep.Paseo.Agents = nil
	rep.Paseo.Workspaces = nil
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rec := call(t, h, http.MethodPost, "/api/hosts/host-1/commands", `{"kind":"send_message","args":{"agentId":"`+agentA1+`","text":"continue"}}`, sameOriginFetch)
	if rec.Code != http.StatusAccepted {
		t.Errorf("daemon gap treated as archival: %d %s", rec.Code, rec.Body)
	}
	page := get(t, h, "/hosts/host-1/agents/"+agentA1, nil)
	if !strings.Contains(page.Body.String(), `id="chat"`) {
		t.Error("daemon gap hid live agent controls")
	}
	if r := readRun(t, h, run); r["status"] != "running" {
		t.Fatalf("outage changed run: %v", r)
	}
	rep.Paseo.Connected = true // now the daemon confirms the agent is gone
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rep.Paseo.Connected = false // a later outage must not erase that confirmation
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rec = call(t, h, http.MethodPost, "/api/hosts/host-1/commands", `{"kind":"send_message","args":{"agentId":"`+agentA1+`","text":"restart"}}`, sameOriginFetch)
	if rec.Code != http.StatusConflict {
		t.Fatalf("confirmed archive became writable during outage: %d", rec.Code)
	}
}

func TestSuccessfulArchiveStaysReadOnlyBeforeNextConnectedReport(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	rep := wfReport()
	sendReport(t, h, rep)
	b := openStream(t, h, "host-1")
	def := workflow.Starting
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	run := startRun(t, h, createWorkflow(t, h, def), "archived before outage")
	succeed(t, b, b.command(), `{"workspaceId":"w-app","agentId":"`+agentA1+`"}`)
	if code, msg := move(t, h, keyOf(t, h, "host-1"), run, map[string]string{"move": "done"}); code != http.StatusOK {
		t.Fatalf("done: %d %s", code, msg)
	}
	succeed(t, b, b.command(), `{"workspaceId":"w-app"}`)
	rep.Paseo.Connected = false
	rep.Paseo.Agents = nil
	rep.Paseo.Workspaces = nil
	if ack := b.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	rec := call(t, h, http.MethodPost, "/api/hosts/host-1/commands", `{"kind":"send_message","args":{"agentId":"`+agentA1+`","text":"restart"}}`, sameOriginFetch)
	if rec.Code != http.StatusConflict {
		t.Errorf("successful archive became writable: %d", rec.Code)
	}
	page := get(t, h, "/hosts/host-1/agents/"+agentA1, nil)
	if strings.Contains(page.Body.String(), `id="chat"`) {
		t.Error("successful archive shows chat during outage")
	}
}

// TestDeletingAWorkflowKeepsItsRuns: a deleted workflow leaves the list, the editor and the task
// picker, and cannot be edited, chosen or run; its finished runs stay readable. A workflow with a
// run still going is not deleted until that run ends.
func TestDeletingAWorkflowKeepsItsRuns(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	ts := h.(*testServer)
	sendReport(t, h, wfReport())
	keep := createWorkflow(t, h, workflow.Starting)
	wf := createWorkflow(t, h, workflow.Starting)
	if rec := call(t, h, http.MethodPut, "/api/workflows/"+wf+"/default", `{"default":true}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("set default = %d", rec.Code)
	}
	run := startRun(t, h, wf, "Delete me later")
	path := "/api/workflows/" + wf

	// a run still going holds the workflow
	if rec := call(t, h, http.MethodDelete, path, "", sameOriginFetch); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "cancel") {
		t.Fatalf("delete with a live run = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}

	// only its own account, from the same origin, signed in
	bob := extraAccountFor(t, ts, "bob")
	if rec := call(t, h, http.MethodDelete, path, "", sameOriginFetch, sessionFor(t, ts.store, bob)); rec.Code != http.StatusNotFound {
		t.Errorf("bob deleted someone's workflow: %d", rec.Code)
	}
	if rec := call(t, anon(h), http.MethodDelete, path, "", sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous delete: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodDelete, path, "", map[string]string{"Content-Type": "application/json", "Origin": "https://other.example.com"}); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin delete: %d", rec.Code)
	}
	for _, id := range []string{"bad-id", "00000000-0000-4000-8000-000000000000"} {
		if rec := call(t, h, http.MethodDelete, "/api/workflows/"+id, "", sameOriginFetch); rec.Code != http.StatusNotFound {
			t.Errorf("delete %s = %d", id, rec.Code)
		}
	}

	if rec := call(t, h, http.MethodDelete, path, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, http.MethodDelete, path, "", sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Errorf("deleted twice: %d", rec.Code)
	}

	// readable with SQL: when it was deleted, and it is no longer the default
	code, rows := sqlPost(t, h, q("SELECT deleted_at IS NOT NULL, is_default FROM workflows WHERE id = '"+wf+"'"))
	if code != http.StatusOK || len(rows.Rows) != 1 || rows.Rows[0][0] != true || rows.Rows[0][1] != false {
		t.Fatalf("deleted workflow through SQL: %d %+v", code, rows)
	}
	if r := readRun(t, h, run); r["status"] != "canceled" {
		t.Errorf("run = %v", r)
	}

	// it can no longer be edited, chosen or run
	if rec := call(t, h, http.MethodPut, path, wfBody(t, "back", workflow.Starting), sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Errorf("edit deleted: %d", rec.Code)
	}
	if rec := call(t, h, http.MethodPut, path+"/default", `{"default":true}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Errorf("default deleted: %d", rec.Code)
	}
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": "x"})
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Errorf("run deleted: %d", rec.Code)
	}

	// pages: gone from the list and the editor; its run is still there, without a link to it
	if rec := get(t, h, "/workflows/"+wf, nil); rec.Code != http.StatusNotFound {
		t.Errorf("editor of deleted = %d", rec.Code)
	}
	list := get(t, h, "/workflows", nil).Body.String()
	if strings.Contains(list, `href="/workflows/`+wf+`"`) || strings.Contains(list, `value="`+wf+`"`) {
		t.Error("the list still offers the deleted workflow")
	}
	if !strings.Contains(list, `href="/workflows/`+keep+`"`) || !strings.Contains(list, "Delete me later") {
		t.Error("the list lost the other workflow or the deleted one's run")
	}
	rp := get(t, h, "/workflow-runs/"+run, nil)
	if rp.Code != http.StatusOK || strings.Contains(rp.Body.String(), `href="/workflows/`+wf+`"`) || !strings.Contains(rp.Body.String(), "(deleted)") {
		t.Errorf("run page of a deleted workflow = %d", rp.Code)
	}

	// the pages offer Delete, behind a confirmation, through the API
	for _, tc := range []struct {
		page   string
		script string
		bundle []byte
	}{
		{list, `src="/workflows_list.js"`, workflowsListJS},
		{get(t, h, "/workflows/"+keep, nil).Body.String(), `src="/workflows_editor.js"`, workflowsEditorJS},
	} {
		if !strings.Contains(tc.page, ">Delete<") || !strings.Contains(tc.page, tc.script) ||
			!strings.Contains(string(tc.bundle), `"DELETE"`) || !strings.Contains(string(tc.bundle), "confirm(") {
			t.Error("a workflows page lacks the Delete action")
		}
	}
}

func TestMoveRepliesControlTurnLifetime(t *testing.T) {
	t.Parallel()
	for _, ending := range []string{"next", "skip", "done", "fail", "ask"} {
		t.Run(ending, func(t *testing.T) {
			t.Parallel()
			h, _ := dbServer(t)
			sendReport(t, h, wfReport())
			key := keyOf(t, h, "host-1")
			b := openStream(t, h, "host-1")
			def := workflow.Starting
			def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
			def.Steps = def.Steps[:2]
			run := startRun(t, h, createWorkflow(t, h, def), "turn lifetime")
			succeed(t, b, b.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
			for _, m := range []map[string]string{{"move": "next"}, {"move": "back", "step": "build", "why": "retry"}, {"move": "skip", "why": "allowed"}} {
				code, msg := move(t, h, key, run, m)
				if code != 200 || !strings.Contains(msg, "Continue in this same turn") {
					t.Fatalf("%v: %d %s", m, code, msg)
				}
			}
			code, msg := move(t, h, key, run, map[string]string{"move": ending, "why": "reason", "note": "question"})
			if code != 200 || !strings.Contains(strings.ToLower(msg), "end your turn") || strings.Contains(msg, "Continue in this same turn") {
				t.Fatalf("ending: %d %s", code, msg)
			}
		})
	}
}

func TestWorkflowsPageStylesWaitingCalloutAndStickyInspector(t *testing.T) {
	t.Parallel()
	run := runRow{ID: "r1", Status: "waiting", Workflow: "Task", Title: "Approve deploy", CreatedAt: t0, Version: 1, Host: "host-1", Repo: "acme/app"}
	rec := httptest.NewRecorder()
	renderWorkflows(rec, "list", map[string]any{
		"Workflows": []map[string]any{{"ID": "w1", "Name": "Task", "Version": 1, "IsDefault": true, "Description": "", "Definition": workflow.Starting}},
		"Waiting":   []waitingRun{{runRow: run, Waited: "5m", Question: "Ship it?"}},
		"List":      runsPage{Runs: []runRow{run}, Page: 1, Total: 1},
		"Now":       t0,
	})
	body := rec.Body.String()
	for _, want := range []string{`class="ask-card"`, "Ship it?", "waiting 5m", "<thead>", "top: calc(var(--topbar-h) + 1rem)"} {
		if !strings.Contains(body, want) {
			t.Errorf("workflows page misses %q", want)
		}
	}
}

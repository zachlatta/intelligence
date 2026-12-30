package webtest

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

var SampleTime = time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

var SampleReport = hostclient.Report{Name: "host-1", CollectedAt: SampleTime, Version: "c1", Paseo: hostclient.PaseoStatus{
	Connected: true, Version: "0.15.3", Hostname: "host-1", PID: 3029, Listen: "0.0.0.0:6767",
	Providers: []hostclient.Provider{{Name: "claude", Available: true}, {Name: "copilot"}},
	Workspaces: []hostclient.Workspace{
		{ID: "w-app", Name: "Login fix", Kind: "worktree", Status: "running", Directory: "/w/app-login", Project: "example/app",
			Branch: "fix-login", Dirty: true, Additions: 12, Deletions: 3},
		{ID: "w-docs", Name: "Docs", Kind: "directory", Status: "done", Directory: "/w/docs", Project: "docs"},
		{ID: "w-idle", Name: "Quiet checkout", Kind: "local_checkout", Status: "done", Directory: "/w/quiet"},
	},
	Agents: []hostclient.Agent{
		{ID: "a1000000-0000-4000-8000-000000000001", WorkspaceID: "w-app", Title: "Fix the <b>login</b> page", Provider: "claude",
			Model: "claude-opus-5-5", Thinking: "medium", Status: "running", Cwd: "/w/app-login", CreatedAt: SampleTime.Add(-time.Hour)},
		{ID: "a2000000-0000-4000-8000-000000000002", WorkspaceID: "w-docs", Title: "Write notes", Provider: "codex",
			Model: "gpt-6.1-sol", Thinking: "high", Status: "idle", Cwd: "/w/docs", CreatedAt: SampleTime.Add(-2 * time.Hour)},
		{ID: "a3000000-0000-4000-8000-000000000003", WorkspaceID: "w-app", Title: "Audit", Provider: "claude",
			Model: "claude-opus-5-5", Thinking: "medium", Status: "idle", Cwd: "/w/app-login", CreatedAt: SampleTime.Add(-3 * time.Hour),
			RequiresAttention: true, AttentionReason: "finished"},
	},
}}

// WorkflowCatalog is a provider catalog with every model the workflow tests' agents use: a host
// must report a run's models to start it.
func WorkflowCatalog() []hostclient.Provider {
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

// WorkflowReport is host-1 with one repository, /w/app (its workspaces' project root).
func WorkflowReport() hostclient.Report {
	rep := SampleReport
	rep.StartRetryKeys = true
	rep.Paseo.Workspaces = append([]hostclient.Workspace(nil), SampleReport.Paseo.Workspaces...)
	rep.Paseo.Workspaces[0].ProjectRoot = "/w/app"
	rep.Paseo.Providers = WorkflowCatalog()
	return rep
}

// WorkflowBody is a workflow request for d, on host-1 unless d names a host.
func WorkflowBody(t *testing.T, name string, d workflow.Definition) string {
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

// CreateWorkflow makes the starting workflow (or d) and returns its id.
func CreateWorkflow(t *testing.T, h http.Handler, d workflow.Definition) string {
	t.Helper()
	rec := Call(t, h, http.MethodPost, "/api/workflows", WorkflowBody(t, "Task from Intelligence", d), SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflows = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	Decode(t, rec.Body.Bytes(), &out)
	if out.ID == "" || out.Version != 1 {
		t.Fatalf("created = %s", rec.Body)
	}
	return out.ID
}

func StartRun(t *testing.T, h http.Handler, wf, input string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": input})
	rec := Call(t, h, http.MethodPost, "/api/workflow-runs", string(body), SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflow-runs = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		ID string `json:"id"`
	}
	Decode(t, rec.Body.Bytes(), &out)
	if rec.Header().Get("Location") != "/workflow-runs/"+out.ID {
		t.Errorf("location = %q", rec.Header().Get("Location"))
	}
	return out.ID
}

func EnrollHost(t *testing.T, h http.Handler, c *http.Cookie, host string) string {
	t.Helper()
	rec := Call(t, h, http.MethodPost, "/api/host-enrollments", `{"host":"`+host+`"}`,
		map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("enroll %s: %d %s", host, rec.Code, rec.Body.String())
	}
	var e struct{ ID, Code, Secret string }
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatal(err)
	}
	claim := Call(t, h, http.MethodPost, "/api/host-enrollments/claim", `{"code":"`+e.Code+`"}`,
		map[string]string{"Content-Type": "application/json"}, c)
	if claim.Code != http.StatusOK {
		t.Fatalf("claim %s: %d %s", host, claim.Code, claim.Body.String())
	}
	keyRec := Call(t, h, http.MethodPost, "/api/host-enrollments/"+e.ID+"/key", "",
		map[string]string{"Authorization": "Bearer " + e.Secret})
	if keyRec.Code != http.StatusOK {
		t.Fatalf("collect key %s: %d %s", host, keyRec.Code, keyRec.Body.String())
	}
	var k struct{ Key string }
	if err := json.Unmarshal(keyRec.Body.Bytes(), &k); err != nil || k.Key == "" {
		t.Fatalf("key %s: %+v err=%v", host, k, err)
	}
	return k.Key
}

func Move(t *testing.T, h http.Handler, key, run string, m map[string]string) (int, string) {
	t.Helper()
	return MoveAny(t, h, key, run, m)
}

func NamedWorkflow(t *testing.T, h http.Handler, name, repo string) string {
	t.Helper()
	d := workflow.Starting
	d.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: repo}
	rec := Call(t, h, http.MethodPost, "/api/workflows", WorkflowBody(t, name, d), SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/workflows = %d %s", rec.Code, rec.Body)
	}
	var out struct{ ID string }
	Decode(t, rec.Body.Bytes(), &out)
	return out.ID
}

func ReadRun(t *testing.T, h http.Handler, run string) map[string]any {
	t.Helper()
	code, r := SQLPost(t, h, SQLQuery(`SELECT title, status, step, repo, branch, workspace_title, workspace_id, orchestrator_id, project_agent_id, note, error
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

func ScheduleStatus(t *testing.T, h http.Handler, id string) string {
	t.Helper()
	code, r := SQLPost(t, h, SQLQuery("SELECT status FROM workflow_schedule_status WHERE id = '"+id+"'"))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("workflow_schedule_status %s: %d %+v", id, code, r)
	}
	return r.Rows[0][0].(string)
}

func CommandsByKind(t *testing.T, b *Host, n int) map[string]hostclient.Command {
	t.Helper()
	out := map[string]hostclient.Command{}
	for range n {
		c := b.Command()
		out[c.Kind] = c
	}
	return out
}

func NextMessage(t *testing.T, host *Host) hostclient.Command {
	t.Helper()
	for range 5 {
		cmd := host.Command()
		if cmd.Kind == hostclient.SendMessageKind {
			return cmd
		}
		Succeed(t, host, cmd, `{}`)
	}
	t.Fatal("no send_message command")
	return hostclient.Command{}
}

func AskingRun(t *testing.T, h http.Handler, b *Host, wf, agent string) string {
	t.Helper()
	id := StartRun(t, h, wf, "asks owner")
	Succeed(t, b, b.Command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`"}`)
	if code, msg := Move(t, h, KeyOf(t, h, "host-1"), id, map[string]string{"move": "ask", "note": "Need input"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	Succeed(t, b, b.Command(), `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`","archivedAgents":1,"parkedAgents":["`+agent+`"]}`)
	return id
}

func ClaimAgentToken(t *testing.T, h http.Handler, key, id, secret string) (int, string) {
	t.Helper()
	rec := Call(t, h, http.MethodPost, "/api/agent-tokens/"+id+"/claim", `{"claimSecret":`+JSONQuote(secret)+`}`, HostJSON(key))
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.Token
}

func RunField(t *testing.T, h http.Handler, run, col string) any {
	t.Helper()
	code, r := SQLPost(t, h, SQLQuery("SELECT "+col+" FROM workflow_runs WHERE id = '"+run+"'"))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("run %s %s: %d %+v", run, col, code, r)
	}
	return r.Rows[0][0]
}

func StartRunOn(t *testing.T, h http.Handler, wf, input, host string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": input, "host": host})
	rec := Call(t, h, http.MethodPost, "/api/workflow-runs", string(body), SameOriginFetch)
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code == http.StatusCreated {
		return rec.Code, out.ID
	}
	return rec.Code, rec.Body.String()
}

func StartNamed(t *testing.T, h http.Handler, wf, input, host string) string {
	t.Helper()
	code, run := StartRunOn(t, h, wf, input, host)
	if code != http.StatusCreated {
		t.Fatalf("start on %s = %d %s", host, code, run)
	}
	return run
}

func RunHost(t *testing.T, h http.Handler, run string) (string, bool) {
	t.Helper()
	code, r := SQLPost(t, h, SQLQuery(`SELECT host, host_chosen FROM workflow_runs WHERE id = '`+run+`'`))
	if code != http.StatusOK || len(r.Rows) != 1 {
		t.Fatalf("run %s: %d %+v", run, code, r)
	}
	hName, _ := r.Rows[0][0].(string)
	chosen, _ := r.Rows[0][1].(bool)
	return hName, chosen
}

func StartedOrchestrator(t *testing.T, b *Host, agent string) string {
	t.Helper()
	ws := b.Command()
	var wa hostclient.CreateWorkspaceArgs
	_ = json.Unmarshal(ws.Args, &wa)
	if ws.Kind != hostclient.CreateWorkspaceKind || wa.Agent == nil {
		t.Fatalf("want the orchestrator's workspace, got %s %s", ws.Kind, ws.Args)
	}
	Succeed(t, b, ws, `{"workspaceId":"w-`+agent+`","agentId":"`+agent+`"}`)
	return wa.Agent.Prompt
}

func RunScheduleNowAPI(t *testing.T, h http.Handler, scheduleID string) string {
	t.Helper()
	rec := Call(t, h, http.MethodPost, "/api/workflow-schedules/"+scheduleID+"/run", `{}`, SameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("run schedule %s now = %d %s", scheduleID, rec.Code, rec.Body)
	}
	var out struct {
		RunID string `json:"runId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.RunID == "" {
		t.Fatalf("decode run schedule response: %v %s", err, rec.Body)
	}
	return out.RunID
}

package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// A Grimm manager tracks a run it did not request and asks to steer it; only the signed-in
// human approves or denies, through browser-session-only routes.
func TestGrimmSteerRequestIsApprovedOnlyInTheBrowser(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	stream := grimmRig(t, h)
	ctx := t.Context()

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{{ID: "implement", Kind: workflow.KindStep, Title: "Implement", Instructions: "Do the work"}}
	wfBody, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Steer test", "definition": def})
	if rec := call(t, h, "POST", "/api/workflows", string(wfBody), sameOriginFetch); rec.Code != 201 {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"watch the login fix"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"mgr-steer-1"}`)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
		if aid == "mgr-steer-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manager not recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// A run started from the board, not by Grimm.
	var wfID string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM workflows WHERE name = 'Factory Task'`).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	if rec := call(t, h, "POST", "/api/workflow-runs", `{"workflowId":"`+wfID+`","input":"Fix the login page"}`, sameOriginFetch); rec.Code != 201 && rec.Code != 202 {
		t.Fatalf("start run: %d %s", rec.Code, rec.Body)
	}
	var runID string
	if err := d.Owner.QueryRow(ctx, `SELECT id::text FROM workflow_runs ORDER BY created_at DESC LIMIT 1`).Scan(&runID); err != nil {
		t.Fatal(err)
	}

	agentHeaders := map[string]string{"Authorization": "Bearer " + keyOf(t, h, "host-1"), grimm.AgentHeader: "mgr-steer-1"}
	agent := func(c grimm.Call) (int, string) {
		b, _ := json.Marshal(c)
		rec := call(t, anon(h), "POST", grimm.AgentPath, string(b), agentHeaders)
		return rec.Code, rec.Body.String()
	}
	if code, body := agent(grimm.Call{Verb: "workflow", Args: []string{"track", runID}}); code != 200 || !strings.Contains(body, "tracking") {
		t.Fatalf("track: %d %s", code, body)
	}
	if code, body := agent(grimm.Call{Verb: "workflow", Args: []string{"input", runID}, Text: "hi"}); code != http.StatusForbidden {
		t.Fatalf("tracked input: %d %s, want 403", code, body)
	}
	if code, body := agent(grimm.Call{Verb: "workflow", Args: []string{"steer", runID}, Reason: "Zach asked me to own it"}); code != 200 || !strings.Contains(body, "pending") {
		t.Fatalf("steer: %d %s", code, body)
	}
	var linkID int64
	if err := d.Owner.QueryRow(ctx, `SELECT id FROM grimm_workflow_runs WHERE session_id = $1 AND run_id = $2`, created.ID, runID).Scan(&linkID); err != nil {
		t.Fatal(err)
	}
	lid := strconv.FormatInt(linkID, 10)
	base := "/api/grimm/sessions/" + created.ID + "/run-links/" + lid

	// The link and its card are readable through /api/sql.
	sqlBody, _ := json.Marshal(map[string]string{"query": "SELECT mode, link_status FROM grimm_workflow_run_status WHERE link_id = " + lid})
	if rec := call(t, h, "POST", "/api/sql", string(sqlBody), sameOriginFetch); rec.Code != 200 || !strings.Contains(rec.Body.String(), "pending") {
		t.Fatalf("sql link = %d %s", rec.Code, rec.Body)
	}

	// Not with the host's key, not signed out, not cross-site.
	if rec := call(t, anon(h), "POST", base+"/approve", `{}`, agentHeaders); rec.Code != http.StatusUnauthorized {
		t.Fatalf("approve with host key = %d %s, want 401", rec.Code, rec.Body)
	}
	if rec := call(t, h, "POST", base+"/approve", `{}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site approve = %d, want 403", rec.Code)
	}
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/run-links/nope/approve", `{}`, sameOriginFetch); rec.Code != http.StatusNotFound {
		t.Fatalf("bad link id = %d, want 404", rec.Code)
	}
	if code, body := agent(grimm.Call{Verb: "workflow", Args: []string{"approve", lid}}); code != http.StatusForbidden {
		t.Fatalf("agent approve = %d %s, want 403", code, body)
	}

	if rec := call(t, h, "POST", base+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	var mode, status string
	_ = d.Owner.QueryRow(ctx, `SELECT mode, link_status FROM grimm_workflow_runs WHERE id = $1`, linkID).Scan(&mode, &status)
	if mode != "steer" || status != "active" {
		t.Fatalf("after approve = %s/%s", mode, status)
	}
	if rec := call(t, h, "POST", base+"/deny", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Fatalf("deny after approve = %d %s, want 409", rec.Code, rec.Body)
	}
	if code, body := agent(grimm.Call{Verb: "workflow", Args: []string{"untrack", runID}}); code != 200 {
		t.Fatalf("untrack: %d %s", code, body)
	}
	if code, body := agent(grimm.Call{Verb: "workflow", Args: []string{"steer", runID}}); code != 200 {
		t.Fatalf("steer again: %d %s", code, body)
	}
	if rec := call(t, h, "POST", base+"/deny", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("deny = %d %s", rec.Code, rec.Body)
	}
	_ = d.Owner.QueryRow(ctx, `SELECT mode, link_status FROM grimm_workflow_runs WHERE id = $1`, linkID).Scan(&mode, &status)
	if mode != "watch" || status != "denied" {
		t.Fatalf("after deny = %s/%s", mode, status)
	}

	// The page streams and follows the tracked run until the session untracks it.
	shown := func() (followed []string, rows string) {
		t.Helper()
		followed, err := grimmFollowedRunIDs(ctx, d.Owner, created.ID)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		last := ""
		if err := grimmSendWorkflowRuns(ctx, d.Owner, w, w, created.ID, "", &last); err != nil {
			t.Fatal(err)
		}
		return followed, w.Body.String()
	}
	if followed, rows := shown(); len(followed) != 1 || !strings.Contains(rows, runID) {
		t.Fatalf("before untrack: followed %v, rows %s", followed, rows)
	}
	if code, body := agent(grimm.Call{Verb: "workflow", Args: []string{"untrack", runID}}); code != 200 {
		t.Fatalf("untrack: %d %s", code, body)
	}
	if followed, rows := shown(); len(followed) != 0 || strings.Contains(rows, runID) {
		t.Fatalf("after untrack: followed %v, rows %s", followed, rows)
	}
}

// The steer card renders Approve/Deny for a pending link (with the current steerer named), joins
// the Needs-you tray, and shows the outcome once decided.
func TestGrimmSteerCardJS(t *testing.T) {
	t.Parallel()
	runBunTest(t, "ts/grimm_runs_cards.test.ts", "steer cards")
}

// TestVerifyGrimmSteerCardBrowser renders a pending steer request (another session steers the run
// now) in a real headless browser from throwaway data, and has the script approve it.
// Skipped unless GRIMM_STEER_BROWSER_SCRIPT is set (a Python Playwright script: url, cookie name,
// cookie value, output path).
func TestVerifyGrimmSteerCardBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_STEER_BROWSER_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_STEER_BROWSER_SCRIPT not set")
	}
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	stream := grimmRig(t, h)
	ctx := t.Context()

	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "implement", Kind: workflow.KindStep, Title: "Implement", Instructions: "Do the work"},
		{ID: "verify", Kind: workflow.KindGate, Title: "Verify", Instructions: "Check it"},
	}
	wfBody, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Build and verify", "definition": def})
	if rec := call(t, h, "POST", "/api/workflows", string(wfBody), sameOriginFetch); rec.Code != 201 {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	newSession := func(title, first, agent string) string {
		t.Helper()
		rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5,"title":"`+title+`"}`, sameOriginFetch)
		if rec.Code != 201 {
			t.Fatalf("create session: %d %s", rec.Code, rec.Body)
		}
		var created struct{ ID string }
		_ = json.Unmarshal(rec.Body.Bytes(), &created)
		next := func(kind string) hostclient.Command {
			t.Helper()
			for {
				c := stream.command()
				if c.Kind == kind {
					return c
				}
				succeed(t, stream, c, `{}`)
			}
		}
		succeed(t, stream, next("create_workspace"), `{"workspaceId":"w-app"}`)
		if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"`+first+`"}`, sameOriginFetch); rec.Code != 202 {
			t.Fatalf("post message: %d %s", rec.Code, rec.Body)
		}
		succeed(t, stream, next("create_agent"), `{"agentId":"`+agent+`"}`)
		deadline := time.Now().Add(5 * time.Second)
		for {
			var aid string
			_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
			if aid == agent {
				return created.ID
			}
			if time.Now().After(deadline) {
				t.Fatal("manager not recorded")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	hostKey := keyOf(t, h, "host-1")
	agent := func(id string, c grimm.Call) {
		t.Helper()
		b, _ := json.Marshal(c)
		if rec := call(t, anon(h), "POST", grimm.AgentPath, string(b), map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: id}); rec.Code != 200 {
			t.Fatalf("%v: %d %s", c.Args, rec.Code, rec.Body)
		}
	}

	newSession("Login fix", "Fix the login page", "mgr-login")
	follow := newSession("Release follow-up", "Take over the login run and add the release note", "mgr-release")
	agent("mgr-login", grimm.Call{Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task", Summary: "Fix the login redirect", Repo: "/w/app", Text: "Fix the login redirect loop."})
	var propID string
	_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE proposal_id IS NOT NULL`).Scan(&propID)
	if rec := call(t, h, "POST", "/api/workflow-proposals/"+propID+"/approve", `{}`, sameOriginFetch); rec.Code != 200 {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	var runID string
	_ = d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, propID).Scan(&runID)
	_, _ = d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-1', title = 'Fix the login redirect' WHERE id = $1`, runID)

	agent("mgr-release", grimm.Call{Verb: "workflow", Args: []string{"steer", runID}, Reason: "Add the release note to this run before it verifies"})
	msg := fmt.Sprintf("I asked to steer run `%s`; the Login fix session steers it now. Approve below and I will send it the release-note change.", runID[:8])
	item, _ := json.Marshal(map[string]any{"type": "assistant_message", "text": msg})
	_, _ = d.Owner.Exec(ctx, `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'mgr-release', 'ep-1', now())
		ON CONFLICT (host, agent_id) DO UPDATE SET synced_at = now()`)
	_, _ = d.Owner.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item, at)
		VALUES ('host-1', 'mgr-release', 1, 1, $1::jsonb, now() + interval '5 seconds')`, string(item))

	srv := serve(t, h)
	c := h.(*testServer).cookie
	out := os.Getenv("GRIMM_WHATSNEW_SHOT")
	if out == "" {
		out = t.TempDir() + "/steer.gif"
	}
	cmd := exec.CommandContext(ctx, "python3", script, srv.URL+"/grimm/"+follow, c.Name, c.Value, out)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	fmt.Println(string(b))
	if err != nil {
		t.Fatalf("browser check failed: %v", err)
	}
	var mode, status string
	_ = d.Owner.QueryRow(ctx, `SELECT mode, link_status FROM grimm_workflow_runs WHERE session_id = $1`, follow).Scan(&mode, &status)
	if mode != "steer" || status != "active" {
		t.Fatalf("after the browser approved: %s/%s", mode, status)
	}
}

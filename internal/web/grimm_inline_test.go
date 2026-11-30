package web

import (
	"encoding/json"
	"fmt"
	"net/http"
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

func TestGrimmInlineEditDenyAskSignoffSecretPrefillAndRefusals(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	stream := grimmRig(t, h)
	ctx := t.Context()

	// Create a workflow with a build step and a requireHumanSignoff step.
	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "implement", Kind: workflow.KindStep, Title: "Implement", Instructions: "Do the work"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach sign-off", Instructions: "Ask Zach", RequireHumanSignoff: true},
	}
	wfBodyJSON, _ := json.Marshal(map[string]any{"name": "Factory Inline", "description": "Inline flow", "definition": def})
	if rec := call(t, h, "POST", "/api/workflows", string(wfBodyJSON), sameOriginFetch); rec.Code != 201 {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}

	// Start a Grimm session and manager.
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID, URL string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"propose Factory Inline"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"mgr-inline-1"}`)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
		if aid == "mgr-inline-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manager agent never recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}
	hostKey := keyOf(t, h, "host-1")
	agentHeaders := map[string]string{
		"Authorization":   "Bearer " + hostKey,
		grimm.AgentHeader: "mgr-inline-1",
	}

	// 1. Grimm requests proposal #1 and prefills suggested edits.
	reqBody, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Inline",
		Summary: "Initial summary", Repo: "/w/app", Text: "Initial brief",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(reqBody), agentHeaders); rec.Code != 200 {
		t.Fatalf("agent workflow request: %d %s", rec.Code, rec.Body)
	}
	var prop1 string
	if err := d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, created.ID).Scan(&prop1); err != nil {
		t.Fatalf("prop1: %v", err)
	}

	pfBody, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"prefill", prop1},
		Summary: "Tighter summary", Repo: "/w/app", Note: "Narrowed to auth package", Text: "Tighter brief",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(pfBody), agentHeaders); rec.Code != 200 {
		t.Fatalf("agent prefill proposal: %d %s", rec.Code, rec.Body)
	}
	var prefillID string
	if err := d.Owner.QueryRow(ctx, `SELECT proposal_prefill->>'id' FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).Scan(&prefillID); err != nil || prefillID == "" {
		t.Fatalf("proposal_prefill id = %q, err = %v", prefillID, err)
	}

	// 2. Host key / Grimm agent MUST be refused on all human-only browser routes.
	hostOnly := map[string]string{"Authorization": "Bearer " + hostKey, "Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}
	for _, tc := range []struct{ method, path, body string }{
		{"PUT", "/api/grimm/sessions/" + created.ID + "/workflow-requests/" + prop1, `{"input":"x","summary":"y"}`},
		{"POST", "/api/grimm/sessions/" + created.ID + "/workflow-prefills/" + prefillID + "/dismiss", `{}`},
		{"POST", "/api/workflow-proposals/" + prop1 + "/approve", `{}`},
		{"POST", "/api/workflow-proposals/" + prop1 + "/reject", `{"reason":"nope"}`},
	} {
		if rec := call(t, anon(h), tc.method, tc.path, tc.body, hostOnly); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with host key = %d, want 401/403", tc.method, tc.path, rec.Code)
		}
	}
	// Agent CLI calls to approve/reject/deny/signoff/reply must return 403.
	for _, verb := range []string{"approve", "reject", "deny", "signoff", "reply"} {
		b, _ := json.Marshal(grimm.Call{Verb: "workflow", Args: []string{verb, prop1}, Text: "x"})
		if rec := call(t, anon(h), "POST", grimm.AgentPath, string(b), agentHeaders); rec.Code != http.StatusForbidden {
			t.Fatalf("agent workflow %s = %d %s, want 403", verb, rec.Code, rec.Body)
		}
	}

	// 3. Browser dismisses prefill, tests legacy repo preservation + explicit repo clear, then edits and denies with reason.
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/workflow-prefills/"+prefillID+"/dismiss", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("dismiss prefill: %d %s", rec.Code, rec.Body)
	}
	// Simulate pre-migration row: stored repo='', brief starts with "Repo: /w/app".
	if _, err := d.Owner.Exec(ctx, `UPDATE grimm_workflow_runs SET repo = '' WHERE proposal_id = $1`, prop1); err != nil {
		t.Fatalf("clear legacy repo col: %v", err)
	}
	// Partial PUT (omitting repo) must keep "Repo: /w/app" in brief and backfill repo.
	if rec := call(t, h, "PUT", "/api/grimm/sessions/"+created.ID+"/workflow-requests/"+prop1,
		`{"summary":"Summary tweak","input":"Repo: /w/app\n\nInitial brief","host":"host-1"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("legacy repo preserve edit: %d %s", rec.Code, rec.Body)
	}
	var legacyRepo, legacyInput string
	_ = d.Owner.QueryRow(ctx, `SELECT repo, input FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).Scan(&legacyRepo, &legacyInput)
	if legacyRepo != "/w/app" || !strings.HasPrefix(legacyInput, "Repo: /w/app\n\n") {
		t.Fatalf("legacy edit lost repo: repo=%q input=%q", legacyRepo, legacyInput)
	}
	// Explicit repo="" clear must clear BOTH stored repo and brief's Repo: line.
	if rec := call(t, h, "PUT", "/api/grimm/sessions/"+created.ID+"/workflow-requests/"+prop1,
		`{"summary":"No repo","input":"Repo: /w/app\n\nInitial brief","repo":"","host":"host-1"}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("clear repo edit: %d %s", rec.Code, rec.Body)
	}
	var clearedRepo, clearedInput string
	_ = d.Owner.QueryRow(ctx, `SELECT repo, input FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).Scan(&clearedRepo, &clearedInput)
	if clearedRepo != "" || strings.HasPrefix(strings.ToLower(clearedInput), "repo:") || clearedInput != "Initial brief" {
		t.Fatalf("clear repo out of sync: repo=%q input=%q", clearedRepo, clearedInput)
	}
	editPayload := `{"summary":"Updated summary","input":"Updated brief","repo":"/w/app","host":"host-1"}`
	if rec := call(t, h, "PUT", "/api/grimm/sessions/"+created.ID+"/workflow-requests/"+prop1, editPayload, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("inline edit: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, "POST", "/api/workflow-proposals/"+prop1+"/reject", `{"reason":"Needs tighter scope"}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("reject with reason: %d %s", rec.Code, rec.Body)
	}
	var gotSum, gotReason string
	if err := d.Owner.QueryRow(ctx, `SELECT summary, reject_reason FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop1).Scan(&gotSum, &gotReason); err != nil {
		t.Fatalf("query rejected: %v", err)
	}
	if gotSum != "Updated summary" || gotReason != "Needs tighter scope" {
		t.Fatalf("summary=%q reject_reason=%q", gotSum, gotReason)
	}

	// 4. Proposal #2 approved -> test inline clarification, sign-off (send back + approve), and secret ask!
	reqBody2, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Inline",
		Summary: "Ship feature", Text: "Build it",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(reqBody2), agentHeaders); rec.Code != 200 {
		t.Fatalf("request #2: %d %s", rec.Code, rec.Body)
	}
	var prop2 string
	_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id <> $2`, created.ID, prop1).Scan(&prop2)
	if rec := call(t, h, "POST", "/api/workflow-proposals/"+prop2+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve prop2: %d %s", rec.Code, rec.Body)
	}
	var runID string
	_ = d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop2).Scan(&runID)
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-inline' WHERE id = $1`, runID); err != nil {
		t.Fatalf("set running: %v", err)
	}

	moveHeaders := map[string]string{"Authorization": "Bearer " + hostKey}
	// 4a. Clarification ask -> Grimm prefills -> browser sends answer.
	if rec := call(t, anon(h), "POST", "/api/workflow-runs/"+runID+"/moves", `{"move":"ask","note":"Pick option A or B?"}`, moveHeaders); rec.Code != 200 {
		t.Fatalf("ask clarification: %d %s", rec.Code, rec.Body)
	}
	pfAsk, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"prefill", runID}, Recommend: "answer", Note: "A is simpler", Text: "Go with option A.",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(pfAsk), agentHeaders); rec.Code != 200 {
		t.Fatalf("prefill ask: %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, h, "POST", "/api/workflow-runs/"+runID+"/reply", `{"text":"Go with option A."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("browser reply clarification: %d %s", rec.Code, rec.Body)
	}

	// 4b. Secret ask -> pending_secrets exposed on grimm_workflow_run_status -> browser submits secret -> value NEVER in events/messages/status!
	if rec := call(t, anon(h), "POST", "/api/workflow-runs/"+runID+"/moves",
		`{"move":"ask","note":"Need deploy token","secrets":[{"name":"DEPLOY_TOKEN","purpose":"Push release","username":"bot"}]}`, moveHeaders); rec.Code != 200 {
		t.Fatalf("ask secret: %d %s", rec.Code, rec.Body)
	}
	var secRaw []byte
	if err := d.Owner.QueryRow(ctx, `SELECT pending_secrets FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop2).Scan(&secRaw); err != nil {
		t.Fatalf("pending_secrets: %v", err)
	}
	var pending []struct {
		ID, Name, Purpose, Username string
		Multiline                   bool
	}
	if err := json.Unmarshal(secRaw, &pending); err != nil || len(pending) != 1 || pending[0].Name != "DEPLOY_TOKEN" {
		t.Fatalf("pending_secrets = %s, err = %v", string(secRaw), err)
	}
	secretVal := "super-secret-value-xyz-98765"
	secBody, _ := json.Marshal(map[string]any{
		"secrets": []map[string]string{{"id": pending[0].ID, "value": secretVal}},
		"text":    "Use staging first",
	})
	// Host key refused on /secrets
	if rec := call(t, anon(h), "POST", "/api/workflow-runs/"+runID+"/secrets", string(secBody), hostOnly); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("host key /secrets = %d, want 401/403", rec.Code)
	}
	if rec := call(t, h, "POST", "/api/workflow-runs/"+runID+"/secrets", string(secBody), sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("browser submit secrets: %d %s", rec.Code, rec.Body)
	}
	// Verify secretVal NEVER leaked into grimm_messages or workflow_run_events!
	var leakCount int
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND text LIKE $2`, runID, "%"+secretVal+"%").Scan(&leakCount)
	if leakCount != 0 {
		t.Fatalf("secret leaked into workflow_run_events!")
	}
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND body LIKE $2`, created.ID, "%"+secretVal+"%").Scan(&leakCount)
	if leakCount != 0 {
		t.Fatalf("secret leaked into grimm_messages!")
	}

	// 4c. Sign-off step -> send back (approve: false) then approve (approve: true).
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'waiting', step = 1, note = 'Ready to ship?' WHERE id = $1`, runID); err != nil {
		t.Fatalf("set signoff waiting: %v", err)
	}
	if rec := call(t, h, "POST", "/api/workflow-runs/"+runID+"/reply", `{"text":"Fix the typo first","approve":false}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("signoff send back: %d %s", rec.Code, rec.Body)
	}
	var approvedCnt int
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'signoff_approved'`, runID).Scan(&approvedCnt)
	if approvedCnt != 0 {
		t.Fatalf("send back recorded signoff_approved!")
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'waiting', step = 1, note = 'Typo fixed. Ready?' WHERE id = $1`, runID); err != nil {
		t.Fatalf("set signoff waiting 2: %v", err)
	}
	if rec := call(t, h, "POST", "/api/workflow-runs/"+runID+"/reply", `{"text":"Looks great","approve":true}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("signoff approve: %d %s", rec.Code, rec.Body)
	}
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'signoff_approved'`, runID).Scan(&approvedCnt)
	if approvedCnt != 1 {
		t.Fatalf("signoff_approved count = %d, want 1", approvedCnt)
	}

	// Verify Grimm page includes data-secrets-configured="true".
	page := call(t, h, "GET", "/grimm/"+created.ID, "", nil)
	if page.Code != 200 || !strings.Contains(page.Body.String(), `data-secrets-configured="true"`) {
		t.Fatalf("grimm page missing data-secrets-configured=true (code %d)", page.Code)
	}

	_ = hostclient.Report{}
}

func TestGrimmInlineEditorRepoFallbackAndClearJS(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not available")
	}
	script := `
const fs = require("fs");
const src = fs.readFileSync("dist/grimm_runs.js", "utf8");
const mkEl = (tag) => {
  const el = {
    tagName: tag.toUpperCase(),
    className: "",
    dataset: {},
    innerHTML: "",
    textContent: "",
    hidden: false,
    listeners: {},
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); },
    querySelector(sel) {
      if (sel === ".gw-edit-btn") return this._editBtn;
      if (sel === ".gw-edit-area") return { focus() {} };
      return null;
    },
    querySelectorAll() { return []; },
    contains() { return false; },
  };
  el._editBtn = { addEventListener(ev, fn) { el._onEdit = fn; } };
  return el;
};
global.CSS = { escape: (s) => s };
global.document = {
  activeElement: null,
  getElementById: () => null,
  createElement: mkEl,
  querySelector: () => null,
  querySelectorAll: () => [],
};
global.window = {};
global.fetch = async () => ({ ok: true, status: 200, text: async () => JSON.stringify({ rows: [] }) });
eval(src);

// 1. Legacy proposal: r.repo is "" while r.input starts with "Repo: /w/legacy".
const legacyItem = { data: { proposalId: "p-legacy", workflowName: "Factory Task", host: "host-1" }, body: "Legacy task" };
const legacyRow = { proposal_id: "p-legacy", workflow_name: "Factory Task", host: "host-1", repo: "", summary: "Legacy task", input: "Repo: /w/legacy\n\nFix bug", proposal_status: "pending" };
window.grimmRuns.update([legacyRow]);
const node1 = window.grimmRuns.renderCard(legacyItem);
if (!node1.innerHTML.includes("/w/legacy")) throw new Error("expected legacy repo pill from input prefix: " + node1.innerHTML);
node1._onEdit();
if (!node1.innerHTML.includes('value="/w/legacy"')) throw new Error("expected editor repo field prefilled with /w/legacy: " + node1.innerHTML);
if (node1.innerHTML.includes("Repo: /w/legacy")) throw new Error("expected Repo: prefix stripped from brief textarea once populated in repo field");

// 2. Cleared proposal: r.repo is "" and r.input has no Repo: prefix, even though stale data.repo had "/w/old".
const clearedItem = { data: { proposalId: "p-clear", workflowName: "Factory Task", host: "host-1", repo: "/w/old" }, body: "Cleared" };
const clearedRow = { proposal_id: "p-clear", workflow_name: "Factory Task", host: "host-1", repo: "", summary: "Cleared", input: "Fix bug", proposal_status: "pending" };
window.grimmRuns.update([clearedRow]);
const node2 = window.grimmRuns.renderCard(clearedItem);
if (node2.innerHTML.includes("/w/old") || node2.innerHTML.includes("gw-repo")) {
  throw new Error("cleared repo resurrected stale data.repo: " + node2.innerHTML);
}
console.log("OK");
`
	cmd := exec.CommandContext(t.Context(), node, "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node JS check failed: %v\n%s", err, string(out))
	}
}

// TestVerifyGrimmInlineBrowser exercises the inline proposal editor, deny with reason,
// proposal/ask prefills, inline secret password form, and inline sign-off approval in a real
// headless browser at desktop and phone widths. Skipped unless GRIMM_INLINE_BROWSER_SCRIPT is set.
func TestVerifyGrimmInlineBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_INLINE_BROWSER_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_INLINE_BROWSER_SCRIPT not set")
	}
	for _, vp := range []struct {
		name          string
		width, height int
	}{{"desktop", 1280, 860}, {"phone", 390, 844}} {
		t.Run(vp.name, func(t *testing.T) {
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
				{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach sign-off", Instructions: "Ask Zach", RequireHumanSignoff: true},
			}
			wfBodyJSON, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Build and sign off", "definition": def})
			if rec := call(t, h, "POST", "/api/workflows", string(wfBodyJSON), sameOriginFetch); rec.Code != 201 {
				t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
			}

			rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5}`, sameOriginFetch)
			if rec.Code != 201 {
				t.Fatalf("create session: %d %s", rec.Code, rec.Body)
			}
			var created struct{ ID string }
			_ = json.Unmarshal(rec.Body.Bytes(), &created)
			succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
			if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Let's handle the OAuth validation and release sign-off"}`, sameOriginFetch); rec.Code != 202 {
				t.Fatalf("post message: %d %s", rec.Code, rec.Body)
			}
			succeed(t, stream, stream.command(), `{"agentId":"mgr-b"}`)
			deadline := time.Now().Add(5 * time.Second)
			for {
				var aid string
				_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
				if aid == "mgr-b" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("manager not recorded")
				}
				time.Sleep(20 * time.Millisecond)
			}
			hostKey := keyOf(t, h, "host-1")
			agentHeaders := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-b"}
			moveHeaders := map[string]string{"Authorization": "Bearer " + hostKey}

			// 1. Pending proposal with Grimm prefill
			req1, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
				Summary: "Add OAuth callback checks", Repo: "/w/app", Text: "Add basic OAuth state checks.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(req1), agentHeaders); r.Code != 200 {
				t.Fatalf("req1: %d %s", r.Code, r.Body)
			}
			var prop1 string
			_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, created.ID).Scan(&prop1)
			pf1, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"prefill", prop1},
				Summary: "Add inline OAuth callback validation", Repo: "/w/app", Recommend: "approve",
				Note: "Scoped to callback handler + unit tests", Text: "Validate OAuth state parameter and add tests.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(pf1), agentHeaders); r.Code != 200 {
				t.Fatalf("pf1: %d %s", r.Code, r.Body)
			}

			// 2. Approved run #2 hitting a secret ask (inline password card)
			req2, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
				Summary: "Configure staging webhook", Repo: "/w/app", Text: "Set up staging webhook signing.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(req2), agentHeaders); r.Code != 200 {
				t.Fatalf("req2: %d %s", r.Code, r.Body)
			}
			var prop2 string
			_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id <> $2`, created.ID, prop1).Scan(&prop2)
			if r := call(t, h, "POST", "/api/workflow-proposals/"+prop2+"/approve", `{}`, sameOriginFetch); r.Code != 200 {
				t.Fatalf("approve prop2: %d %s", r.Code, r.Body)
			}
			var run2 string
			_ = d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop2).Scan(&run2)
			_, _ = d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-2' WHERE id = $1`, run2)
			if r := call(t, anon(h), "POST", "/api/workflow-runs/"+run2+"/moves",
				`{"move":"ask","note":"Need the staging webhook signing secret to finish verification.","secrets":[{"name":"WEBHOOK_SECRET","purpose":"Verify staging signatures"}]}`, moveHeaders); r.Code != 200 {
				t.Fatalf("secret ask: %d %s", r.Code, r.Body)
			}

			// 3. Approved run #3 hitting a sign-off ask with Grimm prefill (recommend approve + drafted note)
			req3, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
				Summary: "Ship billing retry fix", Repo: "/w/app", Text: "Fix retry backoff in billing.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(req3), agentHeaders); r.Code != 200 {
				t.Fatalf("req3: %d %s", r.Code, r.Body)
			}
			var prop3 string
			_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 AND proposal_id NOT IN ($2,$3)`, created.ID, prop1, prop2).Scan(&prop3)
			if r := call(t, h, "POST", "/api/workflow-proposals/"+prop3+"/approve", `{}`, sameOriginFetch); r.Code != 200 {
				t.Fatalf("approve prop3: %d %s", r.Code, r.Body)
			}
			var run3 string
			_ = d.Owner.QueryRow(ctx, `SELECT run_id::text FROM grimm_workflow_run_status WHERE proposal_id = $1`, prop3).Scan(&run3)
			_, _ = d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 1, orchestrator_id = 'orch-3' WHERE id = $1`, run3)
			if r := call(t, anon(h), "POST", "/api/workflow-runs/"+run3+"/moves",
				`{"move":"ask","note":"All 42 billing tests pass. Ready for your sign-off to land."}`, moveHeaders); r.Code != 200 {
				t.Fatalf("signoff ask: %d %s", r.Code, r.Body)
			}
			pf3, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"prefill", run3},
				Recommend: "approve", Note: "Tests and diff look clean", Text: "Looks good to land.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(pf3), agentHeaders); r.Code != 200 {
				t.Fatalf("pf3: %d %s", r.Code, r.Body)
			}

			// Wait for supervisor to post both workflow_ask cards into grimm_messages
			deadline = time.Now().Add(8 * time.Second)
			for {
				var n int
				_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND kind = 'workflow_ask'`, created.ID).Scan(&n)
				if n >= 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("workflow_ask cards not posted in time (got %d)", n)
				}
				time.Sleep(50 * time.Millisecond)
			}

			srv := serve(t, h)
			c := h.(*testServer).cookie
			out := os.Getenv("GRIMM_BROWSER_OUT")
			if out == "" {
				out = t.TempDir()
			}
			shotPath := os.Getenv("GRIMM_WHATSNEW_SHOT")
			cmd := exec.CommandContext(ctx, "python3", script, srv.URL+"/grimm/"+created.ID, c.Name, c.Value, out, vp.name, strconv.Itoa(vp.width), strconv.Itoa(vp.height), shotPath)
			cmd.Env = os.Environ()
			b, err := cmd.CombinedOutput()
			fmt.Println(string(b))
			if err != nil {
				t.Fatalf("browser check failed: %v", err)
			}
		})
	}
}

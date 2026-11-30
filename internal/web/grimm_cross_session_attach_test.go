package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGrimmCrossSessionInlineJS verifies grimm_runs.js renders external proposals (including
// non-run workflow edit proposals) and direct waiting runs (no proposal_id), and updates every
// inline copy and the pinned "Needs you" tray when items are decided elsewhere.
func TestGrimmCrossSessionInlineJS(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const fs = require("fs");
const src = fs.readFileSync("dist/grimm_runs.js", "utf8");

function makeEl(tag) {
  const listeners = {};
  const el = {
    tagName: (tag || "DIV").toUpperCase(),
    className: "",
    dataset: {},
    hidden: false,
    innerHTML: "",
    textContent: "",
    value: "",
    children: [],
    classList: {
      _set: new Set(),
      add(c) { this._set.add(c); },
      remove(c) { this._set.delete(c); },
      toggle(c, on) { if (on === undefined) { if (this._set.has(c)) this._set.delete(c); else this._set.add(c); } else if (on) this._set.add(c); else this._set.delete(c); },
      contains(c) { return this._set.has(c); },
    },
    addEventListener(ev, fn) { (listeners[ev] = listeners[ev] || []).push(fn); },
    contains() { return false; },
    querySelector(sel) {
      if (sel === ".gw-msg-actions") return el._actionsSlot || null;
      return null;
    },
    querySelectorAll() { return []; },
  };
  return el;
}

const trayEl = makeEl("DIV");
const rootEl = makeEl("DIV");
rootEl.dataset.session = "sess-b";
rootEl.dataset.status = "active";
const msgNodes = [];
const attachNodes = [];

global.window = {
  matchMedia: () => ({ matches: false }),
  grimmMd: (s) => "<p>" + s + "</p>",
};
global.CSS = { escape: (s) => String(s) };
global.document = {
  activeElement: null,
  createElement: (tag) => makeEl(tag),
  getElementById: (id) => {
    if (id === "g-needs-tray") return trayEl;
    if (id === "grimm") return rootEl;
    return null;
  },
  querySelector: () => null,
  querySelectorAll: (sel) => {
    if (sel.includes(".g-msg.grimm")) return msgNodes;
    if (sel.includes(".gw-attach-card")) {
      return attachNodes.filter((n) => sel.includes(n.dataset.itemKey || n.dataset.proposalId || "___"));
    }
    return [];
  },
};

eval(src);
const api = global.window.grimmRuns;

const extProp = {
  item_key: "4e01431f-1111-4111-8111-111111111111",
  source: "attached",
  proposal_operation: "run",
  proposal_id: "4e01431f-1111-4111-8111-111111111111",
  workflow_name: "Factory Task",
  host: "host-1",
  summary: "Proposal from Session A",
  input: "Ship cross-session feature",
  proposal_status: "pending",
  run_id: null,
  run_status: "",
};

const defProp = {
  item_key: "a0246d0f-2222-4222-8222-222222222222",
  source: "attached",
  proposal_operation: "update",
  proposal_id: "a0246d0f-2222-4222-8222-222222222222",
  workflow_name: "Factory Task",
  host: "host-1",
  summary: "Update workflow instructions",
  input: "",
  proposal_status: "pending",
  run_id: null,
  run_status: "",
};

const directRun = {
  item_key: "77777777-3333-4333-8333-333333333333",
  source: "attached",
  proposal_operation: "",
  proposal_id: null,
  workflow_name: "OpenWhoop Track",
  host: "host-1",
  summary: "Direct run without proposal",
  proposal_status: "",
  run_id: "77777777-3333-4333-8333-333333333333",
  run_status: "waiting",
  step_title: "Zach sign-off",
  step_kind: "signoff",
  require_human_signoff: true,
  ask_kind: "signoff",
  run_note: "Approve OpenWhoop release?",
  ask_prefill: { id: "pf-1", ask_event_id: 9, reply_text: "Ship it", recommendation: "approve", note: "Tests green" },
};

api.update([extProp, defProp, directRun]);

const msgNode = makeEl("DIV");
msgNode.dataset.id = "t1.1";
const slot = makeEl("DIV");
msgNode._actionsSlot = slot;
msgNodes.push(msgNode);

api.setMessageAttachments("t1.1", [
  { itemKey: extProp.item_key, proposalId: extProp.proposal_id, note: "From Session A" },
  { itemKey: defProp.item_key, proposalId: defProp.proposal_id, note: "Workflow update" },
  { itemKey: directRun.item_key, runId: directRun.run_id, note: "OpenWhoop sign-off" },
]);
api.syncMessageActions(msgNode, "Attached three external items for you.", "t1.1");

if (slot.hidden) throw new Error("slot stayed hidden");
// Pending proposals show once, in the Needs you tray; the inline slot defers to it.
if (slot.innerHTML.includes(extProp.proposal_id) || slot.innerHTML.includes(defProp.proposal_id)) {
  throw new Error("inline slot duplicated a proposal the tray shows: " + slot.innerHTML);
}
if (!trayEl.innerHTML.includes("Approve &amp; start")) throw new Error("tray missing Approve & start for run proposal");
if (!slot.innerHTML.includes("Approve sign-off")) throw new Error("missing Approve sign-off for direct run without proposal_id");
if (!slot.innerHTML.includes("Ship it")) throw new Error("missing ask_prefill for direct run");

// Non-run workflow definition proposal should show "Approve" and "Deny", without "Edit".
const defCardStart = trayEl.innerHTML.indexOf(defProp.proposal_id);
if (defCardStart < 0) throw new Error("tray missing workflow definition proposal: " + trayEl.innerHTML);
const defRest = trayEl.innerHTML.slice(defCardStart);
const nextCard = [extProp.proposal_id, directRun.run_id]
  .map((id) => defRest.indexOf(id, 1))
  .filter((i) => i > 0);
const defChunk = nextCard.length ? defRest.slice(0, Math.min(...nextCard)) : defRest;
if (!defChunk.includes(">Approve<") || defChunk.includes("gw-edit-btn")) {
  throw new Error("non-run proposal should show Approve without Edit: " + defChunk);
}

// Standalone attach card for direct run (no proposal_id).
const attDirect = api.renderAttachCard({
  item_id: "m500",
  kind: "workflow_attach",
  body: "Direct sign-off",
  data: { itemKey: directRun.run_id, runId: directRun.run_id, workflowName: "OpenWhoop Track", targetKind: "ask", askKind: "signoff" },
});
attachNodes.push(attDirect);
if (!attDirect.innerHTML.includes("Approve sign-off")) {
  throw new Error("standalone attach card for direct run missing Approve sign-off: " + attDirect.innerHTML);
}

// Tray shows all 3 items.
if (!trayEl.innerHTML.includes("Needs you (3)")) {
  throw new Error("tray missing Needs you (3): " + trayEl.innerHTML);
}

// Deciding extProp and directRun updates tray, message slot, and standalone attach card.
api.update([
  { ...extProp, proposal_status: "applied", run_id: "99999999-4444-4444-8444-444444444444", run_status: "queued" },
  defProp,
  { ...directRun, run_status: "running" },
]);
if (!trayEl.innerHTML.includes("Needs you (1)")) {
  throw new Error("tray did not update to Needs you (1): " + trayEl.innerHTML);
}
if (slot.innerHTML.includes("Approve &amp; start") || slot.innerHTML.includes("Approve sign-off")) {
  throw new Error("decided items still have buttons in slot: " + slot.innerHTML);
}
if (!attDirect.className.includes("gw-st-muted") || attDirect.innerHTML.includes("Approve sign-off")) {
  throw new Error("decided direct run attach card did not mute: " + attDirect.className + " " + attDirect.innerHTML);
}

console.log("OK");
`
	cmd := exec.CommandContext(t.Context(), node, "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node JS check failed: %v\n%s", err, string(out))
	}
}

// TestGrimmCrossSessionAttachApproveAndLiveTraySync exercises the full end-to-end flow:
// Session A creates a proposal; Session B attaches and prefills it plus a direct waiting run
// (with no proposal); approving the proposal from Session B starts the run and BOTH Session A
// and Session B receive live SSE workflow_runs updates reflecting the decided state.
func TestGrimmCrossSessionAttachApproveAndLiveTraySync(t *testing.T) {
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
	def.Steps = []workflow.Step{
		{ID: "implement", Kind: workflow.KindStep, Title: "Implement", Instructions: "Do the work"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Zach sign-off", Instructions: "Ask Zach", RequireHumanSignoff: true},
	}
	wfBodyJSON, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Cross-session attach test", "definition": def})
	wfRec := call(t, h, "POST", "/api/workflows", string(wfBodyJSON), sameOriginFetch)
	if wfRec.Code != 201 {
		t.Fatalf("create workflow: %d %s", wfRec.Code, wfRec.Body)
	}
	var wfCreated struct{ ID string }
	_ = json.Unmarshal(wfRec.Body.Bytes(), &wfCreated)

	startSession := func(mgrID string) string {
		rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5}`, sameOriginFetch)
		if rec.Code != 201 {
			t.Fatalf("create session: %d %s", rec.Code, rec.Body)
		}
		var created struct{ ID string }
		_ = json.Unmarshal(rec.Body.Bytes(), &created)
		succeed(t, stream, stream.command(), `{"workspaceId":"ws-`+mgrID+`"}`)
		// Wait for the supervisor's manager create_agent command (pre-started on warm-up).
		for {
			c := stream.command()
			if c.Kind == "create_agent" {
				succeed(t, stream, c, `{"agentId":"`+mgrID+`"}`)
				break
			}
			succeed(t, stream, c, `{}`)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			var aid string
			_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
			if aid == mgrID {
				return created.ID
			}
			if time.Now().After(deadline) {
				t.Fatalf("manager %s not recorded", mgrID)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	sessA := startSession("mgr-x-a")
	sessB := startSession("mgr-x-b")

	hostKey := keyOf(t, h, "host-1")
	hdrA := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-x-a"}
	hdrB := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-x-b"}

	// 1. Session A proposes a workflow run.
	reqBody, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Summary: "Session A proposal", Repo: "/w/app", Text: "Build from Session A.",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(reqBody), hdrA); rec.Code != 200 {
		t.Fatalf("sessA request: %d %s", rec.Code, rec.Body)
	}
	var propA string
	if err := d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, sessA).Scan(&propA); err != nil {
		t.Fatalf("propA: %v", err)
	}

	// 2. Create a direct workflow run (NO proposal) waiting on a clarification ask.
	runReq, _ := json.Marshal(map[string]any{"workflowId": wfCreated.ID, "input": "Direct run task"})
	runRec := call(t, h, "POST", "/api/workflow-runs", string(runReq), sameOriginFetch)
	if runRec.Code != 201 {
		t.Fatalf("start direct run: %d %s", runRec.Code, runRec.Body)
	}
	var directRun struct{ ID string }
	_ = json.Unmarshal(runRec.Body.Bytes(), &directRun)
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 0, orchestrator_id = 'orch-direct' WHERE id = $1`, directRun.ID); err != nil {
		t.Fatalf("update directRun: %v", err)
	}
	askBody := `{"move":"ask","note":"Which target environment?"}`
	if rec := call(t, anon(h), "POST", "/api/workflow-runs/"+directRun.ID+"/moves", askBody, map[string]string{"Authorization": "Bearer " + hostKey}); rec.Code != 200 {
		t.Fatalf("move directRun ask: %d %s", rec.Code, rec.Body)
	}

	// 3. Open SSE streams for BOTH Session A and Session B.
	srv := serve(t, h)
	openSSE := func(sessID string) (<-chan string, func()) {
		sctx, cancel := context.WithCancel(ctx)
		req, _ := http.NewRequestWithContext(sctx, http.MethodGet, srv.URL+"/api/grimm/sessions/"+sessID+"/stream", nil)
		req.AddCookie(h.(*testServer).cookie)
		resp, err := srv.Client().Do(req)
		if err != nil {
			cancel()
			t.Fatalf("open SSE %s: %v", sessID, err)
		}
		if resp.StatusCode != 200 {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			cancel()
			t.Fatalf("SSE %s status = %d %s", sessID, resp.StatusCode, string(body))
		}
		ch := make(chan string, 64)
		go func() {
			defer resp.Body.Close()
			defer close(ch)
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
			ev := ""
			for sc.Scan() {
				line := sc.Text()
				if strings.HasPrefix(line, "event: ") {
					ev = strings.TrimPrefix(line, "event: ")
				} else if strings.HasPrefix(line, "data: ") && ev == "workflow_runs" {
					ch <- strings.TrimPrefix(line, "data: ")
				}
			}
		}()
		return ch, cancel
	}
	waitSSE := func(name string, ch <-chan string, want ...string) string {
		t.Helper()
		deadline := time.After(8 * time.Second)
		for {
			select {
			case data, ok := <-ch:
				if !ok {
					t.Fatalf("SSE %s closed before matching %v", name, want)
				}
				okAll := true
				for _, w := range want {
					if !strings.Contains(data, w) {
						okAll = false
						break
					}
				}
				if okAll {
					return data
				}
			case <-deadline:
				t.Fatalf("timed out waiting for SSE %s containing %v", name, want)
			}
		}
	}

	sseA, stopA := openSSE(sessA)
	defer stopA()
	sseB, stopB := openSSE(sessB)
	defer stopB()

	// Session A sees its initial pending proposal.
	waitSSE("sessA-initial", sseA, propA, `"proposal_status":"pending"`)

	// 4. Session B's manager attaches BOTH propA (from Session A) and directRun (no proposal), and prefills directRun.
	attBody, _ := json.Marshal(grimm.Call{
		Verb: "attach", Args: []string{propA[:8], directRun.ID[:8]}, Note: "Needs Zach's input",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(attBody), hdrB); rec.Code != 200 {
		t.Fatalf("sessB attach: %d %s", rec.Code, rec.Body)
	}
	pfBody, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"prefill", directRun.ID[:8]},
		Recommend: "answer", Note: "Use staging", Text: "Deploy to staging",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(pfBody), hdrB); rec.Code != 200 {
		t.Fatalf("sessB prefill directRun: %d %s", rec.Code, rec.Body)
	}

	// Session B's SSE immediately receives BOTH propA and directRun (with prefill).
	waitSSE("sessB-attached", sseB, propA, directRun.ID, `"Deploy to staging"`)

	// 5. Approving propA from the browser starts the run AND notifies BOTH Session A and Session B live.
	if rec := call(t, h, "POST", "/api/workflow-proposals/"+propA+"/approve", `{}`, sameOriginFetch); rec.Code != 200 {
		t.Fatalf("approve propA: %d %s", rec.Code, rec.Body)
	}
	var startedRun string
	if err := d.Owner.QueryRow(ctx, `SELECT coalesce(started_run_id::text, '') FROM workflow_proposals WHERE id = $1`, propA).Scan(&startedRun); err != nil || startedRun == "" {
		t.Fatalf("propA did not start a run: run=%q err=%v", startedRun, err)
	}
	waitSSE("sessB-propA-approved", sseB, propA, `"proposal_status":"applied"`, startedRun)
	waitSSE("sessA-propA-approved", sseA, propA, `"proposal_status":"applied"`, startedRun)

	// 6. Replying to directRun from the browser updates Session B's SSE live to non-waiting.
	if rec := call(t, h, "POST", "/api/workflow-runs/"+directRun.ID+"/reply", `{"text":"Deploy to staging"}`, sameOriginFetch); rec.Code != 204 {
		t.Fatalf("reply directRun: %d %s", rec.Code, rec.Body)
	}
	waitSSE("sessB-directRun-replied", sseB, directRun.ID, `"run_status":"running"`)
}

// TestVerifyGrimmCrossSessionAttachBrowser exercises cross-session attach, inline buttons,
// Needs-you tray, and clicking Approve & start in a real headless browser against a real
// local Intelligence instance with throwaway Postgres data. Skipped unless
// GRIMM_CROSS_SESSION_BROWSER_SCRIPT is set.
func TestVerifyGrimmCrossSessionAttachBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_CROSS_SESSION_BROWSER_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_CROSS_SESSION_BROWSER_SCRIPT not set")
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
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Human sign-off", Instructions: "Wait for human", RequireHumanSignoff: true},
	}
	wfBody1, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Build and verify changes", "definition": def})
	wfRec1 := call(t, h, "POST", "/api/workflows", string(wfBody1), sameOriginFetch)
	if wfRec1.Code != 201 {
		t.Fatalf("create Factory Task: %d %s", wfRec1.Code, wfRec1.Body)
	}
	wfBody2, _ := json.Marshal(map[string]any{"name": "Release Checklist", "description": "Staging verification and sign-off", "definition": def})
	wfRec2 := call(t, h, "POST", "/api/workflows", string(wfBody2), sameOriginFetch)
	if wfRec2.Code != 201 {
		t.Fatalf("create Release Checklist: %d %s", wfRec2.Code, wfRec2.Body)
	}
	var wf2 struct{ ID string }
	_ = json.Unmarshal(wfRec2.Body.Bytes(), &wf2)

	startSession := func(mgrID string) string {
		rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","maxWorkers":5}`, sameOriginFetch)
		if rec.Code != 201 {
			t.Fatalf("create session: %d %s", rec.Code, rec.Body)
		}
		var created struct{ ID string }
		_ = json.Unmarshal(rec.Body.Bytes(), &created)
		succeed(t, stream, stream.command(), `{"workspaceId":"ws-`+mgrID+`"}`)
		for {
			c := stream.command()
			if c.Kind == "create_agent" {
				succeed(t, stream, c, `{"agentId":"`+mgrID+`"}`)
				break
			}
			succeed(t, stream, c, `{}`)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			var aid string
			_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
			if aid == mgrID {
				return created.ID
			}
			if time.Now().After(deadline) {
				t.Fatalf("manager %s not recorded", mgrID)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	sessA := startSession("mgr-shot-a")
	sessB := startSession("mgr-shot-b")

	hostKey := keyOf(t, h, "host-1")
	hdrA := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-shot-a"}
	hdrB := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-shot-b"}
	moveHdr := map[string]string{"Authorization": "Bearer " + hostKey}

	// 1. Session A proposes a Factory Task run.
	reqBody, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Summary: "Add retry backoff for webhook deliveries", Repo: "/w/app",
		Text: "Add exponential backoff with jitter to webhook delivery retries and cover with race tests.",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(reqBody), hdrA); rec.Code != 200 {
		t.Fatalf("sessA request: %d %s", rec.Code, rec.Body)
	}
	var propA string
	if err := d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, sessA).Scan(&propA); err != nil {
		t.Fatalf("propA: %v", err)
	}

	// 2. Direct workflow run (NO proposal) waiting on human sign-off.
	runReq, _ := json.Marshal(map[string]any{"workflowId": wf2.ID, "input": "Promote v2.4 release after staging checks"})
	runRec := call(t, h, "POST", "/api/workflow-runs", string(runReq), sameOriginFetch)
	if runRec.Code != 201 {
		t.Fatalf("start direct run: %d %s", runRec.Code, runRec.Body)
	}
	var directRun struct{ ID string }
	_ = json.Unmarshal(runRec.Body.Bytes(), &directRun)
	if _, err := d.Owner.Exec(ctx, `UPDATE workflow_runs SET status = 'running', step = 1, orchestrator_id = 'orch-shot-direct' WHERE id = $1`, directRun.ID); err != nil {
		t.Fatalf("update directRun: %v", err)
	}
	if rec := call(t, anon(h), "POST", "/api/workflow-runs/"+directRun.ID+"/moves",
		`{"move":"ask","note":"All staging smoke checks passed. Ready to promote v2.4 to production?"}`, moveHdr); rec.Code != 200 {
		t.Fatalf("move directRun signoff ask: %d %s", rec.Code, rec.Body)
	}

	// 3. Human asks Session B to pull up everything waiting across sessions.
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+sessB+"/messages",
		`{"text":"Pull up everything waiting on me across sessions so I can act on it right here."}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post human msg to sessB: %d %s", rec.Code, rec.Body)
	}

	// 4. Session B's manager prefills and attaches BOTH items (from Session A and the direct run).
	pfProp, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"prefill", propA[:8]},
		Recommend: "approve", Note: "From another Grimm session; scope is clean and race tests are specified.",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(pfProp), hdrB); rec.Code != 200 {
		t.Fatalf("prefill propA: %d %s", rec.Code, rec.Body)
	}
	pfRun, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"prefill", directRun.ID[:8]},
		Recommend: "approve", Note: "Staging metrics and migration dry-run are clean.", Text: "Approved for production rollout.",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(pfRun), hdrB); rec.Code != 200 {
		t.Fatalf("prefill directRun: %d %s", rec.Code, rec.Body)
	}
	attCall, _ := json.Marshal(grimm.Call{
		Verb: "attach", Args: []string{propA[:8], directRun.ID[:8]},
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(attCall), hdrB); rec.Code != 200 {
		t.Fatalf("attach in sessB: %d %s", rec.Code, rec.Body)
	}

	// 5. Record Session B manager's reply in transcript_entries referencing both IDs.
	msgText := fmt.Sprintf("Found 2 items waiting on you across your account and attached them inline:\n- Proposal `%s` (Factory Task, created in another session) — ready for Approve & start.\n- Run `%s` (Release Checklist, direct run) — waiting on your sign-off.", propA[:8], directRun.ID[:8])
	itemJSON, _ := json.Marshal(map[string]any{"type": "assistant_message", "text": msgText})
	if _, err := d.Owner.Exec(ctx, `INSERT INTO transcripts (host, agent_id, epoch, synced_at)
		VALUES ('host-1', 'mgr-shot-b', 'ep-1', now())
		ON CONFLICT (host, agent_id) DO UPDATE SET synced_at = now()`); err != nil {
		t.Fatalf("insert transcript: %v", err)
	}
	if _, err := d.Owner.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item, at)
		VALUES ('host-1', 'mgr-shot-b', 1, 1, $1::jsonb, now() + interval '5 seconds')`, string(itemJSON)); err != nil {
		t.Fatalf("insert transcript_entry: %v", err)
	}

	srv := serve(t, h)
	c := h.(*testServer).cookie
	shotPath := os.Getenv("GRIMM_WHATSNEW_SHOT")
	cmd := exec.CommandContext(ctx, "python3", script, srv.URL+"/grimm/"+sessB, c.Name, c.Value, shotPath, propA, directRun.ID)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatalf("browser verification failed: %v\n%s", err, string(out))
	}

	// 6. Verify clicking Approve & start in the real browser actually started the workflow run!
	var status, startedRun string
	if err := d.Owner.QueryRow(ctx, `SELECT status, coalesce(started_run_id::text, '') FROM workflow_proposals WHERE id = $1`, propA).Scan(&status, &startedRun); err != nil {
		t.Fatalf("query propA after browser approve: %v", err)
	}
	if status != "applied" || startedRun == "" {
		t.Fatalf("after browser Approve & start: status=%q started_run_id=%q, want applied + non-empty run", status, startedRun)
	}
}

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
	"github.com/zachlatta/intelligence/internal/workflow"
)

func TestGrimmInlineMessageActionsAndNeedsTrayJS(t *testing.T) {
	t.Parallel()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const fs = require("fs");
const vm = require("vm");

function makeNode(tag, cls) {
  const listeners = new Map();
  const children = [];
  const node = {
    tagName: (tag || "DIV").toUpperCase(),
    className: cls || "",
    dataset: {},
    hidden: false,
    _innerHTML: "",
    textContent: "",
    value: "",
    children,
    classList: {
      add(...cs) {
        const set = new Set((node.className || "").split(/\s+/).filter(Boolean));
        for (const c of cs) set.add(c);
        node.className = [...set].join(" ");
      },
      remove(...cs) {
        const set = new Set((node.className || "").split(/\s+/).filter(Boolean));
        for (const c of cs) set.delete(c);
        node.className = [...set].join(" ");
      },
      toggle(c, force) {
        const set = new Set((node.className || "").split(/\s+/).filter(Boolean));
        const has = set.has(c);
        const next = force === undefined ? !has : !!force;
        if (next) set.add(c); else set.delete(c);
        node.className = [...set].join(" ");
        return next;
      },
      contains(c) {
        return (node.className || "").split(/\s+/).includes(c);
      },
    },
    get innerHTML() { return this._innerHTML; },
    set innerHTML(v) { this._innerHTML = String(v); },
    append(ch) { children.push(ch); },
    setAttribute(k, v) { this[k] = v; },
    getAttribute(k) { return this[k] ?? null; },
    addEventListener(ev, fn) {
      if (!listeners.has(ev)) listeners.set(ev, []);
      listeners.get(ev).push(fn);
    },
    dispatchEvent(ev) {
      for (const fn of listeners.get(ev) || []) fn({ target: node, preventDefault() {} });
    },
    contains() { return false; },
    querySelector(sel) {
      if (sel === ".gw-msg-actions") return children.find((c) => c.classList.contains("gw-msg-actions")) || null;
      if (sel === ".gw-tray-toggle") return node._toggleBtn || null;
      return null;
    },
    querySelectorAll() { return []; },
  };
  return node;
}

const trayEl = makeNode("section", "gw-tray");
trayEl.id = "g-needs-tray";
trayEl.hidden = true;

const msgNodes = [];
const attachNodes = [];

let phoneViewport = false;
let hasTray = true;
const sandbox = {
  window: {
    grimmMd: (t) => "<p>" + t + "</p>",
    matchMedia: (q) => ({ matches: q.includes("720px") ? phoneViewport : false }),
  },
  CSS: { escape: (s) => s },
  document: {
    activeElement: null,
    getElementById(id) {
      if (id === "grimm") return { dataset: { session: "sess-1", secretsConfigured: "true" } };
      if (id === "g-needs-tray") return hasTray ? trayEl : null;
      return null;
    },
    createElement(tag) { return makeNode(tag); },
    querySelector() { return null; },
    querySelectorAll(sel) {
      if (sel === ".g-msg.grimm[data-id]") return msgNodes;
      if (sel.startsWith(".gw-attach-card")) {
        const m = sel.match(/data-proposal-id="([^"]+)"/);
        if (m) return attachNodes.filter((n) => n.dataset.proposalId === m[1]);
        return attachNodes;
      }
      return [];
    },
  },
  fetch: async () => ({ ok: true, status: 200, text: async () => "{}" }),
  console,
  Date,
  Map,
  Set,
  Promise,
  encodeURIComponent,
};
sandbox.window.window = sandbox.window;
vm.runInNewContext(fs.readFileSync("dist/grimm_runs.js", "utf8"), sandbox);
const api = sandbox.window.grimmRuns;

if (typeof api.findMentionedPending !== "function") {
  throw new Error("missing grimmRuns.findMentionedPending");
}
if (typeof api.syncMessageActions !== "function") {
  throw new Error("missing grimmRuns.syncMessageActions");
}
if (typeof api.renderAttachCard !== "function") {
  throw new Error("missing grimmRuns.renderAttachCard");
}
if (typeof api.setMessageAttachments !== "function") {
  throw new Error("missing grimmRuns.setMessageAttachments");
}

const propPending = {
  proposal_id: "f115fabe-1111-4111-8111-111111111111",
  workflow_name: "Factory Task",
  host: "host-1",
  repo: "/w/app",
  summary: "Add OAuth state validation",
  input: "Validate OAuth state parameter.",
  proposal_status: "pending",
  run_id: "",
  run_status: "",
  created_at: "2026-11-29T01:00:00Z",
};
const askWaiting = {
  proposal_id: "aaaa1111-2222-4222-8222-222222222222",
  workflow_name: "Factory Task",
  host: "host-1",
  summary: "Deploy worker",
  proposal_status: "applied",
  run_id: "c0ffee12-3333-4333-8333-333333333333",
  run_status: "waiting",
  ask_kind: "clarification",
  ask_event_id: 11,
  step_title: "Implement",
  run_note: "Which region should we target?",
  ask_prefill: { id: "pf-ask-1", ask_event_id: 11, reply_text: "us-east-1", recommendation: "answer", note: "Matches prod" },
  created_at: "2026-11-29T01:01:00Z",
};
const signoffWaiting = {
  proposal_id: "bbbb2222-4444-4444-8444-444444444444",
  workflow_name: "Factory Task",
  host: "host-1",
  summary: "Billing retry fix",
  proposal_status: "applied",
  run_id: "27b3ef20-5555-4555-8555-555555555555",
  run_status: "waiting",
  ask_kind: "signoff",
  require_human_signoff: true,
  step_kind: "signoff",
  ask_event_id: 22,
  step_title: "Zach sign-off",
  run_note: "All 42 tests pass. Ready for sign-off.",
  created_at: "2026-11-29T01:02:00Z",
};
const runningItem = {
  proposal_id: "cccc3333-6666-4666-8666-666666666666",
  workflow_name: "Factory Task",
  proposal_status: "applied",
  run_id: "99998888-7777-4777-8777-777777777777",
  run_status: "running",
  created_at: "2026-11-29T01:03:00Z",
};

api.update([propPending, askWaiting, signoffWaiting, runningItem]);

// 1. Reference detection: explicit IDs only, no loose text guessing.
const mLoose = api.findMentionedPending("Please approve the pending proposal and sign off the run.");
if (mLoose.length !== 0) throw new Error("loose text matched: " + JSON.stringify(mLoose));

const mUnknown = api.findMentionedPending("Proposal deadbeef and run 99998888 are done.");
if (mUnknown.length !== 0) throw new Error("unknown/non-pending matched: " + JSON.stringify(mUnknown));

const mSubstring = api.findMentionedPending("Commit af115fabe1 touched auth.");
if (mSubstring.length !== 0) throw new Error("substring inside longer hex matched: " + JSON.stringify(mSubstring));

const mExplicit = api.findMentionedPending("Proposal f115fabe needs your Approve, run c0ffee12 has a question, and run 27b3ef20 is at your sign-off. Also [attach:f115fabe].");
if (mExplicit.length !== 3) throw new Error("expected 3 deduped matches, got " + mExplicit.length);
if (mExplicit[0].proposal_id !== propPending.proposal_id || mExplicit[1].proposal_id !== askWaiting.proposal_id || mExplicit[2].proposal_id !== signoffWaiting.proposal_id) {
  throw new Error("wrong match order: " + JSON.stringify(mExplicit.map((x) => x.proposal_id)));
}

// 2. Inline actions under manager message de-duplicate against #g-needs-tray when the tray is present.
const msgNode = makeNode("div", "g-msg grimm");
msgNode.dataset.id = "t1.5";
const actionsSlot = makeNode("div", "gw-msg-actions");
actionsSlot.hidden = true;
msgNode.append(actionsSlot);
msgNodes.push(msgNode);

// Merge structured workflow_attach items (proposal + sign-off) into t1.5; message text mentions proposal + ask (not sign-off).
api.setMessageAttachments("t1.5", [
  { proposalId: propPending.proposal_id, note: "Ready for your approval" },
  { proposalId: signoffWaiting.proposal_id, note: "" },
]);
api.syncMessageActions(msgNode, "Proposal f115fabe needs Approve, and run c0ffee12 asks a question.", "t1.5");
if (!actionsSlot.hidden) throw new Error("actionsSlot should stay hidden when items are already shown in #g-needs-tray");

// 2a. Fallback: when #g-needs-tray is absent, gw-msg-actions renders the 3 deduped inline cards.
hasTray = false;
api.syncMessageActions(msgNode, "Proposal f115fabe needs Approve, and run c0ffee12 asks a question.", "t1.5");
if (actionsSlot.hidden) throw new Error("actionsSlot stayed hidden when tray is absent");
if (!actionsSlot.innerHTML.includes("Approve &amp; start") || !actionsSlot.innerHTML.includes("Edit") || !actionsSlot.innerHTML.includes("Deny")) {
  throw new Error("missing proposal buttons in message actions: " + actionsSlot.innerHTML);
}
if (!actionsSlot.innerHTML.includes("Ready for your approval")) {
  throw new Error("missing merged attach note in message actions: " + actionsSlot.innerHTML);
}
if (!actionsSlot.innerHTML.includes("Send answer") || !actionsSlot.innerHTML.includes("us-east-1")) {
  throw new Error("missing ask reply/prefill in message actions: " + actionsSlot.innerHTML);
}
if (!actionsSlot.innerHTML.includes("Approve sign-off") || !actionsSlot.innerHTML.includes("Zach only")) {
  throw new Error("missing attached sign-off controls in message actions: " + actionsSlot.innerHTML);
}
// Verify proposal was deduplicated (appears once even though both attached AND mentioned in text).
const scopeMatches = actionsSlot.innerHTML.match(/data-scope-key="msg:t1\.5:/g) || [];
if (scopeMatches.length !== 3) {
  throw new Error("expected exactly 3 deduped inline cards (proposal, signoff, ask), got " + scopeMatches.length);
}
hasTray = true;
api.syncMessageActions(msgNode, "Proposal f115fabe needs Approve, and run c0ffee12 asks a question.", "t1.5");

// 2b. Standalone workflow_attach fallback rendering (when there is no manager message in that turn).
const attPropNode = api.renderAttachCard({
  item_id: "m901",
  kind: "workflow_attach",
  body: "Standalone proposal attach",
  data: { proposalId: propPending.proposal_id, workflowName: "Factory Task", targetKind: "proposal" },
});
const attSignNode = api.renderAttachCard({
  item_id: "m902",
  kind: "workflow_attach",
  body: "Standalone sign-off attach",
  data: { proposalId: signoffWaiting.proposal_id, runId: signoffWaiting.run_id, workflowName: "Factory Task", targetKind: "ask", askKind: "signoff" },
});
attachNodes.push(attPropNode, attSignNode);
if (!attPropNode.innerHTML.includes("Approve &amp; start") || !attPropNode.innerHTML.includes("Standalone proposal attach")) {
  throw new Error("standalone attach proposal card missing controls: " + attPropNode.innerHTML);
}
if (!attSignNode.innerHTML.includes("Approve sign-off") || !attSignNode.innerHTML.includes("Zach only")) {
  throw new Error("standalone attach sign-off card missing controls: " + attSignNode.innerHTML);
}

// 3. Pinned "Needs you (3)" tray populated with all 3 items and buttons inline on desktop.
if (trayEl.hidden) throw new Error("trayEl stayed hidden with 3 pending items");
if (trayEl.classList.contains("is-collapsed")) throw new Error("desktop tray should start expanded");
if (!trayEl.innerHTML.includes("Needs you (3)")) {
  throw new Error("tray missing Needs you (3): " + trayEl.innerHTML);
}
if (!trayEl.innerHTML.includes("Approve &amp; start") || !trayEl.innerHTML.includes("Send answer") || !trayEl.innerHTML.includes("Approve sign-off")) {
  throw new Error("tray missing inline buttons: " + trayEl.innerHTML);
}

// 3b. On phone viewports (<=720px), tray defaults to compact collapsed bar.
phoneViewport = true;
api.renderTray();
if (!trayEl.classList.contains("is-collapsed") || !trayEl.innerHTML.includes('aria-expanded="false"')) {
  throw new Error("phone tray should default to collapsed: " + trayEl.className + " " + trayEl.innerHTML);
}
if (!trayEl.innerHTML.includes("Needs you (3)")) {
  throw new Error("collapsed phone tray missing count: " + trayEl.innerHTML);
}
phoneViewport = false;
api.renderTray();

// 4. Resolving items updates counts live, clears message actions, and mutes standalone attach cards.
api.update([
  { ...propPending, proposal_status: "applied", run_id: "newrun11-1111-4111-8111-111111111111", run_status: "queued" },
  askWaiting,
  signoffWaiting,
]);
if (!trayEl.innerHTML.includes("Needs you (2)")) {
  throw new Error("tray did not update to Needs you (2): " + trayEl.innerHTML);
}
if (actionsSlot.innerHTML.includes("Approve &amp; start")) {
  throw new Error("resolved proposal button still in message actions");
}
if (!attPropNode.className.includes("gw-st-muted") || attPropNode.innerHTML.includes("Approve &amp; start")) {
  throw new Error("resolved standalone attach card did not mute/clear: " + attPropNode.className + " " + attPropNode.innerHTML);
}

api.update([
  { ...propPending, proposal_status: "applied", run_id: "newrun11-1111-4111-8111-111111111111", run_status: "running" },
  { ...askWaiting, run_status: "running" },
  { ...signoffWaiting, run_status: "running" },
]);
if (!trayEl.hidden) throw new Error("tray did not hide when all items resolved");
if (!actionsSlot.hidden) throw new Error("message actions slot did not hide when all items resolved");
if (!attSignNode.className.includes("gw-st-muted") || attSignNode.innerHTML.includes("Approve sign-off")) {
  throw new Error("resolved standalone sign-off attach card did not mute/clear: " + attSignNode.className + " " + attSignNode.innerHTML);
}

console.log("OK");
`
	cmd := exec.CommandContext(t.Context(), node, "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node JS check failed: %v\n%s", err, string(out))
	}
}

func TestGrimmAttachAPIAndHumanOnlyEnforcement(t *testing.T) {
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
	wfBodyJSON, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Inline attach test", "definition": def})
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
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"propose Factory Task"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"mgr-att-1"}`)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
		if aid == "mgr-att-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manager not recorded")
		}
		time.Sleep(20 * time.Millisecond)
	}
	hostKey := keyOf(t, h, "host-1")
	agentHeaders := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-att-1"}

	// Create a pending proposal and attach it via AgentPath.
	reqBody, _ := json.Marshal(grimm.Call{
		Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
		Summary: "Add OAuth validation", Repo: "/w/app", Text: "Validate OAuth state.",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(reqBody), agentHeaders); rec.Code != 200 {
		t.Fatalf("request: %d %s", rec.Code, rec.Body)
	}
	var prop1 string
	_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, created.ID).Scan(&prop1)

	attBody, _ := json.Marshal(grimm.Call{
		Verb: "attach", Args: []string{prop1[:8]}, Note: "Ready for your Approve & start",
	})
	if rec := call(t, anon(h), "POST", grimm.AgentPath, string(attBody), agentHeaders); rec.Code != 200 {
		t.Fatalf("attach: %d %s", rec.Code, rec.Body)
	}

	// Verify workflow_attach is readable via /api/sql through grimm_thread.
	sqlBody, _ := json.Marshal(map[string]string{
		"query": fmt.Sprintf("SELECT kind, body, data->>'proposalId' FROM grimm_thread WHERE session_id = '%s' AND kind = 'workflow_attach'", created.ID),
	})
	sqlRec := call(t, h, "POST", "/api/sql", string(sqlBody), sameOriginFetch)
	if sqlRec.Code != 200 || !strings.Contains(sqlRec.Body.String(), prop1) {
		t.Fatalf("sql grimm_thread workflow_attach = %d %s", sqlRec.Code, sqlRec.Body)
	}

	// Verify Grimm agent still cannot approve/reject/signoff/reply.
	for _, verb := range []string{"approve", "reject", "deny", "signoff", "reply"} {
		b, _ := json.Marshal(grimm.Call{Verb: "workflow", Args: []string{verb, prop1}, Text: "x"})
		if rec := call(t, anon(h), "POST", grimm.AgentPath, string(b), agentHeaders); rec.Code != http.StatusForbidden {
			t.Fatalf("agent workflow %s = %d %s, want 403", verb, rec.Code, rec.Body)
		}
	}

	// Verify /grimm/<id> HTML includes the pinned Needs-you tray container above composer.
	pageRec := call(t, h, "GET", "/grimm/"+created.ID, "", nil)
	if pageRec.Code != 200 {
		t.Fatalf("GET /grimm/%s = %d", created.ID, pageRec.Code)
	}
	if !strings.Contains(pageRec.Body.String(), `id="g-needs-tray"`) {
		t.Fatalf("grimm page missing #g-needs-tray")
	}
}

// TestVerifyGrimmInlineActionsBrowser exercises inline actions in manager messages and the
// pinned "Needs you (N)" tray at desktop and phone widths in a real headless browser.
// Skipped unless GRIMM_INLINE_ACTIONS_BROWSER_SCRIPT is set.
func TestVerifyGrimmInlineActionsBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_INLINE_ACTIONS_BROWSER_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_INLINE_ACTIONS_BROWSER_SCRIPT not set")
	}
	for _, vp := range []struct {
		name          string
		width, height int
	}{{"desktop", 1280, 1280}, {"phone", 390, 844}} {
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
			if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"What needs my feedback right now?"}`, sameOriginFetch); rec.Code != 202 {
				t.Fatalf("post message: %d %s", rec.Code, rec.Body)
			}
			succeed(t, stream, stream.command(), `{"agentId":"mgr-ui"}`)
			deadline := time.Now().Add(5 * time.Second)
			for {
				var aid string
				_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, created.ID).Scan(&aid)
				if aid == "mgr-ui" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("manager not recorded")
				}
				time.Sleep(20 * time.Millisecond)
			}
			hostKey := keyOf(t, h, "host-1")
			agentHeaders := map[string]string{"Authorization": "Bearer " + hostKey, grimm.AgentHeader: "mgr-ui"}
			moveHeaders := map[string]string{"Authorization": "Bearer " + hostKey}

			// 1. Pending proposal
			req1, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
				Summary: "Add OAuth state validation", Repo: "/w/app", Text: "Validate OAuth state parameter on callback and add tests.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(req1), agentHeaders); r.Code != 200 {
				t.Fatalf("req1: %d %s", r.Code, r.Body)
			}
			var prop1 string
			_ = d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1`, created.ID).Scan(&prop1)

			// 2. Waiting clarification ask with Grimm prefill
			req2, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"request"}, Workflow: "Factory Task",
				Summary: "Deploy staging worker", Repo: "/w/app", Text: "Roll out staging worker config.",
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
				`{"move":"ask","note":"Should we target us-east-1 or us-west-2 for the staging worker?"}`, moveHeaders); r.Code != 200 {
				t.Fatalf("clarification ask: %d %s", r.Code, r.Body)
			}
			pf2, _ := json.Marshal(grimm.Call{
				Verb: "workflow", Args: []string{"prefill", run2},
				Recommend: "answer", Note: "Matches existing staging DB region", Text: "Target us-east-1 to stay co-located with staging Postgres.",
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(pf2), agentHeaders); r.Code != 200 {
				t.Fatalf("pf2: %d %s", r.Code, r.Body)
			}

			// 3. Waiting sign-off with Grimm prefill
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

			// 4. Manager calls `ctl attach` for prop1 and run3 (sign-off) before writing its reply.
			// These workflow_attach rows must merge into the manager message below without duplicating controls.
			attCall, _ := json.Marshal(grimm.Call{
				Verb: "attach", Args: []string{prop1[:8], run3[:8]},
			})
			if r := call(t, anon(h), "POST", grimm.AgentPath, string(attCall), agentHeaders); r.Code != 200 {
				t.Fatalf("ctl attach: %d %s", r.Code, r.Body)
			}

			// Insert a manager assistant_message into transcript_entries explicitly referencing all 3 items.
			msgText := fmt.Sprintf("Three items need your input right now:\n- Proposal `%s` is ready for your Approve & start.\n- Run `%s` has a quick region question (prefilled below).\n- Run `%s` is at your sign-off.", prop1[:8], run2[:8], run3[:8])
			itemJSON, _ := json.Marshal(map[string]any{"type": "assistant_message", "text": msgText})
			_, err := d.Owner.Exec(ctx, `INSERT INTO transcripts (host, agent_id, epoch, synced_at)
				VALUES ('host-1', 'mgr-ui', 'ep-1', now())
				ON CONFLICT (host, agent_id) DO UPDATE SET synced_at = now()`)
			if err != nil {
				t.Fatalf("insert transcript: %v", err)
			}
			_, err = d.Owner.Exec(ctx, `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item, at)
				VALUES ('host-1', 'mgr-ui', 1, 1, $1::jsonb, now() + interval '5 seconds')`, string(itemJSON))
			if err != nil {
				t.Fatalf("insert transcript_entry: %v", err)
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

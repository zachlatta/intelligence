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
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const fs = require("fs");
const vm = require("vm");
function makeNode(tag) {
  const node = {
    tagName: String(tag || "div").toUpperCase(), className: "", dataset: {}, hidden: false, _html: "",
    classList: {
      add(c) { node.className = (node.className + " " + c).trim(); },
      remove() {}, toggle() { return false; },
      contains(c) { return node.className.split(/\s+/).includes(c); },
    },
    get innerHTML() { return this._html; }, set innerHTML(v) { this._html = String(v); },
    addEventListener() {}, querySelector() { return null; }, querySelectorAll() { return []; }, contains() { return false; },
  };
  return node;
}
const tray = makeNode("section"); tray.id = "g-needs-tray"; tray.hidden = true;
const panelNodes = {};
for (const id of ["g-workflows-panel", "g-right", "g-workflows-active", "g-workflows-finished", "g-workflows-finished-count", "g-workflows-finished-list", "g-workflows-summary", "g-wf-count"]) {
  panelNodes[id] = makeNode("div");
}
const sandbox = {
  window: { grimmMd: (t) => t, matchMedia: () => ({ matches: false }) },
  CSS: { escape: (s) => s },
  document: {
    activeElement: null,
    getElementById(id) {
      if (id === "grimm") return { dataset: { session: "sess-1" } };
      if (id === "g-needs-tray") return tray;
      return panelNodes[id] || null;
    },
    createElement: makeNode, querySelector() { return null; }, querySelectorAll() { return []; },
  },
  fetch: async () => ({ ok: true, status: 204, text: async () => "" }),
  console, Date, Map, Set, Promise, encodeURIComponent,
};
sandbox.window.window = sandbox.window;
vm.runInNewContext(fs.readFileSync("dist/grimm_runs.js", "utf8"), sandbox);
const api = sandbox.window.grimmRuns;
if (typeof api.renderSteerCard !== "function") throw new Error("missing grimmRuns.renderSteerCard");

const pending = {
  proposal_id: null, link_id: 42, mode: "steer", link_status: "pending", link_reason: "Own the follow-up",
  run_id: "c0ffee12-3333-4333-8333-333333333333", run_status: "running", proposal_status: "applied",
  workflow_name: "Factory Task", steer_holder_session_id: "aaaa1111-2222-4222-8222-222222222222",
  steer_holder_title: "Login work", created_at: "2026-11-29T01:00:00Z",
};
api.update([pending]);
const card = api.renderSteerCard({ item_id: "m9", kind: "workflow_steer", body: "Own the follow-up",
  data: { linkId: 42, runId: pending.run_id, workflowName: "Factory Task", reason: "Own the follow-up" } });
const html = card.innerHTML;
for (const want of ["gw-steer-approve", "gw-steer-deny", "Login work", "Own the follow-up", "c0ffee12"]) {
  if (!html.includes(want)) throw new Error("steer card lacks " + want + ": " + html);
}
if (card.dataset.linkId !== "42") throw new Error("steer card link id = " + card.dataset.linkId);
if (tray.hidden || !tray.innerHTML.includes("Steer") || !tray.innerHTML.includes("gw-steer-approve")) {
  throw new Error("tray lacks the pending steer request: " + tray.innerHTML);
}

// A tracked run (no proposal of this session's) keys by its link, in the panel too.
const approved = Object.assign({}, pending, { link_status: "active", steer_holder_session_id: null, steer_holder_title: "" });
api.update([approved]);
const card2 = api.renderSteerCard({ item_id: "m9", kind: "workflow_steer", body: "", data: { linkId: 42, runId: pending.run_id } });
if (card2.innerHTML.includes("gw-steer-approve") || !card2.innerHTML.includes("Approved")) {
  throw new Error("approved card still offers buttons: " + card2.innerHTML);
}
if (!tray.hidden) throw new Error("tray still shows an approved steer request");
const denied = Object.assign({}, pending, { mode: "watch", link_status: "denied" });
api.update([denied]);
const card3 = api.renderSteerCard({ item_id: "m9", kind: "workflow_steer", body: "", data: { linkId: 42, runId: pending.run_id } });
if (!card3.innerHTML.includes("Denied")) throw new Error("denied card: " + card3.innerHTML);

// A tracked run waiting at an ask is in Needs you and tagged tracked; once released it is neither.
const tracked = { proposal_id: null, link_id: 7, mode: "watch", link_status: "active", run_id: "d00dfeed-1111-4111-8111-111111111111",
  run_status: "waiting", ask_kind: "clarification", ask_event_id: 5, run_note: "Which provider?", proposal_status: "applied",
  workflow_name: "Factory Task", created_at: "2026-11-29T02:00:00Z" };
api.update([tracked]);
if (tray.hidden || !tray.innerHTML.includes("d00dfeed")) throw new Error("tracked ask missing from Needs you: " + tray.innerHTML);
if (!panelNodes["g-workflows-active"].innerHTML.includes(">tracked<")) throw new Error("tracked run not tagged: " + panelNodes["g-workflows-active"].innerHTML);
const ask = api.renderAskCard({ item_id: "m11", kind: "workflow_ask", body: "Which provider?",
  data: { linkId: 7, runId: tracked.run_id, askEventId: 5, workflowName: "Factory Task" } });
if (!ask.innerHTML.includes("Waiting on")) throw new Error("tracked ask card not active: " + ask.innerHTML);
// The session untracked a run it requested itself: its row stays, but nothing asks the human here.
const releasedOwn = Object.assign({}, tracked, { proposal_id: "eeee1111-2222-4222-8222-222222222222", mode: "requested", link_status: "released" });
api.update([releasedOwn]);
if (!tray.hidden) throw new Error("released run still in Needs you: " + tray.innerHTML);
const panelHTML = panelNodes["g-workflows-active"].innerHTML;
if (panelHTML.includes(">tracked<") || !panelHTML.includes(">untracked<")) throw new Error("released run tag: " + panelHTML);
const ask2 = api.renderAskCard({ item_id: "m12", kind: "workflow_ask", body: "Which provider?",
  data: { proposalId: releasedOwn.proposal_id, runId: tracked.run_id, askEventId: 5, workflowName: "Factory Task" } });
if (ask2.innerHTML.includes("Waiting on") || ask2.innerHTML.includes("gw-reply")) throw new Error("released ask card still active: " + ask2.innerHTML);
const releasedWatch = Object.assign({}, tracked, { link_status: "released" });
api.update([releasedWatch]);
if (!tray.hidden) throw new Error("released tracked run still in Needs you: " + tray.innerHTML);
console.log("OK");
`
	cmd := exec.CommandContext(t.Context(), node, "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node JS check failed: %v\n%s", err, string(out))
	}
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

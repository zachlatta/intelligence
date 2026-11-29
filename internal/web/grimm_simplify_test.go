package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGrimmSimplifiedChromeAndTabs verifies the simplified mobile-first chrome:
// - Header folds status dot into #g-picker-btn (#g-picker-dot) and hides #g-pill on mobile
// - Exactly 2 tabs (Chat, Team); Quota tab removed; Plans & Directives accessible via overflow menu
// - Redundant activity feed (#g-feed) removed
// - Worker focus has 2 tabs: Updates | Log
// - Bus is visible on mobile (no display:none on .g-bus-panel) and hides system rows by default
func TestGrimmSimplifiedChromeAndTabs(t *testing.T) {
	t.Parallel()
	html := readWebFile(t, "grimm.html")
	css := readWebFile(t, "grimm.css")

	// Status dot folded into session picker button.
	pickerBtnIdx := strings.Index(html, `id="g-picker-btn"`)
	pickerDotIdx := strings.Index(html, `id="g-picker-dot"`)
	if pickerBtnIdx < 0 || pickerDotIdx < 0 || pickerDotIdx < pickerBtnIdx {
		t.Errorf("grimm.html should fold #g-picker-dot inside #g-picker-btn")
	}

	// Only 2 tabs: Chat and Team; no Quota tab.
	if strings.Contains(html, `data-tab="subs"`) {
		t.Errorf("grimm.html should remove the Quota tab (data-tab=\"subs\")")
	}
	for _, want := range []string{`data-tab="chat"`, `data-tab="team"`} {
		if !strings.Contains(html, want) {
			t.Errorf("grimm.html missing tab %s", want)
		}
	}

	// Plans & Directives moved into overflow menu.
	for _, want := range []string{`id="g-more-quota"`, `id="g-more-directives"`} {
		if !strings.Contains(html, want) {
			t.Errorf("grimm.html overflow menu missing %s", want)
		}
	}

	// Redundant activity feed #g-feed dropped.
	if strings.Contains(html, `id="g-feed"`) {
		t.Errorf("grimm.html should drop redundant activity feed #g-feed")
	}

	// Worker focus: 2 tabs (Updates | Log).
	focusTabsStart := strings.Index(html, `id="g-focus-tabs"`)
	if focusTabsStart < 0 {
		t.Fatal("grimm.html missing #g-focus-tabs")
	}
	focusTabsEnd := strings.Index(html[focusTabsStart:], `</div>`)
	focusTabs := html[focusTabsStart : focusTabsStart+focusTabsEnd]
	if !strings.Contains(focusTabs, `data-ftab="updates"`) || !strings.Contains(focusTabs, `data-ftab="log"`) {
		t.Errorf("#g-focus-tabs should contain Updates and Log tabs, got:\n%s", focusTabs)
	}
	if strings.Contains(focusTabs, `data-ftab="reply"`) || strings.Contains(focusTabs, `data-ftab="task"`) || strings.Contains(focusTabs, `data-ftab="bus"`) {
		t.Errorf("#g-focus-tabs should not have old reply/task/bus tabs, got:\n%s", focusTabs)
	}

	// Mobile CSS: #g-pill hidden on mobile, .g-bus-panel NOT hidden on mobile, system bus rows hidden by default.
	mobileIdx := strings.Index(css, "@media (max-width: 780px)")
	if mobileIdx < 0 {
		t.Fatal("grimm.css missing mobile media query")
	}
	mobileCSS := css[mobileIdx:]
	if strings.Contains(mobileCSS, ".g-bus-panel { display: none") {
		t.Errorf("grimm.css must not hide .g-bus-panel on mobile")
	}
	if !strings.Contains(mobileCSS, ".g-pill") || !strings.Contains(mobileCSS, "display: none") {
		t.Errorf("grimm.css should hide .g-pill on mobile now that status dot is in session picker")
	}
	if !strings.Contains(css, ".g-bus:not(.show-system) > li.k-system") {
		t.Errorf("grimm.css should hide k-system bus rows by default")
	}
}

// TestGrimmRichMarkdownAndHelpersJS verifies rich markdown rendering extensions:
// - relative worktree paths become clickable .g-file-link pills
// - horizontal rules and strikethrough render
// - cleanUpdateBody strips boilerplate manager-wakeup framing
// - worked-run collapsing logic groups consecutive reasoning + tool_call items
func TestGrimmRichMarkdownAndHelpersJS(t *testing.T) {
	t.Parallel()
	node := requireNode(t)
	script := `
const assert = require("assert"), fs = require("fs"), vm = require("vm");
const src = fs.readFileSync("grimm.js", "utf8");
const sandbox = {
  window: { addEventListener() {}, matchMedia: () => ({ matches: false }) },
  document: {
    querySelector: () => null,
    querySelectorAll: () => [],
    addEventListener() {},
    createElement: (t) => ({ tagName: t.toUpperCase(), className: "", innerHTML: "", dataset: {}, style: {}, append() {}, addEventListener() {} }),
  },
  navigator: { userAgent: "" },
  location: { pathname: "/", hash: "" },
  matchMedia: () => ({ matches: false }),
  localStorage: { getItem: () => "", setItem() {} },
  sessionStorage: { getItem: () => "", setItem() {}, removeItem() {} },
  setInterval() {},
  clearInterval() {},
  setTimeout, clearTimeout,
  console, Date, Map, Set, RegExp, URL, CSS: { escape: (s) => s },
};
sandbox.window.window = sandbox.window;
vm.runInNewContext(src, sandbox);

const L = sandbox.window.grimmLabels;
assert.ok(L && typeof L.md === "function", "missing grimmLabels.md");
assert.strictEqual(typeof L.cleanUpdateBody, "function", "missing grimmLabels.cleanUpdateBody");
assert.strictEqual(typeof L.resolveRelativePath, "function", "missing grimmLabels.resolveRelativePath");

// 1. Relative worktree paths resolve when worktree is provided.
const rel = L.resolveRelativePath("work/notes/audit.md#L10-L20", "/w/app");
assert.ok(rel && rel.path === "/w/app/work/notes/audit.md" && rel.hash === "#L10-L20", "unexpected rel: " + JSON.stringify(rel));
assert.strictEqual(L.resolveRelativePath("../etc/passwd", "/w/app"), null, "must reject traversal");
assert.strictEqual(L.resolveRelativePath("https://example.com/a.md", "/w/app"), null, "must ignore URLs");

// 2. md() linkifies relative worktree paths inside inline code and prose when worktree is passed.
const html = L.md("See ` + "`work/notes/audit.md`" + ` and ~~old~~\n\n---\n\nDone.", [], "/w/app");
assert.ok(html.includes('class="g-file-link"'), "expected relative path to render as g-file-link: " + html);
assert.ok(html.includes('data-file-path="/w/app/work/notes/audit.md"'), "expected full worktree path in data-file-path: " + html);
assert.ok(html.includes("<del>old</del>"), "expected strikethrough <del>: " + html);
assert.ok(html.includes("<hr>"), "expected horizontal rule <hr>: " + html);

// 3. cleanUpdateBody strips manager wakeup boilerplate.
const rawUpd = "[Grimm update] (from the system, not the human)\n\nWorker **apollo** finished:\n- Done\n\nReview the update and report back to the human.";
const cleaned = L.cleanUpdateBody(rawUpd);
assert.ok(!cleaned.includes("[Grimm update]"), "boilerplate header not stripped: " + cleaned);
assert.ok(!cleaned.includes("Review the update"), "boilerplate footer not stripped: " + cleaned);
assert.ok(cleaned.includes("Worker **apollo** finished:"), "body content lost: " + cleaned);

console.log("ok");
`
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("grimm.js rich markdown/helper check failed: %v\n%s", err, out)
	}
}

// TestGrimmRunsRichMarkdownAndDedupeJS verifies that workflow done_summary and mid-run guidance
// render through markdown, and that gw-msg-actions suppresses items already shown in #g-needs-tray.
func TestGrimmRunsRichMarkdownAndDedupeJS(t *testing.T) {
	t.Parallel()
	node := requireNode(t)
	script := `
const assert = require("assert"), fs = require("fs"), vm = require("vm");
const src = fs.readFileSync("grimm_runs.js", "utf8");
function makeNode(tag, cls) {
  const children = [];
  return {
    tagName: (tag || "DIV").toUpperCase(),
    className: cls || "",
    dataset: {},
    hidden: false,
    innerHTML: "",
    textContent: "",
    children,
    classList: {
      add() {}, remove() {}, toggle() {},
      contains: (c) => (cls || "").split(/\s+/).includes(c),
    },
    append(ch) { children.push(ch); },
    addEventListener() {},
    contains: () => false,
    querySelector(sel) {
      if (sel === ".gw-msg-actions") return children.find((c) => c.className.includes("gw-msg-actions")) || null;
      return null;
    },
    querySelectorAll: () => [],
  };
}
const trayEl = makeNode("section", "gw-tray");
trayEl.id = "g-needs-tray";
const sandbox = {
  window: {
    grimmMd: (t) => "<p>MD:" + t + "</p>",
    matchMedia: () => ({ matches: false }),
  },
  CSS: { escape: (s) => s },
  document: {
    activeElement: null,
    getElementById(id) {
      if (id === "grimm") return { dataset: { session: "sess-1", secretsConfigured: "true" } };
      if (id === "g-needs-tray") return trayEl;
      return null;
    },
    createElement: (tag) => makeNode(tag),
    querySelector: () => null,
    querySelectorAll: () => [],
  },
  fetch: async () => ({ ok: true, status: 200, text: async () => "{}" }),
  console, Date, Map, Set, Promise, encodeURIComponent,
};
sandbox.window.window = sandbox.window;
vm.runInNewContext(src, sandbox);
const api = sandbox.window.grimmRuns;

// 1. done_summary and grimm_events guidance render through window.grimmMd.
const doneRun = {
  proposal_id: "11111111-1111-4111-8111-111111111111",
  workflow_name: "Factory Task",
  proposal_status: "applied",
  run_id: "22222222-2222-4222-8222-222222222222",
  run_status: "succeeded",
  done_summary: "**All green** — see audit.md",
  grimm_events: [{ kind: "input", text: "Use **markdown** here", at: "2026-11-29T01:00:00Z" }],
};
api.update([doneRun]);
const card = api.renderCard({ item_id: "m1", kind: "workflow_request", data: { proposalId: doneRun.proposal_id } });
assert.ok(card.innerHTML.includes("<p>MD:**All green** — see audit.md</p>"), "done_summary should render via grimmMd: " + card.innerHTML);
assert.ok(card.innerHTML.includes("<p>MD:Use **markdown** here</p>"), "grimm_events guidance should render via grimmMd: " + card.innerHTML);

// 2. Deduplication: pending proposal already in #g-needs-tray is suppressed from gw-msg-actions.
const pending = {
  proposal_id: "f115fabe-1111-4111-8111-111111111111",
  workflow_name: "Factory Task",
  proposal_status: "pending",
  summary: "Pending proposal",
  created_at: "2026-11-29T01:00:00Z",
};
api.update([pending]);
assert.strictEqual(trayEl.hidden, false, "tray should be visible");
const msgNode = makeNode("div", "g-msg grimm");
msgNode.dataset.id = "t1.5";
const slot = makeNode("div", "gw-msg-actions");
slot.hidden = true;
msgNode.append(slot);
api.syncMessageActions(msgNode, "Proposal f115fabe needs approval.", "t1.5");
assert.strictEqual(slot.hidden, true, "gw-msg-actions should stay hidden when proposal is already in #g-needs-tray");

console.log("ok");
`
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("grimm_runs.js rich/dedupe check failed: %v\n%s", err, out)
	}
}

// TestGrimmSimplifyCaptureBrowser seeds a realistic throwaway Grimm session and runs the Playwright
// script at GRIMM_CAPTURE_SCRIPT against it for before/after screenshot verification. Skipped unless set.
func TestGrimmSimplifyCaptureBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_CAPTURE_SCRIPT")
	if script == "" {
		t.Skip("GRIMM_CAPTURE_SCRIPT not set")
	}
	d := dbtest.New(t)
	aai := fakeAssemblyAI(t, "demo-key", "demo-tok")
	h := newServer(t, d, d.Owner, "v", func(c *Config) {
		c.AssemblyAIKey = "demo-key"
		c.AssemblyAITokenURL = aai.URL
	})
	id, stream := readySession(t, h)
	ctx := t.Context()

	// Create a throwaway workflow for pending proposal + sign-off cards.
	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "claude"
	def.Orchestrator.Model = "claude-opus-5-5"
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Build it"},
		{ID: "signoff", Kind: workflow.KindSignoff, Title: "Sign off", Instructions: "Human sign off", RequireHumanSignoff: true},
	}
	wfBodyJSON, _ := json.Marshal(map[string]any{"name": "Factory Task", "description": "Demo pipeline", "definition": def})
	if wfRec := call(t, h, "POST", "/api/workflows", string(wfBodyJSON), sameOriginFetch); wfRec.Code != http.StatusCreated {
		t.Fatalf("create workflow: %d %s", wfRec.Code, wfRec.Body)
	}

	if rec := call(t, h, "POST", "/api/grimm/sessions/"+id+"/messages", `{"text":"Audit the mobile layout and render worker updates as rich markdown."}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("message: %d %s", rec.Code, rec.Body)
	}
	msgCmd := stream.command()
	succeed(t, stream, msgCmd, `{}`)

	rep := wfReport()
	rep.Paseo.Providers = []hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Label: "Claude Opus 5.5"}}},
		{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon-medium", Label: "Gemini 4 Neon Medium"}}},
	}
	rep.Paseo.Agents = append(rep.Paseo.Agents,
		hostclient.Agent{ID: "mgr-ready", WorkspaceID: "w-app", Provider: "claude", Status: "idle", CreatedAt: time.Now().Add(-5 * time.Minute)},
		hostclient.Agent{ID: "w-1", WorkspaceID: "w-app", Provider: "claude", Status: "running", CreatedAt: time.Now().Add(-3 * time.Minute)},
		hostclient.Agent{ID: "w-2", WorkspaceID: "w-app", Provider: "antigravity", Status: "idle", CreatedAt: time.Now().Add(-4 * time.Minute)},
	)
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// Wait for manager agent_id to be recorded, then request a pending workflow proposal.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_managers WHERE session_id = $1`, id).Scan(&aid)
		if aid == "mgr-ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for manager")
		}
		time.Sleep(25 * time.Millisecond)
	}

	hostKey := keyOf(t, h, "host-1")
	agentPost := func(c grimm.Call) {
		t.Helper()
		b, _ := json.Marshal(c)
		r := call(t, anon(h), "POST", grimm.AgentPath, string(b), map[string]string{
			"Authorization":   "Bearer " + hostKey,
			grimm.AgentHeader: "mgr-ready",
			"Content-Type":    "application/json",
		})
		if r.Code != 200 {
			t.Fatalf("agent call %v: %d %s", c.Args, r.Code, r.Body)
		}
	}
	agentPost(grimm.Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Factory Task",
		Summary:  "Simplify Grimm mobile UI and add rich worker cards",
		Text:     "Repo: /w/app\n\nSimplify the mobile chrome and render worker bus messages with markdown.",
	})
	var propID string
	if err := d.Owner.QueryRow(ctx, `SELECT proposal_id::text FROM grimm_workflow_runs WHERE session_id = $1 LIMIT 1`, id).Scan(&propID); err != nil {
		t.Fatalf("find proposal: %v", err)
	}

	var acct int64
	if err := d.Owner.QueryRow(ctx, `SELECT account_id FROM grimm_sessions WHERE id = $1`, id).Scan(&acct); err != nil {
		t.Fatal(err)
	}

	// Hire a second worker ("apollo") via the API so all columns/events are populated cleanly.
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+id+"/workers", `{"name":"apollo","role":"analyst","task":"Audit mobile layout and write report"}`, sameOriginFetch); rec.Code != 201 {
		t.Fatalf("hire apollo: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{"agentId":"w-2"}`)
	for {
		var agent string
		_ = d.Owner.QueryRow(ctx, `SELECT agent_id FROM grimm_workers WHERE session_id = $1 AND name = 'apollo'`, id).Scan(&agent)
		if agent == "w-2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for apollo agent")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := d.Owner.Exec(ctx, `UPDATE grimm_workers SET status = 'idle', last_response = $2 WHERE session_id = $1 AND name = 'apollo'`,
		id, "## Audit Summary\n\n- Reduced header to **3 tap targets**\n- Folded consecutive steps into a pill\n- Saved full notes in `work/notes/audit.md`"); err != nil {
		t.Fatalf("update worker apollo: %v", err)
	}

	// Seed manager transcript: seq 1 is the prestart warm-up prompt, seq 2 is the human's first message,
	// followed by consecutive reasoning + tool_call steps and Grimm's reply mentioning the proposal.
	now := time.Now().Add(1 * time.Second)
	mgrBatch := hostclient.TranscriptBatch{Host: "host-1", AgentID: "mgr-ready", Epoch: "e1", Replace: true, Entries: []hostclient.TranscriptEntry{
		{SeqStart: 1, SeqEnd: 1, At: now.Add(-10 * time.Second), Item: json.RawMessage(`{"type":"user_message","text":"warm-up"}`)},
		{SeqStart: 2, SeqEnd: 2, At: now, Item: json.RawMessage(`{"type":"user_message","text":"Audit the mobile layout and render worker updates as rich markdown."}`)},
		{SeqStart: 3, SeqEnd: 3, At: now.Add(1 * time.Second), Item: json.RawMessage(`{"type":"reasoning","text":"Let me check the roster and hire an analyst to audit the UI elements."}`)},
		{SeqStart: 4, SeqEnd: 4, At: now.Add(2 * time.Second), Item: json.RawMessage(`{"type":"tool_call","name":"Bash","status":"completed","detail":{"type":"shell","command":"intelligence grimm ctl hire --role analyst --name apollo","output":"hired apollo (analyst) on antigravity/gemini-4-neon-medium"}}`)},
		{SeqStart: 5, SeqEnd: 5, At: now.Add(3 * time.Second), Item: json.RawMessage(`{"type":"tool_call","name":"Bash","status":"completed","detail":{"type":"shell","command":"intelligence grimm bus read --limit 10","output":"[1] apollo -> grimm (result): Audit complete"}}`)},
		{SeqStart: 6, SeqEnd: 6, At: now.Add(4 * time.Second), Item: json.RawMessage(fmt.Sprintf(`{"type":"assistant_message","text":"**apollo** finished the mobile UI audit and **athena** is implementing the changes.\n\n- Proposal %s is ready for your approval below.\n- Full notes are in `+"`work/notes/audit.md`"+`."}`, propID[:8]))},
	}}
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &mgrBatch}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// Seed worker transcript for athena (w-1) so Worker Focus has rich live log entries.
	wBatch := hostclient.TranscriptBatch{Host: "host-1", AgentID: "w-1", Epoch: "e1", Replace: true, Entries: []hostclient.TranscriptEntry{
		{SeqStart: 1, SeqEnd: 1, At: now, Item: json.RawMessage(`{"type":"reasoning","text":"Checking grimm.css and grimm.js for mobile breakpoints and bus rendering."}`)},
		{SeqStart: 2, SeqEnd: 2, At: now.Add(1 * time.Second), Item: json.RawMessage(`{"type":"tool_call","name":"Read","status":"completed","detail":{"type":"read","filePath":"/w/app/internal/web/grimm.js"}}`)},
		{SeqStart: 3, SeqEnd: 3, At: now.Add(2 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"Found the rendering path:\n\n1. ` + "`busLi()`" + ` sets plain ` + "`textContent`" + `\n2. ` + "`grimm.css`" + ` hides ` + "`.g-bus-panel`" + ` on mobile\n\nPatching both now."}`)},
	}}
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &wBatch}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// Seed thread update (with boilerplate) + rich bus messages (result, handoff, system).
	updateBody := "[Grimm update] (from the system, not the human)\n\nWorker **apollo** finished:\n- Audited 27 UI elements in `work/notes/audit.md`\n- Recommended collapsing 3 tabs into **Chat** and **Team**\n\nReview the update and report back to the human."
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, data, created_at) VALUES ($1,$2,'thread','system','','update',$3,'{"summaries":["apollo finished"]}', now()+interval '5 seconds')`,
			[]any{id, acct, updateBody},
		},
		{
			`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body) VALUES ($1,$2,'bus','apollo','grimm','result',$3)`,
			[]any{id, acct, "**Audit complete** → see `work/notes/audit.md`\n\n- Fold `#g-pill` status dot into the session picker\n- Un-hide `.g-bus-panel` on mobile\n\n```sh\nmake test-pkg PKG=./internal/web\n```"},
		},
		{
			`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body) VALUES ($1,$2,'bus','athena','all','handoff',$3)`,
			[]any{id, acct, "Updated `internal/web/grimm.js` to render bus cards with **markdown** and worktree links."},
		},
		{
			`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body) VALUES ($1,$2,'bus','grimm','athena','system','Hired athena (builder).')`,
			[]any{id, acct},
		},
	} {
		if _, err := d.Owner.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed message: %v", err)
		}
	}

	if rec := call(t, h, "POST", "/api/grimm/sessions/"+id+"/directives", `{"text":"Keep all crucial actions within 2 taps on Pixel."}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("directive: %d %s", rec.Code, rec.Body)
	}

	var threadCount, workerCount, busCount int
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_thread WHERE session_id = $1`, id).Scan(&threadCount)
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_worker_status WHERE session_id = $1`, id).Scan(&workerCount)
	_ = d.Owner.QueryRow(ctx, `SELECT count(*) FROM grimm_messages WHERE session_id = $1 AND channel = 'bus'`, id).Scan(&busCount)
	t.Logf("seeded counts: thread=%d workers=%d bus=%d", threadCount, workerCount, busCount)

	srv := serve(t, h)
	c := h.cookie
	outDir := os.Getenv("GRIMM_CAPTURE_OUT")
	if outDir == "" {
		outDir = t.TempDir()
	}
	prefix := os.Getenv("GRIMM_CAPTURE_PREFIX")
	if prefix == "" {
		prefix = "capture"
	}
	cmd := exec.CommandContext(ctx, "python3", script, srv.URL+"/grimm/"+id, c.Name, c.Value, outDir, prefix)
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	fmt.Println(string(b))
	if err != nil {
		t.Fatalf("capture script failed: %v", err)
	}
}

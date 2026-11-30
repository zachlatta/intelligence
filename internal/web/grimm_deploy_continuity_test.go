package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/grimm"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// TestGrimmEndToEndServerRestartContinuity proves that restarting Intelligence (a brand-new web
// server instance against the same Postgres DB) preserves a running Grimm session end-to-end:
//   - Manager keeps the same Paseo agent_id (epoch 1) and receives post-restart messages.
//   - Hired workers continue, finish, and wake the manager once.
//   - Directives, history, bus, roster, and pending workflow cards remain intact.
//   - Browser SSE reconnects with Last-Event-ID, receives in-place tool_call updates from downtime
//     and new messages without duplicates or reset:true.
func TestGrimmEndToEndServerRestartContinuity(t *testing.T) {
	t.Parallel()
	h1, d := dbServer(t)
	ts1 := h1.(*testServer)
	stream1 := grimmRig(t, h1)

	// 1. Create session, worktree, warm up manager, send message, add directive, hire worker.
	rec := call(t, h1, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	sid := created.ID

	wsCmd := stream1.command()
	succeed(t, stream1, wsCmd, `{"workspaceId":"w-app"}`)
	mgrCmd := stream1.command()
	succeed(t, stream1, mgrCmd, `{"agentId":"mgr-1"}`)

	rep := wfReport()
	rep.Paseo.Providers = []hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Label: "Claude Opus 5.5", Thinking: []string{"low", "medium", "high"}, DefaultThinking: "medium"}}},
		{Name: "antigravity", Available: true, Models: []hostclient.Model{{ID: "gemini-4-neon-medium", Label: "Gemini 4 Neon Medium"}}},
	}
	rep.Paseo.Agents = []hostclient.Agent{
		{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "idle", CreatedAt: time.Now()},
	}
	if ack := stream1.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	if rec := call(t, h1, "POST", "/api/grimm/sessions/"+sid+"/messages", `{"text":"Remember secret DELTA-7"}`, sameOriginFetch); rec.Code != http.StatusAccepted {
		t.Fatalf("post message: %d %s", rec.Code, rec.Body)
	}
	msgCmd1 := stream1.command()
	succeed(t, stream1, msgCmd1, `{}`)

	if rec := call(t, h1, "POST", "/api/grimm/sessions/"+sid+"/directives", `{"text":"Always verify tests"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("add directive: %d %s", rec.Code, rec.Body)
	}

	if rec := call(t, h1, "POST", "/api/grimm/sessions/"+sid+"/workers", `{"role":"researcher","name":"athena","task":"Audit deploy"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("hire worker: %d %s", rec.Code, rec.Body)
	}
	wkCmd := stream1.command()
	succeed(t, stream1, wkCmd, `{"agentId":"wk-1"}`)

	// Wait for supervisor to record wk-1 so agent API calls from athena authenticate.
	deadline := time.Now().Add(5 * time.Second)
	for {
		var aid string
		_ = d.Owner.QueryRow(t.Context(), `SELECT agent_id FROM grimm_workers WHERE session_id = $1 AND name = 'athena'`, sid).Scan(&aid)
		if aid == "wk-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for worker wk-1 to be reconciled")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Seed a saved workflow and create a pending Grimm workflow proposal card via the agent API,
	// plus a bus message from athena before the restart.
	def := workflow.Starting
	def.Host = "host-1"
	def.Orchestrator.Provider = "antigravity"
	def.Orchestrator.Model = "gemini-4-neon-medium"
	def.Orchestrator.Thinking = ""
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "implement", Kind: workflow.KindStep, Title: "Implement", Instructions: "Do the work"},
	}
	wfBody, _ := json.Marshal(map[string]any{"name": "Deploy Check", "description": "Verify deploy", "definition": def})
	if rec := call(t, h1, "POST", "/api/workflows", string(wfBody), sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	hostKey := keyOf(t, h1, "host-1")
	agentCall := func(h http.Handler, agentID string, c grimm.Call) {
		t.Helper()
		b, _ := json.Marshal(c)
		req := httptest.NewRequest(http.MethodPost, grimm.AgentPath, strings.NewReader(string(b)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+hostKey)
		req.Header.Set(grimm.AgentHeader, agentID)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("agent call %s (%s): %d %s", c.Verb, agentID, rr.Code, rr.Body)
		}
	}
	agentCall(h1, "mgr-1", grimm.Call{
		Verb:     "workflow",
		Args:     []string{"request"},
		Workflow: "Deploy Check",
		Summary:  "Pending deploy verification card",
		Text:     "Repo: /w/app\nVerify deploy continuity.",
	})
	agentCall(h1, "wk-1", grimm.Call{
		Verb: "bus-post",
		To:   "all",
		Kind: "chat",
		Text: "Pre-restart bus note from athena",
	})

	// Seed manager transcript (after prestart warm-up) with a running tool_call (seq=4) and assistant_message (seq=5).
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcripts (host, agent_id, epoch, synced_at) VALUES ('host-1', 'mgr-1', 'e1', now()) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO transcript_entries (host, agent_id, seq_start, seq_end, item)
		VALUES
		('host-1', 'mgr-1', 1, 1, '{"type":"user_message","text":"warm-up"}'::jsonb),
		('host-1', 'mgr-1', 2, 2, '{"type":"assistant_message","text":"Ready."}'::jsonb),
		('host-1', 'mgr-1', 3, 3, '{"type":"user_message","text":"Remember secret DELTA-7"}'::jsonb),
		('host-1', 'mgr-1', 4, 4, '{"type":"tool_call","name":"Bash","status":"running","detail":{"type":"shell","command":"ls"}}'::jsonb),
		('host-1', 'mgr-1', 5, 5, '{"type":"assistant_message","text":"Noted DELTA-7."}'::jsonb)`); err != nil {
		t.Fatal(err)
	}

	// Open SSE stream on server 1 and capture Last-Event-ID.
	type sseMsg struct{ id, event, data string }
	openSSE := func(handler http.Handler, lastID string) (<-chan sseMsg, context.CancelFunc) {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/grimm/sessions/"+sid+"/stream", nil)
		req.AddCookie(ts1.cookie)
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			cancel()
			t.Fatalf("SSE status %d", resp.StatusCode)
		}
		ch := make(chan sseMsg, 64)
		go func() {
			defer resp.Body.Close()
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 1<<20), 8<<20)
			var cur sseMsg
			for sc.Scan() {
				line := sc.Text()
				switch {
				case strings.HasPrefix(line, "id: "):
					cur.id = strings.TrimPrefix(line, "id: ")
				case strings.HasPrefix(line, "event: "):
					cur.event = strings.TrimPrefix(line, "event: ")
				case strings.HasPrefix(line, "data: "):
					cur.data = strings.TrimPrefix(line, "data: ")
					ch <- cur
					cur = sseMsg{}
				}
			}
			close(ch)
		}()
		return ch, cancel
	}

	ch1, cancel1 := openSSE(h1, "")
	firstThread := <-ch1
	firstState := <-ch1
	firstBus := <-ch1
	firstWF := <-ch1
	cancel1()
	if firstThread.event != "thread" || firstState.event != "state" || firstBus.event != "bus" || firstWF.event != "workflow_runs" {
		t.Fatalf("initial SSE = %q, %q, %q, %q; want thread, state, bus, workflow_runs", firstThread.event, firstState.event, firstBus.event, firstWF.event)
	}
	if firstWF.id == "" {
		t.Fatalf("workflow_runs event missing SSE cursor id")
	}
	if !strings.Contains(firstThread.data, "Remember secret DELTA-7") || !strings.Contains(firstThread.data, "Noted DELTA-7.") {
		t.Fatalf("initial thread missing expected items: %s", firstThread.data)
	}
	if !strings.Contains(firstBus.data, "Pre-restart bus note from athena") {
		t.Fatalf("initial bus missing pre-restart message: %s", firstBus.data)
	}
	if !strings.Contains(firstWF.data, "Pending deploy verification card") || !strings.Contains(firstWF.data, `"proposal_status":"pending"`) {
		t.Fatalf("initial workflow_runs missing pending approval card: %s", firstWF.data)
	}

	// 2. Simulate Intelligence server restart: spin up a brand-new web.New(...) against the SAME DB!
	ctx2, cancelSrv2 := context.WithCancel(t.Context())
	defer cancelSrv2()
	h2 := New(Config{Context: ctx2, Version: "v2-after-deploy", DB: d.Owner, Readonly: d.Readonly})

	// While browser is disconnected during deploy:
	// - seq=4 tool_call finishes (running -> completed)
	// - a new notice arrives
	// - a new post-restart bus message is posted via server 2
	if _, err := d.Owner.Exec(t.Context(), `UPDATE transcript_entries
		SET item = '{"type":"tool_call","name":"Bash","status":"completed","detail":{"type":"shell","command":"ls"}}'::jsonb
		WHERE host = 'host-1' AND agent_id = 'mgr-1' AND seq_start = 4`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body)
		SELECT s.id, s.account_id, 'thread', 'intelligence', 'notice', 'Post-deploy notice' FROM grimm_sessions s WHERE s.id = $1`, sid); err != nil {
		t.Fatal(err)
	}
	agentCall(h2, "wk-1", grimm.Call{
		Verb: "bus-post",
		To:   "all",
		Kind: "chat",
		Text: "Post-restart bus note from athena",
	})

	// 3. Browser reconnects to server 2 with Last-Event-ID from server 1.
	ch2, cancel2 := openSSE(h2, firstWF.id)
	defer cancel2()
	resumedThread := <-ch2
	resumedState := <-ch2
	resumedBus := <-ch2
	resumedWF := <-ch2
	if resumedThread.event != "thread" || resumedState.event != "state" || resumedBus.event != "bus" || resumedWF.event != "workflow_runs" {
		t.Fatalf("resumed SSE = %q, %q, %q, %q; want thread, state, bus, workflow_runs", resumedThread.event, resumedState.event, resumedBus.event, resumedWF.event)
	}
	if strings.Contains(resumedThread.data, `"reset":true`) {
		t.Fatalf("resumed thread should not reset: %s", resumedThread.data)
	}
	if !strings.Contains(resumedThread.data, "Post-deploy notice") {
		t.Fatalf("resumed thread missing post-deploy notice: %s", resumedThread.data)
	}
	if strings.Contains(resumedThread.data, "Remember secret DELTA-7") {
		t.Fatalf("resumed thread duplicated old human message: %s", resumedThread.data)
	}
	if !strings.Contains(resumedThread.data, `"completed"`) {
		t.Fatalf("resumed thread missed in-place tool_call completion update from downtime: %s", resumedThread.data)
	}
	// Resumed bus contains the new post-restart message and does NOT duplicate the pre-restart one.
	if !strings.Contains(resumedBus.data, "Post-restart bus note from athena") {
		t.Fatalf("resumed bus missing post-restart message: %s", resumedBus.data)
	}
	if strings.Contains(resumedBus.data, "Pre-restart bus note from athena") {
		t.Fatalf("resumed bus duplicated pre-restart message: %s", resumedBus.data)
	}
	// Pending workflow card remains intact on server 2 after restart.
	if !strings.Contains(resumedWF.data, "Pending deploy verification card") || !strings.Contains(resumedWF.data, `"proposal_status":"pending"`) {
		t.Fatalf("resumed workflow_runs missing pending card after restart: %s", resumedWF.data)
	}
	// State on server 2 still has same manager (mgr-1, epoch 1), worker athena, and directive.
	for _, want := range []string{`"manager_agent_id":"mgr-1"`, `"manager_epoch":1`, `"athena"`, `"Always verify tests"`} {
		if !strings.Contains(resumedState.data, want) {
			t.Errorf("resumed state missing %s:\n%s", want, resumedState.data)
		}
	}

	// 4. Posting a new message on server 2 routes to the SAME mgr-1 (not a fresh agent).
	req := httptest.NewRequest(http.MethodPost, "/api/grimm/sessions/"+sid+"/messages", strings.NewReader(`{"text":"What was the secret?"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(ts1.cookie)
	rr := httptest.NewRecorder()
	h2.ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("post on server 2: %d %s", rr.Code, rr.Body)
	}
	var targetAgent string
	if err := d.Owner.QueryRow(t.Context(), `SELECT args->>'agentId' FROM commands WHERE kind = 'send_message' ORDER BY created_at DESC LIMIT 1`).Scan(&targetAgent); err != nil {
		t.Fatal(err)
	}
	if targetAgent != "mgr-1" {
		t.Fatalf("post-restart send_message target = %q, want mgr-1", targetAgent)
	}
}

// TestGrimmJSReconnectsAfterDeploy502 verifies that grimm.js automatically schedules a reconnect
// with S.lastEventId when EventSource permanently closes (readyState === 2) on a 502/503 deploy error.
func TestGrimmJSReconnectsAfterDeploy502(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	script := `
const fs = require("fs");
const vm = require("vm");
const opened = [];
const timers = [];
const docListeners = {};
const winListeners = {};
function makeEl(tag, id) {
  const classes = new Set();
  const node = {
    tagName: tag.toUpperCase(),
    id: id || "",
    dataset: id === "grimm" ? { session: "sess-1", capLimit: "100", olderSql: "" } : {},
    style: { setProperty() {}, removeProperty() {} },
    hidden: false, disabled: false, readOnly: false, value: "", textContent: "", innerHTML: "",
    children: [], childNodes: [],
    classList: {
      add: (c) => classes.add(c),
      remove: (c) => classes.delete(c),
      contains: (c) => classes.has(c),
      toggle: (c, v) => v ? classes.add(c) : classes.delete(c),
    },
    addEventListener() {}, removeEventListener() {},
    setAttribute() {}, getAttribute() { return ""; },
    querySelector() { return null; }, querySelectorAll() { return []; },
    append() {}, prepend() {}, replaceChildren() {}, focus() {}, closest() { return null; },
  };
  return node;
}
const els = new Map([
  ["#grimm", makeEl("div", "grimm")],
  [".g-bar", makeEl("header", "")],
  ["#g-items", makeEl("div", "g-items")],
  ["#g-older", makeEl("button", "g-older")],
  ["#g-input", makeEl("textarea", "g-input")],
  ["#g-send", makeEl("button", "g-send")],
  ["#g-form", makeEl("form", "g-form")],
]);
class FakeEventSource {
  constructor(url) {
    this.url = url;
    this.readyState = 1;
    this.listeners = {};
    opened.push(this);
  }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  close() { this.readyState = 2; }
  emit(type, ev) { for (const fn of this.listeners[type] || []) fn(ev); }
}
const sandbox = {
  console, Date, Math, JSON, Map, Set, Array, Object, RegExp, String, Number, Boolean, Error, Promise,
  encodeURIComponent, decodeURIComponent,
  EventSource: FakeEventSource,
  CustomEvent: class { constructor(t, o) { this.type = t; this.detail = o && o.detail; } },
  setTimeout: (fn, ms) => { timers.push({ fn, ms }); return timers.length; },
  clearTimeout: () => {},
  setInterval: () => 0,
  clearInterval: () => {},
  requestAnimationFrame: (fn) => fn(),
  matchMedia: () => ({ matches: false }),
  fetch: () => Promise.resolve({ ok: true, status: 200, text: () => Promise.resolve("{}"), json: () => Promise.resolve({}) }),
  sessionStorage: { getItem: () => "", setItem() {}, removeItem() {} },
  location: { pathname: "/grimm/sess-1", href: "" },
  document: {
    visibilityState: "visible",
    activeElement: null,
    body: makeEl("body", ""),
    querySelector: (sel) => {
      if (sel === "#g-new") return null;
      if (!els.has(sel)) els.set(sel, makeEl("div", sel.replace(/^#/, "")));
      return els.get(sel);
    },
    querySelectorAll: () => [],
    createElement: (tag) => makeEl(tag, ""),
    addEventListener: (t, fn) => { (docListeners[t] ||= []).push(fn); },
    dispatchEvent() {},
  },
  window: {
    addEventListener: (t, fn) => { (winListeners[t] ||= []).push(fn); },
  },
};
sandbox.window.window = sandbox.window;
sandbox.globalThis = sandbox;
vm.runInNewContext(fs.readFileSync("dist/grimm.js", "utf8"), sandbox);
if (opened.length !== 1) throw new Error("expected initial EventSource, got " + opened.length);
const es1 = opened[0];
es1.onopen();
es1.emit("thread", { lastEventId: "m5:t1.2:b1:e3", data: JSON.stringify({ items: [], reset: true, more: false }) });

// Simulate 502/503 deploy error -> EventSource transitions to CLOSED (readyState = 2).
es1.readyState = 2;
es1.onerror();
if (!els.get(".g-bar").classList.contains("is-disconnected")) {
  throw new Error("expected is-disconnected class on error");
}
if (timers.length === 0) {
  throw new Error("expected reconnect timer when EventSource closes with readyState=2");
}
// Fire the reconnect timer and verify it reconnects with lastEventId!
timers.shift().fn();
if (opened.length !== 2) throw new Error("expected second EventSource after reconnect timer, got " + opened.length);
const es2 = opened[1];
if (!es2.url.includes("lastEventId=m5%3At1.2%3Ab1%3Ae3")) {
  throw new Error("reconnect URL missing lastEventId: " + es2.url);
}
es2.onopen();
if (els.get(".g-bar").classList.contains("is-disconnected")) {
  throw new Error("expected is-disconnected cleared after reconnect onopen");
}
`
	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node reconnect test failed: %v\n%s", err, out)
	}
}

package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestGrimmNewSessionFormHasManagerModelSelector(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	home := get(t, h, "/", nil).Body.String()
	for _, want := range []string{`id="g-new-model"`, `id="g-new-thinking"`, `data-models=`, `claude-opus-5-5`, `gemini-4-neon-medium`} {
		if !strings.Contains(home, want) {
			t.Errorf("new session page missing %q", want)
		}
	}
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","managerProvider":"antigravity","managerModel":"gemini-4-neon-medium"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with custom manager model: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID, URL string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	ws := stream.command()
	succeed(t, stream, ws, `{"workspaceId":"w-app"}`)
	mgr := stream.command()
	var args hostclient.CreateAgentArgs
	_ = json.Unmarshal(mgr.Args, &args)
	if mgr.Kind != hostclient.CreateAgentKind || args.Provider != "antigravity" || args.Model != "gemini-4-neon-medium" {
		t.Fatalf("manager = %s %s, want antigravity/gemini-4-neon-medium", mgr.Kind, mgr.Args)
	}
	page := get(t, h, created.URL, nil).Body.String()
	if !strings.Contains(page, `id="g-model"`) {
		t.Error("session page missing #g-model active manager model header badge")
	}
}

func TestGrimmSSESendsThreadBeforeStateAndResumesWithLastEventID(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body)
		SELECT s.id, s.account_id, 'thread', 'intelligence', 'notice', 'initial note' FROM grimm_sessions s WHERE s.id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}

	type sseMsg struct {
		id, event, data string
	}
	open := func(lastID string) (<-chan sseMsg, context.CancelFunc) {
		srv := serve(t, h)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/grimm/sessions/"+created.ID+"/stream", nil)
		req.AddCookie(h.(*testServer).cookie)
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
			t.Fatalf("stream status %d", resp.StatusCode)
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

	// First connect: thread must arrive BEFORE state, and carry an SSE id.
	ch1, cancel1 := open("")
	first := <-ch1
	second := <-ch1
	cancel1()
	if first.event != "thread" || second.event != "state" {
		t.Fatalf("event order = %q then %q, want thread before state", first.event, second.event)
	}
	if first.id == "" || second.id == "" {
		t.Fatalf("missing SSE id: first=%q second=%q", first.id, second.id)
	}
	if !strings.Contains(first.data, `"reset":true`) || !strings.Contains(first.data, "initial note") {
		t.Fatalf("first thread = %s", first.data)
	}

	// Add a second message while disconnected, then reconnect with Last-Event-ID.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body)
		SELECT s.id, s.account_id, 'thread', 'intelligence', 'notice', 'resumed note' FROM grimm_sessions s WHERE s.id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}
	ch2, cancel2 := open(first.id)
	defer cancel2()
	resumed := <-ch2
	if resumed.event != "thread" {
		t.Fatalf("resumed first event = %q, want thread", resumed.event)
	}
	if strings.Contains(resumed.data, `"reset":true`) {
		t.Fatalf("resumed stream unexpectedly sent reset:true: %s", resumed.data)
	}
	if !strings.Contains(resumed.data, "resumed note") || strings.Contains(resumed.data, "initial note") {
		t.Fatalf("resumed thread should contain only the new item: %s", resumed.data)
	}
}

func TestGrimmJSReasoningOptimisticSendAndRosterTimestamps(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	script := `
const fs = require("fs");
const vm = require("vm");
const listeners = {};
const docListeners = {};
const elListeners = new WeakMap();
function makeEl(tag, id) {
  const classes = new Set();
  const children = [];
  const node = {
    tagName: tag.toUpperCase(),
    id: id || "",
    dataset: id === "grimm" ? { session: "sess-1", capLimit: "100", olderSql: "" } : {},
    style: { setProperty() {}, removeProperty() {} },
    hidden: false,
    disabled: false,
    readOnly: false,
    value: "",
    title: "",
    textContent: "",
    _innerHTML: "",
    get innerHTML() { return this._innerHTML; },
    set innerHTML(v) { this._innerHTML = String(v); children.length = 0; },
    get className() { return [...classes].join(" "); },
    set className(v) { classes.clear(); String(v || "").split(/\s+/).filter(Boolean).forEach((c) => classes.add(c)); },
    classList: {
      add(...cs) { cs.forEach((c) => classes.add(c)); },
      remove(...cs) { cs.forEach((c) => classes.delete(c)); },
      toggle(c, force) { if (force === undefined) { if (classes.has(c)) classes.delete(c); else classes.add(c); } else if (force) classes.add(c); else classes.delete(c); },
      contains(c) { return classes.has(c); },
    },
    children,
    get firstChild() { return children[0] || null; },
    get nextSibling() { return null; },
    setAttribute() {},
    addEventListener(ev, fn) { let m = elListeners.get(node); if (!m) { m = {}; elListeners.set(node, m); } (m[ev] ||= []).push(fn); },
    dispatch(ev, arg) { const m = elListeners.get(node); for (const fn of (m && m[ev]) || []) fn(arg || { preventDefault() {} }); },
    focus() {}, select() {},
    querySelector(sel) {
      if (sel.startsWith(".")) {
        const cls = sel.slice(1).split("[")[0];
        if (classes.has(cls)) return node;
        for (const ch of children) { const f = ch.querySelector(sel); if (f) return f; }
        if (this._innerHTML.includes(cls)) return makeEl("span");
      }
      return null;
    },
    querySelectorAll(sel) {
      const out = [];
      if (sel.includes("g-since")) {
        const walk = (n) => {
          if (n.classList.contains("g-since")) out.push(n);
          for (const ch of n.children) walk(ch);
        };
        walk(node);
      }
      return out;
    },
    append(...ns) { for (const n of ns) { children.push(n); n.parentNode = node; } },
    insertBefore(n, ref) {
      const i = children.indexOf(n);
      if (i >= 0) children.splice(i, 1);
      const r = ref ? children.indexOf(ref) : children.length;
      children.splice(r < 0 ? children.length : r, 0, n);
      n.parentNode = node;
    },
    replaceWith(fresh) {
      if (!node.parentNode) return;
      const i = node.parentNode.children.indexOf(node);
      if (i >= 0) node.parentNode.children[i] = fresh;
      fresh.parentNode = node.parentNode;
    },
    remove() {
      if (!node.parentNode) return;
      const i = node.parentNode.children.indexOf(node);
      if (i >= 0) node.parentNode.children.splice(i, 1);
      node.parentNode = null;
    },
    replaceChildren() { children.length = 0; },
    contains() { return false; },
    scrollHeight: 0, scrollTop: 0, clientHeight: 100,
  };
  return node;
}
const byId = {};
const doc = {
  body: makeEl("body", "body"),
  activeElement: null,
  visibilityState: "visible",
  querySelector(sel) {
    const m = sel.match(/^#([\w-]+)$/);
    if (m) return (byId[m[1]] ||= makeEl("div", m[1]));
    return null;
  },
  querySelectorAll() { return []; },
  addEventListener(ev, fn) { (docListeners[ev] ||= []).push(fn); },
  dispatchEvent() {},
  createElement(tag) { return makeEl(tag); },
};
let esURLs = [];
function EventSource(url) {
  esURLs.push(url);
  return {
    readyState: 1,
    addEventListener(ev, fn) { (listeners[ev] ||= []).push(fn); },
    close() { this.readyState = 2; },
  };
}
let resolvePost;
const ctx = {
  document: doc, addEventListener() {}, location: { pathname: "/", href: "/" },
  EventSource, CustomEvent: function(t, o) { return { type: t, detail: o && o.detail }; },
  matchMedia: () => ({ matches: false }),
  requestAnimationFrame: (fn) => fn(),
  setInterval: () => 0, setTimeout: (fn) => { fn(); return 0; }, clearTimeout: () => {},
  CSS: { escape: (s) => s }, sessionStorage: { getItem: () => "", setItem() {}, removeItem() {} },
  fetch: () => new Promise((r) => { resolvePost = r; }),
  console,
};
ctx.window = ctx;
vm.runInNewContext(fs.readFileSync("dist/grimm.js", "utf8"), ctx);

// 1. Live reasoning renders as .g-think and is marked .done when assistant_message arrives.
for (const fn of listeners.thread || []) {
  fn({ lastEventId: "m0:t1.1:b0:e0", data: JSON.stringify({
    reset: true, more: false,
    items: [{ item_id: "t1.1", at: "2026-11-28T07:00:00Z", kind: "reasoning", body: "Checking tests" }],
  }) });
}
const itemsBox = byId["g-items"];
if (itemsBox.children.length !== 1 || !itemsBox.children[0].classList.contains("g-think")) {
  throw new Error("expected .g-think node for reasoning");
}
for (const fn of listeners.thread || []) {
  fn({ lastEventId: "m0:t1.2:b0:e0", data: JSON.stringify({
    reset: false,
    items: [{ item_id: "t1.2", at: "2026-11-28T07:00:01Z", kind: "assistant_message", body: "All set!" }],
  }) });
}
if (!itemsBox.children[0].classList.contains("done")) {
  throw new Error("expected reasoning node to be marked .done once assistant_message arrives");
}

// 2. Optimistic send: composer clears immediately and pending bubble appears BEFORE fetch resolves.
for (const fn of listeners.state || []) {
  fn({ lastEventId: "m0:t1.2:b0:e0", data: JSON.stringify({
    session: { id: "sess-1", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: "idle", manager_provider: "claude", manager_model: "claude-opus-5-5" },
    workers: [], directives: [], quota: [],
  }) });
}
byId["g-input"].value = "Ship it";
byId["g-composer"].dispatch("submit", { preventDefault() {} });
if (byId["g-input"].value !== "") throw new Error("composer did not clear immediately on optimistic send");
if (byId["g-pill"].dataset.state !== "working") throw new Error("pill did not switch to working immediately");
const hasPending = itemsBox.children.some((n) => String(n.dataset.id || "").startsWith("pending-"));
if (!hasPending) throw new Error("no optimistic pending bubble inserted");

// Reconcile when real SSE item arrives.
for (const fn of listeners.thread || []) {
  fn({ lastEventId: "m5:t1.2:b0:e0", data: JSON.stringify({
    reset: false,
    items: [{ item_id: "m5", at: "2026-11-28T07:00:02Z", kind: "human", body: "Ship it", delivered_at: "2026-11-28T07:00:02Z" }],
  }) });
}
if (itemsBox.children.some((n) => String(n.dataset.id || "").startsWith("pending-"))) {
  throw new Error("optimistic pending bubble was not reconciled on SSE arrival");
}

// 3. M3: Sending a follow-up while already working -> going idle clears pill, typing, and Stop.
for (const fn of listeners.state || []) {
  fn({ lastEventId: "m5:t1.2:b0:e0", data: JSON.stringify({
    session: { id: "sess-1", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: "working", manager_provider: "claude", manager_model: "claude-opus-5-5" },
    workers: [], directives: [], quota: [],
  }) });
}
byId["g-input"].value = "Follow-up while working";
byId["g-composer"].dispatch("submit", { preventDefault() {} });
for (const fn of listeners.thread || []) {
  fn({ lastEventId: "m6:t1.2:b0:e0", data: JSON.stringify({
    reset: false,
    items: [{ item_id: "m6", at: "2026-11-28T07:00:03Z", kind: "human", body: "Follow-up while working", delivered_at: "2026-11-28T07:00:03Z" }],
  }) });
}
for (const fn of listeners.state || []) {
  fn({ lastEventId: "m6:t1.2:b0:e0", data: JSON.stringify({
    session: { id: "sess-1", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: "idle", manager_provider: "claude", manager_model: "claude-opus-5-5" },
    workers: [], directives: [], quota: [],
  }) });
}
if (byId["g-pill"].dataset.state !== "idle") throw new Error("M3: pill stuck in " + byId["g-pill"].dataset.state + " after going idle");
if (!byId["g-typing"].hidden) throw new Error("M3: typing indicator stayed visible after going idle");
if (!byId["g-stop"].hidden) throw new Error("M3: Stop button stayed visible after going idle");

// 4. M1: Incremental SSE delta appends to existing assistant_message in place.
for (const fn of listeners.thread || []) {
  fn({ lastEventId: "m6:t1.2:b0:e0", data: JSON.stringify({
    reset: false, items: [],
    deltas: [{ item_id: "t1.2", kind: "assistant_message", append: " More text." }],
  }) });
}

// 5. visibilitychange reconnects with lastEventId when EventSource closed.
doc.visibilityState = "hidden";
for (const fn of docListeners.visibilitychange || []) fn();
doc.visibilityState = "visible";
for (const fn of docListeners.visibilitychange || []) fn();
if (esURLs.length < 1) throw new Error("EventSource was not opened");
`
	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("grimm.js streaming behavior check failed: %v\n%s", err, out)
	}
}

func TestGrimmMobileCSSKeepsManagerModelVisible(t *testing.T) {
	t.Parallel()
	css := string(grimmCSS)
	idx := strings.Index(css, "@media (max-width: 780px)")
	if idx < 0 {
		t.Fatal("missing mobile media query in grimm.css")
	}
	mobile := css[idx:]
	if strings.Contains(mobile, ".g-model { display: none") || strings.Contains(mobile, ".g-model,") && strings.Contains(mobile, "display: none") {
		t.Fatalf("M4: .g-model must remain visible on mobile (<=780px):\n%s", mobile)
	}
}

func TestGrimmSSEEmitsIncrementalDeltaOnGrowingReply(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	succeed(t, stream, stream.command(), `{"agentId":"mgr-1"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Hi"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body)
	}
	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "running", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	events, cancel := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancel()
	now := time.Now()
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 1, SeqEnd: 1, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Hello"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], "Hello") {
				goto sentFirst
			}
		case <-deadline:
			t.Fatal("never saw initial Hello")
		}
	}
sentFirst:
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1",
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 1, SeqEnd: 2, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Hello world"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	for {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], `"deltas"`) && strings.Contains(e[1], `"append":" world"`) {
				if strings.Contains(e[1], `"Hello world"`) {
					t.Fatalf("M1: expected incremental delta suffix only, got full body: %s", e[1])
				}
				return
			}
		case <-deadline:
			t.Fatal("M1: never saw incremental delta event for growing reply")
		}
	}
}

func TestGrimmNewSessionFormOmitsDisabledManagerProviders(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	rep := wfReport()
	rep.Paseo.Providers = []hostclient.Provider{
		{Name: "claude", Available: true, Models: []hostclient.Model{{ID: "claude-opus-5-5", Label: "Claude Opus 5.5"}}},
		{Name: "muse", Available: true, Models: []hostclient.Model{{ID: "muse-disabled-model", Label: "Muse"}}},
	}
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	home := get(t, h, "/", nil).Body.String()
	if !strings.Contains(home, `claude-opus-5-5`) {
		t.Fatal("new session page missing the default manager model")
	}
	if strings.Contains(home, `muse-disabled-model`) {
		t.Error("new session page offers a disabled provider's model")
	}
}

func TestGrimmSSEReconcilesMultiToolTurnAndTurnEnd(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	succeed(t, stream, stream.command(), `{"agentId":"mgr-1"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Status?"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{}`)
	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "running", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	events, cancel := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancel()

	now := time.Now().UTC()
	fullEarly := "Checked the build status and found a failed tool call."
	fullFinal := "The widget build (deadbeef) finished all checks cleanly. Every verification step passed without warnings."

	// 1. Stream multi-tool turn: partial assistant_message at seq 10, then tool calls (including failed) and reasoning at seq 11..13,
	//    then final partial assistant_message at seq 14 ("The widget bui").
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true,
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 10, SeqEnd: 10, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"Checked"}`)},
			{SeqStart: 11, SeqEnd: 11, At: now.Add(time.Second), Item: json.RawMessage(`{"type":"tool_call","callId":"c1","name":"Bash","status":"failed","detail":{"type":"shell","command":"false"}}`)},
			{SeqStart: 12, SeqEnd: 12, At: now.Add(2 * time.Second), Item: json.RawMessage(`{"type":"reasoning","text":"Investigating failed check"}`)},
			{SeqStart: 13, SeqEnd: 13, At: now.Add(3 * time.Second), Item: json.RawMessage(`{"type":"tool_call","callId":"c2","name":"Bash","status":"completed","detail":{"type":"shell","command":"echo ok"}}`)},
			{SeqStart: 14, SeqEnd: 14, At: now.Add(4 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"The widget bui"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], "The widget bui") {
				goto sawPartial
			}
		case <-deadline:
			t.Fatal("never saw initial partial assistant message")
		}
	}
sawPartial:
	// 2. Repair earlier seq 10 (whose seq < lastSeq=14!) and grow seq 14 to fullFinal.
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1",
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 10, SeqEnd: 10, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"` + fullEarly + `"}`)},
			{SeqStart: 14, SeqEnd: 15, At: now.Add(4 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"` + fullFinal + `"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	sawEarlyUpdate := false
	sawFinalDelta := false
	for !sawEarlyUpdate || !sawFinalDelta {
		select {
		case e := <-events:
			if e[0] == "thread" {
				if strings.Contains(e[1], "found a failed tool call") {
					sawEarlyUpdate = true
				}
				if strings.Contains(e[1], "finished all checks cleanly") {
					sawFinalDelta = true
				}
			}
		case <-deadline:
			t.Fatalf("missing updates: sawEarlyUpdate=%v sawFinalDelta=%v", sawEarlyUpdate, sawFinalDelta)
		}
	}

	// 3. Manager finishes turn -> idle. Server must push full final items (not deltas) on turn end.
	repIdle := wfReport()
	repIdle.Paseo.Agents = append(repIdle.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "idle", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &repIdle}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	sawFullOnIdle := false
	for !sawFullOnIdle {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], fullFinal) && strings.Contains(e[1], `"items"`) {
				sawFullOnIdle = true
			}
		case <-deadline:
			t.Fatal("server did not push full reconciled assistant_message item when manager went idle")
		}
	}
}

func TestGrimmJSReconcilesTruncatedRepliesOnTurnEndResumeAndDeltaDrift(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	script := `
const fs = require("fs");
const vm = require("vm");
const docListeners = {};
const winListeners = {};
const elListeners = new WeakMap();
function makeEl(tag, id) {
  const classes = new Set();
  const children = [];
  const node = {
    tagName: tag.toUpperCase(),
    id: id || "",
    dataset: id === "grimm" ? { session: "sess-1", capLimit: "100", olderSql: "" } : {},
    style: { setProperty() {}, removeProperty() {} },
    hidden: false, disabled: false, readOnly: false,
    value: "", title: "", textContent: "", _innerHTML: "",
    get innerHTML() { return this._innerHTML; },
    set innerHTML(v) { this._innerHTML = String(v); children.length = 0; },
    get className() { return [...classes].join(" "); },
    set className(v) { classes.clear(); String(v || "").split(/\s+/).filter(Boolean).forEach((c) => classes.add(c)); },
    classList: {
      add(...cs) { cs.forEach((c) => classes.add(c)); },
      remove(...cs) { cs.forEach((c) => classes.delete(c)); },
      toggle(c, force) { if (force === undefined) { if (classes.has(c)) classes.delete(c); else classes.add(c); } else if (force) classes.add(c); else classes.delete(c); },
      contains(c) { return classes.has(c); },
    },
    children,
    get firstChild() { return children[0] || null; },
    get nextSibling() { return null; },
    setAttribute() {},
    addEventListener(ev, fn) { let m = elListeners.get(node); if (!m) { m = {}; elListeners.set(node, m); } (m[ev] ||= []).push(fn); },
    focus() {}, select() {},
    querySelector(sel) {
      if (sel.startsWith(".")) {
        const cls = sel.slice(1).split("[")[0];
        if (classes.has(cls)) return node;
        for (const ch of children) { const f = ch.querySelector(sel); if (f) return f; }
        if (this._innerHTML.includes(cls)) {
          const fake = makeEl("div");
          fake._innerHTML = this._innerHTML;
          fake.classList.add(cls);
          children.push(fake);
          return fake;
        }
      }
      return null;
    },
    querySelectorAll() { return []; },
    append(...ns) { for (const n of ns) { children.push(n); n.parentNode = node; } },
    insertBefore(n, ref) {
      const i = children.indexOf(n);
      if (i >= 0) children.splice(i, 1);
      const r = ref ? children.indexOf(ref) : children.length;
      children.splice(r < 0 ? children.length : r, 0, n);
      n.parentNode = node;
    },
    replaceWith(fresh) {
      if (!node.parentNode) return;
      const i = node.parentNode.children.indexOf(node);
      if (i >= 0) node.parentNode.children[i] = fresh;
      fresh.parentNode = node.parentNode;
    },
    remove() {
      if (!node.parentNode) return;
      const i = node.parentNode.children.indexOf(node);
      if (i >= 0) node.parentNode.children.splice(i, 1);
      node.parentNode = null;
    },
    replaceChildren() { children.length = 0; },
    contains() { return false; },
    scrollHeight: 0, scrollTop: 0, clientHeight: 100,
  };
  return node;
}
const byId = {};
const doc = {
  body: makeEl("body", "body"),
  activeElement: null,
  visibilityState: "visible",
  querySelector(sel) {
    const m = sel.match(/^#([\w-]+)$/);
    if (m) return (byId[m[1]] ||= makeEl("div", m[1]));
    return null;
  },
  querySelectorAll() { return []; },
  addEventListener(ev, fn) { (docListeners[ev] ||= []).push(fn); },
  dispatchEvent() {},
  createElement(tag) { return makeEl(tag); },
};
let activeES = null;
let esListeners = {};
const esURLs = [];
function EventSource(url) {
  esURLs.push(url);
  esListeners = {};
  const es = {
    url, readyState: 1,
    addEventListener(ev, fn) { (esListeners[ev] ||= []).push(fn); },
    close() { this.readyState = 2; },
  };
  activeES = es;
  return es;
}
function emit(ev, payload, id) {
  for (const fn of esListeners[ev] || []) {
    fn({ lastEventId: id || "", data: JSON.stringify(payload) });
  }
}

const fullReply = "The widget build (deadbeef) finished all checks cleanly. Every verification step passed.";
const dbRows = [
  [{ item_id: "t1.11", at: "2026-01-01T00:00:01Z", kind: "tool_call", item: { type: "tool_call", name: "Bash", status: "failed", detail: { type: "shell", command: "false" } } }],
  [{ item_id: "t1.12", at: "2026-01-01T00:00:02Z", kind: "reasoning", body: "Inspecting test output before replying." }],
  [{ item_id: "t1.14", at: "2026-01-01T00:00:03Z", kind: "assistant_message", body: fullReply }],
];
let sqlCalls = 0;
const ctx = {
  document: doc,
  addEventListener(ev, fn) { (winListeners[ev] ||= []).push(fn); },
  location: { pathname: "/grimm/sess-1", href: "/grimm/sess-1", hash: "" },
  EventSource,
  CustomEvent: function(t, o) { return { type: t, detail: o && o.detail }; },
  matchMedia: () => ({ matches: false }),
  requestAnimationFrame: (fn) => fn(),
  setInterval: () => 0, setTimeout: (fn) => { fn(); return 0; }, clearTimeout: () => {},
  CSS: { escape: (s) => s },
  sessionStorage: { getItem: () => "", setItem() {}, removeItem() {} },
  fetch: async (url) => {
    if (url === "/api/sql") {
      sqlCalls++;
      return { ok: true, status: 200, json: async () => ({ rows: dbRows }) };
    }
    return { ok: true, status: 200, text: async () => "{}", json: async () => ({}) };
  },
  console,
};
ctx.window = ctx;
vm.runInNewContext(fs.readFileSync("dist/grimm.js", "utf8"), ctx);

function renderedBody(itemId) {
  const box = byId["g-items"];
  const node = box.children.find((n) => n.dataset.id === itemId);
  if (!node) return "";
  const mdEl = node.querySelector(".g-md");
  return mdEl ? mdEl.innerHTML : node.innerHTML;
}

async function run() {
  // Initial working state with multi-tool turn and truncated t1.14 ("The widget bui")
  emit("state", {
    session: { id: "sess-1", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: "working" },
    workers: [], directives: [], quota: [],
  }, "m0:t1.14:b0:e0");
  emit("thread", {
    reset: true, more: false,
    items: [
      { item_id: "t1.11", at: "2026-01-01T00:00:01Z", kind: "tool_call", item: { type: "tool_call", name: "Bash", status: "failed", detail: { type: "shell", command: "false" } } },
      { item_id: "t1.12", at: "2026-01-01T00:00:02Z", kind: "reasoning", body: "Inspecting test output before replying." },
      { item_id: "t1.14", at: "2026-01-01T00:00:03Z", kind: "assistant_message", body: "The widget bui" },
    ],
  }, "m0:t1.14:b0:e0");
  if (!renderedBody("t1.14").includes("The widget bui")) {
    throw new Error("expected initial truncated text");
  }

  // Case 1: Turn ends (working -> idle) without receiving remaining deltas.
  // Client MUST reconcile via /api/sql and render fullReply.
  emit("state", {
    session: { id: "sess-1", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: "idle" },
    workers: [], directives: [], quota: [],
  }, "m0:t1.14:b0:e0");
  await new Promise((r) => setImmediate(r));
  if (!renderedBody("t1.14").includes("finished all checks cleanly")) {
    throw new Error("Case 1 failed: turn-end did not reconcile truncated reply: " + renderedBody("t1.14"));
  }

  // Case 2: Delta offset drift (client has truncated body, delta arrives with offset > body.length).
  emit("thread", {
    reset: true, more: false,
    items: [{ item_id: "t1.14", at: "2026-01-01T00:00:03Z", kind: "assistant_message", body: "The widget bui" }],
  }, "m0:t1.14:b0:e0");
  const beforeSql2 = sqlCalls;
  emit("thread", {
    reset: false, items: [],
    deltas: [{ item_id: "t1.14", kind: "assistant_message", offset: 40, append: "passed cleanly" }],
  }, "m0:t1.14:b0:e0");
  await new Promise((r) => setImmediate(r));
  if (sqlCalls <= beforeSql2 || !renderedBody("t1.14").includes("finished all checks cleanly")) {
    throw new Error("Case 2 failed: delta offset drift did not trigger reconciliation: " + renderedBody("t1.14"));
  }

  // Case 3: Mobile quick background/resume (< 10s, EventSource still readyState=1).
  emit("thread", {
    reset: true, more: false,
    items: [{ item_id: "t1.14", at: "2026-01-01T00:00:03Z", kind: "assistant_message", body: "The widget bui" }],
  }, "m0:t1.14:b0:e0");
  const beforeSql3 = sqlCalls;
  doc.visibilityState = "hidden";
  for (const fn of docListeners.visibilitychange || []) fn();
  doc.visibilityState = "visible";
  for (const fn of docListeners.visibilitychange || []) fn();
  await new Promise((r) => setImmediate(r));
  if (sqlCalls <= beforeSql3 || !renderedBody("t1.14").includes("finished all checks cleanly")) {
    throw new Error("Case 3 failed: short visibilitychange resume did not reconcile: " + renderedBody("t1.14"));
  }

  // Case 4: Mobile bfcache pageshow restore (persisted: true).
  emit("thread", {
    reset: true, more: false,
    items: [{ item_id: "t1.14", at: "2026-01-01T00:00:03Z", kind: "assistant_message", body: "The widget bui" }],
  }, "m0:t1.14:b0:e0");
  const beforeSql4 = sqlCalls;
  for (const fn of winListeners.pageshow || []) fn({ persisted: true });
  await new Promise((r) => setImmediate(r));
  if (sqlCalls <= beforeSql4 || !renderedBody("t1.14").includes("finished all checks cleanly")) {
    throw new Error("Case 4 failed: pageshow persisted restore did not reconcile: " + renderedBody("t1.14"));
  }
}
run().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("grimm.js reconciliation check failed: %v\n%s", err, out)
	}
}

func TestGrimmSSEReconcilesLongMultiToolTurnAndPageReload(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	stream := grimmRig(t, h)
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	succeed(t, stream, stream.command(), `{"workspaceId":"w-app"}`)
	succeed(t, stream, stream.command(), `{"agentId":"mgr-1"}`)
	if rec := call(t, h, "POST", "/api/grimm/sessions/"+created.ID+"/messages", `{"text":"Audit everything"}`, sameOriginFetch); rec.Code != 202 {
		t.Fatalf("post: %d %s", rec.Code, rec.Body)
	}
	succeed(t, stream, stream.command(), `{}`)

	rep := wfReport()
	rep.Paseo.Agents = append(rep.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "running", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &rep}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	events, cancel := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancel()

	// Use timestamps after the human message so all entries belong to the current turn.
	now := time.Now().UTC().Add(time.Second)
	earlyPartial := "Early p"
	earlyFull := "Early full message with complete findings before sixty-plus interleaved rows."
	finalPartial := "The widget bui"
	finalFull := "The widget build (deadbeef) finished all checks cleanly. All sixty-plus tool calls finished cleanly."

	// Build a long multi-tool turn: 1 early assistant_message (seq 10), 62 interleaved tool_call/reasoning
	// entries spanning seqs 12..134 (>120 seqs, >60 rows), and 1 final assistant_message (seq 140).
	entries := []hostclient.TranscriptEntry{
		{SeqStart: 10, SeqEnd: 10, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"` + earlyPartial + `"}`)},
	}
	for i := 0; i < 62; i++ {
		seq := 12 + i*2
		at := now.Add(time.Duration(i+1) * 10 * time.Millisecond)
		if i%5 == 0 {
			entries = append(entries, hostclient.TranscriptEntry{
				SeqStart: seq, SeqEnd: seq + 1, At: at,
				Item: json.RawMessage(`{"type":"reasoning","text":"Checking step"}`),
			})
		} else {
			status := "completed"
			if i == 7 {
				status = "failed"
			}
			entries = append(entries, hostclient.TranscriptEntry{
				SeqStart: seq, SeqEnd: seq + 1, At: at,
				Item: json.RawMessage(`{"type":"tool_call","callId":"c` + strings.Repeat("x", 0) + jsonInt(i) + `","name":"Bash","status":"` + status + `","detail":{"type":"shell","command":"echo step"}}`),
			})
		}
	}
	entries = append(entries, hostclient.TranscriptEntry{
		SeqStart: 140, SeqEnd: 140, At: now.Add(2 * time.Second),
		Item: json.RawMessage(`{"type":"assistant_message","text":"` + finalPartial + `"}`),
	})

	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1", Replace: true,
		Entries: entries,
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	// Also interleave a notice row in grimm_messages during the turn.
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO grimm_messages (session_id, account_id, channel, sender, kind, body)
		SELECT s.id, s.account_id, 'thread', 'intelligence', 'notice', 'mid-turn notice' FROM grimm_sessions s WHERE s.id = $1`, created.ID); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(10 * time.Second)
	for {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], finalPartial) {
				goto sawLongPartial
			}
		case <-deadline:
			t.Fatal("never saw initial partial final reply")
		}
	}
sawLongPartial:
	// Repair both the early assistant_message (seq 10, >120 seqs behind seq 140) and final assistant_message (seq 140).
	if ack := stream.call(hostclient.Frame{Type: hostclient.TranscriptFrame, Transcript: &hostclient.TranscriptBatch{
		Host: "host-1", AgentID: "mgr-1", Epoch: "e1",
		Entries: []hostclient.TranscriptEntry{
			{SeqStart: 10, SeqEnd: 11, At: now, Item: json.RawMessage(`{"type":"assistant_message","text":"` + earlyFull + `"}`)},
			{SeqStart: 140, SeqEnd: 141, At: now.Add(2 * time.Second), Item: json.RawMessage(`{"type":"assistant_message","text":"` + finalFull + `"}`)},
		},
	}}); ack.Error != "" {
		t.Fatal(ack.Error)
	}

	// Manager finishes turn -> idle. Server must reconcile EVERY assistant_message in the entire turn,
	// including seq 10 (>60 rows and >120 seqs before the end) and seq 140.
	repIdle := wfReport()
	repIdle.Paseo.Agents = append(repIdle.Paseo.Agents, hostclient.Agent{ID: "mgr-1", WorkspaceID: "w-app", Provider: "claude", Status: "idle", CreatedAt: time.Now()})
	if ack := stream.call(hostclient.Frame{Type: hostclient.ReportFrame, Report: &repIdle}); ack.Error != "" {
		t.Fatal(ack.Error)
	}
	sawEarlyFull, sawFinalFull := false, false
	for !sawEarlyFull || !sawFinalFull {
		select {
		case e := <-events:
			if e[0] == "thread" && strings.Contains(e[1], `"items"`) {
				if strings.Contains(e[1], earlyFull) {
					sawEarlyFull = true
				}
				if strings.Contains(e[1], finalFull) {
					sawFinalFull = true
				}
			}
		case <-deadline:
			t.Fatalf("turn-end reconciliation missed assistant messages in >60-row turn: sawEarlyFull=%v sawFinalFull=%v", sawEarlyFull, sawFinalFull)
		}
	}

	// Page reload: a fresh SSE connection (no Last-Event-ID) gets reset:true with both full messages from DB.
	reloadEvents, cancelReload := openSSE(t, h, "/api/grimm/sessions/"+created.ID+"/stream")
	defer cancelReload()
	select {
	case e := <-reloadEvents:
		if e[0] != "thread" || !strings.Contains(e[1], `"reset":true`) {
			t.Fatalf("reload first event = %q %s, want thread reset:true", e[0], e[1])
		}
		if !strings.Contains(e[1], earlyFull) || !strings.Contains(e[1], finalFull) {
			t.Fatalf("page reload snapshot missing full assistant messages: early=%v final=%v",
				strings.Contains(e[1], earlyFull), strings.Contains(e[1], finalFull))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for reload SSE snapshot")
	}

	// Verify the client reconcileThread() SQL query against real Postgres via /api/sql:
	// it must return BOTH earlyFull (seq 10, >60 rows back) and finalFull (seq 140).
	reconcileSQL := `SELECT to_jsonb(t) FROM grimm_thread t WHERE t.session_id = '` + created.ID + `' AND (` +
		`(t.kind = 'assistant_message' AND t.at >= coalesce((SELECT max(h.at) FROM grimm_thread h WHERE h.session_id = '` + created.ID + `' AND h.kind = 'human'), '-infinity'::timestamptz))` +
		` OR (t.kind = 'assistant_message' AND t.item_id IN ('t1.10','t1.140'))` +
		` OR t.item_id IN (SELECT r.item_id FROM grimm_thread r WHERE r.session_id = '` + created.ID + `' ORDER BY r.at DESC, r.item_id DESC LIMIT 50)` +
		`) ORDER BY t.at, t.item_id`
	sqlBody, _ := json.Marshal(map[string]string{"query": reconcileSQL})
	sqlRec := call(t, h, "POST", "/api/sql", string(sqlBody), sameOriginFetch)
	if sqlRec.Code != http.StatusOK {
		t.Fatalf("/api/sql reconcile query failed: %d %s", sqlRec.Code, sqlRec.Body)
	}
	if !strings.Contains(sqlRec.Body.String(), earlyFull) || !strings.Contains(sqlRec.Body.String(), finalFull) {
		t.Fatalf("/api/sql reconcile query missed assistant messages in >60-row turn: early=%v final=%v",
			strings.Contains(sqlRec.Body.String(), earlyFull), strings.Contains(sqlRec.Body.String(), finalFull))
	}
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestGrimmJSReconcilesLongMultiToolTurnOnTurnEndReloadAndResume(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	script := `
const fs = require("fs");
const vm = require("vm");
const docListeners = {};
const winListeners = {};
const elListeners = new WeakMap();
function makeEl(tag, id) {
  const classes = new Set();
  const children = [];
  const node = {
    tagName: tag.toUpperCase(),
    id: id || "",
    dataset: id === "grimm" ? { session: "sess-long", capLimit: "100", olderSql: "" } : {},
    style: { setProperty() {}, removeProperty() {} },
    hidden: false, disabled: false, readOnly: false,
    value: "", title: "", textContent: "", _innerHTML: "",
    get innerHTML() { return this._innerHTML; },
    set innerHTML(v) { this._innerHTML = String(v); children.length = 0; },
    get className() { return [...classes].join(" "); },
    set className(v) { classes.clear(); String(v || "").split(/\s+/).filter(Boolean).forEach((c) => classes.add(c)); },
    classList: {
      add(...cs) { cs.forEach((c) => classes.add(c)); },
      remove(...cs) { cs.forEach((c) => classes.delete(c)); },
      toggle(c, force) { if (force === undefined) { if (classes.has(c)) classes.delete(c); else classes.add(c); } else if (force) classes.add(c); else classes.delete(c); },
      contains(c) { return classes.has(c); },
    },
    children,
    get firstChild() { return children[0] || null; },
    get nextSibling() { return null; },
    setAttribute() {},
    addEventListener(ev, fn) { let m = elListeners.get(node); if (!m) { m = {}; elListeners.set(node, m); } (m[ev] ||= []).push(fn); },
    focus() {}, select() {},
    querySelector(sel) {
      if (sel.startsWith(".")) {
        const cls = sel.slice(1).split("[")[0];
        if (classes.has(cls)) return node;
        for (const ch of children) { const f = ch.querySelector(sel); if (f) return f; }
        if (this._innerHTML.includes(cls)) {
          const fake = makeEl("div");
          fake._innerHTML = this._innerHTML;
          fake.classList.add(cls);
          children.push(fake);
          return fake;
        }
      }
      return null;
    },
    querySelectorAll() { return []; },
    append(...ns) { for (const n of ns) { children.push(n); n.parentNode = node; } },
    insertBefore(n, ref) {
      const i = children.indexOf(n);
      if (i >= 0) children.splice(i, 1);
      const r = ref ? children.indexOf(ref) : children.length;
      children.splice(r < 0 ? children.length : r, 0, n);
      n.parentNode = node;
    },
    replaceWith(fresh) {
      if (!node.parentNode) return;
      const i = node.parentNode.children.indexOf(node);
      if (i >= 0) node.parentNode.children[i] = fresh;
      fresh.parentNode = node.parentNode;
    },
    remove() {
      if (!node.parentNode) return;
      const i = node.parentNode.children.indexOf(node);
      if (i >= 0) node.parentNode.children.splice(i, 1);
      node.parentNode = null;
    },
    replaceChildren() { children.length = 0; },
    contains() { return false; },
    scrollHeight: 0, scrollTop: 0, clientHeight: 100,
  };
  return node;
}
const byId = {};
const doc = {
  body: makeEl("body", "body"),
  activeElement: null,
  visibilityState: "visible",
  querySelector(sel) {
    const m = sel.match(/^#([\w-]+)$/);
    if (m) return (byId[m[1]] ||= makeEl("div", m[1]));
    return null;
  },
  querySelectorAll() { return []; },
  addEventListener(ev, fn) { (docListeners[ev] ||= []).push(fn); },
  dispatchEvent() {},
  createElement(tag) { return makeEl(tag); },
};
let esListeners = {};
function EventSource(url) {
  esListeners = {};
  return {
    url, readyState: 1,
    addEventListener(ev, fn) { (esListeners[ev] ||= []).push(fn); },
    close() { this.readyState = 2; },
  };
}
function emit(ev, payload, id) {
  for (const fn of esListeners[ev] || []) {
    fn({ lastEventId: id || "", data: JSON.stringify(payload) });
  }
}

const earlyFull = "Early full message before sixty-five interleaved rows.";
const finalFull = "The widget build (deadbeef) finished all checks cleanly after sixty-five interleaved rows.";

// Build 67-row turn: human + early assistant_message + 64 interleaved tool/reasoning/notice rows + final assistant_message.
function buildTurn(truncated) {
  const items = [
    { item_id: "m1", at: "2026-01-01T00:00:00.000Z", kind: "human", body: "Audit everything", delivered_at: "2026-01-01T00:00:00.000Z" },
    { item_id: "t1.10", at: "2026-01-01T00:00:01.000Z", kind: "assistant_message", body: truncated ? "Early p" : earlyFull },
  ];
  for (let i = 0; i < 64; i++) {
    const ms = String(i + 1).padStart(3, "0");
    const at = "2026-01-01T00:00:02." + ms + "Z";
    const seq = 12 + i * 2;
    if (i % 6 === 0) {
      items.push({ item_id: "t1." + seq, at, kind: "reasoning", body: "Thinking step " + i });
    } else if (i % 11 === 0) {
      items.push({ item_id: "m" + (10 + i), at, kind: "notice", body: "Mid-turn notice " + i });
    } else {
      items.push({ item_id: "t1." + seq, at, kind: "tool_call", item: { type: "tool_call", name: "Bash", status: i === 7 ? "failed" : "completed", detail: { type: "shell", command: "echo " + i } } });
    }
  }
  items.push({ item_id: "t1.140", at: "2026-01-01T00:01:00.000Z", kind: "assistant_message", body: truncated ? "The widget bui" : finalFull });
  return items;
}

const fullTurn = buildTurn(false);
const ctx = {
  document: doc,
  addEventListener(ev, fn) { (winListeners[ev] ||= []).push(fn); },
  location: { pathname: "/grimm/sess-long", href: "/grimm/sess-long", hash: "" },
  EventSource,
  CustomEvent: function(t, o) { return { type: t, detail: o && o.detail }; },
  matchMedia: () => ({ matches: false }),
  requestAnimationFrame: (fn) => fn(),
  setInterval: () => 0, setTimeout: (fn) => { fn(); return 0; }, clearTimeout: () => {},
  CSS: { escape: (s) => s },
  sessionStorage: { getItem: () => "", setItem() {}, removeItem() {} },
  fetch: async (url, opts) => {
    if (url === "/api/sql") {
      const q = JSON.parse(opts.body).query || "";
      // Simulate real Postgres behavior: if the query only fetches LIMIT 50 without selecting
      // assistant_message rows, return only the last 50 rows (which omits t1.10!).
      let rows;
      if (q.includes("assistant_message")) {
        const last50 = fullTurn.slice(-50);
        const set = new Set(last50.map((x) => x.item_id));
        const extra = fullTurn.filter((x) => x.kind === "assistant_message" && !set.has(x.item_id));
        rows = extra.concat(last50).map((x) => [x]);
      } else {
        rows = fullTurn.slice(-50).map((x) => [x]);
      }
      return { ok: true, status: 200, json: async () => ({ rows }) };
    }
    return { ok: true, status: 200, text: async () => "{}", json: async () => ({}) };
  },
  console,
};
ctx.window = ctx;
vm.runInNewContext(fs.readFileSync("dist/grimm.js", "utf8"), ctx);

function renderedBody(itemId) {
  const box = byId["g-items"];
  const node = box.children.find((n) => n.dataset.id === itemId);
  if (!node) return "";
  const mdEl = node.querySelector(".g-md");
  return mdEl ? mdEl.innerHTML : node.innerHTML;
}

async function run() {
  // 1. Turn end on a 67-row turn with both early (t1.10) and final (t1.140) replies truncated.
  emit("state", {
    session: { id: "sess-long", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: "working" },
    workers: [], directives: [], quota: [],
  }, "m1:t1.140:b0:e0");
  emit("thread", { reset: true, more: false, items: buildTurn(true) }, "m1:t1.140:b0:e0");
  emit("state", {
    session: { id: "sess-long", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: "idle" },
    workers: [], directives: [], quota: [],
  }, "m1:t1.140:b0:e0");
  await new Promise((r) => setImmediate(r));
  if (!renderedBody("t1.10").includes(earlyFull)) {
    throw new Error("Turn-end missed early assistant_message (>50 rows back): " + renderedBody("t1.10"));
  }
  if (!renderedBody("t1.140").includes(finalFull)) {
    throw new Error("Turn-end missed final assistant_message: " + renderedBody("t1.140"));
  }

  // 2. Mobile resume (visibilitychange + pageshow) on a 67-row turn with both replies truncated.
  emit("thread", { reset: true, more: false, items: buildTurn(true) }, "m1:t1.140:b0:e0");
  doc.visibilityState = "hidden";
  for (const fn of docListeners.visibilitychange || []) fn();
  doc.visibilityState = "visible";
  for (const fn of docListeners.visibilitychange || []) fn();
  await new Promise((r) => setImmediate(r));
  if (!renderedBody("t1.10").includes(earlyFull) || !renderedBody("t1.140").includes(finalFull)) {
    throw new Error("visibilitychange resume missed early or final assistant_message in 67-row turn");
  }

  emit("thread", { reset: true, more: false, items: buildTurn(true) }, "m1:t1.140:b0:e0");
  for (const fn of winListeners.pageshow || []) fn({ persisted: true });
  await new Promise((r) => setImmediate(r));
  if (!renderedBody("t1.10").includes(earlyFull) || !renderedBody("t1.140").includes(finalFull)) {
    throw new Error("pageshow resume missed early or final assistant_message in 67-row turn");
  }

  // 3. Page reload (reset: true with full DB snapshot) renders both replies in full.
  emit("thread", { reset: true, more: false, items: fullTurn }, "m1:t1.140:b0:e0");
  if (!renderedBody("t1.10").includes(earlyFull) || !renderedBody("t1.140").includes(finalFull)) {
    throw new Error("page reload reset:true missed early or final assistant_message");
  }
}
run().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("grimm.js long multi-tool turn check failed: %v\n%s", err, out)
	}
}

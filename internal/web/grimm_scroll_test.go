package web

import (
	"errors"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestGrimmThreadScrollCSS(t *testing.T) {
	t.Parallel()
	css := readWebFile(t, "grimm.css")
	reThread := regexp.MustCompile(`(?s)\.g-thread\s*\{[^}]*\}`)
	m := reThread.FindString(css)
	if m == "" {
		t.Fatal("grimm.css missing .g-thread rule")
	}
	if strings.Contains(m, "scroll-behavior") && strings.Contains(m, "smooth") {
		t.Errorf(".g-thread must not use scroll-behavior: smooth: %s", m)
	}
	if strings.Contains(m, "overflow-anchor") && strings.Contains(m, "none") {
		t.Errorf(".g-thread must not disable CSS scroll anchoring with overflow-anchor: none: %s", m)
	}
	if !strings.Contains(css, ".g-thread.g-loading") {
		t.Error("grimm.css missing .g-thread.g-loading rule to hide thread until initial pin")
	}
	if !strings.Contains(css, ".g-new-pill") {
		t.Error("grimm.css missing .g-new-pill styling")
	}
}

func TestGrimmJSThreadPinPaginationAndNewPill(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	script := `
const fs = require("fs");
const vm = require("vm");
const listeners = {};
const elListeners = new WeakMap();
const resizeObservers = [];
const intersectionObservers = [];

function makeEl(tag, id) {
  const classes = new Set();
  const children = [];
  const node = {
    tagName: tag.toUpperCase(),
    id: id || "",
    dataset: id === "grimm" ? { session: "sess-1", capLimit: "100", olderSql: "SELECT item FROM older WHERE s=:session AND at<:at AND id<:item" } : {},
    style: { setProperty() {}, removeProperty() {} },
    hidden: false,
    disabled: false,
    readOnly: false,
    value: "",
    title: "",
    textContent: "",
    _innerHTML: "",
    _rectTop: 0,
    _rectBottom: 40,
    isConnected: true,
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
    get firstElementChild() { return children[0] || null; },
    get nextSibling() {
      if (!node.parentNode) return null;
      const i = node.parentNode.children.indexOf(node);
      return i >= 0 && i + 1 < node.parentNode.children.length ? node.parentNode.children[i + 1] : null;
    },
    getBoundingClientRect() { return { top: this._rectTop, bottom: this._rectBottom, height: this._rectBottom - this._rectTop }; },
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
    querySelectorAll() { return []; },
    append(...ns) { for (const n of ns) { children.push(n); n.parentNode = node; } },
    prepend(...ns) { for (const n of ns.reverse()) { children.unshift(n); n.parentNode = node; } },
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
    scrollHeight: 2000, scrollTop: 0, clientHeight: 500,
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
  addEventListener() {},
  dispatchEvent() {},
  createElement(tag) { return makeEl(tag); },
};

// Pre-wire thread children like grimm.html
const thread = (byId["g-thread"] = makeEl("div", "g-thread"));
const olderBtn = (byId["g-older"] = makeEl("button", "g-older"));
const itemsBox = (byId["g-items"] = makeEl("div", "g-items"));
const typingEl = (byId["g-typing"] = makeEl("div", "g-typing"));
thread.append(olderBtn, itemsBox, typingEl);

let sqlCalls = 0;
let olderRowsToReturn = [];
let reconcileRowsToReturn = [];
let reconcileCalls = 0;

const ctx = {
  document: doc,
  addEventListener() {},
  location: { pathname: "/grimm/sess-1", href: "/grimm/sess-1", hash: "" },
  EventSource: function() {
    return {
      readyState: 1,
      addEventListener(ev, fn) { (listeners[ev] ||= []).push(fn); },
      close() { this.readyState = 2; },
    };
  },
  ResizeObserver: function(cb) {
    const o = { cb, targets: [], observe(el) { this.targets.push(el); }, disconnect() {} };
    resizeObservers.push(o);
    return o;
  },
  IntersectionObserver: function(cb, opts) {
    const o = { cb, opts, targets: [], observe(el) { this.targets.push(el); }, disconnect() {} };
    intersectionObservers.push(o);
    return o;
  },
  CustomEvent: function(t, o) { return { type: t, detail: o && o.detail }; },
  matchMedia: () => ({ matches: false }),
  requestAnimationFrame: (fn) => fn(),
  setInterval: () => 0, setTimeout: (fn) => { fn(); return 0; }, clearTimeout: () => {},
  CSS: { escape: (s) => s },
  sessionStorage: { getItem: () => "", setItem() {}, removeItem() {} },
  fetch: async (url, opts) => {
    if (url === "/api/sql") {
      const q = opts && opts.body ? JSON.parse(opts.body).query : "";
      if (q.includes("FROM grimm_thread")) {
        reconcileCalls++;
        return { ok: true, json: async () => ({ rows: reconcileRowsToReturn.map((r) => [r]) }) };
      }
      sqlCalls++;
      return { ok: true, json: async () => ({ rows: olderRowsToReturn.map((r) => [r]) }) };
    }
    return { ok: true, text: async () => "{}", json: async () => ({}) };
  },
  console,
};
ctx.window = ctx;

vm.runInNewContext(fs.readFileSync("dist/grimm.js", "utf8"), ctx);

function emit(ev, data) {
  for (const fn of listeners[ev] || []) fn({ lastEventId: "1", data: JSON.stringify(data) });
}

// 1. Thread starts hidden with g-loading before thread+state arrive.
if (!thread.classList.contains("g-loading")) {
  throw new Error("expected #g-thread to have g-loading class before initial render");
}

// 2. First thread event arrives (with more: true). Still hidden until state arrives!
emit("thread", {
  reset: true,
  more: true,
  items: [
    { item_id: "m10", at: "2026-11-29T10:00:10Z", kind: "human", body: "msg 10" },
    { item_id: "t11", at: "2026-11-29T10:00:11Z", kind: "assistant_message", body: "reply 11" },
  ],
});
if (!thread.classList.contains("g-loading")) {
  throw new Error("expected #g-thread to remain g-loading until state event also arrives");
}

// 3. IntersectionObserver firing before first pin must NOT trigger loadOlder.
if (intersectionObservers.length === 0) {
  throw new Error("expected IntersectionObserver to be registered for older sentinel");
}
intersectionObservers[0].cb([{ isIntersecting: true }]);
if (sqlCalls !== 0) {
  throw new Error("loadOlder fired before initial pin (sqlCalls=" + sqlCalls + ")");
}

// 4. First state event arrives -> pins to bottom and removes g-loading.
thread.scrollHeight = 4000;
thread.clientHeight = 800;
emit("state", {
  session: { id: "sess-1", host: "h1", repo: "/r", title: "r", branch: "b", max_workers: 10, manager_state: "idle" },
  workers: [{ name: "athena", provider: "claude", model: "opus", status: "idle", role: "builder" }],
  directives: [],
  quota: [],
});
if (thread.classList.contains("g-loading")) {
  throw new Error("expected g-loading to be removed after first thread+state render");
}
if (thread.scrollTop !== 4000) {
  throw new Error("expected thread pinned to scrollHeight=4000, got " + thread.scrollTop);
}

// 5. IntersectionObserver firing while still pinned must NOT trigger loadOlder.
intersectionObservers[0].cb([{ isIntersecting: true }]);
if (sqlCalls !== 0) {
  throw new Error("loadOlder fired while still pinned at bottom");
}

// 6. Content grows (e.g. workflow card or async image adds 350px) -> ResizeObserver re-pins while pinned.
if (resizeObservers.length === 0) {
  throw new Error("expected ResizeObserver to be registered");
}
thread.scrollHeight = 4350;
resizeObservers[0].cb();
if (thread.scrollTop !== 4350) {
  throw new Error("ResizeObserver did not re-pin while pinned: scrollTop=" + thread.scrollTop);
}

// 7. User scrolls UP -> unpins, and ResizeObserver no longer yanks back to bottom.
thread.scrollTop = 1000;
thread.dispatch("scroll");
thread.scrollHeight = 4600;
resizeObservers[0].cb();
if (thread.scrollTop !== 1000) {
  throw new Error("ResizeObserver yanked user back to bottom after scrolling up: scrollTop=" + thread.scrollTop);
}

// 8. While scrolled up, new SSE items arrive -> shows '↓ 2 new' pill, does NOT scroll.
emit("thread", {
  reset: false,
  items: [
    { item_id: "m12", at: "2026-11-29T10:00:12Z", kind: "human", body: "msg 12" },
    { item_id: "t13", at: "2026-11-29T10:00:13Z", kind: "assistant_message", body: "reply 13" },
  ],
});
const pill = byId["g-new-pill"] || thread.children.find((c) => c.id === "g-new-pill" || c.classList.contains("g-new-pill"));
if (!pill) {
  throw new Error("expected #g-new-pill element");
}
if (pill.hidden) {
  throw new Error("expected #g-new-pill to be visible when scrolled up and new items arrive");
}
if (pill.textContent !== "↓ 2 new") {
  throw new Error("expected pill text '↓ 2 new', got " + JSON.stringify(pill.textContent));
}
if (thread.scrollTop !== 1000) {
  throw new Error("new items scrolled while user was scrolled up: scrollTop=" + thread.scrollTop);
}

// 9. Scrolling up to sentinel triggers loadOlder and restores position via anchor node.
(async () => {
  const anchor = itemsBox.children[0];
  thread._rectTop = 100;
  anchor._rectTop = 150;
  anchor._rectBottom = 210;
  olderRowsToReturn = [
    { item_id: "m8", at: "2026-11-29T10:00:08Z", kind: "human", body: "msg 8" },
    { item_id: "m9", at: "2026-11-29T10:00:09Z", kind: "human", body: "msg 9" },
  ];
  // Simulate anchor shifting down by 300px once prepended items are inserted
  const origInsertBefore = itemsBox.insertBefore.bind(itemsBox);
  itemsBox.insertBefore = function(n, ref) {
    origInsertBefore(n, ref);
    if (n.dataset && (n.dataset.id === "m8" || n.dataset.id === "m9")) {
      anchor._rectTop = 450;
      anchor._rectBottom = 510;
    }
  };
  thread.scrollTop = 100;
  intersectionObservers[0].cb([{ isIntersecting: true }]);
  await new Promise((r) => setImmediate(r));
  if (sqlCalls !== 1) {
    throw new Error("expected loadOlder to fire once on scroll up, got sqlCalls=" + sqlCalls);
  }
  if (thread.scrollTop !== 400) {
    throw new Error("expected anchor restore scrollTop=400 (100+300), got " + thread.scrollTop);
  }
  // Pill should still show 2 new (loadOlder must not increment unseen)
  if (pill.textContent !== "↓ 2 new") {
    throw new Error("loadOlder changed pill text to " + JSON.stringify(pill.textContent));
  }

  // 10. reconcileThread() triggered on working -> idle while scrolled up must NOT falsely
  // increment the pill for already-rendered items.
  reconcileRowsToReturn = [
    { item_id: "m10", at: "2026-11-29T10:00:10Z", kind: "human", body: "msg 10" },
    { item_id: "t11", at: "2026-11-29T10:00:11Z", kind: "assistant_message", body: "reply 11 updated" },
    { item_id: "t13", at: "2026-11-29T10:00:13Z", kind: "assistant_message", body: "reply 13 final" },
  ];
  emit("state", {
    session: { id: "sess-1", host: "h1", repo: "/r", title: "r", branch: "b", max_workers: 10, manager_state: "working" },
    workers: [{ name: "athena", provider: "claude", model: "opus", status: "idle", role: "builder" }],
    directives: [],
    quota: [],
  });
  emit("state", {
    session: { id: "sess-1", host: "h1", repo: "/r", title: "r", branch: "b", max_workers: 10, manager_state: "idle" },
    workers: [{ name: "athena", provider: "claude", model: "opus", status: "idle", role: "builder" }],
    directives: [],
    quota: [],
  });
  await new Promise((r) => setImmediate(r));
  if (reconcileCalls !== 1) {
    throw new Error("expected reconcileThread to run on working -> idle, got reconcileCalls=" + reconcileCalls);
  }
  if (pill.textContent !== "↓ 2 new") {
    throw new Error("reconcileThread falsely incremented pill for existing items: " + JSON.stringify(pill.textContent));
  }

  // 11. Clicking pill pins to bottom and hides pill.
  thread.scrollHeight = 5000;
  pill.dispatch("click");
  if (!pill.hidden) {
    throw new Error("expected pill to hide after click");
  }
  if (thread.scrollTop !== 5000) {
    throw new Error("expected pill click to jump to scrollHeight=5000, got " + thread.scrollTop);
  }
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command("node", "-e", script)
	cmd.Dir = "."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node check failed: %v\n%s", err, out)
	}
}

// TestGrimmScrollBrowser seeds a 359-row Grimm session and runs the committed Pixel-width
// headless browser verification script (internal/web/testdata/grimm_scroll_browser.py).
// Skips only when uv or Playwright/Chromium is unavailable in the environment.
func TestGrimmScrollBrowser(t *testing.T) {
	t.Parallel()
	script := os.Getenv("GRIMM_SCROLL_BROWSER_SCRIPT")
	if script == "" {
		t.Skip("set GRIMM_SCROLL_BROWSER_SCRIPT to run the headless browser scroll check")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv not available")
	}
	h, d := dbServer(t)
	id, _ := readySession(t, h)
	var acct int64
	if err := d.Owner.QueryRow(t.Context(), `SELECT account_id FROM grimm_sessions WHERE id = $1`, id).Scan(&acct); err != nil {
		t.Fatal(err)
	}
	// Seed 359 thread rows (a realistic long-session size) with alternating human and notice/assistant rows.
	base := time.Now().Add(-10 * time.Hour)
	if _, err := d.Owner.Exec(t.Context(),
		`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, delivered_at, created_at)
		 SELECT $1, $2, 'thread',
		        CASE WHEN i % 2 = 0 THEN 'intelligence' ELSE 'human' END,
		        '',
		        CASE WHEN i % 2 = 0 THEN 'notice' ELSE 'human' END,
		        CASE WHEN i % 2 = 0
		             THEN format('Row %s: assistant/system reply mentioning **athena** and summarizing progress.', lpad(i::text, 3, '0'))
		             ELSE format('Row %s: checking Pixel scroll behavior and pagination with enough text to wrap across multiple lines on a 412px screen.', lpad(i::text, 3, '0'))
		        END,
		        $3 + (i * interval '1 minute'),
		        $3 + (i * interval '1 minute')
		 FROM generate_series(1, 359) AS i`,
		id, acct, base); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	// Wrap handler to expose a test-only POST /_test/push-msg endpoint that inserts a new thread message and wakes SSE.
	mux := http.NewServeMux()
	mux.HandleFunc("POST /_test/push-msg", func(w http.ResponseWriter, r *http.Request) {
		text := r.URL.Query().Get("text")
		if text == "" {
			text = "Live incoming message"
		}
		if _, err := d.Owner.Exec(r.Context(),
			`INSERT INTO grimm_messages (session_id, account_id, channel, sender, recipient, kind, body, delivered_at)
			 VALUES ($1, $2, 'thread', 'intelligence', '', 'notice', $3, now())`,
			id, acct, text); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, _ = d.Owner.Exec(r.Context(), `SELECT pg_notify('fleet', $1)`, "grimm:"+id)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", h)

	srv := serve(t, mux)
	c := h.(*testServer).cookie
	outDir := os.Getenv("GRIMM_SCROLL_BROWSER_OUT")
	if outDir == "" {
		outDir = t.TempDir()
	}
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--with", "playwright", "python", script, srv.URL+"/grimm/"+id, c.Name, c.Value, outDir, srv.URL+"/_test/push-msg")
	cmd.Env = os.Environ()
	b, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 77 {
			t.Skipf("playwright/chromium unavailable: %s", strings.TrimSpace(string(b)))
		}
		t.Fatalf("browser scroll check failed: %v\n%s", err, b)
	}
	t.Log(string(b))
}

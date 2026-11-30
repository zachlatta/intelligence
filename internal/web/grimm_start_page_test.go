package web

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

func TestGrimmStartPageMobileScrollingAndHiddenLabels(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	grimmRig(t, h)

	// Start page (no active session) must opt into the scrollable g-new-body class.
	startPage := get(t, h, "/", nil).Body.String()
	if !strings.Contains(startPage, `<body class="grimm-body g-new-body">`) {
		t.Errorf("start page should render <body class=\"grimm-body g-new-body\"> so mobile can scroll")
	}

	// Start a session and verify /?new=1 still gets g-new-body while /grimm/{id} stays fixed viewport.
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create session: %d %s", rec.Code, rec.Body)
	}
	var created struct{ ID, URL string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	newPage := get(t, h, "/?new=1", nil).Body.String()
	if !strings.Contains(newPage, `<body class="grimm-body g-new-body">`) {
		t.Errorf("/?new=1 should render <body class=\"grimm-body g-new-body\">")
	}
	sessionPage := get(t, h, created.URL, nil).Body.String()
	if !strings.Contains(sessionPage, `<body class="grimm-body">`) {
		t.Errorf("active session page should keep <body class=\"grimm-body\"> without g-new-body")
	}

	css := readWebFile(t, "grimm.css")
	for _, want := range []string{
		`.grimm-body.g-new-body`,
		`height: auto`,
		`min-height: 100dvh`,
		`overflow: visible`,
		`.g-new-form label[hidden] { display: none; }`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("grimm.css missing %q", want)
		}
	}
}

func TestGrimmStartPageThinkingSelectionJS(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	script := `
const assert = require("assert");
const fs = require("fs");
const vm = require("vm");

function makeEl(tag, id) {
  const listeners = {};
  const el = {
    tagName: tag.toUpperCase(),
    id: id || "",
    value: "",
    textContent: "",
    placeholder: "",
    disabled: false,
    checked: false,
    hidden: false,
    dataset: {},
    children: [],
    classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
    style: { setProperty() {}, removeProperty() {} },
    setAttribute() {},
    addEventListener(ev, fn) { (listeners[ev] ||= []).push(fn); },
    async fire(ev, e = {}) {
      for (const fn of listeners[ev] || []) await fn(e);
    },
    append(...nodes) {
      for (const n of nodes) {
        this.children.push(n);
        if (this.tagName === "SELECT") {
          if (n.selected || this.children.length === 1) this.value = n.value;
        }
      }
    },
    get options() { return this.children; },
    get selectedOptions() {
      const found = this.children.find((o) => o.value === this.value);
      return found ? [found] : (this.children[0] ? [this.children[0]] : []);
    },
    set innerHTML(v) {
      if (v === "") { this.children = []; this.value = ""; }
    },
    get innerHTML() { return ""; },
  };
  return el;
}

const byId = {
  "g-new": makeEl("form", "g-new"),
  "g-new-host": makeEl("select", "g-new-host"),
  "g-new-repos": makeEl("datalist", "g-new-repos"),
  "g-new-repo": makeEl("input", "g-new-repo"),
  "g-new-model": makeEl("select", "g-new-model"),
  "g-new-thinking-wrap": makeEl("label", "g-new-thinking-wrap"),
  "g-new-thinking": makeEl("select", "g-new-thinking"),
  "g-new-sandbox": makeEl("input", "g-new-sandbox"),
  "g-new-sandbox-hint": makeEl("p", "g-new-sandbox-hint"),
  "g-new-sandbox-image-wrap": makeEl("label", "g-new-sandbox-image-wrap"),
  "g-new-sandbox-image": makeEl("input", "g-new-sandbox-image"),
  "g-new-title": makeEl("input", "g-new-title"),
  "g-new-base": makeEl("input", "g-new-base"),
  "g-new-cap": makeEl("input", "g-new-cap"),
  "g-new-error": makeEl("p", "g-new-error"),
  "g-new-start": makeEl("button", "g-new-start"),
};
byId["g-new-thinking-wrap"].hidden = true;
byId["g-new-cap"].value = "20";

const host1 = makeEl("option");
host1.value = "host-1";
host1.dataset = {
  desk: "/w/desk",
  repos: "/w/desk\n/w/app",
  models: JSON.stringify([
    { provider: "claude", model: "claude-opus-5-5", label: "Claude Opus 5.5", thinking: ["low", "medium", "high"], defaultThinking: "medium" },
    { provider: "codex", model: "gpt-6.2-sol", label: "GPT-6.2 Sol", thinking: ["medium", "high", "xhigh"], defaultThinking: "high" },
    { provider: "antigravity", model: "gemini-4-neon-medium", label: "Gemini 4 Neon Medium" },
  ]),
  sandbox: "1",
  sandboxImage: "intelligence-sandbox:latest",
};
const host2 = makeEl("option");
host2.value = "host-2";
host2.dataset = { desk: "", repos: "", models: "[]" };
byId["g-new-host"].append(host1, host2);
byId["g-new-host"].value = "host-1";

const posted = [];
const ctx = {
  document: {
    body: makeEl("body", "body"),
    querySelector(sel) {
      const m = sel.match(/^#([\w-]+)$/);
      return m ? (byId[m[1]] || null) : null;
    },
    querySelectorAll() { return []; },
    createElement(tag) { return makeEl(tag); },
    addEventListener() {},
  },
  location: { pathname: "/", href: "/" },
  fetch: async (url, opts) => {
    posted.push({ url, body: JSON.parse(opts.body) });
    return { ok: true, status: 201, text: async () => JSON.stringify({ id: "s1", url: "/grimm/s1" }) };
  },
  console,
  setTimeout,
  clearTimeout,
};
ctx.window = ctx;

vm.runInNewContext(fs.readFileSync("dist/grimm.js", "utf8"), ctx);

(async () => {
  const modelSel = byId["g-new-model"];
  const thinkWrap = byId["g-new-thinking-wrap"];
  const thinkSel = byId["g-new-thinking"];

  // 1. Default model (Claude Opus 5.5) exposes thinking selector with catalog levels.
  assert.strictEqual(modelSel.value, "", "initial model should be default");
  assert.strictEqual(thinkWrap.hidden, false, "thinking wrap must be visible for default model");
  const defaultOpts = thinkSel.options.map((o) => o.value);
  assert.deepStrictEqual(defaultOpts, ["", "low", "medium", "high"]);

  // 2. Picking "high" on default model submits managerThinking: "high".
  thinkSel.value = "high";
  await byId["g-new"].fire("submit", { preventDefault() {} });
  assert.strictEqual(posted.length, 1);
  assert.strictEqual(posted[0].body.managerProvider, "");
  assert.strictEqual(posted[0].body.managerModel, "");
  assert.strictEqual(posted[0].body.managerThinking, "high");

  // 3. Switching to codex/gpt-6.2-sol updates levels and preserves "high"; choosing "xhigh" submits it.
  modelSel.value = "codex/gpt-6.2-sol";
  await modelSel.fire("change");
  assert.strictEqual(thinkWrap.hidden, false);
  assert.deepStrictEqual(thinkSel.options.map((o) => o.value), ["", "medium", "high", "xhigh"]);
  assert.strictEqual(thinkSel.value, "high", "compatible thinking level should be preserved");
  thinkSel.value = "xhigh";
  await byId["g-new"].fire("submit", { preventDefault() {} });
  assert.strictEqual(posted[1].body.managerProvider, "codex");
  assert.strictEqual(posted[1].body.managerModel, "gpt-6.2-sol");
  assert.strictEqual(posted[1].body.managerThinking, "xhigh");

  // 4. Switching to antigravity hides thinking and submits empty managerThinking.
  modelSel.value = "antigravity/gemini-4-neon-medium";
  await modelSel.fire("change");
  assert.strictEqual(thinkWrap.hidden, true, "thinking wrap must be hidden for antigravity");
  await byId["g-new"].fire("submit", { preventDefault() {} });
  assert.strictEqual(posted[2].body.managerProvider, "antigravity");
  assert.strictEqual(posted[2].body.managerModel, "gemini-4-neon-medium");
  assert.strictEqual(posted[2].body.managerThinking, "");

  // 5. Host with empty catalog still offers fallback thinking levels for Default model.
  byId["g-new-host"].value = "host-2";
  await byId["g-new-host"].fire("change");
  assert.strictEqual(thinkWrap.hidden, false, "fallback thinking levels should be shown when catalog is empty");
  assert.ok(thinkSel.options.map((o) => o.value).includes("high"), "fallback options should include high");
})().catch((err) => {
  console.error(err);
  process.exit(1);
});
`
	cmd := exec.Command("node", "-e", script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start-page thinking JS test failed: %v\n%s", err, out)
	}
}

func TestGrimmStartPageThinkingEndToEndHTTP(t *testing.T) {
	t.Parallel()
	h, _ := dbServer(t)
	stream := grimmRig(t, h)

	// Invalid thinking level is rejected with 400.
	bad := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","managerThinking":"bogus"}`, sameOriginFetch)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid thinking: got %d %s, want 400", bad.Code, bad.Body)
	}

	// Valid thinking level on default model is persisted and passed to create_agent.
	rec := call(t, h, "POST", "/api/grimm/sessions", `{"host":"host-1","repo":"/w/app","managerThinking":"high"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create with thinking=high: %d %s", rec.Code, rec.Body)
	}
	ws := stream.command()
	if ws.Kind != hostclient.CreateWorkspaceKind {
		t.Fatalf("first command = %+v", ws)
	}
	succeed(t, stream, ws, `{"workspaceId":"w-app"}`)
	mgr := stream.command()
	var args hostclient.CreateAgentArgs
	_ = json.Unmarshal(mgr.Args, &args)
	if mgr.Kind != hostclient.CreateAgentKind || args.Provider != "claude" || args.Model != "claude-opus-5-5" || args.Thinking != "high" {
		t.Fatalf("manager command = %s %s, want claude/claude-opus-5-5 thinking=high", mgr.Kind, mgr.Args)
	}
}

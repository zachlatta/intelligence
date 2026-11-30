package web

import (
	"os/exec"
	"strings"
	"testing"
)

// The Team tab renders a worker tree: each worker's live sub-workers in a collapsible .g-subtree
// under its card, the cards still focusable by name, and a sub-worker whose parent is archived
// shown at the top level rather than lost.
func TestGrimmTeamRendersAWorkerTreeJS(t *testing.T) {
	t.Parallel()
	node := requireNode(t)
	script := `
const assert = require("assert"), fs = require("fs"), vm = require("vm");
const src = fs.readFileSync("dist/grimm.js", "utf8");
function mk(t) {
  const n = { tagName: t.toUpperCase(), className: "", innerHTML: "", dataset: {}, style: {}, hidden: false, children: [], attrs: {}, on: {},
    append(...cs) { this.children.push(...cs); }, setAttribute(k, v) { this.attrs[k] = v; },
    addEventListener(ev, fn) { this.on[ev] = fn; } };
  Object.defineProperty(n, "textContent", { get() { return this.innerHTML; }, set(v) { this.innerHTML = String(v); } });
  return n;
}
const sandbox = {
  window: { addEventListener() {}, matchMedia: () => ({ matches: false }) },
  document: { querySelector: () => null, querySelectorAll: () => [], addEventListener() {}, createElement: mk },
  navigator: { userAgent: "" }, location: { pathname: "/", hash: "" }, matchMedia: () => ({ matches: false }),
  localStorage: { getItem: () => "", setItem() {} }, sessionStorage: { getItem: () => "", setItem() {}, removeItem() {} },
  setInterval() {}, clearInterval() {}, setTimeout, clearTimeout,
  console, Date, Map, Set, RegExp, URL, CSS: { escape: (s) => s },
};
sandbox.window.window = sandbox.window;
vm.runInNewContext(src, sandbox);
const L = sandbox.window.grimmLabels;
const same = (a, b, m) => assert.strictEqual(JSON.stringify(a), JSON.stringify(b), m); // arrays from the vm are another realm's
const w = (name, parent, status) => ({ name, parent, status: status || "running", role: "worker", provider: "claude", model: "m", login: "x" });
const live = [w("lead", null), w("peer", null, "idle"), w("k1", "lead"), w("k2", "lead", "idle"), w("g1", "k1"), w("orphan", "gone")];
const kids = L.liveChildrenOf(live);
same((kids.get("") || []).map((x) => x.name), ["lead", "peer", "orphan"], "top level");
same(L.subtreeOf(kids, "lead").map((x) => x.name), ["k1", "g1", "k2"], "lead's subtree");

const tree = L.workerNode(live[0], kids);
assert.strictEqual(tree.className, "g-node");
const [card, toggle, sub] = tree.children;
assert.ok(card.className.startsWith("g-card"), "the parent's card comes first: " + card.className);
assert.strictEqual(card.dataset.worker, "lead", "cards still focus by name");
assert.strictEqual(toggle.className, "g-subtree-toggle");
assert.ok(toggle.innerHTML.includes("3 sub-workers") && toggle.innerHTML.includes("2 working"), "toggle: " + toggle.innerHTML);
assert.strictEqual(toggle.attrs["aria-expanded"], "true");
assert.strictEqual(sub.className, "g-subtree");
assert.strictEqual(sub.hidden, false);
same(sub.children.map((n) => n.children[0].dataset.worker), ["k1", "k2"], "children under lead");
const k1 = sub.children[0];
assert.strictEqual(k1.children[2].className, "g-subtree", "a grandchild nests one level further");
assert.strictEqual(k1.children[2].children[0].children[0].dataset.worker, "g1");
// a leaf has no toggle
assert.strictEqual(L.workerNode(live[1], kids).children.length, 1);
console.log("ok");
`
	cmd := exec.Command(node, "-e", script)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("grimm.js worker tree check failed: %v\n%s", err, out)
	}
	css := readWebFile(t, "grimm.css")
	for _, want := range []string{".g-subtree {", ".g-subtree-toggle {"} {
		if !strings.Contains(css, want) {
			t.Errorf("grimm.css lacks %s", want)
		}
	}
	js := readWebFile(t, "dist/grimm.js")
	if !strings.Contains(js, "also archives its ${below} sub-worker") {
		t.Error("archiving a parent from the page does not warn that it cascades")
	}
}

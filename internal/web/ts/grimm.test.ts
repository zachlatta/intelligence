import { describe, expect, test } from "bun:test";
import type { DomEnv } from "./testutil/dom.ts";
import { FakeEventSource, grimmPageHTML, loadGrimm, sessionStream } from "./testutil/grimm.ts";

// The bundled grimm.js in a fresh happy-dom page; window.grimmLabels exposes the helpers these
// tests drive.

interface Worker {
  name: string;
  parent?: string | null;
  status: string;
  role: string;
  provider: string;
  model: string;
  login: string;
  task?: string;
  agent_id?: string;
  last_response?: string;
}

interface GrimmLabels {
  md(text: string, names?: string[], worktree?: string): string;
  cleanUpdateBody(text: string): string;
  resolveRelativePath(path: string, worktree: string): { path: string; hash: string } | null;
  liveChildrenOf(workers: Worker[]): Map<string, Worker[]>;
  subtreeOf(kids: Map<string, Worker[]>, name: string): Worker[];
  workerNode(w: Worker, kids: Map<string, Worker[]>): HTMLElement;
  openFocus(name: string): void;
  setFocusTab(tab: string): void;
}

function loadGrimmLabels(html = "<body></body>"): { dom: DomEnv; L: GrimmLabels } {
  const { dom, L } = loadGrimm(html);
  return { dom, L: L as unknown as GrimmLabels };
}

const names = (ws: Worker[] | undefined): string[] => (ws ?? []).map((w) => w.name);
const child = (n: Element | undefined, i: number): HTMLElement => {
  const c = n?.children[i];
  if (!c) throw new Error(`missing child ${i} of ${n?.outerHTML ?? "nothing"}`);
  return c as HTMLElement;
};

describe("grimm.js", () => {
  test("renders a worker tree with sub-worker toggles", async () => {
    const { dom, L } = loadGrimmLabels();
    try {
      const w = (name: string, parent: string | null, status = "running"): Worker =>
        ({ name, parent, status, role: "worker", provider: "claude", model: "m", login: "x" });
      const live = [w("lead", null), w("peer", null, "idle"), w("k1", "lead"), w("k2", "lead", "idle"), w("g1", "k1"), w("orphan", "gone")];
      const kids = L.liveChildrenOf(live);
      expect(names(kids.get(""))).toEqual(["lead", "peer", "orphan"]);
      expect(names(L.subtreeOf(kids, "lead"))).toEqual(["k1", "g1", "k2"]);

      const tree = L.workerNode(live[0]!, kids);
      expect(tree.className).toBe("g-node");
      const card = child(tree, 0), toggle = child(tree, 1), sub = child(tree, 2);
      expect(card.className.startsWith("g-card")).toBe(true);
      expect(card.dataset.worker).toBe("lead");
      expect(toggle.className).toBe("g-subtree-toggle");
      expect(toggle.innerHTML).toContain("3 sub-workers");
      expect(toggle.innerHTML).toContain("2 working");
      expect(toggle.getAttribute("aria-expanded")).toBe("true");
      expect(sub.className).toBe("g-subtree");
      expect(sub.hidden).toBe(false);
      expect(Array.from(sub.children).map((n) => child(n, 0).dataset.worker)).toEqual(["k1", "k2"]);
      const k1 = child(sub, 0);
      expect(child(k1, 2).className).toBe("g-subtree");
      expect(child(child(child(k1, 2), 0), 0).dataset.worker).toBe("g1");
      expect(L.workerNode(live[1]!, kids).children.length).toBe(1);
    } finally {
      await dom.cleanup();
    }
  });

  test("worker tree cards show budgets, subtree counts and a status rollup", async () => {
    const html = grimmPageHTML({
      dataset: { session: "sess-1", status: "active", tab: "chat", capLimit: "20" },
      hidden: ["g-cap-pop", "g-picker-pop", "g-end-dialog", "g-more-pop", "g-focus", "g-focus-more-pop"],
    });
    const { dom } = loadGrimmLabels(html);
    try {
      const w = (name: string, parent: string | null, status: string, extra: Record<string, unknown> = {}) =>
        ({ name, parent, status, role: "worker", provider: "claude", model: "m", login: "x", task: name + "'s part", ...extra });
      sessionStream().emit("state", {
        session: { id: "sess-1", status: "active", repo: "/w/app", host: "host-1", max_workers: 20, live_workers: 4, manager_state: "idle" },
        workers: [
          w("lead", null, "running", { hire_budget: 1, hire_budget_granted: 4 }),
          w("k1", "lead", "running", { requires_attention: true }),
          w("k2", "lead", "idle"),
          w("k3", "lead", "archived"),
          w("peer", null, "idle"),
        ],
        directives: [],
        quota: [],
      });
      const doc = dom.document;
      const card = (root: string, name: string): HTMLElement => {
        const n = doc.querySelector(`#${root} .g-card[data-worker="${name}"]`);
        if (!n) throw new Error(`no card for ${name} in #${root}: ${doc.getElementById(root)?.innerHTML}`);
        return n as unknown as HTMLElement;
      };
      const tree = (c: HTMLElement): string => c.querySelector(".g-card-tree")?.textContent ?? "";
      expect(tree(card("g-roster", "lead"))).toBe("budget 3/4 used, 1 left · sub-workers: 2 live (1 working, 1 idle), 1 archived");
      expect(tree(card("g-roster", "k1"))).toBe("");
      expect(tree(card("g-roster", "peer"))).toBe("");
      expect(tree(card("g-roster-archived", "k3"))).toBe("under lead");

      const toggle = doc.querySelector("#g-roster .g-subtree-toggle")?.textContent ?? "";
      expect(toggle).toContain("2 sub-workers");
      expect(toggle).toContain("1 working");
      expect(toggle).toContain("1 idle");
      expect(toggle).toContain("1 archived");
      expect(toggle).toContain("1 needs you");

      // a budget change re-renders the lead's card in place
      sessionStream().emit("state", {
        session: { id: "sess-1", status: "active", repo: "/w/app", host: "host-1", max_workers: 20, live_workers: 4, manager_state: "idle" },
        workers: [
          w("lead", null, "running", { hire_budget: 0, hire_budget_granted: 4 }),
          w("k1", "lead", "idle"),
          w("k2", "lead", "idle"),
          w("k3", "lead", "archived"),
          w("k4", "lead", "running"),
          w("peer", null, "idle"),
        ],
        directives: [],
        quota: [],
      });
      expect(tree(card("g-roster", "lead"))).toBe("budget 4/4 used, 0 left · sub-workers: 3 live (1 working, 2 idle), 1 archived");
      expect(doc.querySelector("#g-roster .g-subtree-toggle")?.textContent ?? "").not.toContain("needs you");
    } finally {
      await dom.cleanup();
    }
  });

  test("rich markdown, relative worktree links and update cleanup", async () => {
    const { dom, L } = loadGrimmLabels();
    try {
      const rel = L.resolveRelativePath("work/notes/audit.md#L10-L20", "/w/app");
      expect(rel).toEqual({ path: "/w/app/work/notes/audit.md", hash: "#L10-L20" });
      expect(L.resolveRelativePath("../etc/passwd", "/w/app")).toBeNull();
      expect(L.resolveRelativePath("https://example.com/a.md", "/w/app")).toBeNull();

      const html = L.md("See `work/notes/audit.md` and ~~old~~\n\n---\n\nDone.", [], "/w/app");
      expect(html).toContain('class="g-file-link"');
      expect(html).toContain('data-file-path="/w/app/work/notes/audit.md"');
      expect(html).toContain("<del>old</del>");
      expect(html).toContain("<hr>");

      const cleaned = L.cleanUpdateBody("[Grimm update] (from the system, not the human)\n\nWorker **apollo** finished:\n- Done\n\nReview the update and report back to the human.");
      expect(cleaned).not.toContain("[Grimm update]");
      expect(cleaned).not.toContain("Review the update");
      expect(cleaned).toContain("Worker **apollo** finished:");
    } finally {
      await dom.cleanup();
    }
  });

  test("relative links resolve against the worktree, not the repo", async () => {
    const { dom, L } = loadGrimmLabels();
    try {
      const html = L.md("Check `work/notes/audit.md`", [], "/w/worktrees/grimm-wt-1");
      expect(html).toContain('data-file-path="/w/worktrees/grimm-wt-1/work/notes/audit.md"');
      expect(html).not.toContain('data-file-path="/w/app/');
    } finally {
      await dom.cleanup();
    }
  });

  test("worker focus keeps open disclosures across re-renders", async () => {
    const html = grimmPageHTML({
      dataset: { session: "sess-1", status: "active", tab: "chat", capLimit: "20" },
      hidden: ["g-cap-pop", "g-picker-pop", "g-end-dialog", "g-more-pop", "g-focus", "g-focus-more-pop"],
      inner: { "g-focus-tabs": `<button data-ftab="updates"></button><button data-ftab="log"></button>` },
    });
    const { dom, L } = loadGrimmLabels(html);
    try {
      const mainES = FakeEventSource.sources[0];
      if (!mainES) throw new Error("grimm.js opened no session stream");
      mainES.emit("state", {
        session: { id: "sess-1", status: "active", repo: "/w/app", worktree: "/w/wt-1", host: "host-1", max_workers: 20, live_workers: 1, manager_state: "idle" },
        workers: [{ name: "athena", role: "builder", status: "running", provider: "claude", model: "claude-opus-5-5", login: "one", task: "Build the thing", agent_id: "w-1" }],
        directives: [],
        quota: [],
      });
      // With no override, md() resolves relative paths against the session's worktree, not its repo.
      const wtLink = L.md("See `work/notes/audit.md`");
      expect(wtLink).toContain('data-file-path="/w/wt-1/work/notes/audit.md"');
      expect(wtLink).not.toContain('data-file-path="/w/app/');
      const longBody = "Line 1\nLine 2\nLine 3\nLine 4\nLine 5\nLine 6\nLine 7\nLine 8\n" + "x".repeat(350);
      mainES.emit("bus", { items: [{ id: 101, sender: "athena", recipient: "grimm", kind: "result", body: longBody, created_at: "2026-11-29T12:00:00Z" }] });

      L.openFocus("athena");
      const focusES = FakeEventSource.sources[1];
      if (!focusES) throw new Error("openFocus opened no worker stream");
      const body = dom.document.getElementById("g-focus-body") as unknown as HTMLElement;
      const q = <T extends Element = HTMLElement>(sel: string): T => {
        const n = body.querySelector(sel);
        if (!n) throw new Error(`missing ${sel} in ${body.innerHTML}`);
        return n as unknown as T;
      };
      const open = (det: HTMLDetailsElement): void => {
        det.open = true;
        det.dispatchEvent(new dom.window.Event("toggle") as unknown as Event);
      };

      // 1. Open "Task & plan" and expand the long bus card with its "Show more" button.
      open(q<HTMLDetailsElement>(".g-focus-task"));
      q(".k-result .g-bus-more").click();
      expect(q(".k-result").classList.contains("open")).toBe(true);

      // 2. New worker and bus events re-render; both stay open.
      focusES.emit("worker", { name: "athena", role: "builder", status: "running", provider: "claude", model: "claude-opus-5-5", login: "one", task: "Build the thing", agent_id: "w-1", last_response: "Working..." });
      mainES.emit("bus", { items: [{ id: 102, sender: "athena", recipient: "all", kind: "handoff", body: "Second update", created_at: "2026-11-29T12:01:00Z" }] });
      expect(q<HTMLDetailsElement>(".g-focus-task").open).toBe(true);
      expect(q(".k-result").classList.contains("open")).toBe(true);

      // 3. Open reasoning and tool rows in Log; a new log entry keeps them open.
      L.setFocusTab("log");
      focusES.emit("entries", {
        reset: true,
        items: [
          { seq_start: 1, kind: "reasoning", text: "Thinking deeply about layout" },
          { seq_start: 2, kind: "tool_call", item: { name: "Bash", status: "completed", detail: { type: "shell", command: "go test ./...", output: "ok" } } },
        ],
      });
      open(q<HTMLDetailsElement>(".g-log-think"));
      open(q<HTMLDetailsElement>(".g-log-tool"));
      focusES.emit("entries", { reset: false, items: [{ seq_start: 3, kind: "assistant_message", text: "All tests pass." }] });
      expect(q<HTMLDetailsElement>(".g-log-think").open).toBe(true);
      expect(q<HTMLDetailsElement>(".g-log-tool").open).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });
});

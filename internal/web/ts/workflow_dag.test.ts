import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import {
  EDGES_SQL,
  NODES_SQL,
  STATE_META,
  buildGraph,
  components,
  edgePath,
  layers,
  layout,
  nodeSummary,
  pathOf,
  reach,
  rowsOf,
  stateLabel,
  stepText,
  wrapLines,
  NODE_W,
} from "./workflow_dag/model.ts";
import { mountDag, primaryAction } from "./workflow_dag/view.ts";

type Row = Record<string, unknown>;

function node(id: string, state: string, extra: Row = {}): Row {
  return {
    kind: state === "proposal" ? "proposal" : "run",
    id,
    status: state === "proposal" ? "pending" : state === "ask" || state === "signoff" || state === "secret" ? "waiting" : state,
    state,
    title: `Task ${id}`,
    workflow_name: "Factory",
    host: "host-1",
    repo: "/w/app",
    step: 1,
    step_count: 4,
    step_title: "Build it",
    ask_kind: "",
    queue_reason: "",
    queue_position: 0,
    current_activity: "",
    note: "",
    error: "",
    created_at: `2026-11-29T10:0${id.length % 10}:00Z`,
    updated_at: "2026-11-29T10:00:00Z",
    ...extra,
  };
}

function edge(from: string, to: string, extra: Row = {}): Row {
  return { from_kind: "run", from_id: from, to_kind: "run", to_id: to, condition: "on_success", state: "waiting", from_status: "running", from_title: `Task ${from}`, ...extra };
}

describe("workflow_dag model", () => {
  test("rowsOf keys rows by column", () => {
    expect(rowsOf({ columns: [{ name: "a" }, { name: "b" }], rows: [[1, "x"], [2, "y"]] })).toEqual([{ a: 1, b: "x" }, { a: 2, b: "y" }]);
    expect(rowsOf(null)).toEqual([]);
  });

  test("the queries read the graph views", () => {
    expect(NODES_SQL).toContain("FROM workflow_graph_nodes");
    expect(EDGES_SQL).toContain("FROM workflow_graph_edges");
  });

  test("a finished upstream becomes a settled ghost node; edges to unknown nodes drop", () => {
    const g = buildGraph([node("b", "dependency_blocked")], [
      edge("a", "b", { state: "blocked", from_status: "failed", from_title: "Setup" }),
      edge("a", "zzz"),
    ]);
    expect(g.nodes.size).toBe(2);
    const a = g.nodes.get("run:a");
    expect(a?.ghost).toBe(true);
    expect(a?.state).toBe("failed");
    expect(a?.title).toBe("Setup");
    expect(stateLabel(a!)).toBe("Failed");
    expect(g.edges).toEqual([{ from: "run:a", to: "run:b", condition: "on_success", state: "blocked" }]);
    expect(g.up.get("run:b")).toEqual(["run:a"]);
    expect(g.down.get("run:a")).toEqual(["run:b"]);
  });

  test("layers put a chain left to right and fan-in after all its inputs", () => {
    // a -> b -> d, c -> d, d -> e, d -> f
    const g = buildGraph(["a", "b", "c", "d", "e", "f"].map((id) => node(id, "running")), [
      edge("a", "b"), edge("b", "d"), edge("c", "d"), edge("d", "e"), edge("d", "f"),
    ]);
    const l = layers(g, [...g.nodes.keys()]);
    expect(l.get("run:a")).toBe(0);
    expect(l.get("run:c")).toBe(0);
    expect(l.get("run:b")).toBe(1);
    expect(l.get("run:d")).toBe(2);
    expect(l.get("run:e")).toBe(3);
    expect(l.get("run:f")).toBe(3);
    expect([...reach(g, "run:d", "up")].sort()).toEqual(["run:a", "run:b", "run:c"]);
    expect([...reach(g, "run:d", "down")].sort()).toEqual(["run:e", "run:f"]);
    expect([...pathOf(g, "run:b")].sort()).toEqual(["run:a", "run:b", "run:d", "run:e", "run:f"]);
  });

  test("a cycle does not hang the layout", () => {
    const g = buildGraph([node("a", "running"), node("b", "running")], [edge("a", "b"), edge("b", "a")]);
    const lay = layout(g);
    expect(lay.pos.size).toBe(2);
    expect(edgePath(lay.pos.get("run:a")!, lay.pos.get("run:b")!)).toMatch(/^M/);
  });

  test("layout stacks chains first, most urgent first, and grids standalone nodes beneath", () => {
    const g = buildGraph([
      node("q1", "queued"), node("q2", "waiting_dependency"),
      node("w1", "running"), node("w2", "waiting_dependency"),
      node("s1", "proposal"), node("s2", "ask"), node("s3", "running"), node("s4", "stalled"),
    ], [
      edge("q1", "q2"),
      edge("w1", "w2"),
      edge("x", "w1", { state: "satisfied", from_status: "succeeded" }),
    ]);
    // make the w chain urgent: its downstream needs you
    g.nodes.get("run:w2")!.state = "ask";
    const lay = layout(g, { maxWidth: 3 * NODE_W });
    expect(lay.groups.map((gr) => gr.label)).toEqual(["Dependency chains", "Independent"]);
    const y = (k: string): number => lay.pos.get(k)!.y;
    const x = (k: string): number => lay.pos.get(k)!.x;
    expect(y("run:w2") < y("run:q2")).toBe(true);
    expect(x("run:w1")).toBeGreaterThan(x("run:x"));
    expect(x("run:w2")).toBeGreaterThan(x("run:w1"));
    // standalone: needs you, then stalled, then proposal, then running
    const singles = ["run:s2", "run:s4", "proposal:s1", "run:s3"];
    const order = [...singles].sort((a, b) => y(a) - y(b) || x(a) - x(b));
    expect(order).toEqual(singles);
    for (const k of singles) expect(y(k)).toBeGreaterThan(y("run:q2"));
    expect(components(g).filter((c) => c.length > 1).length).toBe(2);
  });

  test("only standalone nodes read as one group", () => {
    const lay = layout(buildGraph([node("a", "running"), node("b", "queued")], []));
    expect(lay.groups.map((g) => g.label)).toEqual(["Unfinished workflows"]);
  });

  test("step text and labels say where each node is", () => {
    const g = buildGraph([
      node("r", "running"),
      node("q", "queued", { queue_position: 2 }),
      node("p", "proposal", { step_count: 3 }),
      node("f", "starting", { status: "finding_project" }),
      node("s", "signoff"),
    ], []);
    expect(stepText(g.nodes.get("run:r")!)).toBe("Step 2/4 · Build it");
    expect(stepText(g.nodes.get("run:q")!)).toBe("2nd in line on host-1");
    expect(stepText(g.nodes.get("proposal:p")!)).toBe("3 steps · awaiting approval");
    expect(stateLabel(g.nodes.get("run:f")!)).toBe("Finding project");
    expect(stateLabel(g.nodes.get("run:s")!)).toBe("Needs you · sign-off");
    expect(primaryAction(g.nodes.get("run:s")!)).toEqual({ label: "Review & sign off", href: "/workflow-runs/s#reply", primary: true });
    expect(primaryAction(g.nodes.get("proposal:p")!).href).toBe("/workflow-proposals/p");
  });

  test("waiting_bot is labeled Waiting on bot and not counted as Needs you", () => {
    const g = buildGraph([
      node("b", "waiting_bot", { status: "waiting", title: "Bot-handled run" }),
      node("z", "ask", { status: "waiting", title: "Human run" }),
    ], []);
    const b = g.nodes.get("run:b")!;
    expect(stateLabel(b)).toBe("Waiting on bot");
    expect(STATE_META[b.state].legend).not.toBe("Needs you");
    const needsYou = [...g.nodes.values()].filter((n) => !n.ghost && STATE_META[n.state].legend === "Needs you").length;
    expect(needsYou).toBe(1);
  });
});

interface Harness {
  el: HTMLElement;
  ctl: ReturnType<typeof mountDag>;
  queries: string[];
  setData: (nodes: Row[], edges: Row[]) => void;
  cleanup: () => Promise<void>;
}

const cols = (rows: Row[]): { name: string }[] => Object.keys(rows[0] || {}).map((name) => ({ name }));

async function harness(nodes: Row[], edges: Row[], opts: Parameters<typeof mountDag>[1] = {}): Promise<Harness> {
  const dom = installDom({ html: `<body><section><div id="map"></div></section></body>` });
  let data = { nodes, edges };
  const queries: string[] = [];
  const el = dom.document.getElementById("map") as unknown as HTMLElement;
  const ctl = mountDag(el, {
    pollMs: 0,
    fetchSQL: async (sql) => {
      queries.push(sql);
      const rows = sql.includes("workflow_graph_nodes") ? data.nodes : data.edges;
      const c = cols(rows.length ? rows : [sql.includes("workflow_graph_nodes") ? node("x", "running") : edge("x", "y")]);
      return { columns: c, rows: rows.map((r) => c.map((k) => r[k.name])) };
    },
    ...opts,
  });
  await tick(5);
  return {
    el, ctl, queries,
    setData: (n, e) => { data = { nodes: n, edges: e }; },
    cleanup: async () => { ctl.destroy(); await dom.cleanup(); },
  };
}

const click = (el: Element | null): void => {
  el?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
};

describe("workflow_dag view", () => {
  test("draws a node per run and proposal, edges by state, and a legend with counts", async () => {
    const h = await harness([
      node("a", "running"), node("b", "waiting_dependency"), node("p", "proposal"), node("s", "ask"),
    ], [edge("a", "b"), edge("z", "b", { state: "satisfied", from_status: "succeeded" }), edge("a", "p", { to_kind: "proposal", condition: "on_any_finish" })]);
    try {
      expect(h.queries.length).toBe(2);
      const nodes = [...h.el.querySelectorAll(".dag-node")];
      expect(nodes.length).toBe(5);
      expect(h.el.querySelector('.dag-node[data-key="run:z"]')?.getAttribute("class")).toContain("is-ghost");
      expect(h.el.querySelector('.dag-node[data-key="run:s"]')?.getAttribute("class")).toContain("tone-warn");
      expect(h.el.querySelector('.dag-node[data-key="proposal:p"]')?.getAttribute("class")).toContain("is-proposal");
      expect(h.el.querySelectorAll(".dag-edge.e-waiting").length).toBe(2);
      expect(h.el.querySelectorAll(".dag-edge.e-satisfied").length).toBe(1);
      expect(h.el.querySelector(".dag-edge.c-on_any_finish .dag-edge-label")?.textContent).toBe("any finish");
      const legend = [...h.el.querySelectorAll(".dag-chip")].map((c) => c.textContent?.trim());
      expect(legend).toEqual(["Needs you 1", "Proposal 1", "Running 1", "Waiting on dep 1"]);
      const runNode = h.el.querySelector('.dag-node[data-key="run:a"]');
      expect(runNode?.querySelector(".dag-host text")?.textContent).toBe("host-1");
      expect(runNode?.querySelector(".dag-sub")?.textContent).toBe("Factory · Step 2/4 · Build it");
      expect(runNode?.querySelectorAll(".dag-steps rect").length).toBe(4);
      expect(runNode?.querySelectorAll(".dag-steps rect.done").length).toBe(1);
      expect(runNode?.querySelectorAll(".dag-steps rect.now").length).toBe(1);
      expect(h.el.querySelector(".dag-live-text")?.textContent).toContain("Live");
    } finally { await h.cleanup(); }
  });

  test("clicking a node highlights its path and opens its details with actions", async () => {
    const h = await harness([
      node("a", "running"), node("b", "waiting_dependency"), node("c", "running"),
      node("s", "secret", { note: "Need the **token**" }),
    ], [edge("a", "b"), edge("a", "s")]);
    try {
      click(h.el.querySelector('.dag-node[data-key="run:b"] .dag-card'));
      expect(h.ctl.selected()).toBe("run:b");
      expect(h.el.querySelector(".dag-stage")?.classList.contains("has-focus")).toBe(true);
      const on = [...h.el.querySelectorAll(".dag-node.on-path")].map((n) => (n as HTMLElement).dataset.key).sort();
      expect(on).toEqual(["run:a", "run:b"]);
      expect(h.el.querySelector('.dag-edge[data-from="run:a"][data-to="run:b"]')?.classList.contains("on-path")).toBe(true);
      expect(h.el.querySelector('.dag-edge[data-from="run:a"][data-to="run:s"]')?.classList.contains("on-path")).toBe(false);
      const detail = h.el.querySelector(".dag-detail") as HTMLElement;
      expect(detail.hidden).toBe(false);
      expect(detail.querySelector(".dag-d-title")?.textContent).toBe("Task b");
      expect(detail.querySelector(".dag-d-rel h4")?.textContent).toBe("Waits on 1");
      expect(detail.querySelector("a.btn.primary")?.getAttribute("href")).toBe("/workflow-runs/b");

      // jump to the upstream from the details
      click(detail.querySelector('[data-dag-select="run:a"]'));
      expect(h.ctl.selected()).toBe("run:a");
      expect(detail.querySelector(".dag-d-rel h4")?.textContent).toBe("Holds up 2");

      // a waiting node offers the reply
      click(h.el.querySelector('.dag-node[data-key="run:s"]'));
      const links = [...detail.querySelectorAll("a.btn")].map((a) => [a.textContent, a.getAttribute("href")]);
      expect(links).toEqual([
        ["Provide the secret", "/workflow-runs/s#reply"],
        ["Open run", "/workflow-runs/s"],
      ]);
      expect(detail.querySelector(".dag-d-note")?.textContent).toBe("Need the **token**");

      // Escape clears the selection
      h.el.querySelector(".dag-stage")?.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
      expect(h.ctl.selected()).toBe(null);
      expect(detail.hidden).toBe(true);
    } finally { await h.cleanup(); }
  });

  test("zoom buttons and keys change the view; Fit restores it", async () => {
    const h = await harness([node("a", "running"), node("b", "queued")], [edge("a", "b")]);
    try {
      const k0 = h.ctl.transform().k;
      click(h.el.querySelector('[data-dag-zoom="in"]'));
      expect(Math.abs(h.ctl.transform().k - (k0 * 1.25)) < 1e-6).toBe(true);
      h.el.querySelector(".dag-stage")?.dispatchEvent(new KeyboardEvent("keydown", { key: "-", bubbles: true }));
      expect(Math.abs(h.ctl.transform().k - (k0)) < 1e-6).toBe(true);
      click(h.el.querySelector('[data-dag-zoom="in"]'));
      click(h.el.querySelector('[data-dag-zoom="fit"]'));
      expect(Math.abs(h.ctl.transform().k - (k0)) < 1e-6).toBe(true);
      expect(h.el.querySelector(".dag-viewport")?.getAttribute("transform")).toContain("scale(");
    } finally { await h.cleanup(); }
  });

  describe("touch pan and pinch", () => {
    type Ptr = { id: number; x: number; y: number };
    const fire = (stage: Element, type: string, p: Ptr, extra: Record<string, unknown> = {}): void => {
      const Ctor = (window as unknown as { PointerEvent: typeof PointerEvent }).PointerEvent;
      stage.dispatchEvent(new Ctor(type, { bubbles: true, cancelable: true, pointerId: p.id, pointerType: "touch", isPrimary: p.id === 1, button: type === "pointermove" ? -1 : 0, clientX: p.x, clientY: p.y, ...extra }));
    };
    const close = (a: { k: number; x: number; y: number }, b: { k: number; x: number; y: number }): void => {
      expect(a.k).toBeCloseTo(b.k, 6);
      expect(a.x).toBeCloseTo(b.x, 6);
      expect(a.y).toBeCloseTo(b.y, 6);
    };
    // Two fingers down at A and B, then B spreads out: a 2x pinch about their midpoint.
    const pinchOut = (stage: Element): { a: Ptr; b: Ptr } => {
      const a = { id: 1, x: 100, y: 100 }, b = { id: 2, x: 200, y: 100 };
      fire(stage, "pointerdown", a);
      fire(stage, "pointerdown", b);
      b.x = 300;
      fire(stage, "pointermove", b);
      return { a, b };
    };

    for (const lift of ["second", "first"] as const) {
      for (const how of ["pointerup", "pointercancel"] as const) {
        test(`releasing a pinch (${lift} finger ${how}, then the other) keeps the zoomed view where it is`, async () => {
          const h = await harness([node("a", "running"), node("b", "queued")], [edge("a", "b")]);
          try {
            const stage = h.el.querySelector(".dag-stage") as Element;
            const k0 = h.ctl.transform().k;
            const { a, b } = pinchOut(stage);
            const zoomed = h.ctl.transform();
            expect(zoomed.k).toBeCloseTo(Math.min(2.5, k0 * 2), 6);

            const [gone, kept] = lift === "second" ? [b, a] : [a, b];
            fire(stage, how, gone);
            close(h.ctl.transform(), zoomed);

            // the remaining finger drifts a little as it lifts: the view follows it, no jump
            kept.x += 2; kept.y += 1;
            fire(stage, "pointermove", kept);
            close(h.ctl.transform(), { k: zoomed.k, x: zoomed.x + 2, y: zoomed.y + 1 });

            fire(stage, "pointerup", kept);
            close(h.ctl.transform(), { k: zoomed.k, x: zoomed.x + 2, y: zoomed.y + 1 });
          } finally { await h.cleanup(); }
        });
      }
    }

    test("a pinching finger lifting while a third is down does not jump the view", async () => {
      const h = await harness([node("a", "running"), node("b", "queued")], [edge("a", "b")]);
      try {
        const stage = h.el.querySelector(".dag-stage") as Element;
        const { a, b } = pinchOut(stage);
        const zoomed = h.ctl.transform();
        const c = { id: 3, x: 200, y: 200 };
        fire(stage, "pointerdown", c);
        fire(stage, "pointerup", a);
        close(h.ctl.transform(), zoomed);
        // b and c pinch from their own spread, not from the a-b pair that is gone
        fire(stage, "pointermove", b);
        close(h.ctl.transform(), zoomed);
        c.x = 250; c.y = 150;
        fire(stage, "pointermove", c);
        expect(h.ctl.transform().k).toBeCloseTo(zoomed.k / 2, 6);
        const halved = h.ctl.transform();
        fire(stage, "pointerup", b);
        fire(stage, "pointerup", c);
        close(h.ctl.transform(), halved);
      } finally { await h.cleanup(); }
    });

    test("a one-finger drag pans and a tap on empty space still clears the selection", async () => {
      const h = await harness([node("a", "running"), node("b", "queued")], [edge("a", "b")]);
      try {
        const stage = h.el.querySelector(".dag-stage") as Element;
        const t0 = h.ctl.transform();
        const p = { id: 1, x: 50, y: 50 };
        fire(stage, "pointerdown", p);
        p.x = 80; p.y = 70;
        fire(stage, "pointermove", p);
        fire(stage, "pointerup", p);
        close(h.ctl.transform(), { k: t0.k, x: t0.x + 30, y: t0.y + 20 });

        await tick(1);
        click(h.el.querySelector('.dag-node[data-key="run:a"] .dag-card'));
        expect(h.ctl.selected()).toBe("run:a");
        await tick(1);
        const tap = { id: 2, x: 10, y: 10 };
        fire(stage, "pointerdown", tap);
        fire(stage, "pointerup", tap);
        expect(h.ctl.selected()).toBe(null);
      } finally { await h.cleanup(); }
    });

    test("ctrl + wheel zooms about the cursor", async () => {
      const h = await harness([node("a", "running"), node("b", "queued")], [edge("a", "b")]);
      try {
        const stage = h.el.querySelector(".dag-stage") as Element;
        const t0 = h.ctl.transform();
        // happy-dom's WheelEvent lacks the mouse fields: a MouseEvent named "wheel" carries them
        const ev = new MouseEvent("wheel", { bubbles: true, cancelable: true, ctrlKey: true, clientX: 40, clientY: 30 });
        Object.defineProperty(ev, "deltaY", { value: -20 });
        stage.dispatchEvent(ev);
        const f = Math.exp(0.2);
        const k = Math.max(0.2, Math.min(2.5, t0.k * f));
        const r = k / t0.k;
        close(h.ctl.transform(), { k, x: 40 - (40 - t0.x) * r, y: 30 - (30 - t0.y) * r });
      } finally { await h.cleanup(); }
    });
  });

  test("a legend chip highlights every node in that state", async () => {
    const h = await harness([node("a", "running"), node("b", "queued"), node("c", "running")], []);
    try {
      click(h.el.querySelector('[data-dag-legend="Running"]'));
      const on = [...h.el.querySelectorAll(".dag-node.on-path")].map((n) => (n as HTMLElement).dataset.key).sort();
      expect(on).toEqual(["run:a", "run:c"]);
      expect(h.el.querySelector('[data-dag-legend="Running"]')?.getAttribute("aria-pressed")).toBe("true");
    } finally { await h.cleanup(); }
  });

  test("refresh keeps the selection and updates node states live", async () => {
    const updates: number[] = [];
    const h = await harness([node("a", "running"), node("b", "waiting_dependency")], [edge("a", "b")], {
      onUpdate: (u) => updates.push(u.count),
    });
    try {
      click(h.el.querySelector('.dag-node[data-key="run:b"]'));
      const before = h.el.querySelector('.dag-node[data-key="run:b"]');
      h.setData([node("b", "running", { step: 0 })], [edge("a", "b", { state: "satisfied", from_status: "succeeded" })]);
      await h.ctl.refresh();
      const after = h.el.querySelector('.dag-node[data-key="run:b"]');
      expect(after).toBe(before); // the same element, so it glides rather than blinks
      expect(after?.getAttribute("data-state")).toBe("running");
      expect(h.el.querySelector('.dag-node[data-key="run:a"]')?.getAttribute("class")).toContain("is-ghost");
      expect(h.ctl.selected()).toBe("run:b");
      expect(updates).toEqual([2, 1]);
      h.setData([], []);
      await h.ctl.refresh();
      expect(h.ctl.selected()).toBe(null);
      expect((h.el.querySelector(".dag-empty") as HTMLElement).hidden).toBe(false);
      expect(h.el.querySelector(".dag-empty")?.textContent).toContain("Nothing unfinished");
    } finally { await h.cleanup(); }
  });

  test("a caller's primary action takes the run link's place", async () => {
    const seen: string[] = [];
    const h = await harness([
      node("a", "running"), node("b", "waiting_dependency"), node("c", "running"),
    ], [edge("a", "b")], {
      actions: (n) => n.id === "a" ? [{ label: "Show in chat", primary: true, run: () => seen.push(n.id) }] : [],
    });
    try {
      click(h.el.querySelector('.dag-node[data-key="run:a"]'));
      const btn = h.el.querySelector(".dag-detail button.btn.primary");
      expect(btn?.textContent).toBe("Show in chat");
      expect(h.el.querySelector(".dag-detail a.btn.primary")).toBe(null); // the run link steps aside
      click(btn);
      expect(seen).toEqual(["a"]);
      expect(h.el.querySelectorAll(".dag-detail a.btn").length).toBe(1); // Open run
    } finally { await h.cleanup(); }
  });

  test("a failed read says so and keeps the last graph", async () => {
    let fail = false;
    const dom = installDom({ html: `<body><div id="map"></div></body>` });
    const el = dom.document.getElementById("map") as unknown as HTMLElement;
    const n = node("a", "running");
    const c = cols([n]);
    const ctl = mountDag(el, {
      pollMs: 0,
      fetchSQL: async (sql) => {
        if (fail) throw new Error("timeout");
        return sql.includes("nodes") ? { columns: c, rows: [c.map((k) => n[k.name])] } : { columns: [], rows: [] };
      },
    });
    try {
      await tick(5);
      fail = true;
      await ctl.refresh();
      expect(el.querySelector(".dag-live")?.classList.contains("is-error")).toBe(true);
      expect(el.querySelector(".dag-live-text")?.textContent).toBe("Could not refresh: timeout");
      expect(el.querySelectorAll(".dag-node").length).toBe(1);
    } finally { ctl.destroy(); await dom.cleanup(); }
  });

  test("wrapLines wraps long summaries into 2–3 readable lines with ellipsis on overflow", () => {
    expect(NODES_SQL).toContain("summary");
    expect(wrapLines("Short title", 34, 3)).toEqual(["Short title"]);
    const wrapped = wrapLines(
      "Propagate proposal summaries onto workflow runs and render wrapped multi-line cards on the workflow map",
      34,
      3,
    );
    expect(wrapped.length).toBe(3);
    for (const line of wrapped) expect(line.length <= 34).toBe(true);
    expect(wrapped[0]).toBe("Propagate proposal summaries onto");
    expect(wrapped[2]?.endsWith("…")).toBe(true);
    // Single overly long token splits cleanly without hanging
    const longToken = wrapLines("a".repeat(80), 34, 2);
    expect(longToken.length).toBe(2);
    expect(longToken[0]?.length).toBe(34);
    expect((longToken[1]?.length ?? 99) <= 34).toBe(true);
    expect(longToken[1]?.endsWith("…")).toBe(true);
  });

  test("the drawer heads an activity Now only while the run is at work", async () => {
    const h = await harness([
      node("a", "running", { current_activity: "Reads the change" }),
      node("b", "queued", { current_activity: "Reads the change" }),
    ], []);
    try {
      const heads = ["a", "b"].map((id) => {
        click(h.el.querySelector(`.dag-node[data-key="run:${id}"] .dag-card`));
        return [...h.el.querySelectorAll(".dag-detail .dag-d-line b")].map((b) => b.textContent);
      });
      expect(heads).toEqual([["Now"], ["Last report"]]);
    } finally { await h.cleanup(); }
  });

  test("DAG node cards wrap multi-line summaries and detail drawer shows the full summary", async () => {
    const longSummary = "Propagate proposal summaries onto workflow runs, preserve them on retry, and render readable multi-line cards on the DAG map";
    const h = await harness([
      node("a", "running", { title: longSummary, summary: longSummary }),
      node("b", "queued", { title: "Raw fallback prefix...", summary: "Clear summary that overrides raw fallback title" }),
    ], [edge("a", "b")]);
    try {
      const aNode = h.el.querySelector('.dag-node[data-key="run:a"]');
      const tspans = [...(aNode?.querySelectorAll(".dag-title tspan") || [])].map((t) => t.textContent || "");
      expect(tspans.length).toBe(3);
      expect(tspans.join(" ").length).toBeGreaterThan(50);
      expect(tspans[2]?.endsWith("…")).toBe(true);

      // Selecting node a shows the full untruncated summary in the drawer
      click(aNode?.querySelector(".dag-card") || null);
      const detail = h.el.querySelector(".dag-detail") as HTMLElement;
      expect(detail.hidden).toBe(false);
      expect(detail.querySelector("[data-dag-summary]")?.textContent).toBe(longSummary);
      expect(detail.querySelector(".dag-d-summary")).toBe(null); // not duplicated when title === summary

      // Selecting node b (distinct title & summary) renders the summary on the card and prominently in the drawer
      const bNode = h.el.querySelector('.dag-node[data-key="run:b"]');
      const bLines = [...(bNode?.querySelectorAll(".dag-title tspan") || [])].map((t) => t.textContent || "").join(" ");
      expect(bLines).toContain("Clear summary that overrides");
      expect(bLines).not.toContain("Raw fallback prefix");
      expect(nodeSummary(h.ctl.graph().nodes.get("run:b")!)).toBe("Clear summary that overrides raw fallback title");

      click(bNode?.querySelector(".dag-card") || null);
      expect(detail.querySelector(".dag-d-title")?.textContent).toBe("Raw fallback prefix...");
      expect(detail.querySelector(".dag-d-summary")?.textContent).toBe("Clear summary that overrides raw fallback title");
    } finally { await h.cleanup(); }
  });
});

describe("workflow_dag live", () => {
  const panel = (el: HTMLElement): HTMLElement => el.querySelector(".dag-live-panel") as HTMLElement;
  const frame = (el: HTMLElement): HTMLIFrameElement | null => el.querySelector(".dag-live-panel iframe.dag-lp-frame");

  test("clicking a card opens its own live page beside the map", async () => {
    const h = await harness([
      node("a", "running"), node("b", "waiting_dependency"), node("s", "signoff", { note: "Sign off?" }), node("p", "proposal"),
    ], [edge("a", "b")], { livePanel: true });
    try {
      expect(panel(h.el).hidden).toBe(true);
      click(h.el.querySelector('.dag-node[data-key="run:b"] .dag-card'));
      expect(h.ctl.selected()).toBe("run:b");
      expect(h.ctl.opened()).toBe("run:b");
      expect(panel(h.el).hidden).toBe(false);
      expect((h.el.querySelector(".dag-detail") as HTMLElement).hidden).toBe(true); // the panel takes its place
      expect(document.documentElement.classList.contains("dag-live-open")).toBe(true); // the page makes room
      expect(frame(h.el)?.getAttribute("src")).toBe("/workflow-runs/b?embed=1");
      expect(panel(h.el).querySelector(".dag-lp-title")?.textContent).toBe("Task b");
      expect(panel(h.el).querySelector("[data-dag-lp-full]")?.getAttribute("href")).toBe("/workflow-runs/b");
      expect(panel(h.el).querySelector(".dag-lp-rel h4")?.textContent).toBe("Waits on 1");
      // the path stays lit on the map
      const on = [...h.el.querySelectorAll(".dag-node.on-path")].map((n) => (n as HTMLElement).dataset.key).sort();
      expect(on).toEqual(["run:a", "run:b"]);

      // a run waiting on you opens at what it asks
      click(h.el.querySelector('.dag-node[data-key="run:s"]'));
      expect(frame(h.el)?.getAttribute("src")).toBe("/workflow-runs/s?embed=1#ask"); // the question, then the reply box
      // a proposal opens its review
      click(h.el.querySelector('.dag-node[data-key="proposal:p"]'));
      expect(frame(h.el)?.getAttribute("src")).toBe("/workflow-proposals/p?embed=1");
      expect(panel(h.el).querySelector("[data-dag-lp-full]")?.getAttribute("href")).toBe("/workflow-proposals/p");

      // an upstream in the panel's header opens in its place
      click(h.el.querySelector('.dag-node[data-key="run:b"]'));
      click(panel(h.el).querySelector('[data-dag-select="run:a"]'));
      expect(h.ctl.opened()).toBe("run:a");
      expect(frame(h.el)?.getAttribute("src")).toBe("/workflow-runs/a?embed=1");

      // the close button shuts it, and the selection with it
      click(panel(h.el).querySelector("[data-dag-lp-close]"));
      expect(panel(h.el).hidden).toBe(true);
      expect(h.ctl.opened()).toBe(null);
      expect(h.ctl.selected()).toBe(null);
      expect(frame(h.el)).toBe(null);
      expect(document.documentElement.classList.contains("dag-live-open")).toBe(false);
    } finally { await h.cleanup(); }
  });

  test("a live refresh keeps the open page as it is, and a finished run stays open", async () => {
    const h = await harness([node("a", "running"), node("b", "waiting_dependency")], [edge("a", "b")], { livePanel: true });
    try {
      click(h.el.querySelector('.dag-node[data-key="run:b"]'));
      const before = frame(h.el);
      expect(before).not.toBe(null);
      h.setData([node("a", "running"), node("b", "ask", { status: "waiting", note: "Which?" })], [edge("a", "b", { state: "satisfied" })]);
      await h.ctl.refresh();
      expect(frame(h.el)).toBe(before); // not reloaded: drafts, scroll and the live chat stay
      expect(panel(h.el).querySelector(".dag-badge")?.textContent).toContain("Needs you");

      // the run finishes and leaves the map: its page stays open
      h.setData([node("a", "running")], []);
      await h.ctl.refresh();
      expect(h.ctl.opened()).toBe("run:b");
      expect(frame(h.el)).toBe(before);
      expect(panel(h.el).querySelector(".dag-badge")?.textContent).toBe("Off the map");

      // clicking the map's background keeps it open; Escape closes it
      const stage = h.el.querySelector(".dag-stage") as HTMLElement;
      stage.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
      expect(h.ctl.opened()).toBe(null);
    } finally { await h.cleanup(); }
  });

  test("the open page can ask the map to open another run or to close", async () => {
    const h = await harness([node("a", "running"), node("b", "waiting_dependency")], [edge("a", "b")], { livePanel: true });
    try {
      click(h.el.querySelector('.dag-node[data-key="run:b"]'));
      const f = frame(h.el) as HTMLIFrameElement;
      const post = (data: unknown, origin = location.origin, source: unknown = f.contentWindow): void => {
        window.dispatchEvent(new MessageEvent("message", { data, origin, source: source as Window }));
      };
      post({ type: "intelligence:open", href: "/workflow-runs/a" }, "https://evil.test");
      expect(h.ctl.opened()).toBe("run:b"); // another origin is ignored
      post({ type: "intelligence:open", href: "/workflow-runs/a" });
      expect(h.ctl.opened()).toBe("run:a");
      // a run that is not on the map opens too
      const f2 = frame(h.el) as HTMLIFrameElement;
      post({ type: "intelligence:open", href: "/workflow-runs/zzz" }, location.origin, f2.contentWindow);
      expect(h.ctl.opened()).toBe("run:zzz");
      expect(frame(h.el)?.getAttribute("src")).toBe("/workflow-runs/zzz?embed=1");
      post({ type: "intelligence:close" }, location.origin, frame(h.el)?.contentWindow);
      expect(h.ctl.opened()).toBe(null);
    } finally { await h.cleanup(); }
  });

  test("a wake from the map stream refreshes at once, and many wakes refresh once", async () => {
    let wake: () => void = () => {};
    let setLive: (on: boolean) => void = () => {};
    let closed = false;
    const h = await harness([node("a", "running")], [], {
      wakeDelayMs: 0,
      wake: (onWake, onLive) => { wake = onWake; setLive = onLive; return { close: () => { closed = true; } }; },
    });
    try {
      expect(h.queries.length).toBe(2);
      setLive(true);
      expect(h.el.querySelector(".dag-live")?.classList.contains("is-streaming")).toBe(true);
      h.setData([node("a", "running"), node("b", "queued")], []);
      wake(); wake(); wake();
      await tick(10);
      expect(h.queries.length).toBe(4); // one more read of nodes and edges
      expect(h.el.querySelectorAll(".dag-node").length).toBe(2);
      setLive(false);
      expect(h.el.querySelector(".dag-live")?.classList.contains("is-streaming")).toBe(false);
    } finally { await h.cleanup(); }
    expect(closed).toBe(true);
  });

  test("a wake while a read is in flight reads again after it", async () => {
    let wake: () => void = () => {};
    let release: () => void = () => {};
    let hold = false;
    const dom = installDom({ html: `<body><div id="map"></div></body>` });
    const el = dom.document.getElementById("map") as unknown as HTMLElement;
    let reads = 0;
    let rows: Row[] = [node("a", "running")];
    const ctl = mountDag(el, {
      pollMs: 0,
      wakeDelayMs: 0,
      wake: (onWake) => { wake = onWake; return { close: () => {} }; },
      fetchSQL: async (sql) => {
        if (sql.includes("workflow_graph_nodes")) {
          reads++;
          if (hold) await new Promise<void>((r) => { release = r; });
        }
        const r = sql.includes("workflow_graph_nodes") ? rows : [];
        const c = cols(r.length ? r : [edge("x", "y")]);
        return { columns: c, rows: r.map((x) => c.map((k) => x[k.name])) };
      },
    });
    try {
      await tick(5);
      expect(reads).toBe(1);
      hold = true;
      wake();
      await tick(5);
      expect(reads).toBe(2);
      rows = [node("a", "running"), node("b", "running")];
      hold = false;
      wake(); // arrives mid-read
      release();
      await tick(10);
      expect(reads).toBe(3);
      expect(el.querySelectorAll(".dag-node").length).toBe(2);
    } finally { ctl.destroy(); await dom.cleanup(); }
  });
});

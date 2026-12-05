import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "../testutil/dom.ts";
import { buildFleet, fleetQuota, fleetRunRow, fleetWorkerRow, FleetTimeline, FLEET_MANAGER_KEY } from "./fleet.ts";
import { FleetView } from "./fleetview.ts";
import type { GrimmSession, GrimmWorker, GrimmWorkflowItem } from "./types.ts";

// pick keeps the fields of row that want names, to compare just those.
function pick(row: object | null, want: Record<string, unknown>): Record<string, unknown> {
  const r = (row || {}) as Record<string, unknown>;
  return Object.fromEntries(Object.keys(want).map((k) => [k, r[k]]));
}

const NOW = new Date("2026-11-29T15:00:00");
const today = (h: number): string => new Date(2026, 10, 29, h, 0, 0).toISOString();
const yesterday = new Date(2026, 10, 28, 9, 0, 0).toISOString();

const session: GrimmSession = { id: "s1", host: "demo-host", manager_state: "idle", manager_model: "claude-opus-5-5", status: "active" };
const worker = (name: string, extra: Partial<GrimmWorker> = {}): GrimmWorker => ({
  name, role: "builder", status: "running", provider: "claude", model: "claude-opus-5-5", host: "demo-host",
  created_at: today(9), turn_at: today(14), ...extra,
});
const run = (id: string, extra: Partial<GrimmWorkflowItem> = {}): GrimmWorkflowItem => ({
  item_key: id, run_id: id, run_status: "running", run_title: "Ship " + id, workflow_name: "Factory Task", host: "build-host",
  run_step: 2, step_count: 7, step_id: "build", step_title: "Build", run_created_at: today(10), proposal_status: "applied", ...extra,
});

describe("fleet model", () => {
  test("a worker that leads a tree shows its budget and its sub-workers' rollup; a sub-worker its parent", () => {
    const ws = [
      worker("lead", { hire_budget: 1, hire_budget_granted: 3 }),
      worker("k1", { parent: "lead" }),
      worker("k2", { parent: "lead", status: "archived", archived_at: today(13) }),
      worker("solo"),
    ];
    expect(fleetWorkerRow(ws[0]!, NOW, ws)!.stage).toBe("budget 2/3 used, 1 left · sub-workers: 1 live (1 working), 1 archived");
    expect(fleetWorkerRow(ws[1]!, NOW, ws)!.stage).toBe("under lead");
    expect(fleetWorkerRow(ws[2]!, NOW, ws)!.stage).toBe("under lead");
    expect(fleetWorkerRow(ws[3]!, NOW, ws)!.stage).toBe("");
    const rows = buildFleet({ session, runs: [], workers: ws, now: NOW }).flatMap((g) => g.rows);
    expect(rows.find((r) => r.worker === "lead")?.stage).toContain("sub-workers: 1 live");
  });

  test("a failed sub-worker counts as live in its parent's line, as ctl roster counts it", () => {
    const ws = [
      worker("lead", { hire_budget: 1, hire_budget_granted: 3 }),
      worker("k1", { parent: "lead" }),
      worker("k2", { parent: "lead", status: "failed" }),
    ];
    expect(fleetWorkerRow(ws[0]!, NOW, ws)!.stage).toBe("budget 2/3 used, 1 left · sub-workers: 2 live (1 working, 1 failed)");
  });

  test("sub-workers nest under their parent, at any depth, in the group of the tree's most urgent member", () => {
    const ws = [
      worker("lead", { hire_budget: 2, hire_budget_granted: 4, created_at: today(9) }),
      worker("k1", { parent: "lead", status: "idle", created_at: today(10) }),
      worker("g1", { parent: "k1", created_at: today(11) }),
      worker("k2", { parent: "lead", created_at: today(12) }),
      worker("peer", { status: "idle", created_at: today(13) }),
      worker("gone", { parent: "lead", status: "archived", archived_at: today(13) }),
    ];
    const flat = (gs: ReturnType<typeof buildFleet>) =>
      gs.flatMap((g) => g.rows.filter((r) => r.kind === "worker").map((r) => `${g.id}:${r.worker}@${r.depth ?? 0}`));
    expect(flat(buildFleet({ session, runs: [], workers: ws, now: NOW }))).toEqual([
      "running:lead@0", "running:k1@1", "running:g1@2", "running:k2@1", "idle:peer@0", "done:gone@0",
    ]);
    // the tree goes where its most urgent member is: one sub-worker needing you takes it to Needs you
    const needy = ws.map((w) => (w.name === "g1" ? { ...w, requires_attention: true } : w));
    expect(flat(buildFleet({ session, runs: [], workers: needy, now: NOW }))).toEqual([
      "needs:lead@0", "needs:k1@1", "needs:g1@2", "needs:k2@1", "idle:peer@0", "done:gone@0",
    ]);
    // a sub-worker keeps its own status badge
    const g1 = buildFleet({ session, runs: [], workers: needy, now: NOW }).flatMap((g) => g.rows).find((r) => r.worker === "g1");
    expect(g1?.status).toBe("Needs you");
  });

  test("runs land in the group their state says, with stage n of m, host and what they wait on", () => {
    const r = fleetRunRow(run("a", { waiting_on: "tests to pass" }), NOW)!;
    expect(r.group).toBe("running");
    expect(r.stage).toBe("3 of 7 · Build");
    expect(r.host).toBe("build-host");
    expect(r.waitsOn).toBe("tests to pass");
    expect(r.since).toBe(today(10));
    expect(pick(fleetRunRow(run("b", { run_status: "waiting", ask_kind: "signoff" }), NOW)!, { group: "needs", waitsOn: "Your sign-off" })).toEqual({ group: "needs", waitsOn: "Your sign-off" });
    // A V2 run parked for Zach's sign-off waits on him, as a waiting sign-off ask does.
    expect(pick(fleetRunRow(run("p", { run_status: "parked_signoff", ask_kind: "signoff" }), NOW)!, { group: "needs", status: "Waiting on you", waitsOn: "Your sign-off" })).toEqual({ group: "needs", status: "Waiting on you", waitsOn: "Your sign-off" });
    expect(pick(fleetRunRow(run("c", { run_status: "failed", run_error: "boom\nstack" }), NOW)!, { group: "failed", waitsOn: "boom" })).toEqual({ group: "failed", waitsOn: "boom" });
    expect(fleetRunRow(run("d", { run_status: "stalled" }), NOW)!.group).toBe("failed");
    expect(fleetRunRow(run("e", { step_id: "land", step_title: "Land and deploy" }), NOW)!.group).toBe("landing");
    expect(pick(fleetRunRow(run("f", { run_status: "queued", queue_reason: "memory on build-host" }), NOW)!, { group: "queued", waitsOn: "memory on build-host" })).toEqual({ group: "queued", waitsOn: "memory on build-host" });
    expect(fleetRunRow(run("g", { run_status: "succeeded", run_finished_at: today(12) }), NOW)!.group).toBe("done");
    expect(fleetRunRow(run("h", { run_status: "succeeded", run_finished_at: yesterday }), NOW)).toBeNull();
    expect(fleetRunRow(run("i", { link_status: "released" }), NOW)).toBeNull();
    expect(pick(fleetRunRow({ item_key: "p1", proposal_id: "p1", proposal_status: "pending", summary: "Try it" }, NOW)!, { group: "needs", key: "r:p1", stage: "" })).toEqual({ group: "needs", key: "r:p1", stage: "" });
  });

  test("workers land in needs, failed, running, idle or done today", () => {
    expect(pick(fleetWorkerRow(worker("nova", { requires_attention: true, attention_reason: "permission: Bash" }), NOW)!, { group: "needs", waitsOn: "permission: Bash" })).toEqual({ group: "needs", waitsOn: "permission: Bash" });
    expect(fleetWorkerRow(worker("vega", { status: "failed" }), NOW)!.group).toBe("failed");
    expect(pick(fleetWorkerRow(worker("lyra", { status: "idle", parent: "nova" }), NOW)!, { group: "idle", waitsOn: "A message from nova", stage: "under nova" })).toEqual({ group: "idle", waitsOn: "A message from nova", stage: "under nova" });
    expect(fleetWorkerRow(worker("ara", { status: "archived", archived_at: today(11) }), NOW)!.group).toBe("done");
    expect(fleetWorkerRow(worker("old", { status: "archived", archived_at: yesterday }), NOW)).toBeNull();
    const busy = fleetWorkerRow(worker("kai", { activity: { type: "tool_call", name: "Bash", detail: { type: "shell", command: "make test" } } }), NOW)!;
    expect(busy.group).toBe("running");
    expect(busy.waitsOn.length).toBeGreaterThan(0);
  });

  test("buildFleet orders groups and puts the manager first", () => {
    const groups = buildFleet({ session, workers: [worker("nova"), worker("lyra", { status: "idle" })], runs: [run("a"), run("b", { run_status: "waiting" })], now: NOW });
    expect(groups.map((g) => g.id)).toEqual(["needs", "running", "idle"]);
    expect(groups.find((g) => g.id === "idle")!.rows.map((r) => r.key)).toEqual([FLEET_MANAGER_KEY, "w:lyra"]);
    expect(groups.find((g) => g.id === "running")!.rows.map((r) => r.key)).toEqual(["r:a", "w:nova"]);
  });

  test("timelines file update lines by subject and refile a reused update row", () => {
    const tl = new FleetTimeline();
    const item = { item_id: "m7", kind: "update", at: today(14), body: "[Grimm update] a", data: { summaries: ["nova done"] } };
    const touched = tl.fileUpdate(item, [
      { item_id: "m7", wakeup_id: 1, worker: "nova", summary: "nova finished" },
      { item_id: "m7", wakeup_id: 2, run_id: "a", summary: "run a at step 3" },
    ]);
    expect([...touched].sort()).toEqual(["r:a", "w:nova"]);
    expect(tl.get("w:nova").map((e) => e.text)).toEqual(["nova finished"]);
    const again = tl.fileUpdate({ ...item, body: "[Grimm update] b" }, [{ item_id: "m7", wakeup_id: 3, worker: "nova", summary: "nova finished again" }]);
    expect([...again].sort()).toEqual(["r:a", "w:nova"]);
    expect(tl.get("r:a")).toEqual([]);
    expect(tl.get("w:nova").map((e) => e.text)).toEqual(["nova finished again"]);
    tl.fileUpdate({ item_id: "m9", kind: "update", at: today(14), body: "x", data: { summaries: ["Grimm was updated"] } }, []);
    expect(tl.get(FLEET_MANAGER_KEY).map((e) => e.text)).toEqual(["Grimm was updated"]);
    tl.fileNotice({ item_id: "m10", kind: "notice", at: today(14), body: "Tracking run a", data: { runId: "a" } });
    expect(tl.get("r:a").map((e) => e.text)).toEqual(["Tracking run a"]);
  });

  test("quota strip shows the top plans", () => {
    const q = fleetQuota([
      { provider: "claude", model: "claude-opus-5-5", eligible: true, remaining_pct: 70 },
      { provider: "codex", model: "gpt-5", eligible: true, remaining_pct: 40 },
      { provider: "antigravity", model: "x", eligible: false },
    ]);
    expect(q.top.map((p) => [p.pct, p.next])).toEqual([[70, true], [40, false]]);
    expect(q.more).toBe(1);
  });
});

describe("FleetView", () => {
  let dom: DomEnv;
  beforeEach(() => { dom = installDom({ html: `<body><div id="list"></div><div id="quota"></div><span id="count"></span></body>` }); });
  afterEach(async () => { await dom.cleanup(); });

  const view = (): FleetView => new FleetView({
    list: document.getElementById("list") as unknown as HTMLElement,
    quota: document.getElementById("quota") as unknown as HTMLElement,
    count: document.getElementById("count") as unknown as HTMLElement,
  });
  const rowNodes = (): Map<string, Element> => new Map([...document.querySelectorAll(".g-fl-row")].map((n) => [(n as HTMLElement).dataset.key || "", n as unknown as Element]));

  test("an update line changes only its worker's row", () => {
    const v = view();
    const tl = new FleetTimeline();
    const workers = [worker("nova"), worker("lyra"), worker("vega")];
    const input = { session, workers, runs: [run("a")], quota: [], events: tl, now: NOW };
    v.render(input);
    const before = rowNodes();
    const html = new Map([...before].map(([k, n]) => [k, n.innerHTML]));
    tl.fileUpdate({ item_id: "m1", kind: "update", at: today(14), body: "u", data: {} }, [{ item_id: "m1", wakeup_id: 1, worker: "lyra", summary: "lyra posted a result" }]);
    v.render(input);
    const after = rowNodes();
    expect(v.rows.stats).toEqual({ created: 0, updated: 1, moved: 0, removed: 0 });
    for (const [k, n] of after) {
      expect(n === before.get(k)).toBe(true);
      if (k === "w:lyra") expect(n.innerHTML).toContain("lyra posted a result");
      else expect(n.innerHTML).toBe(html.get(k)!);
    }
  });

  test("100 workers render once, then a change to one touches one node", () => {
    const v = view();
    const tl = new FleetTimeline();
    const workers = Array.from({ length: 100 }, (_, i) => worker("w" + i, { turn_at: new Date(NOW.getTime() - i * 1000).toISOString() }));
    v.render({ session, workers, runs: [], quota: [], events: tl, now: NOW });
    expect(v.rows.stats.created).toBe(101);
    const before = rowNodes();
    const next = workers.map((w) => ({ ...w }));
    next[37] = { ...next[37]!, status: "idle", finished_at: NOW.toISOString() };
    v.render({ session, workers: next, runs: [], quota: [], events: tl, now: NOW });
    expect(v.rows.stats.created).toBe(0);
    expect(v.rows.stats.updated).toBe(1);
    const after = rowNodes();
    expect(after.size).toBe(101);
    expect([...after].filter(([k, n]) => n !== before.get(k)).length).toBe(0);
    expect((after.get("w:w37") as HTMLElement).dataset.group).toBe("idle");
    expect(document.getElementById("count")!.textContent).toBe("99");
  });

  test("an open timeline stays open when its row updates", () => {
    const v = view();
    const tl = new FleetTimeline();
    tl.fileUpdate({ item_id: "m1", kind: "update", at: today(13), body: "u", data: {} }, [{ item_id: "m1", wakeup_id: 1, worker: "nova", summary: "first" }]);
    const input = { session, workers: [worker("nova")], runs: [], quota: [], events: tl, now: NOW };
    v.render(input);
    const det = document.querySelector(".g-fl-row[data-key='w:nova'] details") as unknown as HTMLDetailsElement;
    det.open = true;
    v.open.add("w:nova");
    tl.fileUpdate({ item_id: "m2", kind: "update", at: today(14), body: "u", data: {} }, [{ item_id: "m2", wakeup_id: 2, worker: "nova", summary: "second" }]);
    v.render(input);
    const det2 = document.querySelector(".g-fl-row[data-key='w:nova'] details") as unknown as HTMLDetailsElement;
    expect(det2.open).toBe(true);
    expect(det2.textContent).toContain("second");
  });
});

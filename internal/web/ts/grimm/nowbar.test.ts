import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "../testutil/dom.ts";
import { bindNow, connectionText, etaIn, itemParts, nowSetNeeds, nowSetStreamDown, nowSummary, nowUpdate, render, resetNow, shortElapsed } from "./nowbar.ts";
import type { GrimmNowRunningItem, GrimmSessionConnection } from "../api/types.gen.ts";

const NOW = new Date("2026-11-29T15:00:00Z").getTime();
const ago = (min: number): string => new Date(NOW - min * 60000).toISOString();
const ahead = (min: number): string => new Date(NOW + min * 60000).toISOString();

const worker = (name: string, extra: Partial<GrimmNowRunningItem> = {}): GrimmNowRunningItem => ({
  kind: "worker", item_key: name, title: name, role: "builder", status: "running", host: "demo-host", run_id: "",
  since: ago(4), step: null, step_count: null, step_title: "", step_since: null, eta: null, eta_estimated: false,
  wait_kind: "", wait_reason: "", ...extra,
});
const run = (id: string, extra: Partial<GrimmNowRunningItem> = {}): GrimmNowRunningItem => ({
  kind: "run", item_key: id, title: "Export page", role: "", status: "running", host: "demo-host", run_id: id,
  since: ago(12), step: 2, step_count: 4, step_title: "Do the work", step_since: ago(3), eta: ahead(20), eta_estimated: true,
  wait_kind: "", wait_reason: "", ...extra,
});
const conn = (state: string, queued = 0): GrimmSessionConnection => ({
  state, host: "demo-host", host_availability: "available", paseo_error: "", queued_messages: queued,
});

describe("now bar text", () => {
  test("elapsed and ETA read short", () => {
    expect(shortElapsed(ago(0.5), NOW)).toBe("30s");
    expect(shortElapsed(ago(12), NOW)).toBe("12m");
    expect(shortElapsed(ago(65), NOW)).toBe("1h 5m");
    expect(etaIn(ahead(20), NOW)).toBe("~20m");
    expect(etaIn(ahead(120), NOW)).toBe("~2h");
    expect(etaIn(ago(1), NOW)).toBe("");
    expect(etaIn(null, NOW)).toBe("");
  });

  test("a run shows its step, elapsed time and ETA; a queued or dependent run says why it waits", () => {
    expect(itemParts(run("r1"), NOW)).toEqual({ title: "Export page", meta: ["2/4 Do the work", "12m", "ETA ~20m (est.)"], wait: "" });
    const q = itemParts(run("r2", { status: "queued", eta: null, wait_kind: "queued", wait_reason: "2 runs queued on demo-host ahead of it" }), NOW);
    expect(q.wait).toBe("queued: 2 runs queued on demo-host ahead of it");
    expect(itemParts(run("r5", { wait_kind: "queued", step: 1, step_since: null, eta: null }), NOW).meta).toEqual(["12m"]);
    const d = itemParts(run("r3", { status: "waiting_dependency", wait_kind: "waiting_dependency", wait_reason: "waiting on Build (running)" }), NOW);
    expect(d.wait).toBe("waiting on Build (running)");
    expect(itemParts(run("r6", { wait_kind: "waiting_dependency", wait_reason: "" }), NOW).wait).toBe("waiting on a dependency");
    expect(itemParts(run("r4", { wait_kind: "waiting", wait_reason: "waiting on Zach" }), NOW).wait).toBe("waiting on you");
  });

  test("a worker shows its role and how long it has worked", () => {
    expect(itemParts(worker("athena"), NOW)).toEqual({ title: "athena", meta: ["builder", "4m"], wait: "" });
    expect(itemParts(worker("hermes", { status: "starting", role: "worker" }), NOW).meta).toEqual(["starting"]);
  });

  test("the summary counts workers and runs and names the next ETA", () => {
    expect(nowSummary([worker("a"), worker("b"), run("r1"), run("r2", { wait_kind: "queued", eta: null })], NOW))
      .toBe("2 workers · 2 runs (1 waiting) · next ETA ~20m");
    expect(nowSummary([worker("a")], NOW)).toBe("1 worker");
    expect(nowSummary([], NOW)).toBe("");
  });

  test("the banner says what is down and that the message is queued", () => {
    expect(connectionText(conn("ok"), false)).toBe("");
    expect(connectionText(conn("host_offline", 1), false)).toBe("Reconnecting to demo-host — your message is queued, no need to send again.");
    expect(connectionText(conn("paseo_down", 2), false)).toBe("Reconnecting to Paseo on demo-host — your messages are queued, no need to send again.");
    expect(connectionText(conn("paseo_down"), false)).toBe("Reconnecting to Paseo on demo-host — anything you send now is queued until it is back.");
    expect(connectionText(conn("restarting", 1), false)).toBe("Grimm failed to start and is starting again — your message is queued, no need to send again.");
    expect(connectionText(conn("retrying", 1), false)).toBe("A message did not reach Grimm, resending it — your message is queued, no need to send again.");
    expect(connectionText(conn("reconnecting"), false)).toContain("Reconnecting to Grimm");
    expect(connectionText(conn("ok"), true)).toContain("Reconnecting to Intelligence");
  });
});

describe("now bar on the page", () => {
  let dom: DomEnv;
  const opened: string[] = [];
  let needsOpened = 0;
  beforeEach(() => {
    dom = installDom({
      html: `<body><main id="g-center"><p id="g-reconnect" hidden></p><section id="g-now" hidden><div>
        <button id="g-now-toggle" aria-expanded="true"></button><span id="g-now-summary"></span>
        <button id="g-now-needs" hidden>Needs you <b id="g-now-needs-n">0</b></button></div>
        <ul id="g-now-list"></ul></section></main></body>`,
    });
    resetNow();
    localStorage.clear();
    opened.length = 0;
    needsOpened = 0;
    bindNow({ openWorker: (n) => opened.push(n), openNeeds: () => { needsOpened++; } });
  });
  afterEach(async () => { await dom.cleanup(); });

  const $ = (id: string): HTMLElement => document.getElementById(id) as unknown as HTMLElement;

  test("hides when nothing runs and nothing needs the human, and shows what runs", () => {
    nowUpdate({ items: [], connection: conn("ok") });
    expect($("g-now").hidden).toBe(true);
    expect($("g-reconnect").hidden).toBe(true);
    nowUpdate({ items: [worker("athena"), run("r1")], connection: conn("ok") });
    expect($("g-now").hidden).toBe(false);
    expect($("g-now-summary").textContent).toContain("1 worker · 1 run");
    const items = $("g-now-list").querySelectorAll("li");
    expect(items.length).toBe(2);
    expect(items[0]!.textContent).toContain("athena");
    expect(items[1]!.textContent).toContain("2/4 Do the work");
  });

  test("the Needs you count shows on its own and opens the tray", () => {
    nowUpdate({ items: [], connection: conn("ok") });
    document.dispatchEvent(new CustomEvent("grimm-needs", { detail: 3 }));
    expect($("g-now").hidden).toBe(false);
    expect($("g-now-needs").hidden).toBe(false);
    expect($("g-now-needs-n").textContent).toBe("3");
    $("g-now-needs").click();
    expect(needsOpened).toBe(1);
    nowSetNeeds(0);
    expect($("g-now").hidden).toBe(true);
  });

  test("a worker opens its focus; the toggle folds the list and remembers it", () => {
    nowUpdate({ items: [worker("athena")], connection: conn("ok") });
    ($("g-now-list").querySelector("button") as unknown as HTMLElement).click();
    expect(opened).toEqual(["athena"]);
    $("g-now-toggle").click();
    expect($("g-now-list").hidden).toBe(true);
    expect($("g-now-toggle").getAttribute("aria-expanded")).toBe("false");
    expect(localStorage.getItem("grimm-now-collapsed")).toBe("1");
    render();
    expect($("g-now-list").hidden).toBe(true);
  });

  test("the banner shows while a message cannot reach Grimm", () => {
    nowUpdate({ items: [], connection: conn("host_offline", 1) });
    expect($("g-reconnect").hidden).toBe(false);
    expect($("g-reconnect").textContent).toContain("your message is queued");
    nowUpdate({ items: [], connection: conn("ok") });
    expect($("g-reconnect").hidden).toBe(true);
    nowSetStreamDown(true);
    expect($("g-reconnect").hidden).toBe(false);
    nowSetStreamDown(false);
    expect($("g-reconnect").hidden).toBe(true);
  });
});

// Page tests: the whole Grimm page (grimm.ts and grimm_runs.ts, bundled as the server serves them)
// against a session page's markup, fed by a fake stream. They cover the phone's three tabs, the
// Fleet tab's keyed rendering, the chat filter and the desktop layout.

import { afterEach, beforeAll, beforeEach, describe, expect, test } from "bun:test";
import { fileURLToPath } from "node:url";
import { installDom, tick, type DomEnv } from "../testutil/dom.ts";

const SESSION = "00000000-0000-4000-8000-0000000000aa";
const bundles = new Map<string, string>();

async function bundle(name: string): Promise<string> {
  const path = fileURLToPath(new URL(`../${name}`, import.meta.url));
  const r = await Bun.build({ entrypoints: [path], target: "browser", format: "iife", minify: false });
  if (!r.success || !r.outputs[0]) throw new Error(`build ${name}: ${r.logs.join("\n")}`);
  return r.outputs[0].text();
}

beforeAll(async () => {
  bundles.set("grimm_runs", await bundle("grimm_runs.ts"));
  bundles.set("grimm", await bundle("grimm.ts"));
});

const PAGE = `<body class="grimm-body">
<header class="g-bar topbar"><div id="g-picker-wrap"><span id="g-picker-label"></span><button id="g-picker-btn"></button><span id="g-picker-dot"></span>
  <div id="g-picker-pop" hidden><ul class="g-picker-list"><li><a href="/grimm/${SESSION}" class="is-current"><span class="g-picker-name">app <span class="g-sandbox-tag">Sandbox</span></span></a></li></ul>
    <button type="button" id="g-picker-rename">Rename this session…</button></div>
  <form id="g-rename-pop" hidden><input type="text" id="g-rename-input" maxlength="200"><button type="submit" id="g-rename-save">Save</button>
    <button type="button" id="g-rename-cancel">Cancel</button><p id="g-rename-error"></p></form></div>
  <span id="g-chip"><span id="g-repo"></span><code id="g-branch"></code></span>
  <button id="g-cap"><b id="g-cap-live"></b>/<b id="g-cap-max"></b></button>
  <span id="g-pill"><span id="g-pill-label"></span><span id="g-model"></span></span>
  <button id="g-bar-toggle"></button><div id="g-more-pop" hidden><button type="button" id="g-more-rename">Rename session…</button></div></header>
<div id="grimm" class="grimm" data-session="${SESSION}" data-status="active" data-tab="chat" data-cap-limit="100">
  <nav class="g-tabs" id="g-tabs">
    <button type="button" data-tab="needs">Needs you <span id="g-needs-count" hidden></span></button>
    <button type="button" data-tab="fleet">Fleet <span id="g-fleet-count" hidden></span></button>
    <button type="button" data-tab="chat" class="active">Chat</button>
  </nav>
  <aside class="g-col g-left" id="g-left"><div id="g-quota"></div><p id="g-quota-meta"></p><ol id="g-directives"></ol></aside>
  <main class="g-col g-center" id="g-center">
    <div class="g-thread" id="g-thread"><div id="g-empty"></div><button id="g-older" hidden></button><div id="g-items"></div><div id="g-typing" hidden><span id="g-typing-label"></span></div></div>
    <section class="gw-tray" id="g-needs-tray" hidden></section>
    <p class="g-needs-empty" id="g-needs-empty"></p>
    <form class="g-composer" id="g-composer"><div class="g-box"><ul id="g-attach-drafts" hidden></ul><textarea id="g-input"></textarea>
      <div id="g-actions"><input id="g-attach-picker" type="file" hidden><button type="button" id="g-attach-btn"></button><button type="button" id="g-stop" hidden></button><button type="submit" id="g-send"></button></div></div>
      <p id="g-attach-status"></p></form>
  </main>
  <section class="g-col g-fleet" id="g-fleet">
    <div id="g-fleet-hosts" hidden></div><div id="g-fleet-quota"></div><div id="g-fleet-list"></div><p id="g-fleet-empty"></p>
  </section>
  <aside class="g-col g-right" id="g-right">
    <div id="g-roster"><p>No workers yet.</p></div><details id="g-archived" hidden><summary><span id="g-archived-count"></span></summary><div id="g-roster-archived"></div></details>
    <span id="g-team-summary"></span>
    <section id="g-workflows-panel" hidden><span id="g-workflows-summary"></span><span id="g-wf-count" hidden></span><div id="g-workflows-active"></div>
      <details id="g-workflows-finished" hidden><summary><span id="g-workflows-finished-count"></span></summary><div id="g-workflows-finished-list"></div></details></section>
    <ul id="g-bus"></ul><button id="g-bus-sys-toggle" hidden></button>
    <section id="g-focus" hidden><div id="g-focus-name"></div><div id="g-focus-sub"></div><span id="g-focus-status"></span><div id="g-focus-tabs"><button data-ftab="updates"></button><button data-ftab="log"></button></div><div id="g-focus-body"></div><form id="g-focus-form"><input id="g-focus-input"></form></section>
  </aside>
</div></body>`;

interface Listener { (e: { data: string; lastEventId: string }): void }

class FakeEventSource {
  static all: FakeEventSource[] = [];
  url: string;
  readyState = 1;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  private listeners = new Map<string, Listener[]>();
  constructor(url: string) { this.url = url; FakeEventSource.all.push(this); }
  addEventListener(type: string, fn: Listener): void {
    const list = this.listeners.get(type) || [];
    list.push(fn);
    this.listeners.set(type, list);
  }
  close(): void { this.readyState = 2; }
  emit(type: string, data: unknown): void {
    for (const fn of this.listeners.get(type) || []) fn({ data: JSON.stringify(data), lastEventId: "" });
  }
}

interface MQ { matches: boolean; media: string; fns: (() => void)[]; addEventListener: (t: string, fn: () => void) => void; removeEventListener: () => void }

let dom: DomEnv;
let phone = true;
const queries: MQ[] = [];
let puts: { url: string; body: unknown }[] = [];
let putStatus = 204;
let subjects: Record<string, { item_id: string; wakeup_id: number; worker?: string; run_id?: string; summary: string }[]> = {};
const g = globalThis as Record<string, unknown>;
const saved = new Map<string, unknown>();

function setPhone(on: boolean): void {
  phone = on;
  for (const q of queries) {
    const was = q.matches;
    q.matches = q.media.includes("max-width") ? on : false;
    if (was !== q.matches) q.fns.forEach((fn) => fn());
  }
}

function stream(): FakeEventSource {
  const es = FakeEventSource.all.find((e) => e.url.includes("/stream") && !e.url.includes("/workers/"));
  if (!es) throw new Error("no session stream");
  return es;
}

const $ = <T extends Element = HTMLElement>(sel: string): T => {
  const n = document.querySelector(sel);
  if (!n) throw new Error("missing " + sel);
  return n as unknown as T;
};

beforeEach(() => {
  dom = installDom({ html: PAGE, url: `https://intelligence.test/grimm/${SESSION}` });
  FakeEventSource.all = [];
  queries.length = 0;
  subjects = {};
  phone = true;
  for (const k of ["EventSource", "matchMedia", "CSS", "setInterval", "queueMicrotask"]) saved.set(k, g[k]);
  g.EventSource = FakeEventSource;
  (dom.window as unknown as Record<string, unknown>).EventSource = FakeEventSource;
  const mm = (media: string): MQ => {
    const q: MQ = { matches: media.includes("max-width") ? phone : false, media, fns: [],
      addEventListener: (_t, fn) => { q.fns.push(fn); }, removeEventListener: () => {} };
    queries.push(q);
    return q;
  };
  g.matchMedia = mm;
  (dom.window as unknown as Record<string, unknown>).matchMedia = mm;
  g.CSS = { escape: (s: string) => String(s).replace(/["\\]/g, "\\$&") };
  g.setInterval = () => 0; // no 1 s ticker between tests
  puts = [];
  putStatus = 204;
  g.fetch = async (url: string, opts: { method?: string; body?: string }) => {
    if (opts && opts.method === "PUT") {
      puts.push({ url, body: JSON.parse(opts.body || "{}") });
      if (putStatus >= 400) return { ok: false, status: putStatus, headers: new Headers({ "content-type": "application/json" }), json: async () => ({ error: "the server is down" }), text: async () => JSON.stringify({ error: "the server is down" }) };
      return { ok: true, status: 204, headers: new Headers(), json: async () => ({}), text: async () => "" };
    }
    const q = opts && opts.body ? (JSON.parse(opts.body) as { query?: string }).query || "" : "";
    const rows: unknown[][] = [];
    if (q.includes("grimm_update_subjects")) {
      for (const [id, list] of Object.entries(subjects)) if (q.includes(`'${id}'`)) for (const s of list) rows.push([s]);
    }
    return { ok: true, status: 200, json: async () => ({ rows }) };
  };
  Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
  new Function(bundles.get("grimm_runs")!)();
  new Function(bundles.get("grimm")!)();
});

afterEach(async () => {
  // Let the page's short timers (the phone viewport sync after focus or blur) run before the
  // window they use goes away.
  await tick(200);
  for (const [k, v] of saved) { if (v === undefined) delete g[k]; else g[k] = v; }
  await dom.cleanup();
});

const session = { id: SESSION, status: "active", host: "demo-host", repo: "/w/app", manager_state: "idle", live_workers: 3, max_workers: 20 };
const worker = (name: string, status = "running"): Record<string, unknown> => ({
  name, role: "builder", status, provider: "claude", model: "claude-opus-5-5", login: "z@example.com", host: "demo-host",
  created_at: new Date(Date.now() - 600000).toISOString(), turn_at: new Date(Date.now() - 60000).toISOString(),
});
const at = (s: number): string => new Date(Date.UTC(2026, 10, 29, 12, 0, s)).toISOString();

async function boot(workers: Record<string, unknown>[], items: Record<string, unknown>[]): Promise<void> {
  const es = stream();
  es.emit("state", { session, workers, directives: [], quota: [{ provider: "claude", model: "claude-opus-5-5", eligible: true, remaining_pct: 64 }] });
  es.emit("thread", { items, reset: true, more: false });
  await tick(5);
}

const chatIds = (): string[] => [...document.querySelectorAll("#g-items [data-id]")].map((n) => (n as HTMLElement).dataset.id || "");
const fleetRows = (): Map<string, Element> => new Map([...document.querySelectorAll("#g-fleet-list .g-fl-row")].map((n) => [(n as HTMLElement).dataset.key || "", n as unknown as Element]));

describe("Grimm page on a phone", () => {
  test("an update event changes one Fleet row and adds nothing to Chat", async () => {
    subjects = {
      m2: [{ item_id: "m2", wakeup_id: 1, worker: "nova", summary: "nova finished its turn" }],
      m4: [{ item_id: "m4", wakeup_id: 2, worker: "lyra", summary: "lyra posted a result" }],
    };
    await boot([worker("nova"), worker("lyra"), worker("vega")], [
      { item_id: "m1", kind: "human", at: at(1), body: "Ship it", delivered_at: at(1) },
      { item_id: "t1.0", kind: "assistant_message", at: at(2), body: "On it." },
      { item_id: "m2", kind: "update", at: at(3), body: "[Grimm update] nova finished", data: { summaries: ["nova finished"] } },
      { item_id: "m3", kind: "notice", at: at(4), body: "Hired nova." },
    ]);
    expect(chatIds()).toEqual(["m1", "t1.0"]);
    expect(fleetRows().get("w:nova")!.textContent).toContain("nova finished its turn");
    expect(fleetRows().get("grimm")!.textContent).toContain("Hired nova.");

    const chatBefore = [...$("#g-items").childNodes];
    const before = fleetRows();
    const html = new Map([...before].map(([k, n]) => [k, n.innerHTML]));
    stream().emit("thread", { items: [{ item_id: "m4", kind: "update", at: at(5), body: "[Grimm update] lyra", data: { summaries: ["lyra"] } }] });
    await tick(5);

    const chatAfter = [...$("#g-items").childNodes];
    expect(chatAfter.length === chatBefore.length && chatAfter.every((n, i) => n === chatBefore[i])).toBe(true);
    expect(chatIds()).toEqual(["m1", "t1.0"]);
    expect($("#g-thread").querySelector(".g-update")).toBeNull();
    const after = fleetRows();
    expect(after.size).toBe(before.size);
    const changed = [...after].filter(([k, n]) => n.innerHTML !== html.get(k)).map(([k]) => k);
    expect(changed).toEqual(["w:lyra"]);
    expect([...after].filter(([k, n]) => n !== before.get(k)).map(([k]) => k)).toEqual([]);
    expect(after.get("w:lyra")!.textContent).toContain("lyra posted a result");
  });

  test("100 workers render without a full rebuild of the roster or the Fleet", async () => {
    const workers = Array.from({ length: 100 }, (_, i) => worker("w" + String(i).padStart(3, "0")));
    await boot(workers, []);
    const roster = $("#g-roster");
    const cards = new Map([...roster.querySelectorAll(".g-card")].map((n) => [(n as HTMLElement).dataset.worker || "", n]));
    expect(cards.size).toBe(100);
    const cardHTML = new Map([...cards].map(([k, n]) => [k, n.innerHTML]));
    const rows = fleetRows();
    expect(rows.size).toBe(101); // the manager and 100 workers

    const rosterMutations: MutationRecord[] = [];
    const listMutations: MutationRecord[] = [];
    const mo = new MutationObserver((recs) => { for (const r of recs) (r.target === roster ? rosterMutations : listMutations).push(r); });
    mo.observe(roster, { childList: true });
    for (const box of document.querySelectorAll("#g-fleet-list .g-fl-rows")) mo.observe(box as unknown as Node, { childList: true });

    const next = workers.map((w) => ({ ...w }));
    next[42] = { ...next[42]!, activity: { type: "reasoning" }, task: "Write the migration" };
    stream().emit("state", { session, workers: next, directives: [], quota: [] });
    await tick(5);
    mo.disconnect();

    const cardsAfter = [...roster.querySelectorAll(".g-card")];
    expect(cardsAfter.length).toBe(100);
    expect(cardsAfter.filter((n) => n !== cards.get((n as HTMLElement).dataset.worker || "")).length).toBe(0);
    const changed = cardsAfter.filter((n) => n.innerHTML !== cardHTML.get((n as HTMLElement).dataset.worker || "")).map((n) => (n as HTMLElement).dataset.worker);
    expect(changed).toEqual(["w042"]);
    expect(rosterMutations.length).toBe(0);
    expect(listMutations.length).toBe(0);
    const rowsAfter = fleetRows();
    expect([...rowsAfter].filter(([k, n]) => n !== rows.get(k)).map(([k]) => k)).toEqual([]);
  });

  test("tabs keep each tab's scroll position", async () => {
    await boot([worker("nova")], [{ item_id: "m1", kind: "human", at: at(1), body: "hi", delivered_at: at(1) }]);
    const thread = $("#g-thread");
    Object.defineProperty(thread, "scrollHeight", { configurable: true, value: 2000 });
    Object.defineProperty(thread, "clientHeight", { configurable: true, value: 500 });
    const click = (tab: string): void => { ($(`#g-tabs button[data-tab="${tab}"]`) as HTMLButtonElement).click(); };
    const grimm = $("#grimm");

    // Chat scrolled up from the bottom stays where it was.
    thread.scrollTop = 1500; thread.dispatchEvent(new Event("scroll"));
    thread.scrollTop = 600; thread.dispatchEvent(new Event("scroll"));
    click("fleet");
    expect(grimm.dataset.tab).toBe("fleet");
    const fleet = $("#g-fleet");
    fleet.scrollTop = 300;
    click("needs");
    expect(grimm.dataset.tab).toBe("needs");
    const tray = $("#g-needs-tray");
    tray.scrollTop = 120;
    // A browser can reset an element's scroll while display: none hides it.
    thread.scrollTop = 0; fleet.scrollTop = 0;
    click("chat");
    expect(thread.scrollTop).toBe(600);
    tray.scrollTop = 0;
    click("fleet");
    expect(fleet.scrollTop).toBe(300);
    click("needs");
    expect(tray.scrollTop).toBe(120);

    // Chat pinned to its newest message stays pinned.
    click("chat");
    thread.scrollTop = 1500; thread.dispatchEvent(new Event("scroll"));
    click("fleet");
    thread.scrollTop = 0;
    click("chat");
    expect(thread.scrollTop).toBe(2000);
    expect([...document.querySelectorAll("#g-tabs button.active")].map((b) => (b as HTMLElement).dataset.tab)).toEqual(["chat"]);
  });

  test("a worker opened from Fleet shows over it", async () => {
    await boot([worker("nova")], []);
    ($("#g-tabs button[data-tab=fleet]") as HTMLButtonElement).click();
    ($(".g-fl-open[data-worker=nova]") as HTMLButtonElement).click();
    expect($("#grimm").dataset.tab).toBe("fleet");
    expect($("#grimm").dataset.focus).toBe("nova");
    expect($("#g-focus").hidden).toBe(false);
  });

  test("the Needs you tab shows the tray expanded with its count", async () => {
    await boot([], []);
    stream().emit("workflow_runs", { items: [{ item_key: "p1", proposal_id: "p1", proposal_status: "pending", summary: "Ship the fleet", workflow_name: "Factory Task", source: "session" }] });
    await tick(5);
    expect($("#g-needs-count").textContent).toBe("1");
    expect($("#g-needs-count").hidden).toBe(false);
    expect($("#g-needs-tray").classList.contains("is-collapsed")).toBe(true); // a phone's chat keeps it folded
    ($("#g-tabs button[data-tab=needs]") as HTMLButtonElement).click();
    expect($("#g-needs-tray").classList.contains("is-collapsed")).toBe(false);
    expect($("#g-needs-tray").textContent).toContain("Ship the fleet");
    expect(fleetRows().get("r:p1")!.closest(".g-fl-group")!.className).toContain("g-fl-g-needs");
  });
});

describe("Grimm page on a desktop", () => {
  test("keeps update rows in the chat, the Team roster and the expanded tray", async () => {
    setPhone(false);
    subjects = { m2: [{ item_id: "m2", wakeup_id: 1, worker: "nova", summary: "nova finished its turn" }] };
    await boot([worker("nova"), worker("lyra", "idle")], [
      { item_id: "m1", kind: "human", at: at(1), body: "Ship it", delivered_at: at(1) },
      { item_id: "m2", kind: "update", at: at(3), body: "[Grimm update] nova finished", data: { summaries: ["nova finished"] } },
      { item_id: "m3", kind: "notice", at: at(4), body: "Hired nova." },
    ]);
    expect(chatIds()).toEqual(["m1", "m2", "m3"]);
    expect($("#g-items").querySelector(".g-update")).not.toBeNull();
    expect([...$("#g-roster").querySelectorAll(".g-card")].map((n) => (n as HTMLElement).dataset.worker)).toEqual(["nova", "lyra"]);
    stream().emit("workflow_runs", { items: [{ item_key: "p1", proposal_id: "p1", proposal_status: "pending", summary: "Ship it", workflow_name: "Factory Task", source: "session" }] });
    await tick(5);
    expect($("#g-workflows-panel").hidden).toBe(false);
    expect($("#g-needs-tray").hidden).toBe(false);
    expect($("#g-needs-tray").classList.contains("is-collapsed")).toBe(false);

    // Narrowing to a phone moves update rows and notices out of the chat; widening brings them back.
    setPhone(true);
    expect(chatIds()).toEqual(["m1"]);
    setPhone(false);
    expect(chatIds()).toEqual(["m1", "m2", "m3"]);
  });

  test("a worker's card opens its focus panel as before", async () => {
    setPhone(false);
    await boot([worker("nova")], []);
    ($("#g-roster .g-card[data-worker=nova]") as HTMLElement).click();
    expect($("#g-focus").hidden).toBe(false);
    expect($("#grimm").dataset.tab).toBe("chat");
  });
});

describe("Renaming a started session", () => {
  const key = (k: string): void => { $("#g-rename-input").dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true })); };
  const submit = (): void => { $("#g-rename-pop").dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })); };

  test("the ⋯ menu opens it with the current name; Enter saves and the header, picker and tab title follow", async () => {
    setPhone(false);
    await boot([], []);
    expect($("#g-picker-label").textContent).toBe("/w/app");
    stream().emit("state", { session: { ...session, title: "app" }, workers: [], directives: [], quota: [] });
    await tick(5);
    expect(document.title).toBe("Grimm · app");

    ($("#g-more-rename") as HTMLButtonElement).click();
    expect($("#g-rename-pop").hidden).toBe(false);
    const inp = $<HTMLInputElement>("#g-rename-input");
    expect(inp.value).toBe("app");
    inp.value = "  Launch plan  ";
    submit();
    await tick(5);
    expect(puts).toEqual([{ url: `/api/grimm/sessions/${SESSION}`, body: { title: "Launch plan" } }]);
    expect($("#g-rename-pop").hidden).toBe(true);
    expect($("#g-picker-label").textContent).toBe("Launch plan");
    expect($("#g-repo").textContent).toBe("Launch plan");
    expect(document.title).toBe("Grimm · Launch plan");
    expect($(".g-picker-list a.is-current .g-picker-name").textContent).toBe("Launch plan Sandbox");

    // A later stream state keeps the new name (the server pushes it after the PUT).
    stream().emit("state", { session: { ...session, title: "Launch plan" }, workers: [], directives: [], quota: [] });
    await tick(5);
    expect($("#g-picker-label").textContent).toBe("Launch plan");
  });

  test("a blank name is refused in place; Escape cancels without saving", async () => {
    await boot([], []);
    ($("#g-picker-rename") as HTMLButtonElement).click();
    const inp = $<HTMLInputElement>("#g-rename-input");
    inp.value = "   ";
    submit();
    await tick(5);
    expect(puts).toEqual([]);
    expect($("#g-rename-error").textContent).toBe("Enter a name.");
    expect($("#g-rename-pop").hidden).toBe(false);
    inp.value = "Something else";
    key("Escape");
    expect($("#g-rename-pop").hidden).toBe(true);
    expect(puts).toEqual([]);
    expect($("#g-picker-label").textContent).toBe("/w/app");
  });

  test("an API failure keeps the popover open with the error and the old name", async () => {
    await boot([], []);
    putStatus = 500;
    ($("#g-more-rename") as HTMLButtonElement).click();
    $<HTMLInputElement>("#g-rename-input").value = "New name";
    submit();
    await tick(5);
    expect(puts.length).toBe(1);
    expect($("#g-rename-pop").hidden).toBe(false);
    expect($("#g-rename-error").textContent).toContain("Could not rename");
    expect($("#g-picker-label").textContent).toBe("/w/app");
  });

  test("an ended session offers no rename", async () => {
    const es = stream();
    es.emit("state", { session: { ...session, status: "archived" }, workers: [], directives: [], quota: [] });
    es.emit("thread", { items: [], reset: true, more: false });
    await tick(5);
    expect($("#g-more-rename").hidden).toBe(true);
    expect($("#g-picker-rename").hidden).toBe(true);
  });
});

describe("The header's manager badge", () => {
  test("names a Codex manager's speed beside its model", async () => {
    setPhone(false);
    await boot([], []);
    stream().emit("state", { session: { ...session, manager_provider: "codex", manager_model: "gpt-6.2-sol", manager_thinking: "xhigh", manager_service_tier: "ultrafast" }, workers: [], directives: [], quota: [] });
    await tick(5);
    expect($("#g-model").textContent).toBe(" · gpt-6.2-sol xhigh · ultrafast");

    stream().emit("state", { session: { ...session, manager_provider: "codex", manager_model: "gpt-6.2-sol", manager_service_tier: "" }, workers: [], directives: [], quota: [] });
    await tick(5);
    expect($("#g-model").textContent).toBe(" · gpt-6.2-sol");
  });
});

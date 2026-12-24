import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "../testutil/dom.ts";
import { isOutlinerCardURL, mountMCPAppCard, mountOutlinerCard, type OutlinerCardState, type OutlinerFrame } from "./mcp_host.ts";

// The Outliner's proposal card in a chat: a frame of the one configured origin, which is heard and
// never spoken to.

const HOST = "https://intelligence.example.com";
const OUTLINER = "https://outliner.example.com:8443";
const ID = "0f0f0f0f-1111-4222-8333-444444444444";
const OTHER = "0f0f0f0f-1111-4222-8333-555555555555";
const ONE = `${OUTLINER}/proposals/${ID}/card`;
const LIST = `${OUTLINER}/proposals/card`;

describe("which addresses are cards", () => {
  test("only the configured origin's two card pages, exactly", () => {
    expect([isOutlinerCardURL(ONE, OUTLINER), isOutlinerCardURL(LIST, OUTLINER)]).toEqual([true, true]);
    for (const bad of ["", `https://elsewhere.example.net/proposals/${ID}/card`, `${OUTLINER}.evil.example.net/proposals/card`, `https://outliner.example.com/proposals/card`, `http://outliner.example.com:8443/proposals/card`,
      `${OUTLINER}/proposals/${ID}`, `${OUTLINER}/proposals/x/card`, `${OUTLINER}/proposals/../card`, `${ONE}?x=1`, `${ONE}#x`, `${ONE}/`, `${ONE}\n`, `${OUTLINER}/proposals/${ID.toUpperCase()}/card`, `${OUTLINER}@evil.example.net/proposals/card`,
      "/proposals/card", "javascript:alert(1)"]) {
      expect([bad, isOutlinerCardURL(bad, OUTLINER)]).toEqual([bad, false]);
    }
  });
  test("none without the setting", () => {
    expect([isOutlinerCardURL(ONE, ""), isOutlinerCardURL("/proposals/card", "")]).toEqual([false, false]);
  });
});

describe("the frame", () => {
  let env: DomEnv;
  let win: Window;
  let mounted: OutlinerFrame[];
  beforeEach(() => {
    env = installDom({ url: `${HOST}/bots/chief` });
    win = env.window as unknown as Window;
    mounted = [];
  });
  afterEach(async () => {
    for (const m of mounted) m.destroy();
    await env.cleanup();
  });

  const mount = (url = ONE): { frame: OutlinerFrame; opened: string[]; asked: string[]; states: OutlinerCardState[]; told: unknown[]; say: (data: unknown, origin?: string, source?: unknown) => void; used: () => number } => {
    const opened: string[] = [];
    const asked: string[] = [];
    const states: OutlinerCardState[] = [];
    const told: unknown[] = [];
    let used = 0;
    const frame = mountOutlinerCard(url, OUTLINER, {
      window: win, document: env.window.document as unknown as Document, openLink: (u) => void opened.push(u),
      confirmOpenLink: (u) => { asked.push(u); return false; }, onState: (s) => void states.push(s), onUsed: () => void used++,
    }) as OutlinerFrame;
    mounted.push(frame);
    win.document.body.append(frame.iframe);
    const w = { postMessage: (m: unknown) => void told.push(m) };
    Object.defineProperty(frame.iframe, "contentWindow", { value: w });
    const say = (data: unknown, origin = OUTLINER, source: unknown = w): void => void win.dispatchEvent(new MessageEvent("message", { data, origin, source: source as Window }));
    return { frame, opened, asked, states, told, say, used: () => used };
  };
  const size = (height: unknown): unknown => ({ jsonrpc: "2.0", method: "ui/notifications/size-changed", params: { height } });
  const link = (url: unknown): unknown => ({ jsonrpc: "2.0", id: "link-1", method: "ui/open-link", params: { url } });
  const changed = (id: string, status = "approved"): unknown => ({ jsonrpc: "2.0", method: "outliner/proposal-changed", params: { id, status } });
  const watchSrc = (f: OutlinerFrame): (() => number) => {
    let n = 0;
    Object.defineProperty(f.iframe, "src", { get: () => ONE, set: () => void n++ });
    return () => n;
  };

  test("has exactly its sandbox, and no other permission", () => {
    const { frame } = mount();
    expect([frame.iframe.getAttribute("sandbox"), frame.iframe.getAttribute("allow"), frame.iframe.src]).toEqual(["allow-scripts allow-forms allow-same-origin", null, ONE]);
  });

  test("is not made for another address, without the setting, or for this site itself", () => {
    const bad = (url: string, origin: string): unknown => mountOutlinerCard(url, origin, { window: win, document: env.window.document as unknown as Document });
    expect(bad(`https://elsewhere.example.net/proposals/${ID}/card`, OUTLINER)).toBeNull();
    expect(bad(ONE, "")).toBeNull();
    expect(bad(`${HOST}/proposals/card`, HOST)).toBeNull();
  });

  test("hears only its own window on the configured origin", () => {
    const { frame, opened, states, say } = mount();
    const other = {};
    for (const [origin, source] of [["https://elsewhere.example.net", undefined], [HOST, undefined], ["null", undefined], ["", undefined], ["https://outliner.example.com", undefined], [OUTLINER, other], [OUTLINER, win], [OUTLINER, null]] as const) {
      say(size(300), origin, source);
      say(link(`${OUTLINER}/x`), origin, source);
    }
    expect([frame.iframe.style.height, opened, states]).toEqual(["", [], []]);
    say(size(300));
    expect([frame.iframe.style.height, states]).toEqual(["300px", ["shown"]]);
  });

  test("its height is limited, and nonsense is ignored", () => {
    const { frame, say } = mount();
    say(size(500.2));
    expect(frame.iframe.style.height).toBe("501px");
    for (const bad of [0, -5, NaN, Infinity, "900", null, {}, undefined]) say(size(bad));
    expect(frame.iframe.style.height).toBe("501px");
    say(size(1e9));
    expect(frame.iframe.style.height).toBe("1400px");
    say(size(1));
    expect(frame.iframe.style.height).toBe("40px");
  });

  test("opens a safe link: the Outliner's at once, another site's when the reader agrees, no other", () => {
    const { opened, asked, say } = mount();
    say(link(`${OUTLINER}/proposals/${ID}`));
    expect([opened, asked]).toEqual([[`${OUTLINER}/proposals/${ID}`], []]);
    say(link("https://elsewhere.example.net/x"));
    expect([opened.length, asked]).toEqual([1, ["https://elsewhere.example.net/x"]]);
    for (const bad of ["javascript:alert(1)", "data:text/html,x", "http://elsewhere.example.net/", "//elsewhere.example.net/", "/bots", "", 7, null, "intent://x#Intent;end"]) say(link(bad));
    expect([opened.length, asked.length]).toEqual([1, 1]);
  });

  test("does nothing else, and is told nothing, whatever it asks", () => {
    const { frame, opened, states, told, say } = mount();
    const calls: string[] = [];
    const real = globalThis.fetch;
    globalThis.fetch = (async (u: string) => { calls.push(String(u)); return new Response("{}"); }) as unknown as typeof fetch;
    for (const method of ["ui/initialize", "ui/notifications/initialized", "ui/message", "tools/call", "intelligence/undo-proposal", "intelligence/revoke-agent-token", "intelligence/decision-result", "ui/size-changed", "nonsense"]) {
      say({ jsonrpc: "2.0", id: 1, method, params: { id: ID, name: "query", arguments: { query: "SELECT 1" }, text: "Approved", height: 300, outcome: "confirm", targetKind: "proposal", targetId: ID } });
    }
    say({ method: "ui/open-link", params: { url: OUTLINER } }); // no jsonrpc
    say("text");
    say(null);
    say(size(300));
    say(link(`${OUTLINER}/x`));
    say(changed(ID));
    win.dispatchEvent(new Event("resize"));
    frame.destroy();
    globalThis.fetch = real;
    expect([told, calls, opened, states]).toEqual([[], [], [`${OUTLINER}/x`], ["shown"]]);
  });

  const enter = async (f: OutlinerFrame): Promise<void> => {
    f.iframe.tabIndex = 0;
    f.iframe.focus();
    win.dispatchEvent(new Event("blur"));
    await new Promise((r) => setTimeout(r, 5));
  };

  test("a card that takes the focus as it loads gives it back, once, and is not in use by that", async () => {
    const doc = win.document;
    const box = doc.body.appendChild(doc.createElement("textarea"));
    const { frame, used } = mount();
    const button = doc.body.appendChild(doc.createElement("button"));
    button.focus();
    box.focus(); // from one thing here to another
    await new Promise((r) => setTimeout(r, 5));
    await enter(frame);
    expect([doc.activeElement === box, used()]).toEqual([true, 0]);
    await enter(frame); // the reader's own tap
    expect([doc.activeElement === frame.iframe, used()]).toEqual([true, 1]);
    box.focus();
    box.blur();
    await new Promise((r) => setTimeout(r, 5));
    frame.retry();
    await enter(frame); // with nothing to give it back to
    expect(doc.activeElement === doc.body).toBe(true);
  });

  test("the reader's tap in a card that has just loaded is theirs, unless they were just writing here", async () => {
    const doc = win.document;
    const box = doc.body.appendChild(doc.createElement("textarea"));
    const active = { isActive: true };
    Object.defineProperty(win.navigator, "userActivation", { value: active, configurable: true });
    box.focus();
    const tapped = mount();
    await enter(tapped.frame);
    expect([doc.activeElement === tapped.frame.iframe, tapped.used()]).toEqual([true, 1]);
    box.focus();
    const grabbed = mount();
    box.dispatchEvent(new KeyboardEvent("keydown", { key: "a", bubbles: true }));
    await enter(grabbed.frame);
    expect([doc.activeElement === box, grabbed.used()]).toEqual([true, 0]);
  });

  test("a change refreshes the other cards that show it, but for one in use", async () => {
    const [a, list, other, busy] = [mount(ONE), mount(LIST), mount(`${OUTLINER}/proposals/${OTHER}/card`), mount(LIST)];
    const loads = [a, list, other, busy].map((c) => watchSrc(c.frame));
    busy.frame.settle = 0;
    busy.frame.iframe.dispatchEvent(new Event("load"));
    await new Promise((r) => setTimeout(r, 5));
    await enter(busy.frame);
    expect([busy.used(), list.used()]).toEqual([1, 0]);
    for (const bad of [changed("x"), changed(ID, "decided"), { jsonrpc: "2.0", method: "outliner/proposal-changed" }]) a.say(bad);
    expect(loads.map((n) => n())).toEqual([0, 0, 0, 0]);
    a.say(changed(ID));
    expect(loads.map((n) => n())).toEqual([0, 1, 0, 0]);
    list.say(changed(OTHER, "rejected"));
    expect(loads.map((n) => n())).toEqual([0, 1, 1, 0]);
  });

  test("one that loads and says nothing has failed; it is tried again when asked, and once back online", async () => {
    const { frame, states, say } = mount();
    frame.quiet = 5;
    const loads = watchSrc(frame);
    frame.iframe.dispatchEvent(new Event("load")); // as a browser's error page does
    expect(states).toEqual([]);
    await new Promise((r) => setTimeout(r, 15));
    expect(states).toEqual(["failed"]);
    frame.retry();
    expect([states, loads()]).toEqual([["failed", "loading"], 1]);
    win.dispatchEvent(new Event("online"));
    expect(loads()).toBe(2);
    say(size(300)); // before its load event, as the card does
    frame.iframe.dispatchEvent(new Event("load"));
    await new Promise((r) => setTimeout(r, 15));
    win.dispatchEvent(new Event("online"));
    expect([states, loads()]).toEqual([["failed", "loading", "shown"], 2]);
  });

  test("once gone it hears nothing", () => {
    const { frame, opened, say } = mount();
    frame.destroy();
    say(link(`${OUTLINER}/x`));
    expect(opened).toEqual([]);
  });

  test("another MCP App keeps its rules: no address but this site's, an opaque origin, no Outliner messages", () => {
    const app = mountMCPAppCard({ id: "a", server: "pdw", resourceUri: "ui://pdw/x", appUrl: ONE }, { window: win, document: env.window.document as unknown as Document });
    expect([app.iframe.getAttribute("src"), app.iframe.getAttribute("sandbox")]).toEqual([null, "allow-scripts allow-forms"]);
    app.destroy();
  });
});

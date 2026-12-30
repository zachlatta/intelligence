import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { type DomEnv, installDom, loadTSModule, tick } from "./testutil/dom.ts";

// The probes a page sends once a link to another page here is opened, and how the next page reports them.

let dom: DomEnv;
let asked: string[];
let posts: Record<string, unknown>[];
let answer: (() => Promise<unknown>) | undefined;
let timers: { fn: () => void; ms: number; live: boolean }[];
let clock: number;
const real = { fetch: globalThis.fetch, now: Date.now, setInterval: globalThis.setInterval, clearInterval: globalThis.clearInterval, performance: globalThis.performance };
const START = 1_700_000_000_000;

function page(html: string, nav: Record<string, unknown> = {}, timeOrigin = START): void {
  dom.document.body.innerHTML = `<nav class="topnav"></nav>${html}`;
  Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
  const g = globalThis as Record<string, unknown>;
  g.performance = {
    timeOrigin,
    now: () => clock - timeOrigin,
    getEntriesByType: () => [{ type: "navigate", startTime: 0, workerStart: 0, fetchStart: 1, requestStart: 3, responseStart: 40,
      domContentLoadedEventEnd: 80, loadEventEnd: 100, duration: 100, nextHopProtocol: "h2", serverTiming: [{ name: "response", description: "EXAMPLEID" }], ...nav }],
  };
  loadTSModule("pageload.ts");
  dom.window.addEventListener("click", (e) => e.preventDefault()); // after the script's own: happy-dom would follow the link
}

function click(selector: string, init: Record<string, unknown> = {}): void {
  dom.document.querySelector(selector)!.dispatchEvent(new dom.window.MouseEvent("click", { bubbles: true, cancelable: true, button: 0, ...init }) as never);
}

/** pass lets ms go by, every interval firing on time. */
async function pass(ms: number): Promise<void> {
  for (let left = ms; left > 0; left -= 200) {
    await tick(0); // what was asked is answered first
    clock += 200;
    for (const t of timers) if (t.live) t.fn();
  }
  await tick(1);
}

beforeEach(() => {
  dom = installDom({ url: "https://intelligence.test/hosts?x=1", html: "<body></body>" });
  dom.window.sessionStorage.clear();
  [asked, posts, timers, clock, answer] = [[], [], [], START + 5000, undefined];
  const g = globalThis as Record<string, unknown>;
  Date.now = () => clock;
  g.setInterval = (fn: () => void, ms: number) => timers.push({ fn, ms, live: true });
  g.clearInterval = (n: number) => { const t = timers[n - 1]; if (t) t.live = false; };
  g.fetch = (url: string, opts: { body?: string }) => {
    if (url === "/api/page-loads") {
      posts.push(JSON.parse(opts.body ?? "") as Record<string, unknown>);
      return Promise.resolve({ ok: true, status: 204 });
    }
    asked.push(url);
    return answer ? answer() : Promise.resolve({ ok: true, text: () => Promise.resolve(String(clock + 7)) });
  };
});
afterEach(async () => {
  dom.window.dispatchEvent(new dom.window.Event("pagehide"));
  Date.now = real.now;
  Object.assign(globalThis, { fetch: real.fetch, setInterval: real.setInterval, clearInterval: real.clearInterval, performance: real.performance });
  await dom.cleanup();
});

describe("a page being left", () => {
  test("probes at once and then every 200 ms, and stops after 10 s", async () => {
    page('<a id="next" href="/workflows"><span>go</span></a>');
    await tick(1);
    expect(asked).toEqual([]);
    click("#next");
    expect(asked).toEqual(["/api/page-probe"]);
    await pass(1000);
    expect(timers.map((t) => t.ms)).toEqual([200]);
    expect(asked.length).toBe(6);
    await pass(20_000);
    expect(asked.length).toBe(50);
    expect(timers.some((t) => t.live)).toBe(false);
  });

  test("stops when it is unloaded, and starts over on another click", async () => {
    page('<a id="next" href="/workflows">go</a>');
    click("#next");
    await pass(400);
    click("#next");
    expect(timers.filter((t) => t.live).length).toBe(1);
    dom.window.dispatchEvent(new dom.window.Event("pagehide"));
    const n = asked.length;
    await pass(1000);
    expect(asked.length).toBe(n);
  });

  test("probes for nothing but a plain click on a link to another page here", async () => {
    page(`<a id="away" href="https://elsewhere.example/x">a</a><a id="hash" href="#credentials">b</a><a id="same" href="/hosts?x=1#part">c</a>
      <a id="tab" href="/usage" target="_blank">d</a><a id="file" href="/usage" download>e</a><a id="mail" href="mailto:a@example.com">f</a>
      <a id="next" href="/usage">g</a><button id="button">h</button>`);
    for (const s of ["#away", "#hash", "#same", "#tab", "#file", "#mail", "#button"]) click(s);
    for (const key of ["metaKey", "ctrlKey", "shiftKey", "altKey"]) click("#next", { [key]: true });
    click("#next", { button: 1 });
    dom.document.body.addEventListener("click", (e) => e.preventDefault()); // the page opens it itself
    click("#next");
    await pass(600);
    expect(asked).toEqual([]);
  });
});

describe("the page that opened", () => {
  test("reports the probes, from its own start, with its response's id and its connection's protocol", async () => {
    page('<a id="next" href="/workflows">go</a>', {}, START - 60_000);
    await tick(5);
    posts = [];
    click("#next"); // at START + 5000
    await pass(200);
    answer = () => new Promise(() => {});
    await pass(200); // never answered
    dom.window.dispatchEvent(new dom.window.Event("pagehide"));
    clock = START + 5700;
    page("", {}, START + 5010);
    await tick(5);
    expect(posts.length).toBe(1);
    const { responseId, protocol, firstByteAgoMs, probes } = posts[0] ?? {};
    expect({ responseId, protocol, firstByteAgoMs, probes }).toEqual({
      responseId: "EXAMPLEID",
      protocol: "h2",
      firstByteAgoMs: 650,
      probes: [
        { sentMs: -10, serverAtMs: START + 5007, backMs: -10 },
        { sentMs: 190, serverAtMs: START + 5207, backMs: 190 },
        { sentMs: 390, serverAtMs: null, backMs: null },
      ],
    });
    expect(dom.window.sessionStorage.length).toBe(0);
  });

  test("leaves out what is not known, and notes that were for another load", async () => {
    dom.window.sessionStorage.setItem("intelligence.pageProbes", JSON.stringify({ at: START - 60_000, probes: [{ sent: START - 60_000 }] }));
    page("", { nextHopProtocol: "", serverTiming: undefined }, START);
    await tick(5);
    expect(posts.length).toBe(1);
    for (const k of ["responseId", "protocol", "probes"]) expect(k in posts[0]!).toBe(false);
    expect(dom.window.sessionStorage.length).toBe(0);
  });

  test("reports as ever when the notes are not readable", async () => {
    dom.window.sessionStorage.setItem("intelligence.pageProbes", "{not json");
    page("");
    await tick(5);
    expect(posts.length).toBe(1);
    expect("probes" in posts[0]!).toBe(false);
  });
});

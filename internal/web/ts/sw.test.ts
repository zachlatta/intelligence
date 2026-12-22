import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

// The service worker answers every navigation, so a page's request waits for the worker to start
// unless navigation preload sends it at once. Production pages took milliseconds on the server
// (GET / p95 17 ms) and seconds to their first byte in the browser (p95 7.3 s on reload,
// 2026-12-01): the worker turns preload on, and a navigation answers with the preloaded response.

type Listener = (event: any) => void;

function loadWorker(opts: { windows?: unknown[]; opened?: string[]; preload?: boolean; fetch?: (req: unknown) => Promise<unknown> } = {}) {
  const listeners: Record<string, Listener> = {};
  const enabled: boolean[] = [];
  const self: any = {
    addEventListener: (type: string, fn: Listener) => {
      listeners[type] = fn;
    },
    skipWaiting: () => {},
    location: { origin: "https://intelligence.test" },
    clients: {
      claim: () => Promise.resolve(),
      matchAll: () => Promise.resolve(opts.windows ?? []),
      openWindow: (url: string) => { opts.opened?.push(url); return Promise.resolve(); },
    },
    registration: opts.preload === false ? {} : {
      navigationPreload: { enable: () => { enabled.push(true); return Promise.resolve(); } },
    },
  };
  const fetched: unknown[] = [];
  const fetchFn = (req: unknown) => {
    fetched.push(req);
    return opts.fetch ? opts.fetch(req) : Promise.resolve("network");
  };
  class FakeResponse {
    constructor(public body: string, public init: unknown) {}
  }
  const src = readFileSync(fileURLToPath(new URL("../sw.js", import.meta.url)), "utf8");
  new Function("self", "fetch", "Response", src)(self, fetchFn, FakeResponse);
  const on = (type: string): Listener => {
    const fn = listeners[type];
    if (!fn) throw new Error("sw.js adds no " + type + " listener");
    return fn;
  };
  return { on, enabled, fetched };
}

async function activate(w: ReturnType<typeof loadWorker>) {
  const waits: Promise<unknown>[] = [];
  w.on("activate")({ waitUntil: (p: Promise<unknown>) => waits.push(p) });
  await Promise.all(waits);
}

async function navigate(w: ReturnType<typeof loadWorker>, preloadResponse: Promise<unknown> | undefined) {
  let answer: Promise<unknown> | undefined;
  const waits: Promise<unknown>[] = [];
  w.on("fetch")({
    request: { mode: "navigate", url: "https://intelligence.test/" },
    preloadResponse,
    respondWith: (p: Promise<unknown>) => { answer = p; },
    waitUntil: (p: Promise<unknown>) => waits.push(p),
  });
  await Promise.all(waits);
  return answer;
}

describe("service worker navigations", () => {
  test("activation turns navigation preload on", async () => {
    const w = loadWorker();
    await activate(w);
    expect(w.enabled).toEqual([true]);
  });

  test("activation works where the browser has no navigation preload", async () => {
    const w = loadWorker({ preload: false });
    await activate(w);
    expect(w.enabled).toEqual([]);
  });

  test("a navigation answers with the preloaded response, without fetching again", async () => {
    const w = loadWorker();
    await activate(w);
    expect(await navigate(w, Promise.resolve("preloaded"))).toBe("preloaded");
    expect(w.fetched).toEqual([]);
  });

  test("without a preloaded response, a navigation fetches", async () => {
    const w = loadWorker();
    expect(await navigate(w, Promise.resolve(undefined))).toBe("network");
    expect(await navigate(w, undefined)).toBe("network");
    expect(w.fetched.length).toBe(2);
  });

  test("offline, a navigation says the server could not be reached", async () => {
    const w = loadWorker({ fetch: () => Promise.reject(new Error("offline")) });
    const res: any = await navigate(w, undefined);
    expect(res.body).toContain("could not reach the server");
    expect(res.init.status).toBe(503);
  });

  test("other requests are left to the browser", () => {
    const w = loadWorker();
    let answered = false;
    w.on("fetch")({ request: { mode: "cors" }, respondWith: () => { answered = true; } });
    expect(answered).toBe(false);
  });
});

describe("a tapped notification", () => {
  const origin = "https://intelligence.test";
  // an open window: answers says whether its page goes to the path itself, as the Bots app does
  const open = (url: string, answers: boolean) => {
    const w = {
      url: origin + url, asked: [] as string[], navigated: [] as string[],
      focus: () => Promise.resolve(w),
      navigate: (to: string) => { w.navigated.push(to.slice(origin.length)); return Promise.resolve(w); },
      postMessage: (m: { type: string; path: string }, [port]: [MessagePort]) => {
        w.asked.push(m.path);
        if (answers) port.postMessage(true);
      },
    };
    return w;
  };
  const tap = async (windows: ReturnType<typeof open>[], url: string): Promise<string[]> => {
    const opened: string[] = [];
    const w = loadWorker({ windows, opened });
    const waits: Promise<unknown>[] = [];
    w.on("notificationclick")({ action: "", notification: { data: { url }, close: () => {} }, waitUntil: (p: Promise<unknown>) => waits.push(p) });
    await Promise.all(waits);
    return opened;
  };

  test("in the Bots app goes to its bot there, even the one the page was loaded on", async () => {
    const w = open("/bots/chief", true); // where it was loaded; it may show another bot by now
    await tap([w], "/bots/chief");
    expect([w.asked, w.navigated]).toEqual([["/bots/chief"], []]);
  });

  test("loads the page where the app does not answer, or another page is open", async () => {
    const silent = open("/bots/chief", false);
    await tap([silent], "/bots/scout");
    expect(silent.navigated).toEqual(["/bots/scout"]);
    const hosts = open("/hosts", false);
    await tap([hosts], "/bots/scout");
    expect([hosts.asked, hosts.navigated]).toEqual([[], ["/bots/scout"]]);
    const bots = open("/bots/chief", true);
    await tap([bots], "/workflow-runs/7");
    expect([bots.asked, bots.navigated]).toEqual([[], ["/workflow-runs/7"]]);
  });

  test("opens a window when none is open", async () => {
    expect(await tap([], "/bots/chief")).toEqual([`${origin}/bots/chief`]);
  });
});

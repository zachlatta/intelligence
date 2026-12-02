import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

// The service worker answers every navigation, so a page's request waits for the worker to start
// unless navigation preload sends it at once. Production pages took milliseconds on the server
// (GET / p95 17 ms) and seconds to their first byte in the browser (p95 7.3 s on reload,
// 2026-12-01): the worker turns preload on, and a navigation answers with the preloaded response.

type Listener = (event: any) => void;

function loadWorker(opts: { preload?: boolean; fetch?: (req: unknown) => Promise<unknown> } = {}) {
  const listeners: Record<string, Listener> = {};
  const enabled: boolean[] = [];
  const self: any = {
    addEventListener: (type: string, fn: Listener) => {
      listeners[type] = fn;
    },
    skipWaiting: () => {},
    clients: { claim: () => Promise.resolve() },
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

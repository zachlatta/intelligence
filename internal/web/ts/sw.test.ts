import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { OFFLINE_COPY_MARKER, SHELL_ASSETS } from "./bots_next/offline_cache.ts";
import { SHELL_CACHE } from "./lib/offline_clear.ts";

// The service worker answers every navigation, so a page's request waits for the worker to start
// unless navigation preload sends it at once. Production pages took milliseconds on the server
// (GET / p95 17 ms) and seconds to their first byte in the browser (p95 7.3 s on reload,
// 2026-12-01): the worker turns preload on, and a navigation answers with the preloaded response.

type Listener = (event: any) => void;

function loadWorker(opts: { windows?: unknown[]; opened?: string[]; preload?: boolean; fetch?: (req: unknown) => Promise<unknown>; caches?: Map<string, unknown> } = {}) {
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
    clone() { return new FakeResponse(this.body, this.init); }
  }
  const cacheStore = opts.caches;
  const fakeCaches = cacheStore ? {
    open: async () => ({
      addAll: async (urls: string[]) => { for (const u of urls) cacheStore.set(u, new FakeResponse(`asset:${u}`, { status: 200 })); },
      put: async (req: any, res: any) => {
        const key = typeof req === "string" ? req : new URL(req.url).pathname;
        cacheStore.set(key, res);
      },
      match: async (req: any) => {
        const key = typeof req === "string" ? req : new URL(req.url).pathname;
        return cacheStore.get(key);
      },
    }),
    match: async (req: any) => {
      const key = typeof req === "string" ? req : new URL(req.url).pathname;
      return cacheStore.get(key);
    },
    delete: async () => { cacheStore.clear(); return true; },
  } : undefined;
  const src = readFileSync(fileURLToPath(new URL("../sw.js", import.meta.url)), "utf8");
  new Function("self", "fetch", "Response", "caches", src)(self, fetchFn, FakeResponse, fakeCaches);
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

async function navigate(w: ReturnType<typeof loadWorker>, preloadResponse: Promise<unknown> | undefined, url = "https://intelligence.test/") {
  let answer: Promise<unknown> | undefined;
  const waits: Promise<unknown>[] = [];
  w.on("fetch")({
    request: { mode: "navigate", method: "GET", url },
    preloadResponse,
    respondWith: (p: Promise<unknown>) => { answer = p; },
    waitUntil: (p: Promise<unknown>) => waits.push(p),
  });
  await Promise.all(waits);
  return answer;
}

describe("service worker navigations", () => {
  test("it names the shell cache, its assets and the copy marker as the app does", () => {
    const src = readFileSync(fileURLToPath(new URL("../sw.js", import.meta.url)), "utf8");
    const cache = new Function("self", `${src}; return { SHELL_CACHE, SHELL_ASSETS };`)({ addEventListener: () => {} });
    expect(cache).toEqual({ SHELL_CACHE, SHELL_ASSETS });
    expect(src).toContain(`caches.match("${OFFLINE_COPY_MARKER}")`);
  });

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
    w.on("fetch")({ request: { mode: "cors", method: "GET", url: "https://intelligence.test/api/sql" }, respondWith: () => { answered = true; } });
    expect(answered).toBe(false);
  });

  test("offline, /bots serves the static offline shell when assets are cached, and 503 when not", async () => {
    const cached = new Map<string, unknown>([["/bots_next.js", "cached-js"]]);
    const w = loadWorker({ fetch: () => Promise.reject(new Error("offline")), caches: cached });
    const res: any = await navigate(w, undefined, "https://intelligence.test/bots/chief");
    expect(res.init.status).toBe(200);
    expect(res.body).toContain('id="bots-next"');
    expect(res.body).toContain("data-offline-shell");

    // Non-bots routes still return 503 offline.
    const hosts: any = await navigate(w, undefined, "https://intelligence.test/hosts");
    expect(hosts.init.status).toBe(503);

    // Without cached assets (e.g. after sign-out), /bots falls back to 503.
    cached.clear();
    const empty: any = await navigate(w, undefined, "https://intelligence.test/bots");
    expect(empty.init.status).toBe(503);
  });

  test("proxy 502, proxy 404 without X-Intelligence-App, and hung server fall back to offline shell; real app 404 passes through", async () => {
    const mkRes = (status: number, headers: Record<string, string> = {}) => ({
      status,
      headers: { get: (k: string) => headers[k] ?? headers[k.toLowerCase()] ?? null },
    });
    const cached = new Map<string, unknown>([["/bots_next.js", "cached-js"]]);

    // Proxy 502 -> offline shell
    const w502 = loadWorker({ fetch: async () => mkRes(502), caches: cached });
    const r502: any = await navigate(w502, undefined, "https://intelligence.test/bots");
    expect(r502.init.status).toBe(200);
    expect(r502.body).toContain("data-offline-shell");

    // Proxy 404 (no X-Intelligence-App) -> offline shell
    const w404 = loadWorker({ fetch: async () => mkRes(404), caches: cached });
    const r404: any = await navigate(w404, undefined, "https://intelligence.test/bots");
    expect(r404.init.status).toBe(200);
    expect(r404.body).toContain("data-offline-shell");

    // Real app 404 (with X-Intelligence-App: 1) -> passes through
    const wApp404 = loadWorker({ fetch: async () => mkRes(404, { "X-Intelligence-App": "1" }), caches: cached });
    const rApp404: any = await navigate(wApp404, undefined, "https://intelligence.test/bots/missing");
    expect(rApp404.status).toBe(404);

    // Hung server (never resolves) WITH saved copy marker -> offline shell within 1s
    cached.set("/__offline_has_copy", "1");
    const wHang = loadWorker({ fetch: () => new Promise(() => {}), caches: cached });
    const t0 = Date.now();
    const rHang: any = await navigate(wHang, undefined, "https://intelligence.test/bots");
    expect(Date.now() - t0 < 1500).toBe(true);
    expect(rHang.init.status).toBe(200);
    expect(rHang.body).toContain("data-offline-shell");

    // Slow (>850 ms) working server WITHOUT saved copy marker -> waits for live response, does NOT time out to dead Offline page
    cached.delete("/__offline_has_copy");
    const liveRes = mkRes(200, { "X-Intelligence-App": "1" });
    const wSlow = loadWorker({ fetch: () => new Promise((resolve) => setTimeout(() => resolve(liveRes), 950)), caches: cached });
    const rSlow: any = await navigate(wSlow, undefined, "https://intelligence.test/bots");
    expect(rSlow).toBe(liveRes);
  });

  test("online subresources are not intercepted; ?offline=1 shell assets come from cache", async () => {
    const cached = new Map<string, unknown>([["/bots_next.js", "cached-js"]]);
    const w = loadWorker({ fetch: () => Promise.reject(new Error("offline")), caches: cached });
    // Online request for /bots_next.js is left to the browser (0 ms SW overhead).
    let onlineAnswered = false;
    w.on("fetch")({
      request: { mode: "no-cors", method: "GET", url: "https://intelligence.test/bots_next.js" },
      respondWith: () => { onlineAnswered = true; },
      waitUntil: () => {},
    });
    expect(onlineAnswered).toBe(false);

    // Offline shell request for /bots_next.js?offline=1 is served directly from cache.
    let answer: Promise<unknown> | undefined;
    w.on("fetch")({
      request: { mode: "no-cors", method: "GET", url: "https://intelligence.test/bots_next.js?offline=1" },
      respondWith: (p: Promise<unknown>) => { answer = p; },
      waitUntil: () => {},
    });
    expect(await answer).toBe("cached-js");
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

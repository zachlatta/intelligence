import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { SAVED_CHATS } from "./bots_next/offline_cache.ts";
import { SHELL_CACHE } from "./lib/offline_clear.ts";

// The service worker answers /bots navigations (other pages go straight to the network, by static
// routing where the browser has it), so a page's request waits for the worker to start
// unless navigation preload sends it at once. Production pages took milliseconds on the server
// (GET / p95 17 ms) and seconds to their first byte in the browser (p95 7.3 s on reload,
// 2026-12-01): the worker turns preload on, and a navigation answers with the preloaded response.

type Listener = (event: any) => void;

function loadWorker(opts: { windows?: unknown[]; opened?: string[]; preload?: boolean; fetch?: (req: unknown) => Promise<unknown>; caches?: Map<string, unknown>; setTimeout?: typeof setTimeout; clearTimeout?: typeof clearTimeout } = {}) {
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
  const cacheStore = opts.caches;
  const key = (req: any): string => { const u = new URL(typeof req === "string" ? req : req.url, "https://intelligence.test"); return u.pathname + u.search; };
  const cache = cacheStore && {
    put: async (req: any, res: any) => void cacheStore.set(key(req), res),
    match: async (req: any) => { const hit: any = await cacheStore.get(key(req)); return hit?.clone?.() ?? hit; },
    keys: async () => [...cacheStore.keys()].map((k) => ({ url: `https://intelligence.test${k}` })),
    delete: async (req: any) => cacheStore.delete(key(req)),
  };
  const fakeCaches = cache && { open: async () => cache, match: cache.match, delete: async () => { cacheStore?.clear(); return true; } };
  const src = readFileSync(fileURLToPath(new URL("../sw.js", import.meta.url)), "utf8");
  new Function("self", "fetch", "Response", "caches", "setTimeout", "clearTimeout", src)(
    self, fetchFn, Response, fakeCaches, opts.setTimeout ?? setTimeout, opts.clearTimeout ?? clearTimeout,
  );
  const on = (type: string): Listener => {
    const fn = listeners[type];
    if (!fn) throw new Error("sw.js adds no " + type + " listener");
    return fn;
  };
  return { on, enabled, fetched, registration: self.registration };
}

test("only a worker able to close notices confirms its current subscription", async () => {
  const w = loadWorker();
  const request = () => new Promise<void>(resolve => {
    w.on("message")({ data: { type: "confirm-card-close" }, waitUntil: resolve });
  });
  w.registration.pushManager = { getSubscription: async () => ({ endpoint: "https://example.com/device" }) };
  await request();
  expect(w.fetched).toEqual([]);
  w.registration.getNotifications = async () => [];
  await request();
  expect(w.fetched).toEqual(["/api/push-subscriptions/card-close"]);
});

test("card close targets an exact notice and survives duplicate delivery and worker restart", async () => {
  const caches = new Map<string, unknown>();
  const shown = new Set<any>();
  async function deliver(payload: object) {
    const w = loadWorker({caches});
    w.registration.getNotifications = async () => [...shown];
    w.registration.showNotification = async (_: string, opts: any) => {
      const entry = {data: opts.data, close: () => shown.delete(entry)};
      shown.add(entry);
    };
    const waits: Promise<unknown>[] = [];
    w.on("push")({data:{json:()=>payload},waitUntil:(p: Promise<unknown>)=>waits.push(p)});
    await Promise.all(waits);
  }
  const notice = {title:"Review",tag:"same",cardKey:"event:12"};
  await deliver(notice);
  await deliver(notice);
  expect(shown.size).toBe(1);
  await deliver({...notice,cardKey:"event:13"});
  await deliver({closeCards:["event:12","digest:24"]});
  await deliver({closeCards:["event:12"]});
  await deliver(notice);
  await deliver({...notice,cardKey:"digest:24"});
  expect([...shown].map(n=>n.data.cardKey)).toEqual(["event:13"]);
});

// the static Bots page and its files, of version v, as the server has them and as a device keeps them
const V1 = "1111111111111111", V2 = "2222222222222222";
const shell = (v: string): string => `<html><link href="/bots_next.css?shell=${v}"><script src="/bots_next.js?shell=${v}"></script><div id="bots-next" data-offline-shell="1"></div></html>`;
const kept = (v: string, chats?: unknown[]): Map<string, unknown> => new Map<string, unknown>([
  ["/bots-shell", new Response(shell(v))], [`/bots_next.css?shell=${v}`, new Response(`css ${v}`)], [`/bots_next.js?shell=${v}`, new Response(`js ${v}`)],
  ...(chats ? [[SAVED_CHATS, new Response(JSON.stringify({ chats }))] as [string, unknown]] : []),
]);
/** A server of version v: of a file it has that one's alone. */
const serves = (v: () => string, page: () => Promise<unknown> = () => new Promise((r) => setTimeout(() => r(new Response("", { headers: { "X-Intelligence-App": "1" } })), 20))) => async (req: any): Promise<unknown> => {
  const url = new URL(typeof req === "string" ? req : req.url, "https://intelligence.test");
  if (url.pathname === "/bots-shell") return new Response(shell(v()));
  if (!url.searchParams.has("shell")) return page();
  return url.searchParams.get("shell") === v() ? new Response(`${url.pathname.endsWith(".js") ? "js" : "css"} ${v()}`) : new Response("", { status: 404 });
};
const CHIEF = { bots: ["chief", "b1"], thread: "t1", main: true, messages: [3, 4, 5] };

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
  const got = await answer;
  await Promise.all(waits);
  return got;
}

describe("service worker navigations", () => {
  test("it names the shell cache and where the saved chats are as the app does", () => {
    const src = readFileSync(fileURLToPath(new URL("../sw.js", import.meta.url)), "utf8");
    const names = new Function("self", `${src}; return { SHELL_CACHE, SAVED_CHATS };`)({ addEventListener: () => {} });
    expect(names).toEqual({ SHELL_CACHE, SAVED_CHATS });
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

  test("a /bots navigation answers with the preloaded response, without fetching again", async () => {
    const w = loadWorker();
    await activate(w);
    expect(await navigate(w, Promise.resolve("preloaded"), "https://intelligence.test/bots")).toBe("preloaded");
    expect(w.fetched).toEqual([]);
  });

  test("without a preloaded response, a /bots navigation fetches", async () => {
    const w = loadWorker();
    expect(await navigate(w, Promise.resolve(undefined), "https://intelligence.test/bots")).toBe("network");
    expect(await navigate(w, undefined, "https://intelligence.test/bots/chief")).toBe("network");
    expect(w.fetched.length).toBe(2);
  });

  test("offline, a /bots navigation without cached assets says the server could not be reached", async () => {
    const w = loadWorker({ fetch: () => Promise.reject(new Error("offline")) });
    const res: any = await navigate(w, undefined, "https://intelligence.test/bots");
    expect(await res.text()).toContain("could not reach the server");
    expect(res.status).toBe(503);
  });

  test("install registers static routes routing /bots navigations to fetch-event and other navigations to network", async () => {
    const w = loadWorker();
    const added: unknown[] = [];
    const waits: Promise<unknown>[] = [];
    w.on("install")({
      addRoutes: (rules: unknown) => {
        added.push(rules);
        return Promise.resolve();
      },
      waitUntil: (p: Promise<unknown>) => waits.push(p),
    });
    await Promise.all(waits);
    expect(added).toEqual([
      [
        { condition: { requestMode: "navigate", urlPattern: { pathname: "/bots" } }, source: "fetch-event" },
        { condition: { requestMode: "navigate", urlPattern: { pathname: "/bots/*" } }, source: "fetch-event" },
        { condition: { requestMode: "navigate" }, source: "network" },
      ],
    ]);
  });

  test("install works cleanly in browsers without static routing (addRoutes)", () => {
    const w = loadWorker();
    expect(() => w.on("install")({})).not.toThrow();
  });

  test("non-/bots navigations without preloadResponse bypass the service worker; with preloadResponse (no-addRoutes fallback) they consume preload without double-fetching", async () => {
    const w = loadWorker({ caches: kept(V1, [CHIEF]) });
    for (const path of ["/", "/hosts", "/hosts/h1/agents/a1", "/workflow-runs/123", "/workflow-proposals"]) {
      // Without preloadResponse (or static-routed browser), fetch does not intercept.
      let answered = false;
      w.on("fetch")({
        request: { mode: "navigate", method: "GET", url: `https://intelligence.test${path}` },
        preloadResponse: undefined,
        respondWith: () => { answered = true; },
        waitUntil: () => {},
      });
      expect(answered).toBe(false);

      // With preloadResponse (fallback for browsers with navigationPreload but no addRoutes),
      // fetch consumes preloadResponse instead of discarding it and causing a second request.
      let fallbackAnswer: Promise<unknown> | undefined;
      w.on("fetch")({
        request: { mode: "navigate", method: "GET", url: `https://intelligence.test${path}` },
        preloadResponse: Promise.resolve(`preloaded:${path}`),
        respondWith: (p: Promise<unknown>) => { fallbackAnswer = p; },
        waitUntil: () => {},
      });
      expect(await fallbackAnswer).toBe(`preloaded:${path}`);
    }
    expect(w.fetched).toEqual([]);
  });

  test("online /bots navigation resolves immediately without waiting for slow cache reads", async () => {
    const liveRes = { status: 200, headers: { get: (k: string) => (k === "X-Intelligence-App" ? "1" : null) } };
    const hanging = new Map<string, unknown>();
    hanging.get = () => new Promise(() => {});
    const w = loadWorker({ caches: hanging });
    expect(await navigate(w, Promise.resolve(liveRes), "https://intelligence.test/bots")).toBe(liveRes);
  });

  test("other requests are left to the browser", () => {
    const w = loadWorker();
    let answered = false;
    w.on("fetch")({ request: { mode: "cors", method: "GET", url: "https://intelligence.test/api/sql" }, respondWith: () => { answered = true; } });
    expect(answered).toBe(false);
  });

  test("offline, /bots serves the static page when it is kept with its files, and 503 when not", async () => {
    const cached = kept(V1);
    const w = loadWorker({ fetch: () => Promise.reject(new Error("offline")), caches: cached });
    const res: any = await navigate(w, undefined, "https://intelligence.test/bots/chief");
    expect(res.status).toBe(200);
    expect(await res.text()).toContain('data-offline-shell="1"');

    // Non-bots routes are not intercepted by the service worker at all.
    expect(await navigate(w, undefined, "https://intelligence.test/hosts")).toBeUndefined();

    // a file of it is gone, or all of it (after sign-out)
    cached.delete(`/bots_next.css?shell=${V1}`);
    expect((await navigate(w, undefined, "https://intelligence.test/bots") as Response).status).toBe(503);
    cached.clear();
    expect((await navigate(w, undefined, "https://intelligence.test/bots") as Response).status).toBe(503);
  });

  test("proxy 502/404 without X-Intelligence-App and hung >4s server fall back to the static page; app 404/5xx and slow <4s loads pass through", async () => {
    const mkRes = (status: number, headers: Record<string, string> = {}): Response => new Response("", { status, headers });
    const isShell = async (r: any): Promise<void> => {
      expect(r.status).toBe(200);
      expect(await r.text()).toContain('data-offline-shell="1"');
    };
    for (const status of [500, 502, 503, 404]) {
      await isShell(await navigate(loadWorker({ fetch: async () => mkRes(status), caches: kept(V1) }), undefined, "https://intelligence.test/bots"));
    }
    // Real app errors (WITH X-Intelligence-App: 1) -> pass through as-is
    for (const status of [404, 500, 502, 503]) {
      const wApp = loadWorker({ fetch: async () => mkRes(status, { "X-Intelligence-App": "1" }), caches: kept(V1) });
      expect((await navigate(wApp, undefined, "https://intelligence.test/bots/missing") as Response).status).toBe(status);
    }

    const scheduled: { ms: number; fn: () => void; cleared: boolean }[] = [];
    const timers = {
      setTimeout: ((fn: () => void, ms: number) => {
        const entry = { ms, fn, cleared: false };
        scheduled.push(entry);
        return entry;
      }) as unknown as typeof setTimeout,
      clearTimeout: ((id: any) => { id.cleared = true; }) as unknown as typeof clearTimeout,
    };
    const soon = (): Promise<void> => new Promise((r) => setTimeout(r, 5));

    // Hung server, with something saved -> after 4 s the static page
    const hang = navigate(loadWorker({ fetch: () => new Promise(() => {}), caches: kept(V1, []), ...timers }), undefined, "https://intelligence.test/bots");
    await soon();
    expect(scheduled.map((s) => s.ms)).toEqual([4000]);
    scheduled[0]?.fn();
    await isShell(await hang);

    // Slow (<4 s) working server, with something saved -> its answer, and no timer left
    const live = mkRes(200, { "X-Intelligence-App": "1" });
    for (const saved of [[], undefined]) { // and without anything saved, however slow
      scheduled.length = 0;
      let answer!: (v: unknown) => void;
      const slow = navigate(loadWorker({ fetch: () => new Promise((r) => { answer = r; }), caches: kept(V1, saved), ...timers }), undefined, "https://intelligence.test/bots");
      await soon();
      expect(scheduled.map((s) => s.ms)).toEqual(saved ? [4000] : []);
      answer(live);
      expect(await slow).toBe(live);
      expect(scheduled.every((s) => s.cleared)).toBe(true);
    }
  });
});

describe("a saved chat", () => {
  const at = (path: string) => `https://intelligence.test${path}`;
  const opens = async (path: string, chats: unknown[] = [CHIEF]): Promise<string> => {
    const live = new Response("the server's page", { headers: { "X-Intelligence-App": "1" } });
    // the server answers late, as it does over a phone's connection
    const w = loadWorker({ fetch: serves(() => V1, () => new Promise((r) => setTimeout(() => r(live), 20))), caches: kept(V1, chats) });
    return ((await navigate(w, undefined, at(path))) as Response).text();
  };

  test("is framed only by this site, as the server's page is", async () => {
    const saved = loadWorker({ fetch: serves(() => V1), caches: kept(V1, [CHIEF]) });
    const offline = loadWorker({ fetch: () => Promise.reject(new Error("offline")), caches: kept(V1, [CHIEF]) });
    for (const [w, path] of [[saved, "/bots/chief"], [offline, "/bots/other"]] as const) {
      const res = (await navigate(w, undefined, at(path))) as Response;
      expect(res.headers.get("Content-Security-Policy")).toBe("frame-ancestors 'self'");
      expect(res.headers.get("X-Frame-Options")).toBe("SAMEORIGIN");
    }
  });

  test("keeps the current frame policy when the shell assets stay the same", async () => {
    const caches = kept(V1, [CHIEF]);
    for (const origin of [" https://outliner.example.com:8443", ""]) {
      const meta = `<meta http-equiv="Content-Security-Policy" content="frame-src 'self'${origin}">`;
      const page = shell(V1).replace("<html>", "<html>" + meta);
      const worker = loadWorker({ caches, fetch: async () => new Response(page) });
      const waits: Promise<unknown>[] = [];
      worker.on("message")({ data: { type: "shell" }, waitUntil: (p: Promise<unknown>) => waits.push(p) });
      await Promise.all(waits);
      const offline = loadWorker({ caches, fetch: async () => { throw new Error("offline"); } });
      const res = await navigate(offline, undefined, at("/bots/channels")) as Response;
      expect(res.headers.get("Content-Security-Policy")).toBe("frame-ancestors 'self'");
      expect(res.headers.get("X-Frame-Options")).toBe("SAMEORIGIN");
      expect(await res.text()).toContain(meta);
    }
  });

  test("opens from the device at once, without waiting for the server", async () => {
    for (const path of ["/bots/chief", "/bots/b1", "/bots/chief?thread=T1", "/bots/chief?message=4", "/bots/chief?thread=t1&message=5&find=words"]) {
      expect(await opens(path)).toContain('data-offline-shell="saved"');
    }
    const never = loadWorker({ fetch: serves(() => V1, () => new Promise(() => {})), caches: kept(V1, [CHIEF]) });
    // its answer is not waited for; only what keeps the worker alive is
    let answer: Promise<Response> | undefined;
    never.on("fetch")({ request: { mode: "navigate", method: "GET", url: at("/bots/chief") }, respondWith: (p: Promise<Response>) => { answer = p; }, waitUntil: () => {} });
    expect(await (await answer)?.text()).toContain('data-offline-shell="saved"');
  });

  test("opens from the device at once, too, at a message newer than all that is saved, as a new message's notice links to", async () => {
    for (const path of ["/bots/chief?message=6", "/bots/chief?thread=t1&message=900"]) {
      const w = loadWorker({ fetch: serves(() => V1, () => new Promise(() => {})), caches: kept(V1, [CHIEF]) }); // the server never answers
      let answer: Promise<Response> | undefined;
      w.on("fetch")({ request: { mode: "navigate", method: "GET", url: at(path) }, respondWith: (p: Promise<Response>) => { answer = p; }, waitUntil: () => {} });
      const late = new Promise<Response>((r) => setTimeout(() => r(new Response("nothing yet")), 500));
      expect([path, (await (await Promise.race([answer, late]))?.text())?.includes('data-offline-shell="saved"')]).toEqual([path, true]);
    }
  });

  test("opens from the device also when the server answers first, but not when the device's storage hangs", async () => {
    const live = new Response("the server's page", { headers: { "X-Intelligence-App": "1" } });
    const slowly = kept(V1, [CHIEF]);
    const get = slowly.get.bind(slowly);
    slowly.get = ((k: string) => new Promise((r) => setTimeout(() => r(get(k)), 30))) as never;
    expect(await ((await navigate(loadWorker({ caches: slowly }), Promise.resolve(live), at("/bots/chief"))) as Response).text()).toContain('data-offline-shell="saved"');
    const hangs = kept(V1, [CHIEF]);
    hangs.get = (() => new Promise(() => {})) as never;
    let answer: Promise<Response> | undefined;
    loadWorker({ caches: hangs }).on("fetch")({ request: { mode: "navigate", method: "GET", url: at("/bots/chief") }, preloadResponse: Promise.resolve(live), respondWith: (p: Promise<Response>) => { answer = p; }, waitUntil: () => {} });
    expect(await answer).toBe(live);
  });

  test("any other address goes to the server", async () => {
    for (const path of ["/bots", "/bots?about=1", "/bots/", "/bots/scout", "/bots/channels", "/bots/channels/general", "/bots/chief/pages/plan", "/bots/chief?thread=t2",
      "/bots/chief?message=2", "/bots/chief?thread=t2&message=9", "/bots/chief?message=9&other=1", "/bots/chief?message=words", "/bots/chief?message=-9", "/bots/chief?message=9e3", "/bots/chief?other=1"]) expect([path, await opens(path)]).toEqual([path, "the server's page"]);
    expect(await opens("/bots/chief", [{ ...CHIEF, main: false }])).toBe("the server's page");
    // a list that does not say which messages are saved cannot say that one is newer
    expect(await opens("/bots/chief?message=9", [{ ...CHIEF, messages: [] }])).toBe("the server's page");
    // what an older version wrote says of no chat
    const w = loadWorker({ fetch: async () => new Response("the server's page", { headers: { "X-Intelligence-App": "1" } }), caches: kept(V1).set(SAVED_CHATS, new Response("1")) });
    expect(await ((await navigate(w, undefined, at("/bots/chief"))) as Response).text()).toBe("the server's page");
  });

  test("is opened with the version kept, and the next time with the server's of now", async () => {
    const caches = kept(V1, [CHIEF]);
    const w = loadWorker({ fetch: serves(() => V2), caches });
    expect(await ((await navigate(w, undefined, at("/bots/chief"))) as Response).text()).toContain(V1);
    const next = await ((await navigate(w, undefined, at("/bots/chief"))) as Response).text();
    expect([next.includes(V2), next.includes(V1)]).toEqual([true, false]);
    // a tab still loading the page before gets the files of that one
    const file = async (v: string): Promise<string> => {
      let answer: Promise<Response> | undefined;
      w.on("fetch")({ request: { mode: "no-cors", method: "GET", url: at(`/bots_next.js?shell=${v}`) }, respondWith: (p: Promise<Response>) => { answer = p; }, waitUntil: () => {} });
      return (await answer as Response).text();
    };
    expect([await file(V1), await file(V2)]).toEqual([`js ${V1}`, `js ${V2}`]);
    // one that neither the device nor the server has: the page starts over with the server's
    expect(await file("3333333333333333")).toBe("location.reload();");
    expect(caches.size).toBe(0);
  });

  test("the saved rows get a frame before the app scripts, even if another tab opens", async () => {
    const caches = kept(V1, [CHIEF]);
    const html = shell(V1).replace("<script", '<script src="/bots_saved.js?shell=abc"></script><script');
    caches.set("/bots_saved.js?shell=abc", new Response("saved"));
    caches.set("/bots-shell", new Response(html));
    const w = loadWorker({ caches, fetch: () => new Promise(() => {}) });
    let answer!: Promise<Response>;
    w.on("fetch")({
      request: { mode: "navigate", method: "GET", url: at("/bots/chief") },
      resultingClientId: "one", preloadResponse: Promise.resolve(new Response("network")),
      respondWith: (p: Promise<Response>) => { answer = p; }, waitUntil: () => {},
    });
    const reader = (await answer).body!.getReader();
    const first = new TextDecoder().decode((await reader.read()).value);
    expect(first).toContain("bots_next.css");
    expect(first).not.toContain("bots_next.js");
    w.on("message")({ source: { id: "two" }, data: { type: "start-app" } });
    w.on("message")({ source: { id: "one" }, data: { type: "start-app" } });
    const rest = new TextDecoder().decode((await reader.read()).value);
    expect(first + rest).toBe(html.replace('shell="1"', 'shell="saved"'));
    expect((await reader.read()).done).toBe(true);
  });

  test("a missing file after a deploy falls back to the last complete version without waiting for the new script", async () => {
    const caches = kept(V1, [CHIEF]);
    await navigate(loadWorker({ fetch: serves(() => V2), caches }), undefined, at("/bots/chief"));
    for (const file of ["bots_next.js", "bots_next.css"]) {
      const key = `/${file}?shell=${V2}`;
      const missing = caches.get(key);
      caches.delete(key);
      const w = loadWorker({ caches, fetch: () => new Promise(() => {}) });
      let answer!: Promise<Response>;
      w.on("fetch")({
        request: { mode: "navigate", method: "GET", url: at("/bots/chief") },
        preloadResponse: Promise.resolve(new Response("network")),
        respondWith: (p: Promise<Response>) => { answer = p; }, waitUntil: () => {},
      });
      expect(await (await answer).text()).toBe(shell(V1).replace('shell="1"', 'shell="saved"'));
      caches.set(key, missing);
    }
  });

  test("the page is fetched once more when that was cut off, as when a phone changes networks, and no more than that", async () => {
    const now = ((fn: () => void) => setTimeout(fn)) as unknown as typeof setTimeout;
    const keep = async (cut: number): Promise<[boolean, number]> => {
      const caches = new Map<string, unknown>(), server = serves(() => V1);
      let left = cut, pages = 0;
      const w = loadWorker({ caches, setTimeout: now, fetch: async (req) => {
        if (req === "/bots-shell") pages++;
        else if (left > 0 && left--) throw new TypeError("Failed to fetch");
        return server(req);
      } });
      const until: Promise<unknown>[] = [];
      w.on("message")({ data: { type: "shell" }, waitUntil: (p: Promise<unknown>) => void until.push(p) });
      await Promise.all(until);
      return [caches.has("/bots-shell") && caches.has(`/bots_next.js?shell=${V1}`), pages];
    };
    expect(await keep(0)).toEqual([true, 1]);
    expect(await keep(1)).toEqual([true, 2]);
    expect(await keep(100)).toEqual([false, 2]);
  });

  test("a deploy in the middle of fetching the page keeps the one there was, whole", async () => {
    const caches = kept(V1, [CHIEF]);
    let asked = 0;
    const w = loadWorker({ fetch: serves(() => (asked++ < 2 ? V2 : "4444444444444444")), caches });
    await navigate(w, undefined, at("/bots/chief"));
    expect(await (caches.get("/bots-shell") as Response).clone().text()).toBe(shell(V1));
    expect(await ((await navigate(loadWorker({ fetch: serves(() => V1), caches }), undefined, at("/bots/chief"))) as Response).text()).toContain(V1);
  });

  test("a partial page cannot replace the complete shell on a device", async () => {
    const caches = kept(V1, [CHIEF]);
    const server = serves(() => V2);
    const w = loadWorker({ caches, fetch: async (req) =>
      req === "/bots-shell" ? new Response(shell(V2).split("</html>")[0]) : server(req) });
    await navigate(w, undefined, at("/bots/chief"));
    expect(await (caches.get("/bots-shell") as Response).clone().text()).toBe(shell(V1));
  });

  test("the page asks for the static page to be kept, and a new worker sees to it where chats are saved", async () => {
    const ask = async (caches: Map<string, unknown>, type: "message" | "install"): Promise<boolean> => {
      const waits: Promise<unknown>[] = [];
      loadWorker({ fetch: serves(() => V1), caches }).on(type)({ data: { type: "shell" }, waitUntil: (p: Promise<unknown>) => waits.push(p) });
      await Promise.all(waits);
      return caches.has("/bots-shell") && caches.has(`/bots_next.js?shell=${V1}`);
    };
    expect(await ask(new Map(), "message")).toBe(true);
    expect(await ask(new Map(), "install")).toBe(false);
    expect(await ask(new Map([[SAVED_CHATS, new Response("1")]]), "install")).toBe(true);
  });

  test("files of a page the server sent are left to the browser", () => {
    const w = loadWorker({ caches: kept(V1, [CHIEF]) });
    let answered = false;
    w.on("fetch")({ request: { mode: "no-cors", method: "GET", url: at("/bots_next.js") }, respondWith: () => { answered = true; }, waitUntil: () => {} });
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
    const fastTimeout = ((fn: () => void) => setTimeout(fn, 0)) as unknown as typeof setTimeout;
    const w = loadWorker({ windows, opened, setTimeout: fastTimeout });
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

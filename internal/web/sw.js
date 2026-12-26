// Intelligence service worker: enables PWA installability, delivers Web Push notifications, and
// answers for the Bots app with its static page (GET /bots-shell) at once when the chat asked for is
// saved on this device, and when the server cannot be reached.
// Never caches authenticated HTML or API responses, and never intercepts the files of a page the server sent.

const SHELL_CACHE = "intelligence-shell-v1";
const SHELL_PAGE = "/bots-shell";
const PREVIOUS_PAGE = "/__previous_bots_shell";
// What the app says is saved on this device (ts/bots_next/offline_cache.ts): {"chats": [{"bots": [the
// names an address has for its bot], "thread", "main", "messages": [ids]}]}. An older version wrote "1".
const SAVED_CHATS = "/__offline_has_copy";
// If the server accepts TCP but does not answer within this window, serve the static Bots page
// so a hung link opens the saved copy without treating a normal 1–3 s phone load as offline.
const OFFLINE_NAV_TIMEOUT_MS = 4000;
// A chat's address waits this long at most to know whether the chat is saved here, once the server has
// answered: so a saved one opens the same way each time, and storage that hangs holds up nothing.
const LOOKUP_MS = 300;
// The static page is fetched once more this long after that was cut off: a phone that changes networks drops
// what it was asking, and the page asks for it once.
const AGAIN_MS = 1000;

function isBotsPath(pathname) {
  return pathname === "/bots" || pathname.startsWith("/bots/");
}

// shellFiles are the addresses of the files that the static page html is made with, each with the hash of
// what is in it: the server answers one with that very content or not at all.
function shellFiles(html) {
  const files = [...html.matchAll(/(?:src|href)="(\/[\w.-]+\?shell=[0-9a-f]+)"/g)].map((m) => m[1]);
  // A truncated response or a proxy's error page must never displace a working app.
  if (!html.trimEnd().endsWith("</html>") || !html.includes('data-offline-shell="1"') || !files.some((f) => f.startsWith("/bots_next.js?")) ||
      !files.some((f) => f.startsWith("/bots_next.css?"))) return [];
  return files;
}

function isShellFile(url) {
  const u = new URL(url);
  return u.origin === self.location.origin && /^\/[\w.-]+$/.test(u.pathname) && u.searchParams.has("shell");
}

// Use the newest complete page. If an asset disappeared since the update,
// the previous page can still open immediately with its own files.
async function keptShell() {
  const cache = await caches.open(SHELL_CACHE);
  const [page, keys] = await Promise.all([cache.match(SHELL_PAGE), cache.keys()]);
  const have = new Set(keys.map((r) => { const u = new URL(r.url, self.location.origin); return u.pathname + u.search; }));
  const complete = async (res) => {
    if (!res) return "";
    const html = await res.text();
    const files = shellFiles(html);
    return files.length && files.every((f) => have.has(f)) ? html : "";
  };
  return (await complete(page)) || complete(await cache.match(PREVIOUS_PAGE));
}

/** @type {Promise<void> | undefined} */
let refreshing;

// refreshShell brings the static page up to date, for the next time one is opened. The page is stored last,
// once all of its files are, so what is kept is always of one version. The files of the page before stay for
// a tab that is still loading it.
function refreshShell() {
  refreshing ??= fetchShell()
    .catch(() => new Promise((r) => setTimeout(r, AGAIN_MS)).then(fetchShell))
    .catch(() => {})
    .finally(() => { refreshing = undefined; });
  return refreshing;
}

async function fetchShell() {
  const res = await fetch(SHELL_PAGE, { cache: "no-store", credentials: "omit" });
  const html = res.status === 200 && !res.redirected ? await res.text() : "";
  const files = shellFiles(html);
  if (!files.length) return;
  const cache = await caches.open(SHELL_CACHE);
  const before = await keptShell();
  if (before === html) return;
  const missing = [];
  for (const f of files) if (!(await cache.match(f))) missing.push(f);
  const got = await Promise.all(missing.map((f) => fetch(f, { credentials: "omit" })));
  if (got.some((r) => r.status !== 200 || r.redirected)) return; // another deploy meanwhile: try next time
  await Promise.all(got.map((r, i) => cache.put(missing[i], r)));
  if (before) await cache.put(PREVIOUS_PAGE, new Response(before));
  await cache.put(SHELL_PAGE, new Response(html, { headers: { "Content-Type": "text/html; charset=utf-8" } }));
  const keep = new Set([...files, ...shellFiles(before), SHELL_PAGE, PREVIOUS_PAGE, SAVED_CHATS]);
  for (const r of await cache.keys()) {
    const u = new URL(r.url, self.location.origin);
    if (!keep.has(u.pathname + u.search)) await cache.delete(r);
  }
}

// shellFile answers for a file of the static page. One that is not kept any more comes from the server, if it
// still has that version; if not, the page starts over with the server's.
async function shellFile(request) {
  const hit = await caches.match(request.url);
  if (hit) return hit;
  const res = await fetch(request);
  if (res.status !== 404 || new URL(request.url).pathname !== "/bots_next.js") return res;
  await caches.delete(SHELL_CACHE);
  return new Response("location.reload();", { headers: { "Content-Type": "text/javascript; charset=utf-8" } });
}

async function savedChats() {
  const kept = await caches.match(SAVED_CHATS);
  if (!kept) return null;
  const saved = await kept.json().catch(() => null);
  return { chats: Array.isArray(saved?.chats) ? saved.chats : [] };
}

// isSavedChat says whether address url is a chat that saved has. At a message (?message=) it is when that is saved,
// or newer than all that is, as in a new message's notice: the app shows what is saved and goes to it once it comes.
function isSavedChat(url, saved) {
  const u = new URL(url);
  const [, , ref = "", ...rest] = u.pathname.split("/");
  if (!ref || rest.length || [...u.searchParams.keys()].some((k) => k !== "thread" && k !== "message" && k !== "find")) return false;
  const thread = (u.searchParams.get("thread") || "").toLowerCase();
  const message = u.searchParams.get("message") || "";
  const newer = (ids) => /^[1-9]\d{0,14}$/.test(message) && ids.length > 0 && ids.every((id) => id < Number(message));
  return saved.chats.some((c) => c.bots.includes(ref) && (thread ? c.thread === thread : c.main) && (!message || c.messages.includes(Number(message)) || newer(c.messages)));
}

function isProxyFailure(res) {
  if (!res || typeof res.status !== "number") return false;
  const appHeader = res.headers && typeof res.headers.get === "function" ? res.headers.get("X-Intelligence-App") : "";
  if (appHeader) return false;
  return res.status === 404 || res.status >= 500;
}

function plainOfflineResponse() {
  return new Response("Offline — Intelligence could not reach the server.", {
    status: 503,
    headers: { "Content-Type": "text/plain; charset=utf-8" },
  });
}

function isBotsURL(url) {
  try {
    return isBotsPath(new URL(url, self.location.origin).pathname);
  } catch {
    return false;
  }
}

// Give the saved messages a frame before the browser parses the app scripts.
// Stream the same HTML in two pieces. Older pages, unsupported browsers and
// offline fallbacks get it all together. Never depend on the page answering.
const starting = new Map();
function savedPage(html, client) {
  const page = html.replace('data-offline-shell="1"', 'data-offline-shell="saved"');
  const first = page.match(/<script src="\/bots_saved\.js\?shell=[0-9a-f]+"><\/script>/);
  if (!first || !client || typeof ReadableStream === "undefined") return page;
  const at = first.index + first[0].length;
  const encoder = new TextEncoder();
  return new ReadableStream({
    start(controller) {
      const resume = () => {
        clearTimeout(timer);
        starting.delete(client);
        controller.enqueue(encoder.encode(page.slice(at)));
        controller.close();
      };
      const timer = setTimeout(resume, 500);
      starting.set(client, { resume, timer });
      controller.enqueue(encoder.encode(page.slice(0, at)));
    },
    cancel() {
      clearTimeout(starting.get(client)?.timer);
      starting.delete(client);
    },
  });
}

// shellResponse is the static page, framed only by this site, as the server's pages are. saved: the server may well be there, and the app says nothing of being offline.
function shellResponse(html, saved, client = "") {
  return new Response(saved ? savedPage(html, client) : html, {
    status: 200,
    headers: {
      "Content-Type": "text/html; charset=utf-8", "Cache-Control": "no-store",
      "Content-Security-Policy": "frame-ancestors 'self'", "X-Frame-Options": "SAMEORIGIN",
    },
  });
}

function navigateBots(event, ev) {
  const network = Promise.resolve(ev.preloadResponse).then((preloaded) => preloaded || fetch(event.request));
  if (typeof caches === "undefined") {
    return network.catch(plainOfflineResponse);
  }
  return new Promise((resolve) => {
    let settled = false;
    /** @type {ReturnType<typeof setTimeout> | undefined} */
    let timer;
    const finish = (res) => {
      if (settled) return;
      settled = true;
      if (timer !== undefined) clearTimeout(timer);
      resolve(res);
    };
    const kept = Promise.all([keptShell(), savedChats()]).catch(() => /** @type {["", null]} */ (["", null]));
    kept.then(([shell, saved]) => {
      if (settled || !shell || !saved) return;
      if (isSavedChat(event.request.url, saved)) {
        // the app asks for what is new itself, so this answer is not read; the next time it opens with the version of now
        ev.waitUntil(network.then((res) => res.body?.cancel()).catch(() => {}));
        ev.waitUntil(refreshShell());
        finish(shellResponse(shell, true, ev.resultingClientId));
        return;
      }
      // Only race against the 4 s timeout when a saved offline copy actually exists on device;
      // without one, a slow (>4 s) working server must finish loading the live app.
      timer = setTimeout(() => finish(shellResponse(shell, false)), OFFLINE_NAV_TIMEOUT_MS);
    });
    // Resolve healthy online responses immediately without waiting for CacheStorage reads, but for a chat's.
    network.then(
      (res) => {
        if (!isProxyFailure(res)) {
          if (new URL(event.request.url).pathname.split("/").length !== 3) {
            finish(res);
            return;
          }
          const late = setTimeout(() => finish(res), LOOKUP_MS);
          kept.then(() => {
            clearTimeout(late);
            finish(res);
          });
          return;
        }
        kept.then(([shell]) => finish(shell ? shellResponse(shell, false) : res));
      },
      () => {
        kept.then(([shell]) => finish(shell ? shellResponse(shell, false) : plainOfflineResponse()));
      }
    );
  });
}

self.addEventListener("install", (event) => {
  const ev = /** @type {any} */ (event);
  if (typeof ev.addRoutes === "function") {
    // Route /bots navigations to fetch-event and send all other navigations directly to network so
    // non-/bots pages bypass the worker completely (1 request, no discarded navigationPreload).
    ev.waitUntil(
      Promise.resolve()
        .then(() =>
          ev.addRoutes([
            { condition: { requestMode: "navigate", urlPattern: { pathname: "/bots" } }, source: "fetch-event" },
            { condition: { requestMode: "navigate", urlPattern: { pathname: "/bots/*" } }, source: "fetch-event" },
            { condition: { requestMode: "navigate" }, source: "network" },
          ])
        )
        .catch(() => {})
    );
  }
  // A device with saved chats has the static page before this version of the worker answers for it.
  if (typeof caches !== "undefined") {
    ev.waitUntil(savedChats().then((saved) => (saved ? refreshShell() : undefined)).catch(() => {}));
  }
  self.skipWaiting();
});

// The app asks for the static page to be kept, once it has nothing better to do.
self.addEventListener("message", (event) => {
  const ev = /** @type {any} */ (event);
  if (ev.data?.type === "confirm-card-close") ev.waitUntil(confirmCardClose());
  if (ev.data?.type === "start-app") starting.get(ev.source?.id)?.resume();
  if (ev.data?.type === "shell" && typeof caches !== "undefined") ev.waitUntil(refreshShell());
});

// A page can be newer than its controller. The worker itself confirms
// the capability, for the device already subscribed to this account.
const worker = /** @type {ServiceWorkerGlobalScope} */ (/** @type {unknown} */ (self));
async function confirmCardClose() {
  try {
    if (!worker.registration.getNotifications || !worker.registration.pushManager) return;
    const sub = await worker.registration.pushManager.getSubscription();
    if (sub) await fetch("/api/push-subscriptions/card-close", {
      method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ endpoint: sub.endpoint }),
    });
  } catch { /* Offline. The account page can ask the active worker again. */ }
}

// Navigation preload: the browser sends a page's request while this worker starts, rather than
// after, so a navigation does not wait for the worker to boot before it reaches the server.
worker.addEventListener("activate", (event) => {
  const reg = /** @type {any} */ (self).registration;
  const preload = reg && reg.navigationPreload;
  event.waitUntil(Promise.all([self.clients.claim(), confirmCardClose(), preload ? preload.enable() : Promise.resolve()]));
});

self.addEventListener("fetch", (event) => {
  const ev = /** @type {any} */ (event);
  if (event.request.mode === "navigate") {
    if (isBotsURL(ev.request.url)) {
      event.respondWith(navigateBots(event, ev));
      return;
    }
    // Fallback for browsers with navigationPreload but without static routing (addRoutes):
    // consume preloadResponse instead of discarding it and issuing a second server request.
    if (ev.preloadResponse) {
      ev.respondWith(Promise.resolve(ev.preloadResponse).then((preloaded) => preloaded || fetch(ev.request)));
    }
    return;
  }
  if (ev.request.method === "GET" && typeof caches !== "undefined" && isShellFile(ev.request.url)) {
    ev.respondWith(shellFile(ev.request));
  }
});

// pushActions keeps a payload's buttons whose URL is a same-origin API route: each is
// { action, title, url }.
function pushActions(raw) {
  if (!Array.isArray(raw)) return [];
  return raw
    .filter(
      (a) =>
        a &&
        typeof a.action === "string" &&
        a.action &&
        typeof a.title === "string" &&
        a.title &&
        typeof a.url === "string" &&
        a.url.startsWith("/api/")
    )
    .map((a) => ({ action: a.action, title: a.title, url: a.url }));
}

// goneTo asks an open Bots window (ts/bots_next/engine.ts) to go to a Bots path itself, which keeps
// what is on it, and says whether it did. A window's url may be where it was loaded, not where it
// has gone to since, so it cannot be asked of the browser.
function goneTo(client, path) {
  if (!isBotsPath(path.split(/[?#]/)[0]) || !isBotsPath(new URL(client.url).pathname) || !client.postMessage) return Promise.resolve(false);
  return new Promise((resolve) => {
    const channel = new MessageChannel();
    channel.port1.onmessage = () => resolve(true);
    setTimeout(() => resolve(false), 1000);
    client.postMessage({ type: "open", path }, [channel.port2]);
  });
}

// openPath focuses an open Intelligence window on path, or opens one.
function openPath(raw) {
  const path = typeof raw === "string" && raw.startsWith("/") && !raw.startsWith("//") ? raw : "/";
  const target = new URL(path, self.location.origin).href;
  return self.clients.matchAll({ type: "window", includeUncontrolled: true }).then((list) => {
    for (const client of list) {
      if (client.url.startsWith(self.location.origin) && "focus" in client) {
        return client.focus().then((focused) =>
          goneTo(focused || client, path).then((there) => {
            if (!there && focused && "navigate" in focused && focused.url !== target) {
              return focused.navigate(target);
            }
            return focused;
          })
        );
      }
    }
    if (self.clients.openWindow) {
      return self.clients.openWindow(target);
    }
  });
}

// Web Push can deliver a close first. Persist keys for longer than the
// one-day push TTL, including across restarts. Keep them out of shell data.
const CARD_CACHE = "intelligence-card-notices-v1";
const CARD_INDEX = "/__closed_cards";
const closedCards = new Map();
let delivery = Promise.resolve();

async function handleCardPush(keys, key, show) {
  const cache = typeof caches !== "undefined" ? await caches.open(CARD_CACHE).catch(() => null) : null;
  const old = await cache?.match(CARD_INDEX).catch(() => null);
  const records = old ? await old.json().catch(() => ({})) : {};
  if (keys) {
    const now = Date.now();
    const cutoff = now - 2 * 86400000;
    for (const [id, time] of closedCards) if (time < cutoff) closedCards.delete(id);
    for (const id of Object.keys(records)) if (records[id] < cutoff) delete records[id];
    const exact = new Set(keys.filter((id) => typeof id === "string" && /^(event|digest):[0-9]+$/.test(id)));
    for (const id of exact) {
      records[id] = now;
      closedCards.set(id, now);
    }
    await cache?.put(CARD_INDEX, new Response(JSON.stringify(records))).catch(() => {});
    for (const notice of await worker.registration.getNotifications()) {
      if (exact.has(notice.data?.cardKey)) notice.close();
    }
    return;
  }
  if (key && (records[key] || closedCards.has(key))) return;
  if (key && worker.registration.getNotifications) {
    const visible = await worker.registration.getNotifications().catch(() => []);
    if (visible.some((notice) => notice.data?.cardKey === key)) return;
  }
  await show();
}

worker.addEventListener("push", (event) => {
  let key = "";
  /** @type {string[] | undefined} */
  let closing;
  /** @type {{title: string, body: string, url: string, tag?: string, actions: {action: string, title: string, url: string}[]}} */
  let payload = { title: "Intelligence", body: "", url: "/", actions: [] };
  if (event.data) {
    try {
      const parsed = event.data.json();
      if (parsed && typeof parsed === "object") {
        if (Array.isArray(parsed.closeCards)) closing = parsed.closeCards;
        if (typeof parsed.cardKey === "string") key = parsed.cardKey;
        payload = {
          title: typeof parsed.title === "string" && parsed.title ? parsed.title : "Intelligence",
          body: typeof parsed.body === "string" ? parsed.body : "",
          url: typeof parsed.url === "string" && parsed.url ? parsed.url : "/",
          tag: typeof parsed.tag === "string" ? parsed.tag : undefined,
          actions: pushActions(parsed.actions),
        };
      }
    } catch {
      const text = event.data.text();
      if (text) payload.body = text;
    }
  }
  const show = () => worker.registration.showNotification(payload.title, /** @type {NotificationOptions} */ ({
      body: payload.body,
      icon: "/icon-192.png",
      badge: "/notification-badge.png",
      tag: payload.tag,
      actions: payload.actions.map((a) => ({ action: a.action, title: a.title })),
      data: { url: payload.url, actions: payload.actions, ...(key ? { cardKey: key } : {}) },
    }));
  if (!closing && !key) {
    event.waitUntil(show());
    return;
  }
  delivery = delivery.catch(() => {}).then(() => handleCardPush(closing, key, show));
  event.waitUntil(delivery);
});

self.addEventListener("notificationclick", (e) => {
  const event = /** @type {any} */ (e);
  event.notification.close();
  const data = event.notification.data || {};
  const url = typeof data.url === "string" ? data.url : "/";
  const picked = event.action ? pushActions(data.actions).find((a) => a.action === event.action) : undefined;
  if (!picked) {
    event.waitUntil(openPath(url));
    return;
  }
  // An action (Retry) is a same-origin JSON route under "/api/": POST it, then open the page it
  // names (Location: the new run), or the notice's own page should it be refused.
  event.waitUntil(
    fetch(picked.url, {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: "{}",
    })
      .then((res) => openPath(res.ok ? res.headers.get("Location") || url : url))
      .catch(() => openPath(url))
  );
});

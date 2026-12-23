// Intelligence service worker: enables PWA installability, delivers Web Push notifications, and
// serves the static unauthenticated Bots shell when offline so cached chats can be read on-device.
// Never caches authenticated HTML or API responses, and never intercepts online subresource loads.

const SHELL_CACHE = "intelligence-shell-v1";
const SHELL_ASSETS = [
  "/ui.css",
  "/bots_next.css",
  "/bots_next.js",
  "/localtime.js",
];
// If the server accepts TCP but does not answer within this window, serve the cached Bots shell
// so opening the app offline or on a dead link stays under 1 s.
const OFFLINE_NAV_TIMEOUT_MS = 850;

// Minimal unauthenticated Bots shell used only when the server is unreachable. Its assets use
// ?offline=1 so this worker only intercepts subresources for the offline shell and adds 0 ms to
// online page loads. bots_next.js reads the account's device-cached chats from localStorage.
const OFFLINE_BOTS_SHELL = `<!doctype html>
<html lang="en" class="bots-next">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover, interactive-widget=resizes-content">
<meta name="theme-color" content="#ffffff" media="(prefers-color-scheme: light)">
<meta name="theme-color" content="#070809" media="(prefers-color-scheme: dark)">
<title>Bots · Intelligence</title>
<link rel="stylesheet" href="/ui.css?offline=1">
<link rel="stylesheet" href="/bots_next.css?offline=1">
<script src="/localtime.js?offline=1" defer></script>
<script src="/bots_next.js?offline=1" defer></script>
</head>
<body class="bots-next-body" data-quiet-whatsnew>
<div id="bots-next" data-offline-shell="1"></div>
</body>
</html>`;

function isBotsPath(pathname) {
  return pathname === "/bots" || pathname.startsWith("/bots/");
}

function offlineAssetPath(url) {
  try {
    const u = new URL(url, self.location.origin);
    if (u.origin === self.location.origin && u.search === "?offline=1" && SHELL_ASSETS.includes(u.pathname)) {
      return u.pathname;
    }
    return "";
  } catch {
    return "";
  }
}

function isProxyFailure(res) {
  if (!res || typeof res.status !== "number") return false;
  if (res.status >= 500) return true;
  if (res.status === 404) {
    const appHeader = res.headers && typeof res.headers.get === "function" ? res.headers.get("X-Intelligence-App") : "";
    return !appHeader;
  }
  return false;
}

function offlineShellResponse() {
  return new Response(OFFLINE_BOTS_SHELL, {
    status: 200,
    headers: { "Content-Type": "text/html; charset=utf-8" },
  });
}

function plainOfflineResponse() {
  return new Response("Offline — Intelligence could not reach the server.", {
    status: 503,
    headers: { "Content-Type": "text/plain; charset=utf-8" },
  });
}

function botsPathOf(url) {
  try {
    const pathname = new URL(url, self.location.origin).pathname;
    return isBotsPath(pathname);
  } catch {
    return false;
  }
}

function navigateBotsWithFallback(event, ev) {
  const network = Promise.resolve(ev.preloadResponse).then((preloaded) => preloaded || fetch(event.request));
  if (typeof caches === "undefined" || !botsPathOf(ev.request.url)) {
    return network.catch(plainOfflineResponse);
  }
  return Promise.all([caches.match("/bots_next.js"), caches.match("/__offline_has_copy")])
    .then(([shellHit, copyHit]) => {
      if (!shellHit) return network.catch(plainOfflineResponse);
      // Only race against the 850 ms timeout when a saved offline copy actually exists on device;
      // without one, a slow (>850 ms) working server must finish loading the live app.
      if (!copyHit) {
        return network.then(
          (res) => (isProxyFailure(res) ? offlineShellResponse() : res),
          () => offlineShellResponse()
        );
      }
      return new Promise((resolve) => {
        let settled = false;
        const finish = (res) => {
          if (settled) return;
          settled = true;
          clearTimeout(timer);
          resolve(res);
        };
        const timer = setTimeout(() => finish(offlineShellResponse()), OFFLINE_NAV_TIMEOUT_MS);
        network.then(
          (res) => finish(isProxyFailure(res) ? offlineShellResponse() : res),
          () => finish(offlineShellResponse())
        );
      });
    })
    .catch(() => network.catch(plainOfflineResponse));
}

self.addEventListener("install", () => {
  self.skipWaiting();
});

// Navigation preload: the browser sends a page's request while this worker starts, rather than
// after, so a navigation does not wait for the worker to boot before it reaches the server.
self.addEventListener("activate", (event) => {
  const reg = /** @type {any} */ (self).registration;
  const preload = reg && reg.navigationPreload;
  event.waitUntil(Promise.all([self.clients.claim(), preload ? preload.enable() : Promise.resolve()]));
});

self.addEventListener("fetch", (event) => {
  const ev = /** @type {any} */ (event);
  if (event.request.mode === "navigate") {
    event.respondWith(navigateBotsWithFallback(event, ev));
    return;
  }
  if (ev.request.method === "GET" && typeof caches !== "undefined") {
    const assetPath = offlineAssetPath(ev.request.url);
    if (assetPath) {
      ev.respondWith(caches.match(assetPath).then((hit) => hit || fetch(assetPath)));
    }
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
  const isBots = (p) => /^\/bots(\/|$)/.test(p);
  if (!isBots(path.split(/[?#]/)[0]) || !isBots(new URL(client.url).pathname) || !client.postMessage) return Promise.resolve(false);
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

self.addEventListener("push", (event) => {
  /** @type {{title: string, body: string, url: string, tag?: string, actions: {action: string, title: string, url: string}[]}} */
  let payload = { title: "Intelligence", body: "", url: "/", actions: [] };
  if (event.data) {
    try {
      const parsed = event.data.json();
      if (parsed && typeof parsed === "object") {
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
  event.waitUntil(
    self.registration.showNotification(payload.title, {
      body: payload.body,
      icon: "/icon-192.png",
      badge: "/notification-badge.png",
      tag: payload.tag,
      actions: payload.actions.map((a) => ({ action: a.action, title: a.title })),
      data: { url: payload.url, actions: payload.actions },
    })
  );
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

// Intelligence service worker: enables PWA installability and delivers Web Push notifications.
// Never caches authenticated HTML or API responses.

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
  if (event.request.mode !== "navigate") return;
  event.respondWith(
    Promise.resolve(/** @type {any} */ (event).preloadResponse)
      .then((preloaded) => preloaded || fetch(event.request))
      .catch(() =>
        new Response("Offline — Intelligence could not reach the server.", {
          status: 503,
          headers: { "Content-Type": "text/plain; charset=utf-8" },
        })
      )
  );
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

(() => {
  // internal/web/ts/lib/offline_clear.ts
  var SHELL_CACHE = "intelligence-shell-v1";
  var CACHE_PREFIX = "bots-next:cache:";
  var SIGNOUT_SENTINEL = "bots-next:signout-signal";
  var CHANNEL_NAME = "intelligence-offline";
  var LOCAL_EVENT = "intelligence:offline-cleared";
  function notifyCleared() {
    try {
      window.dispatchEvent(new CustomEvent(LOCAL_EVENT));
    } catch {}
    try {
      if (typeof BroadcastChannel !== "undefined") {
        const ch = new BroadcastChannel(CHANNEL_NAME);
        ch.postMessage({ type: "cleared" });
        ch.close();
      }
    } catch {}
    try {
      localStorage.setItem(SIGNOUT_SENTINEL, String(Date.now()));
      localStorage.removeItem(SIGNOUT_SENTINEL);
    } catch {}
  }
  async function clearOfflineData() {
    notifyCleared();
    try {
      const keys = Object.keys(localStorage).filter((k) => k.startsWith(CACHE_PREFIX));
      for (const k of keys)
        localStorage.removeItem(k);
    } catch {}
    if (typeof caches !== "undefined") {
      await caches.delete(SHELL_CACHE).catch(() => {});
    }
  }

  // internal/web/ts/api/client.ts
  class NetworkError extends Error {
    constructor(message = "No connection.", options) {
      super(message, options);
      this.name = "NetworkError";
    }
  }

  class APIError extends Error {
    status;
    statusText;
    body;
    isAppJSON;
    constructor(message, status, statusText, body, isAppJSON = true) {
      super(message);
      this.name = "APIError";
      this.status = status;
      this.statusText = statusText;
      this.body = body;
      this.isAppJSON = isAppJSON;
    }
  }
  async function fetchJSON(method, path, body, opts = {}) {
    const headers = {};
    const init = { method, headers };
    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }
    if (opts.keepalive !== undefined)
      init.keepalive = opts.keepalive;
    if (opts.credentials !== undefined)
      init.credentials = opts.credentials;
    if (opts.signal !== undefined)
      init.signal = opts.signal;
    let r;
    try {
      r = await fetch(path, init);
    } catch (err) {
      if (err instanceof Error && (err.name === "TimeoutError" || err.name === "AbortError"))
        throw err;
      throw new NetworkError("No connection.", { cause: err });
    }
    if (r.status === 401) {
      clearOfflineData();
      if (opts.redirectOnUnauthorized) {
        if (location.pathname !== "/login") {
          location.href = "/login?next=" + encodeURIComponent(location.pathname);
        }
        throw new APIError("signed out", 401, r.statusText ?? "", null, true);
      }
    }
    let rawText = "";
    let parsed = undefined;
    let parsedJSON = false;
    if (r.status !== 204) {
      if (typeof r.text === "function") {
        rawText = await r.text();
        if (rawText) {
          try {
            parsed = JSON.parse(rawText);
            parsedJSON = Boolean(parsed && typeof parsed === "object");
          } catch {
            parsed = { error: rawText };
          }
        }
      } else if (typeof r.json === "function") {
        try {
          parsed = await r.json();
          parsedJSON = Boolean(parsed && typeof parsed === "object");
        } catch {
          parsed = undefined;
        }
      }
    }
    if (!r.ok) {
      const ct = typeof r.headers?.get === "function" ? r.headers.get("Content-Type") ?? "" : "";
      const isAppJSON = parsedJSON && (ct === "" || ct.includes("application/json"));
      const obj = parsed && typeof parsed === "object" ? parsed : null;
      const msg = obj && typeof obj.error === "string" && obj.error || obj && typeof obj.message === "string" && obj.message || rawText || `${r.status} ${r.statusText ?? ""}`.trim();
      throw new APIError(msg, r.status, r.statusText ?? "", parsed ?? rawText, isAppJSON);
    }
    return parsed === undefined ? {} : parsed;
  }
  async function reportPageLoad(report) {
    await fetchJSON("POST", "/api/page-loads", report, {
      keepalive: true,
      credentials: "same-origin"
    });
  }

  // internal/web/ts/lib/pageprobes.ts
  var NOTES = "intelligence.pageProbes";
  var EVERY_MS = 200;
  var FOR_MS = 1e4;
  var START_WITHIN_MS = 2000;
  function save(notes) {
    try {
      sessionStorage.setItem(NOTES, JSON.stringify(notes));
    } catch {}
  }
  function opensPage(e) {
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey)
      return false;
    const link = e.target instanceof Element ? e.target.closest("a[href]") : null;
    if (!(link instanceof HTMLAnchorElement) || link.hasAttribute("download") || link.target && link.target !== "_self")
      return false;
    const to = new URL(link.href, location.href);
    return to.origin === location.origin && to.pathname + to.search !== location.pathname + location.search;
  }
  function probeOnLeaving() {
    let timer;
    const stop = () => clearInterval(timer);
    addEventListener("click", (e) => {
      if (!opensPage(e))
        return;
      stop();
      const notes = { at: Date.now(), probes: [] };
      const probe = async () => {
        if (Date.now() - notes.at >= FOR_MS)
          return stop();
        const note = { sent: Date.now() };
        notes.probes.push(note);
        save(notes);
        try {
          const res = await fetch("/api/page-probe", { cache: "no-store" });
          const server = Number(await res.text());
          note.back = Date.now();
          if (res.ok && server > 0)
            note.server = server;
          save(notes);
        } catch {}
      };
      timer = setInterval(() => void probe(), EVERY_MS);
      probe();
    });
    addEventListener("pagehide", stop);
  }
  function takeProbes() {
    try {
      const raw = sessionStorage.getItem(NOTES);
      if (!raw)
        return;
      sessionStorage.removeItem(NOTES);
      const notes = JSON.parse(raw);
      const start = performance.timeOrigin;
      const waited = start - notes.at;
      if (!(waited > -100 && waited < START_WITHIN_MS))
        return;
      const since = (at) => at === undefined ? null : Math.round((at - start) * 100) / 100;
      return notes.probes.map((n) => ({ sentMs: since(n.sent) ?? 0, serverAtMs: n.server ?? null, backMs: since(n.back) }));
    } catch {
      return;
    }
  }

  // internal/web/ts/lib/pagestyles.ts
  var AGAIN_MS = [500, 1000, 2000];
  function wasLost(link) {
    try {
      return !link.sheet?.cssRules;
    } catch {
      return true;
    }
  }
  function askAgain(link, [ms, ...rest]) {
    if (ms === undefined)
      return;
    setTimeout(() => {
      const next = link.cloneNode();
      next.addEventListener("error", () => {
        if (wasLost(next))
          askAgain(next, rest);
      }, { once: true });
      link.replaceWith(next);
    }, ms);
  }
  function restoreStyles(again = AGAIN_MS) {
    for (const link of document.querySelectorAll("link[rel=stylesheet]"))
      if (wasLost(link))
        askAgain(link, again);
  }

  // internal/web/ts/pageload.ts
  if (document.readyState === "complete")
    restoreStyles();
  else
    addEventListener("load", () => restoreStyles(), { once: true });
  if (document.querySelector("nav.topnav")) {
    let report = function() {
      const nav = performance.getEntriesByType && performance.getEntriesByType("navigation")[0];
      if (!nav || !nav.loadEventEnd)
        return;
      const fetchStart = nav.fetchStart || 0;
      const requestStart = nav.requestStart || 0;
      const workerStartMs = nav.workerStart > 0 ? ms(fetchStart - nav.workerStart) : 0;
      const connectMs = requestStart > 0 ? ms(requestStart - fetchStart) : null;
      const serverWaitMs = requestStart > 0 ? ms(nav.responseStart - requestStart) : null;
      reportPageLoad({
        path: location.pathname,
        navigationType: nav.type || "navigate",
        ttfbMs: ms(nav.responseStart - nav.startTime),
        domContentLoadedMs: ms(nav.domContentLoadedEventEnd - nav.startTime),
        loadMs: ms(nav.loadEventEnd - nav.startTime),
        durationMs: ms(nav.duration),
        workerStartMs,
        connectMs,
        serverWaitMs,
        responseId: nav.serverTiming?.find((t) => t.name === "response")?.description || undefined,
        protocol: nav.nextHopProtocol || undefined,
        firstByteAgoMs: ms(performance.now() - nav.responseStart),
        probes
      }).catch(() => {});
    };
    const ms = (v) => Math.max(0, Math.round((v || 0) * 100) / 100);
    const probes = takeProbes();
    probeOnLeaving();
    const later = () => setTimeout(report, 0);
    if (document.readyState === "complete")
      later();
    else
      addEventListener("load", later, { once: true });
  }
})();

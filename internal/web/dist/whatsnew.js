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
  async function querySQL(query, opts = {}) {
    const req = opts.limit !== undefined ? { query, limit: opts.limit } : { query };
    return fetchJSON("POST", "/api/sql", req, {
      signal: opts.signal,
      redirectOnUnauthorized: opts.redirectOnUnauthorized
    });
  }
  async function querySQLRows(query, opts = {}) {
    const res = await querySQL(query, opts);
    return res.rows || [];
  }
  async function querySQLRowsOrNull(query, opts = {}) {
    try {
      return await querySQLRows(query, opts);
    } catch (err) {
      if (err instanceof APIError)
        return null;
      throw err;
    }
  }
  async function markWhatsNewSeen(ids) {
    await fetchJSON("POST", "/api/whats-new/seen", { ids });
  }

  // internal/web/ts/whatsnew.ts
  var seen = (ids) => markWhatsNewSeen(ids);
  async function unseen() {
    const rows = await querySQLRowsOrNull("SELECT id, title FROM whats_new_unseen ORDER BY released_on DESC, position").catch(() => null);
    if (!rows)
      return [];
    return rows.map((row) => ({ id: String(row[0] ?? ""), title: String(row[1] ?? "") }));
  }
  function setCount(n) {
    const dot = document.getElementById("nav-sw-whatsnew");
    if (dot) {
      dot.hidden = n === 0;
      if (n > 0)
        dot.title = n + " unseen What's New";
      else
        dot.removeAttribute("title");
    }
    const link = document.getElementById("nav-whats-new");
    const count = link?.querySelector(".unseen-count");
    if (!count)
      return;
    count.hidden = n === 0;
    count.textContent = n === 0 ? "" : String(n);
    if (n === 0)
      link.removeAttribute("aria-label");
    else
      link.setAttribute("aria-label", "What's New, " + n + " unseen");
  }
  function note(entries) {
    const top = document.querySelector("header.topbar");
    if (!top || document.querySelector(".whatsnew-note"))
      return;
    const wrap = document.createElement("div");
    wrap.className = "container";
    const box = document.createElement("div");
    box.className = "whatsnew-note";
    box.setAttribute("role", "status");
    const what = document.createElement("span");
    what.className = "what";
    const b = document.createElement("b");
    b.textContent = "New: " + entries[0].title;
    what.append(b);
    if (entries.length > 1)
      what.append(" and " + (entries.length - 1) + " more");
    const open = document.createElement("a");
    open.className = "btn sm";
    open.href = "/whats-new";
    open.textContent = "See what's new";
    const dismiss = document.createElement("button");
    dismiss.type = "button";
    dismiss.className = "btn sm ghost";
    dismiss.textContent = "Dismiss";
    dismiss.addEventListener("click", async () => {
      dismiss.disabled = true;
      try {
        await seen(entries.map((e) => e.id));
        wrap.remove();
        setCount(0);
      } catch {
        dismiss.disabled = false;
        dismiss.textContent = "Dismiss (failed, try again)";
      }
    });
    box.append(what, open, dismiss);
    wrap.append(box);
    top.after(wrap);
  }
  async function run() {
    const shown = [...document.querySelectorAll("[data-unseen]")].map((el) => el.dataset.unseen);
    if (shown.length) {
      try {
        await seen(shown);
      } catch (err) {
        console.warn(err);
      }
    }
    const left = (await unseen()).filter((e) => !shown.includes(e.id));
    setCount(left.length);
    if (left.length && location.pathname !== "/whats-new" && !document.body?.hasAttribute("data-quiet-whatsnew"))
      note(left);
  }
  if (document.readyState === "loading")
    document.addEventListener("DOMContentLoaded", run);
  else
    run();
})();

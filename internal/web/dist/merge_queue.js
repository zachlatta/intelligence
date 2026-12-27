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

  // internal/web/ts/api/mergequeue.ts
  var send = (path, body) => fetchJSON("POST", "/api/queue/" + path, body, { redirectOnUnauthorized: true });
  var stopQueue = (req) => send("stop", req);
  var startQueue = (req) => send("start", req);
  var saveQueueSettings = (req) => send("settings", req);
  var takeOutOfQueue = (run, req) => send(`items/${encodeURIComponent(run)}/remove`, req);
  var putFirstInQueue = (run) => send(`items/${encodeURIComponent(run)}/prioritize`, {});

  // internal/web/ts/lib/mergequeue.ts
  function parseNames(text) {
    return text.split(/[\s,]+/).filter((name) => name !== "");
  }
  function mountMergeQueue(root, saved, ask = (q) => prompt(q)) {
    const progress = root.querySelector("#queue-progress");
    async function run(control, work) {
      control.disabled = true;
      if (progress) {
        progress.className = "progress meta";
        progress.textContent = "Saving…";
      }
      try {
        await work();
        saved();
      } catch (err) {
        if (progress) {
          progress.className = "progress warn";
          progress.textContent = `Not saved: ${err instanceof Error ? err.message : String(err)}`;
        }
        control.disabled = false;
      }
    }
    const on = (scope, act, work) => {
      const button = scope.querySelector(`[data-act="${act}"]`);
      button?.addEventListener("click", () => {
        const doing = work();
        if (doing)
          run(button, () => doing);
      });
    };
    for (const card of root.querySelectorAll("[data-queue]")) {
      const repo = card.dataset.queue ?? "";
      on(card, "stop", () => {
        const why = ask("Why stop the queue?");
        return why === null ? null : stopQueue({ repo, why });
      });
      on(card, "start", () => startQueue({ repo }));
    }
    for (const item of root.querySelectorAll("[data-change]")) {
      const id = item.dataset.change ?? "";
      on(item, "remove", () => {
        const why = ask("Why take this change out? Its run and its sign-off stay as they are.");
        return why === null ? null : takeOutOfQueue(id, { why });
      });
      on(item, "undo", () => takeOutOfQueue(id, { undo: true }));
      on(item, "first", () => putFirstInQueue(id));
    }
    for (const card of root.querySelectorAll("[data-queue-settings]")) {
      const form = card.querySelector("form");
      const button = form?.querySelector("button[type=submit]");
      if (!form || !button)
        continue;
      form.addEventListener("submit", (event) => {
        event.preventDefault();
        const value = (name) => form.querySelector(`[name="${name}"]`)?.value ?? "";
        const edits = (role) => {
          const input = form.querySelector(`[name="${role}"]`);
          return input && input.value !== input.defaultValue ? parseNames(input.value) : undefined;
        };
        const stop = edits("stop");
        const reorder = edits("reorder");
        const names = new Set([...stop ?? [], ...reorder ?? []]);
        const options = Array.from(root.querySelectorAll("#queue-bots option"));
        const ids = Object.fromEntries(options.filter((option) => names.has(option.value)).map((option) => [option.value, option.dataset.id ?? ""]));
        run(button, () => saveQueueSettings({
          repo: card.dataset.queueSettings ?? "",
          mode: value("mode"),
          ...stop ? { stopBotSlugs: stop } : {},
          ...reorder ? { reorderBotSlugs: reorder } : {},
          ...stop || reorder ? { botIds: ids } : {}
        }));
      });
    }
  }

  // internal/web/ts/merge_queue.ts
  mountMergeQueue(document, () => location.reload());
})();

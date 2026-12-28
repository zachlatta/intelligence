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
  var checkReleaseLogin = (repo) => send("check-login", { repo });
  var resolveStuckRelease = (train) => send(`trains/${encodeURIComponent(train)}/resolve`, {});
  var takeOutOfQueue = (run, req) => send(`items/${encodeURIComponent(run)}/remove`, req);
  var putFirstInQueue = (run) => send(`items/${encodeURIComponent(run)}/prioritize`, {});

  // internal/web/ts/lib/mergequeue.ts
  function parseNames(text) {
    return text.split(/[\s,]+/).filter((name) => name !== "");
  }
  function mountMergeQueue(root, saved, ask = (q) => prompt(q)) {
    const progress = root.querySelector("#queue-progress");
    const say = (out, kind, text) => {
      if (!out)
        return;
      out.className = `progress ${kind}`.trim();
      out.textContent = text;
    };
    async function run(control, work, out = null) {
      control.disabled = true;
      say(out ?? progress, "meta", out ? "Working…" : "Saving…");
      try {
        await work();
        saved();
      } catch (err) {
        const why = err instanceof Error ? err.message : String(err);
        say(out ?? progress, "warn", out ? why : `Not saved: ${why}`);
        control.disabled = false;
      }
    }
    const on = (scope, act, work, out = null) => {
      const button = scope.querySelector(`[data-act="${act}"]`);
      button?.addEventListener("click", () => {
        const doing = work();
        if (doing)
          run(button, () => doing, out);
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
    for (const box of root.querySelectorAll("[data-resolve]")) {
      on(box, "resolve", () => resolveStuckRelease(box.dataset.resolve ?? ""), box.querySelector("[data-result]"));
    }
    for (const box of root.querySelectorAll("[data-clear]")) {
      const form = box.querySelector("form");
      const button = form?.querySelector("button[type=submit]");
      const out = box.querySelector("[data-result]");
      if (!form || !button)
        continue;
      form.addEventListener("submit", (event) => {
        event.preventDefault();
        if (button.disabled)
          return;
        const resolution = form.querySelector('[name="why"]')?.value.trim() ?? "";
        if (resolution === "") {
          say(out, "warn", "Write why it can be cleared.");
          return;
        }
        const { repo = "", clear: resolveLease = "", tip: observedTip = "" } = box.dataset;
        run(button, () => saveQueueSettings({ repo, resolveLease, observedTip, sendersDrained: true, resolution }), out);
      });
    }
    for (const card of root.querySelectorAll("[data-queue-mode]")) {
      const repo = card.dataset.queueMode ?? "";
      const out = card.querySelector("[data-result]");
      on(card, "mode-off", () => saveQueueSettings({ repo, mode: "off" }), out);
      on(card, "mode-shadow", () => saveQueueSettings({ repo, mode: "shadow" }), out);
      const check = async () => {
        const found = await checkReleaseLogin(repo);
        say(out, found.ok ? "" : "warn", found.ok ? "The release login has what it needs." : found.reason ?? "The release login does not work.");
      };
      on(card, "check-login", check, out);
      const panel = card.querySelector("[data-land-panel]");
      const land = card.querySelector('[data-act="mode-land"]');
      const form = panel?.querySelector("form");
      const password = form?.querySelector('[name="password"]');
      const confirm = form?.querySelector("button[type=submit]");
      land?.addEventListener("click", () => {
        if (!panel)
          return;
        panel.hidden = !panel.hidden;
        land.setAttribute("aria-expanded", String(!panel.hidden));
        if (password && panel.hidden)
          password.value = "";
        else
          password?.focus();
      });
      if (!form || !password || !confirm)
        continue;
      form.addEventListener("submit", (event) => {
        event.preventDefault();
        if (confirm.disabled)
          return;
        const typed = password.value;
        password.value = "";
        if (typed === "") {
          say(out, "warn", "Type your password.");
          return;
        }
        run(confirm, () => saveQueueSettings({ repo, mode: "land", password: typed, landBinding: form.dataset.binding ?? "" }), out);
      });
    }
    for (const card of root.querySelectorAll("[data-queue-hosts]")) {
      const form = card.querySelector("form");
      const button = form?.querySelector("button[type=submit]");
      const out = card.querySelector("[data-result]");
      if (!form || !button)
        continue;
      form.addEventListener("submit", (event) => {
        event.preventDefault();
        const inputs = Array.from(form.querySelectorAll("input"));
        if (inputs.every((input) => input.value === input.defaultValue)) {
          say(out, "", "Nothing changed.");
          return;
        }
        const hosts = new Map;
        for (const row of form.querySelectorAll("[data-hosts]")) {
          const release = row.querySelector('[name="release"]')?.value.trim() ?? "";
          const runs = parseNames(row.querySelector('[name="runs"]')?.value ?? "");
          if (runs.length === 0)
            continue;
          if (release === "") {
            say(out, "warn", `Name the release host that may test runs from ${runs.join(", ")}.`);
            return;
          }
          hosts.set(release, [...hosts.get(release) ?? [], ...runs]);
        }
        run(button, () => saveQueueSettings({ repo: card.dataset.queueHosts ?? "", unwalledHostAllowlist: Object.fromEntries(hosts) }), out);
      });
    }
    for (const card of root.querySelectorAll("[data-queue-settings]")) {
      const form = card.querySelector("form");
      const button = form?.querySelector("button[type=submit]");
      if (!form || !button)
        continue;
      form.addEventListener("submit", (event) => {
        event.preventDefault();
        const edits = (role) => {
          const input = form.querySelector(`[name="${role}"]`);
          return input && input.value !== input.defaultValue ? parseNames(input.value) : undefined;
        };
        const stop = edits("stop");
        const reorder = edits("reorder");
        if (!stop && !reorder) {
          say(progress, "", "Nothing changed.");
          return;
        }
        const names = new Set([...stop ?? [], ...reorder ?? []]);
        const options = Array.from(root.querySelectorAll("#queue-bots option"));
        const ids = Object.fromEntries(options.filter((option) => names.has(option.value)).map((option) => [option.value, option.dataset.id ?? ""]));
        run(button, () => saveQueueSettings({
          repo: card.dataset.queueSettings ?? "",
          ...stop ? { stopBotSlugs: stop } : {},
          ...reorder ? { reorderBotSlugs: reorder } : {},
          botIds: ids
        }));
      });
    }
  }

  // internal/web/ts/merge_queue.ts
  mountMergeQueue(document, () => location.reload());
})();

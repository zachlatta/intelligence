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

  // internal/web/ts/api/devboxes.ts
  var OPTS = { redirectOnUnauthorized: true };
  function saveDevboxSpendLimit(limit, req) {
    return fetchJSON("PUT", `/api/devbox/spend-limits/${encodeURIComponent(limit)}`, req, OPTS);
  }

  // internal/web/ts/lib/spendlimits.ts
  function parseUSD(text) {
    const t = text.trim();
    if (t === "")
      return null;
    const m = /^\$?((?:\d+|\d{1,3}(?:,\d{3})+)?(?:\.\d{1,2})?)$/.exec(t);
    const v = m?.[1] ? Number(m[1].replaceAll(",", "")) : NaN;
    if (!Number.isFinite(v))
      return "Give an amount in dollars, such as 25 or 12.50.";
    if (v <= 0)
      return "Give an amount in dollars above $0. Empty the field for the server's value.";
    return v;
  }
  function usd(v) {
    return "$" + v.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  }
  function largeRaise(err) {
    if (!(err instanceof APIError) || err.status !== 409)
      return null;
    const body = err.body;
    return body?.confirmNeeded ? body : null;
  }
  function mountLimit(form, saved) {
    const limit = form.dataset.limit ?? "";
    const input = form.querySelector('input[name="usd"]');
    const ask = form.querySelector(".limit-confirm");
    const askText = form.querySelector("[data-confirm-text]");
    const progress = form.querySelector(".progress");
    if (!input || !ask || !askText || !progress)
      return;
    const before = input.value;
    let asked = null;
    const say = (text, kind) => {
      progress.textContent = text;
      progress.className = kind ? `progress ${kind}` : "progress";
    };
    const drop = () => {
      asked = null;
      ask.hidden = true;
    };
    const buttons = (disabled) => {
      for (const b of form.querySelectorAll("button"))
        b.disabled = disabled;
    };
    const send = async (amount, confirm) => {
      drop();
      say("Saving…", "meta");
      buttons(true);
      try {
        await saveDevboxSpendLimit(limit, confirm ? { usd: amount, confirm } : { usd: amount });
        saved();
      } catch (err) {
        const raise = largeRaise(err);
        if (raise) {
          asked = { usd: amount };
          askText.textContent = `This raises the limit from ${usd(raise.fromUsd)} to ${usd(raise.toUsd)}. Are you sure?`;
          ask.hidden = false;
          say("", "");
        } else {
          say(err instanceof Error ? err.message.trim() : String(err), "warn");
        }
      } finally {
        buttons(false);
      }
    };
    form.addEventListener("submit", (e) => {
      e.preventDefault();
      const amount = parseUSD(input.value);
      if (typeof amount === "string") {
        drop();
        say(amount, "warn");
        return;
      }
      send(amount, false);
    });
    input.addEventListener("input", drop);
    form.addEventListener("click", (e) => {
      const act = e.target?.closest("[data-act]")?.dataset.act;
      if (act === "clear")
        send(null, false);
      if (act === "confirm" && asked)
        send(asked.usd, true);
      if (act === "cancel") {
        drop();
        input.value = before;
      }
    });
  }

  // internal/web/ts/settings.ts
  for (const form of document.querySelectorAll("form[data-limit]")) {
    mountLimit(form, () => location.reload());
  }
})();

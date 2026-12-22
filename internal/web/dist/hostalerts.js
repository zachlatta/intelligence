(() => {
  // internal/web/ts/api/client.ts
  class APIError extends Error {
    status;
    statusText;
    body;
    constructor(message, status, statusText, body) {
      super(message);
      this.name = "APIError";
      this.status = status;
      this.statusText = statusText;
      this.body = body;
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
    const r = await fetch(path, init);
    if (r.status === 401 && opts.redirectOnUnauthorized) {
      if (location.pathname !== "/login") {
        location.href = "/login?next=" + encodeURIComponent(location.pathname);
      }
      throw new APIError("signed out", 401, r.statusText ?? "", null);
    }
    let rawText = "";
    let parsed = undefined;
    if (r.status !== 204) {
      if (typeof r.text === "function") {
        rawText = await r.text();
        if (rawText) {
          try {
            parsed = JSON.parse(rawText);
          } catch {
            parsed = { error: rawText };
          }
        }
      } else if (typeof r.json === "function") {
        try {
          parsed = await r.json();
        } catch {
          parsed = undefined;
        }
      }
    }
    if (!r.ok) {
      const obj = parsed && typeof parsed === "object" ? parsed : null;
      const msg = obj && typeof obj.error === "string" && obj.error || obj && typeof obj.message === "string" && obj.message || rawText || `${r.status} ${r.statusText ?? ""}`.trim();
      throw new APIError(msg, r.status, r.statusText ?? "", parsed ?? rawText);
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

  // internal/web/ts/hostalerts.ts
  var el = (tag, cls, text) => {
    const e = document.createElement(tag);
    if (cls)
      e.className = cls;
    if (text !== undefined)
      e.textContent = text;
    return e;
  };
  var when = (iso) => {
    const d = new Date(iso);
    return isNaN(d) ? "" : d.toLocaleString([], { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
  };
  var span = (ms) => {
    const m = Math.max(0, Math.floor(ms / 60000));
    return m < 60 ? m + " min" : Math.floor(m / 60) + " h" + (m % 60 ? " " + m % 60 + " min" : "");
  };
  function note(a) {
    const box = el("div", "login-alert broken host-silent");
    box.setAttribute("role", "alert");
    const what = el("div", "what");
    const link = el("a", "", a.host);
    link.href = "/hosts/" + encodeURIComponent(a.host);
    const head = el("b");
    head.append(link, " stopped reporting");
    what.append(head);
    what.append(" " + span(Date.now() - Date.parse(a.last_seen)) + " ago (last heard " + when(a.last_seen) + "). ");
    what.append(a.active_runs === 1 ? "1 run is waiting on it. " : (a.active_runs || "No") + " runs are waiting on it. ");
    if (a.oom_kills > 0) {
      what.append("Last recorded: " + a.oom_kills + (a.oom_kills === 1 ? " OOM kill" : " OOM kills") + (a.last_oom_at ? " up to " + when(a.last_oom_at) : "") + (a.oom_comms ? " (" + a.oom_comms + ")" : "") + ". ");
    } else {
      what.append("No OOM kills recorded. ");
    }
    if (a.notify) {
      if (a.alert_sent_at)
        what.append(el("span", "story", "You were sent a phone notification " + when(a.alert_sent_at) + "."));
      else if (a.alert_error)
        what.append(el("span", "story", "The phone notification failed: " + a.alert_error));
    }
    box.append(what);
    return box;
  }
  async function run() {
    const rows = await querySQLRowsOrNull(`SELECT host, last_seen, opened_at, active_runs, oom_kills, last_oom_at, oom_comms, notify,
      alert_sent_at, alert_error FROM host_silence_current ORDER BY last_seen`);
    if (!rows || !rows.length)
      return;
    const top = document.querySelector("header.topbar");
    if (!top || document.querySelector(".host-alerts"))
      return;
    const keys = ["host", "last_seen", "opened_at", "active_runs", "oom_kills", "last_oom_at", "oom_comms", "notify", "alert_sent_at", "alert_error"];
    const wrap = el("div", "container host-alerts");
    for (const row of rows)
      wrap.append(note(Object.fromEntries(keys.map((k, i) => [k, row[i]]))));
    top.after(wrap);
    if (!document.title.startsWith("⚠"))
      document.title = "⚠ Host silent · " + document.title;
  }
  if (document.readyState === "loading")
    document.addEventListener("DOMContentLoaded", () => run().catch(console.warn));
  else
    run().catch(console.warn);
})();

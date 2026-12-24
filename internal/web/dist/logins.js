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
  async function resolveLoginIncident(incidentId, note) {
    await fetchJSON("POST", `/api/login-incidents/${encodeURIComponent(String(incidentId))}/resolve`, { note });
  }

  // internal/web/ts/logins.ts
  var sql = (query) => querySQLRowsOrNull(query);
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
  var DISMISSED = "login-alerts-dismissed";
  function alertKey(a) {
    const ends = Math.round(Date.parse(a.expires_at) / 3600000);
    return JSON.stringify([a.kind, a.host, a.provider, a.login, a.incident_id ? "incident " + a.incident_id : "ends " + (ends || "")]);
  }
  function dismissed() {
    try {
      const kept = JSON.parse(localStorage.getItem(DISMISSED) ?? "[]");
      return Array.isArray(kept) ? kept.filter((k) => typeof k === "string") : [];
    } catch {
      return [];
    }
  }
  function keepDismissed(keys) {
    try {
      localStorage.setItem(DISMISSED, JSON.stringify(keys));
    } catch {}
  }
  var plural = (n, one, many) => n + " " + (n === 1 ? one : many);
  var providerNames = { claude: "Claude", codex: "Codex", muse: "Muse", antigravity: "Antigravity" };
  var providerName = (p) => providerNames[p] || p;
  function story(a) {
    if (!a.interrupted)
      return a.source === "meter" ? "The host's meter says it has no working sign-in; no agent has hit it yet." : "";
    const parts = [];
    if (a.recovered)
      parts.push(a.recovered + " resumed on a working login");
    if (a.waiting)
      parts.push(a.waiting + " waiting for a working login");
    if (a.stuck)
      parts.push(a.stuck + " left for you to resume");
    return plural(a.interrupted, "agent turn", "agent turns") + " failed on it" + (parts.length ? ": " + parts.join(", ") + "." : ".");
  }
  function note(a) {
    const broken = a.kind === "broken";
    const box = el("div", "login-alert " + (broken ? "broken" : "expiring"));
    box.setAttribute("role", broken ? "alert" : "status");
    const what = el("div", "what");
    const where = a.host === "broker" && a.source === "broker" ? " held by the subscription broker" : " on " + a.host;
    const head = el("b", "", broken ? providerName(a.provider) + " login " + a.label + where + " stopped working" : providerName(a.provider) + " login " + a.label + where + " ends " + when(a.expires_at));
    what.append(head);
    if (broken)
      what.append(" since " + when(a.since) + ": " + (a.reason === "login_expired" ? "its sign-in expired." : a.reason === "logged_out" ? "the host is signed out of it." : "the provider refused it."));
    else
      what.append(". Renew it before then, or every agent using it stops.");
    const s = broken ? story(a) : "";
    if (s)
      what.append(el("span", "story", " " + s));
    const how = el("details", "fix");
    how.append(el("summary", "", "How to fix"), el("p", "", a.fix));
    if (a.command) {
      const pre = el("pre", "cmd");
      pre.append(el("code", "", a.command));
      how.append(pre);
    }
    if (broken && a.message)
      how.append(el("p", "said", (a.source === "meter" ? "The host's meter said: " : "The provider said: ") + a.message));
    what.append(how);
    box.append(what);
    const cmd = a.command;
    if (cmd) {
      const label = a.first_step ? "Copy first step" : "Copy command";
      const copy = el("button", "btn sm", label);
      if (a.first_step)
        copy.title = "Only the first step: see How to fix";
      copy.type = "button";
      copy.addEventListener("click", async () => {
        try {
          await navigator.clipboard.writeText(cmd);
          copy.textContent = "Copied";
        } catch {
          copy.textContent = cmd;
        }
      });
      box.append(copy);
    }
    if (broken && a.incident_id) {
      const incidentId = a.incident_id;
      const fixed = el("button", "btn sm ghost", "Mark fixed");
      fixed.type = "button";
      fixed.title = "You signed it in again: resume what waited for it";
      fixed.addEventListener("click", async () => {
        fixed.disabled = true;
        try {
          await resolveLoginIncident(incidentId, "marked fixed from " + location.pathname);
          box.remove();
        } catch {
          fixed.disabled = false;
          fixed.textContent = "Mark fixed (failed, try again)";
        }
      });
      box.append(fixed);
    }
    const dismiss = el("button", "btn sm ghost", "Dismiss");
    dismiss.type = "button";
    dismiss.title = "Hide this note in this browser. The login is not changed; a new problem with it shows again.";
    dismiss.addEventListener("click", () => {
      const key = alertKey(a);
      keepDismissed([...dismissed().filter((k) => k !== key), key]);
      const wrap = box.parentElement;
      box.remove();
      if (!wrap?.querySelector(".login-alert.broken") && document.title.startsWith(BROKEN_TITLE)) {
        document.title = document.title.slice(BROKEN_TITLE.length);
      }
      if (!wrap?.childElementCount)
        wrap?.remove();
    });
    box.append(dismiss);
    return box;
  }
  var BROKEN_TITLE = "⚠ Login broken · ";
  async function alerts() {
    const rows = await sql(`SELECT kind, incident_id, host, provider, login, label, reason, message, fix, command, first_step, source,
    since, expires_at, interrupted, waiting, recovered, stuck FROM login_alerts ORDER BY kind, since`);
    if (!rows)
      return;
    const keys = [
      "kind",
      "incident_id",
      "host",
      "provider",
      "login",
      "label",
      "reason",
      "message",
      "fix",
      "command",
      "first_step",
      "source",
      "since",
      "expires_at",
      "interrupted",
      "waiting",
      "recovered",
      "stuck"
    ];
    const all = rows.map((row) => Object.fromEntries(keys.map((k, i) => [k, row[i]])));
    const kept = dismissed();
    const current = new Set(all.map(alertKey));
    const hidden = kept.filter((k) => current.has(k));
    if (hidden.length < kept.length)
      keepDismissed(hidden);
    const shown = all.filter((a) => !hidden.includes(alertKey(a)));
    if (!shown.length)
      return;
    const top = document.querySelector("header.topbar");
    if (!top || document.querySelector(".login-alerts"))
      return;
    const wrap = el("div", "container login-alerts");
    wrap.append(...shown.map(note));
    top.after(wrap);
    if (shown.some((a) => a.kind === "broken") && !document.title.startsWith("⚠"))
      document.title = BROKEN_TITLE + document.title;
  }
  var statusWords = {
    waiting: "Waiting for a working login",
    resumed: "Resumed",
    parent_notified: "Handed to its parent",
    superseded: "Carried on by itself",
    gone: "Agent gone",
    gave_up: "Gave up: resume it by hand",
    expired: "Gave up after a day"
  };
  async function history() {
    const table = document.getElementById("login-history");
    if (!table)
      return;
    const rows = await sql(`SELECT x.at, x.host, x.provider, coalesce(nullif(i.login, ''), '?'), coalesce(nullif(x.title, ''), x.agent_id),
    x.model, x.status, x.outcome, x.run_id::text, x.agent_id, i.resolved_at
    FROM agent_interruptions x LEFT JOIN login_incidents i ON i.id = x.incident_id ORDER BY x.at DESC LIMIT 50`);
    if (!rows || !rows.length)
      return;
    const body = table.querySelector("tbody");
    for (const [at, host, provider, login, who, model, status, outcome, run, agent, fixed] of rows) {
      const tr = el("tr");
      const agentCell = el("td");
      const link = el("a", "", who);
      link.href = run ? "/workflow-runs/" + encodeURIComponent(run) : "/hosts/" + encodeURIComponent(host) + "/agents/" + encodeURIComponent(agent);
      agentCell.append(link);
      if (model)
        agentCell.append(el("span", "muted", " " + provider + "/" + model));
      const st = el("td");
      st.append(el("span", "badge " + (status === "waiting" ? "orange" : status === "gave_up" || status === "expired" ? "red" : ""), statusWords[status] || status));
      if (outcome)
        st.title = outcome;
      tr.append(el("td", "", when(at)), el("td", "", host), el("td", "mono", login + (fixed ? "" : " (broken)")), agentCell, st);
      body.append(tr);
    }
    table.closest("section").hidden = false;
  }
  async function run() {
    await Promise.all([alerts().catch(console.warn), history().catch(console.warn)]);
  }
  if (document.readyState === "loading")
    document.addEventListener("DOMContentLoaded", run);
  else
    run();
})();

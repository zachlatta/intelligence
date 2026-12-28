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

  // internal/web/ts/lib/format.ts
  var escMap = {
    "&": "&amp;",
    "<": "&lt;",
    ">": "&gt;",
    '"': "&quot;",
    "'": "&#39;"
  };
  function esc(s) {
    return String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] ?? c);
  }

  // internal/web/ts/workflows_run/access.ts
  var UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
  var DURATIONS = [5, 15, 30, 60, 120, 240];
  var DEFAULT_MINUTES = 30;
  var MAX_COMMAND = 4096;
  var ended = (status) => status === "succeeded" || status === "failed" || status === "canceled";
  function newAccessState(run, title) {
    return {
      run,
      title,
      data: null,
      loaded: false,
      busy: false,
      notice: "",
      error: "",
      target: "",
      minutes: DEFAULT_MINUTES,
      mode: "exact",
      command: "",
      reason: "",
      understood: false,
      review: null,
      revoking: "",
      open: {}
    };
  }
  var when = (iso) => iso ? new Date(iso).toLocaleString() : "";
  var clock = (d) => d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  function span(minutes) {
    if (minutes >= 60 && minutes % 60 === 0)
      return minutes === 60 ? "1 hour" : `${minutes / 60} hours`;
    return minutes === 1 ? "1 minute" : `${minutes} minutes`;
  }
  function fromNow(iso, now) {
    const ms = new Date(iso).getTime() - now.getTime();
    const m = Math.max(1, Math.round(Math.abs(ms) / 60000));
    const n = m >= 120 ? `${Math.round(m / 60)} hours` : m === 1 ? "1 minute" : `${m} minutes`;
    return ms >= 0 ? `in ${n}` : `${n} ago`;
  }
  var where = (t) => `${t.login} on ${t.address}${t.port && t.port !== 22 ? ` port ${t.port}` : ""}`;
  var kindOf = (a) => a.catalog_engine === "pdw" ? "PDW" : "Proxy secret";
  function readOnlyGuaranteed(a) {
    if (a.requested_access === "read")
      return true;
    const g = a.grant_accesses ?? [];
    return (a.live_grants ?? 0) > 0 && g.length > 0 && g.every((x) => x === "read");
  }
  var mayWrite = (a) => a.catalog_engine === "pdw" && !readOnlyGuaranteed(a) && (a.live_grants ?? 0) > 0;
  function accessText(a) {
    if (a.catalog_engine !== "pdw")
      return { text: "calls to its API through the gateway", warn: false };
    if (a.requested_access === "read")
      return { text: "read-only: the run asked for read-only, and no grant widens it", warn: false };
    if (readOnlyGuaranteed(a))
      return { text: "read-only: every live grant that could cover the run is read-only", warn: false };
    if (!(a.live_grants ?? 0))
      return { text: "not decided: no live grant covers the run now, so its PDW requests are refused whatever you choose", warn: true };
    const asked = a.requested_access === "write" ? "The run asked for read and write" : "The run did not ask for read-only";
    return { text: `may include write. ${asked}, and a grant that could cover it allows write (PDW's own review still decides each change)`, warn: true };
  }
  var intoGuest = (d) => d === "exec_env" || d === "tmpfs_file";
  function oneDelivery(d) {
    if (d === "proxy")
      return "proxy: through the gateway, the value never enters the container";
    if (d === "exec_env")
      return "exec_env: the value enters the container as an environment variable";
    if (d === "tmpfs_file")
      return "tmpfs_file: the value enters the container as a file in its memory";
    return d;
  }
  function deliveryText(a) {
    const possible = a.possible_deliveries ?? [];
    const asked = a.requested_delivery ?? a.catalog_delivery ?? "";
    const warn = possible.some(intoGuest);
    if (possible.length === 1 && possible[0]) {
      const d = possible[0];
      const pinned = asked && d !== asked ? ` (the run asked for ${asked}; the grant gives ${d})` : "";
      return { text: `${oneDelivery(d)}${pinned}`, warn };
    }
    if (possible.length > 1) {
      return {
        text: `depends on which grant covers the run: ${possible.join(" or ")}${asked ? ` (the run asked for ${asked})` : ""}.${warn ? " With exec_env or tmpfs_file the value enters the container." : ""}`,
        warn
      };
    }
    return { text: asked ? `${oneDelivery(asked)}, as asked; no live grant covers the run now` : "no live grant covers the run now", warn: intoGuest(asked) };
  }
  var scopeText = (a) => a.scope === "per_use" ? "one use (asked again for every call)" : "this whole run";
  function approvalHistory(a) {
    if (a.effective_status === "run_ended") {
      return { cls: "", label: "ended", detail: "the run ended before anyone decided; nothing was approved" };
    }
    if (a.status === "denied")
      return { cls: "red", label: "denied", detail: `by ${a.decided_by} ${when(a.decided_at)}` };
    if (a.status === "approved" && a.scope === "per_use" && a.used_at) {
      return { cls: "green", label: "approved, used", detail: `by ${a.decided_by} ${when(a.decided_at)}; used ${when(a.used_at)}` };
    }
    if (a.status === "approved")
      return { cls: "green", label: "approved", detail: `by ${a.decided_by} ${when(a.decided_at)}` };
    return { cls: "orange", label: "waiting", detail: "" };
  }
  function grantHistory(g, now) {
    if (g.state === "live")
      return { cls: "green", label: "live", detail: `until ${when(g.expires_at)} (${fromNow(g.expires_at, now)})` };
    if (g.state === "expired")
      return { cls: "", label: "expired", detail: `ended ${when(g.expires_at)}` };
    if (g.revoke_reason === "run_ended")
      return { cls: "", label: "ended", detail: `with the run, ${when(g.revoked_at)}` };
    if (g.revoke_reason === "target_disabled")
      return { cls: "", label: "ended", detail: `the target was removed, ${when(g.revoked_at)}` };
    return { cls: "red", label: "revoked", detail: `revoked by ${g.revoked_by || "the owner"} ${when(g.revoked_at)}` };
  }
  var sessionEnd = {
    exit: "the command finished",
    expired: "its time ran out",
    revoked: "the grant was revoked or the run ended",
    drained: "the gateway restarted",
    error: "an error",
    client_gone: "the agent went away",
    lost: "the gateway lost it"
  };
  function accessHTML(s, now) {
    const msgs = `${s.error ? `<p class="banner" role="alert" id="run-access-error">${esc(s.error)}</p>` : ""}${s.notice ? `<p class="meta" role="status" id="run-access-status">${esc(s.notice)}</p>` : ""}`;
    if (!s.loaded || !s.data)
      return `${msgs}<p class="meta">Loading this run's access…</p>`;
    const d = s.data;
    if (!d.v2)
      return `${msgs}<p class="meta">This is a V1 run: its agents use their host's own access.</p>`;
    const over = ended(d.runStatus);
    const parts = [];
    parts.push(`<div class="ra-bar"><span class="meta">${over ? "This run has ended: nothing waits on you, and no access can be granted to it. Its history stays below." : "Nothing here is granted or decided until you choose."}</span><span class="grow"></span><button type="button" class="btn sm ghost" id="run-access-refresh"${s.busy ? " disabled" : ""}>Refresh</button></div>`);
    parts.push(msgs);
    const waiting = d.approvals.filter((a) => a.actionable);
    const decided = d.approvals.filter((a) => !a.actionable);
    parts.push(`<h3 class="ra-h">Waiting for your approval</h3>`);
    if (!waiting.length) {
      parts.push(`<p class="meta" id="run-access-none-waiting">${over ? "Nothing: the run has ended." : "No PDW or proxy secret approval is waiting."}</p>`);
    } else {
      parts.push(`<ul class="ra-list" id="run-access-waiting">${waiting.map((a) => `<li class="ra-item" data-approval="${esc(a.id)}">
  <div class="ra-line"><span class="badge orange">waiting</span><span class="badge">${esc(kindOf(a))}</span><b class="mono">${esc(a.catalog_name)}</b><span class="meta">asked ${esc(when(a.requested_at))}</span></div>
  <dl class="ra-facts">
    <dt>Run</dt><dd>${esc(s.title || s.run)} <span class="meta mono">${esc(s.run.slice(0, 8))}</span></dd>
    <dt>Scope</dt><dd>${esc(scopeText(a))}</dd>
    <dt>Access</dt><dd${accessText(a).warn ? ' class="ra-warn"' : ""}>${esc(accessText(a).text)}</dd>
    <dt>Delivery</dt><dd${deliveryText(a).warn ? ' class="ra-warn"' : ""}>${esc(deliveryText(a).text)}</dd>
    ${a.why ? `<dt>Why</dt><dd>${esc(a.why)}</dd>` : ""}
    ${a.cost_estimate ? `<dt>Cost</dt><dd>${esc(a.cost_estimate)}</dd>` : ""}
  </dl>
  <div class="ra-actions"><button type="button" class="btn sm primary" data-approve="${esc(a.id)}"${s.busy ? " disabled" : ""}>${a.scope === "per_use" ? "Approve one use" : mayWrite(a) ? "Approve PDW for this run (may include write)" : `Approve ${esc(kindOf(a))} for this run`}</button><button type="button" class="btn sm ghost" data-deny="${esc(a.id)}"${s.busy ? " disabled" : ""}>Deny</button></div>
</li>`).join("")}</ul><p class="hint">After you approve, the agent may need to retry the request that was refused.</p>`);
    }
    parts.push(`<h3 class="ra-h">SSH</h3>`);
    const live = d.grants.filter((g) => g.state === "live");
    if (live.length) {
      parts.push(`<ul class="ra-list" id="run-access-live-grants">${live.map((g) => {
        const h = grantHistory(g, now);
        const confirming = s.revoking === g.id;
        return `<li class="ra-item" data-grant="${esc(g.id)}">
  <div class="ra-line"><span class="badge ${h.cls}">${esc(h.label)}</span><b class="mono">${esc(g.target)}</b><span class="meta">${esc(h.detail)}</span></div>
  <dl class="ra-facts">
    <dt>Where</dt><dd class="mono">${esc(where(g))}</dd>
    <dt>Command</dt><dd>${g.command ? `exactly <code class="ra-cmd">${esc(g.command)}</code>` : `<b>any command</b> (unrestricted)`}</dd>
    <dt>Sessions</dt><dd>${g.sessions} so far${g.open_sessions ? `, <b>${g.open_sessions} open</b>` : ""}</dd>
    <dt>Granted</dt><dd>by ${esc(g.granted_by)} ${esc(when(g.granted_at))}${g.reason ? ` · ${esc(g.reason)}` : ""}</dd>
  </dl>
  ${confirming ? `<div class="ra-confirm" role="group" aria-label="Confirm revocation"><p>Revoke this grant now? Its open sessions end at once, and the run's next <code>intelligence ssh ${esc(g.target)}</code> is refused.</p><div class="ra-actions"><button type="button" class="btn sm danger" data-revoke-confirm="${esc(g.id)}"${s.busy ? " disabled" : ""}>Revoke access</button><button type="button" class="btn sm ghost" data-revoke-cancel>Keep it</button></div></div>` : over ? "" : `<div class="ra-actions"><button type="button" class="btn sm" data-revoke="${esc(g.id)}"${s.busy ? " disabled" : ""}>Revoke</button></div>`}
</li>`;
      }).join("")}</ul>`);
    } else {
      parts.push(`<p class="meta" id="run-access-no-live-grant">This run has no live SSH grant.</p>`);
    }
    if (!over)
      parts.push(grantFormHTML(s, d, now));
    const pastGrants = d.grants.filter((g) => g.state !== "live");
    if (decided.length || pastGrants.length || d.sessions.length) {
      parts.push(`<details class="ra-history" id="run-access-history"${over ? " open" : ""}><summary><h3 class="ra-h">History</h3><span class="meta">${decided.length + pastGrants.length} decisions and grants, ${d.sessions.length} SSH sessions</span></summary>`);
      if (decided.length) {
        parts.push(`<ul class="ra-list ra-past">${decided.map((a) => {
          const h = approvalHistory(a);
          return `<li data-approval="${esc(a.id)}"><span class="badge ${h.cls}">${esc(h.label)}</span> <span class="badge">${esc(kindOf(a))}</span> <b class="mono">${esc(a.catalog_name)}</b> <span class="meta">${esc(a.scope === "per_use" ? "one use" : "this run")} · ${esc(h.detail)}</span></li>`;
        }).join("")}</ul>`);
      }
      if (pastGrants.length) {
        parts.push(`<ul class="ra-list ra-past">${pastGrants.map((g) => {
          const h = grantHistory(g, now);
          return `<li data-grant="${esc(g.id)}"><span class="badge ${h.cls}">${esc(h.label)}</span> <span class="badge">SSH</span> <b class="mono">${esc(g.target)}</b> <span class="meta">${g.command ? "one exact command" : "any command"} · granted by ${esc(g.granted_by)} ${esc(when(g.granted_at))} · ${esc(h.detail)} · ${g.sessions} sessions</span></li>`;
        }).join("")}</ul>`);
      }
      if (d.sessions.length) {
        parts.push(`<p class="meta" style="margin:.5rem 0 .2rem">SSH sessions (never their commands, input or output):</p><ul class="ra-list ra-past" id="run-access-sessions">${d.sessions.map((x) => `<li><span class="badge ${x.ended_at ? "" : "green"}">${x.ended_at ? "ended" : "open"}</span> <b class="mono">${esc(x.target)}</b> <span class="meta">started ${esc(when(x.started_at))} · ${x.command_match === "pinned" ? "the grant's command" : "an unpinned command"}, ${x.command_bytes} bytes${x.ended_at ? ` · ended ${esc(when(x.ended_at))}: ${esc(sessionEnd[x.end_reason] ?? x.end_reason)}${x.exit_status !== null ? `, exit ${x.exit_status}` : ""}` : ` · ends by ${esc(when(x.expires_at))}`}</span></li>`).join("")}</ul>`);
      }
      parts.push(`</details>`);
    }
    parts.push(helpHTML());
    return parts.join("");
  }
  function grantFormHTML(s, d, now) {
    if (!d.targets.length) {
      return `<p class="hint" id="run-access-no-targets">No SSH target is set up for this account, so there is nothing to grant. An operator adds one first (README, SSH access (V2)).</p>`;
    }
    if (s.review) {
      const r = s.review;
      const until = new Date(now.getTime() + r.minutes * 60000);
      const session = Math.round(r.target.max_session_seconds / 60);
      return `<div class="ra-review" id="run-access-review" role="group" aria-labelledby="run-access-review-h">
  <h4 id="run-access-review-h">Confirm this SSH grant</h4>
  <dl class="ra-facts">
    <dt>Who</dt><dd>this run, <b>${esc(s.title || s.run)}</b> <span class="meta mono">${esc(s.run.slice(0, 8))}</span>: its agents, through the gateway. No key enters its container.</dd>
    <dt>Where</dt><dd><b class="mono">${esc(r.target.name)}</b>, <span class="mono">${esc(where(r.target))}</span></dd>
    <dt>Duration</dt><dd>${esc(span(r.minutes))}, until about ${esc(clock(until))} (counted from when you grant); each session at most ${esc(span(session))}. It ends sooner if you revoke it or the run ends.</dd>
    <dt>Command</dt><dd>${r.mode === "exact" ? `exactly <code class="ra-cmd">${esc(r.command)}</code>, nothing else` : `<b class="ra-warn">any command</b> (unrestricted)`}</dd>
    ${r.reason ? `<dt>Reason</dt><dd>${esc(r.reason)}</dd>` : ""}
  </dl>
  ${r.mode === "any" ? `<p class="banner" id="run-access-any-warning"><b>Unrestricted.</b> Until it ends, this run's agents can run any command as <span class="mono">${esc(r.target.login)}</span> on ${esc(r.target.name)}, and what a command starts outside its session can outlast it.</p>` : ""}
  <div class="ra-actions"><button type="button" class="btn sm primary" id="run-access-grant"${s.busy ? " disabled" : ""}>Grant SSH access</button><button type="button" class="btn sm ghost" id="run-access-back"${s.busy ? " disabled" : ""}>Back</button></div>
</div>`;
    }
    const options = d.targets.map((t) => `<option value="${esc(t.id)}"${t.id === s.target ? " selected" : ""}>${esc(t.name)} (${esc(where(t))})</option>`).join("");
    const durations = DURATIONS.map((m) => `<option value="${m}"${m === s.minutes ? " selected" : ""}>${esc(span(m))}</option>`).join("");
    return `<details class="ra-grant" id="run-access-grant-form"${s.target || s.command || s.mode === "any" ? " open" : ""}><summary>Grant SSH access to this run</summary>
  <p class="meta" style="margin:.4rem 0">Enabled targets: ${d.targets.map((t) => `<span class="mono">${esc(t.name)}</span>`).join(", ")}.</p>
  <div class="fields ra-fields">
    <div><label for="run-access-target">Target</label><select id="run-access-target"><option value="">Choose a target</option>${options}</select></div>
    <div><label for="run-access-minutes">For</label><select id="run-access-minutes">${durations}</select></div>
  </div>
  <fieldset class="ra-mode"><legend>Command</legend>
    <label class="check"><input type="radio" name="run-access-mode" value="exact" id="run-access-mode-exact"${s.mode === "exact" ? " checked" : ""}> One exact command (recommended)</label>
    ${s.mode === "exact" ? `<input type="text" id="run-access-command" class="mono" maxlength="${MAX_COMMAND}" autocomplete="off" spellcheck="false" placeholder="the exact command the agent asked for" value="${esc(s.command)}"><p class="hint">The agent can run this command and nothing else. Never put a secret in it: the agent passes values on stdin.</p>` : ""}
    <label class="check"><input type="radio" name="run-access-mode" value="any" id="run-access-mode-any"${s.mode === "any" ? " checked" : ""}> Any command (unrestricted)</label>
    ${s.mode === "any" ? `<div class="banner" id="run-access-any-choice"><p style="margin:0 0 .3rem"><b>Unrestricted access is a separate choice.</b> The run's agents could run any command on the target until the grant ends.</p><label class="check"><input type="checkbox" id="run-access-understood"${s.understood ? " checked" : ""}> I understand, and want to allow any command</label></div>` : ""}
  </fieldset>
  <div><label for="run-access-reason">Reason (optional, shown on the grant)</label><input type="text" id="run-access-reason" maxlength="500" autocomplete="off" value="${esc(s.reason)}"></div>
  <div class="ra-actions"><button type="button" class="btn sm primary" id="run-access-review-btn"${s.busy ? " disabled" : ""}>Review grant</button></div>
</details>`;
  }
  function helpHTML() {
    return `<details class="ra-help" id="run-access-help"><summary>How an agent asks for access</summary><div class="md">
  <p><b>PDW.</b> A V2 run asks for PDW as it starts, as its workflow says (by default read-only, or full access while PDW settings give it). Where your grant wants an approval for each run, it waits above; its agents use the <code>pdw</code> CLI as usual and retry after you approve. The token stays in the secret broker.</p>
  <p><b>Proxy secrets.</b> Its workflow declares them (<code>secrets</code>). An agent calls the API through <code>$INTELLIGENCE_SECRETS_URL/&lt;name&gt;/&lt;path&gt;</code> (a <code>/</code> in the name as <code>%2F</code>); the gateway adds the value, which never enters the container. An approval for each use waits above with the agent's reason.</p>
  <p><b>SSH.</b> An agent asks you with <code>intelligence workflow ask</code>, naming the target, the exact command and why. You grant it here; then it runs <code>intelligence ssh &lt;target&gt; -- &lt;command&gt; [args...]</code>. It never handles a key: the gateway signs a short-lived certificate for each session. A value the command needs goes on stdin, never in its arguments.</p>
</div></details>`;
  }
  function failure(e, action, command = "") {
    let msg;
    if (e instanceof APIError) {
      switch (e.status) {
        case 401:
          msg = "You are signed out. Sign in again, then refresh this page.";
          break;
        case 403:
          msg = "This change must come from your own signed-in browser session on this site.";
          break;
        case 404:
          msg = action === "decide" ? "That approval was already decided (perhaps in another tab), or is not yours. The panel now shows where it stands." : action === "revoke" ? "That grant had already ended or been revoked. The panel now shows where it stands." : "Nothing was granted: the target you reviewed was removed or replaced since, or the run is not this account's. Review the grant again.";
          break;
        case 409:
          msg = "The run has ended, so there is nothing left to decide.";
          break;
        case 400:
          msg = `Not changed: ${e.message}`;
          break;
        default:
          msg = `The change failed (${e.status}). The panel now shows what took effect.`;
      }
    } else {
      msg = "The change failed: the server could not be reached. The panel now shows what took effect.";
    }
    if (command)
      msg = msg.split(command).join("…");
    return msg;
  }
  var rowsOf = (rows) => rows.map((r) => r[0]).map((raw) => typeof raw === "string" ? JSON.parse(raw) : raw).filter((x) => !!x && typeof x === "object");
  async function loadAccess(run) {
    if (!UUID.test(run))
      return null;
    const [runRows, approvals, targets, grants, sessions] = await Promise.all([
      querySQLRows(`SELECT status, runtime FROM workflow_runs WHERE id = '${run}'`),
      querySQLRows(`SELECT to_jsonb(a) FROM (SELECT id::text, catalog_name, catalog_engine, scope, why, cost_estimate, status, effective_status, actionable, requested_at, decided_at, decided_by, used_at, requested_access, requested_delivery, request_source, catalog_delivery, live_grants, grant_accesses, possible_deliveries FROM secret_approval_status WHERE run_id = '${run}' ORDER BY actionable DESC, requested_at DESC LIMIT 50) a`),
      querySQLRows(`SELECT to_jsonb(t) FROM (SELECT id::text, name, login, address, port, extract(epoch FROM max_session)::int AS max_session_seconds FROM ssh_targets WHERE disabled_at IS NULL ORDER BY name LIMIT 100) t`),
      querySQLRows(`SELECT to_jsonb(g) FROM (SELECT id::text, target, login, address, port, command, reason, granted_by, granted_at, expires_at, revoked_at, revoked_by, revoke_reason, state, sessions, open_sessions, last_session_at FROM ssh_grant_status WHERE run_id = '${run}' ORDER BY granted_at DESC LIMIT 50) g`),
      querySQLRows(`SELECT to_jsonb(s) FROM (SELECT s.id::text, t.name AS target, s.command_match, s.command_bytes, s.started_at, s.expires_at, s.ended_at, s.end_reason, s.exit_status FROM ssh_sessions s JOIN ssh_targets t ON t.id = s.target_id WHERE s.run_id = '${run}' ORDER BY s.started_at DESC LIMIT 50) s`)
    ]);
    const r = runRows[0];
    if (!r)
      return null;
    return {
      runStatus: String(r[0] ?? ""),
      v2: r[1] === "container",
      approvals: rowsOf(approvals),
      targets: rowsOf(targets),
      grants: rowsOf(grants),
      sessions: rowsOf(sessions)
    };
  }
  function mountAccess(section, now = () => new Date) {
    const run = section.dataset.runAccess ?? "";
    const body = section.querySelector("#run-access-body");
    if (!UUID.test(run) || !body)
      return null;
    const s = newAccessState(run, section.dataset.runTitle ?? "");
    let version = 0;
    const draw = () => {
      const active = document.activeElement;
      const focusID = active instanceof HTMLElement && body.contains(active) ? active.id : "";
      const caret = active instanceof HTMLInputElement && active.type === "text" ? active.selectionStart : null;
      body.innerHTML = accessHTML(s, now());
      body.querySelectorAll("details[id]").forEach((d) => {
        const was = s.open[d.id];
        if (was !== undefined)
          d.open = was;
        d.addEventListener("toggle", () => s.open[d.id] = d.open);
      });
      wire();
      if (focusID) {
        const el = document.getElementById(focusID);
        if (el instanceof HTMLElement) {
          el.focus();
          if (el instanceof HTMLInputElement && caret !== null)
            el.setSelectionRange(caret, caret);
        }
      }
    };
    const reload = async () => {
      const mine = ++version;
      try {
        const data = await loadAccess(run);
        if (mine !== version)
          return;
        s.data = data;
        if (s.data && !s.data.targets.some((t) => t.id === s.target))
          s.target = "";
        const reviewed = s.review?.target.id;
        if (s.review && (!s.data || ended(s.data.runStatus) || !s.data.targets.some((t) => t.id === reviewed))) {
          if (s.data && !ended(s.data.runStatus))
            s.error = "The target you reviewed was removed or replaced. Choose a target and review the grant again.";
          s.review = null;
        }
        if (s.revoking && !s.data?.grants.some((g) => g.id === s.revoking && g.state === "live"))
          s.revoking = "";
      } catch (e) {
        if (mine !== version)
          return;
        s.error = e instanceof APIError && e.status === 401 ? "You are signed out. Sign in again, then refresh this page." : "Could not read this run's access. Press Refresh to try again.";
      }
      s.loaded = true;
      draw();
    };
    const act = async (fn, done, action, command = "") => {
      if (s.busy)
        return;
      s.busy = true;
      s.error = "";
      s.notice = "";
      draw();
      let ok = false;
      try {
        await fn();
        ok = true;
      } catch (e) {
        s.error = failure(e, action, command);
      }
      s.busy = false;
      if (ok)
        s.notice = done;
      await reload();
    };
    const wire = () => {
      const $ = (id) => body.querySelector(`#${id}`);
      const refresh = $("run-access-refresh");
      if (refresh) {
        refresh.onclick = () => {
          s.error = "";
          s.notice = "";
          reload().then(() => {
            if (!s.error) {
              s.notice = `Refreshed at ${now().toLocaleTimeString()}.`;
              draw();
            }
          });
        };
      }
      body.querySelectorAll("[data-approve],[data-deny]").forEach((b) => {
        b.onclick = () => {
          const approve = b.dataset.approve !== undefined;
          const id = (approve ? b.dataset.approve : b.dataset.deny) ?? "";
          const a = s.data?.approvals.find((x) => x.id === id);
          if (!UUID.test(id) || !a)
            return;
          const what = `${kindOf(a)} ${a.catalog_name}`;
          act(() => fetchJSON("POST", `/api/secret-approvals/${id}/${approve ? "approve" : "deny"}`, {}), approve ? `Approved ${what} ${a.scope === "per_use" ? "for one use" : "for this run"}.` : `Denied ${what}.`, "decide");
        };
      });
      const target = $("run-access-target");
      if (target)
        target.onchange = () => s.target = target.value;
      const minutes = $("run-access-minutes");
      if (minutes)
        minutes.onchange = () => s.minutes = Number(minutes.value) || DEFAULT_MINUTES;
      const command = $("run-access-command");
      if (command)
        command.oninput = () => s.command = command.value;
      const reason = $("run-access-reason");
      if (reason)
        reason.oninput = () => s.reason = reason.value;
      const understood = $("run-access-understood");
      if (understood)
        understood.onchange = () => s.understood = understood.checked;
      body.querySelectorAll('input[name="run-access-mode"]').forEach((r) => {
        r.onchange = () => {
          s.mode = r.value === "any" ? "any" : "exact";
          s.understood = false;
          s.error = "";
          draw();
        };
      });
      const review = $("run-access-review-btn");
      if (review) {
        review.onclick = () => {
          s.error = "";
          s.notice = "";
          const t = s.data?.targets.find((x) => x.id === s.target);
          const cmd = s.command.trim();
          if (!t)
            s.error = "Choose a target.";
          else if (!DURATIONS.includes(s.minutes))
            s.error = "Choose how long the grant lasts.";
          else if (s.mode === "exact" && !cmd)
            s.error = "Enter the exact command, or choose Any command.";
          else if (s.mode === "exact" && new TextEncoder().encode(cmd).length > MAX_COMMAND)
            s.error = `The command is longer than ${MAX_COMMAND} bytes.`;
          else if (s.mode === "any" && !s.understood)
            s.error = "Tick I understand to allow any command, or choose One exact command.";
          else if (s.reason.length > 500)
            s.error = "The reason is longer than 500 characters.";
          if (s.error || !t) {
            draw();
            return;
          }
          s.review = { target: t, minutes: s.minutes, mode: s.mode, command: s.mode === "exact" ? cmd : "", reason: s.reason.trim() };
          draw();
        };
      }
      const back = $("run-access-back");
      if (back) {
        back.onclick = () => {
          s.review = null;
          draw();
        };
      }
      const grant = $("run-access-grant");
      if (grant) {
        grant.onclick = () => {
          const r = s.review;
          if (!r)
            return;
          const until = new Date(now().getTime() + r.minutes * 60000);
          act(async () => {
            await fetchJSON("POST", "/api/ssh-grants", { run_id: run, target: r.target.name, target_id: r.target.id, command: r.command, reason: r.reason, expires_at: until.toISOString() });
            s.review = null;
            s.command = "";
            s.reason = "";
            s.mode = "exact";
            s.understood = false;
          }, `Granted ${r.target.name} to this run, ${r.mode === "exact" ? "for one exact command" : "for any command"}, until ${clock(until)}.`, "grant", r.command);
        };
      }
      body.querySelectorAll("[data-revoke]").forEach((b) => {
        b.onclick = () => {
          s.revoking = b.dataset.revoke ?? "";
          s.error = "";
          s.notice = "";
          draw();
        };
      });
      body.querySelectorAll("[data-revoke-cancel]").forEach((b) => {
        b.onclick = () => {
          s.revoking = "";
          draw();
        };
      });
      body.querySelectorAll("[data-revoke-confirm]").forEach((b) => {
        b.onclick = () => {
          const id = b.dataset.revokeConfirm ?? "";
          const g = s.data?.grants.find((x) => x.id === id);
          if (!UUID.test(id) || !g)
            return;
          act(async () => {
            await fetchJSON("POST", `/api/ssh-grants/${id}/revoke`, {});
            s.revoking = "";
          }, `Revoked the SSH grant to ${g.target}. Its open sessions are ending.`, "revoke");
        };
      });
    };
    draw();
    reload();
    return { reload, state: s };
  }

  // internal/web/ts/api/sse.ts
  function openSSEStream(url, opts) {
    const es = new EventSource(url);
    if (opts.onOpen) {
      es.onopen = () => {
        opts.onOpen?.();
      };
    }
    if (opts.onError) {
      es.onerror = (ev) => {
        opts.onError?.(ev);
      };
    }
    for (const eventName of opts.events) {
      es.addEventListener(eventName, (ev) => {
        const me = ev;
        const lastEventId = me?.lastEventId || "";
        const handler = opts.on?.[eventName];
        if (!opts.onEvent && !handler)
          return;
        const data = JSON.parse(me.data);
        if (opts.onEvent) {
          opts.onEvent({ type: eventName, data, lastEventId });
        }
        if (handler) {
          handler(data, lastEventId);
        }
      });
    }
    return {
      get raw() {
        return es;
      },
      get readyState() {
        return es.readyState;
      },
      close() {
        es.close();
      }
    };
  }

  // internal/web/ts/workflows_run/chat.ts
  var NEAR_END = 48;
  function moveTitle(e) {
    const step = e.stepTitle ? e.stepTitle : "the step";
    switch (e.kind) {
      case "next":
        return e.toStepTitle ? `✓ ${step} → ${e.toStepTitle}` : `✓ ${step} done`;
      case "skip":
        return e.toStepTitle ? `↷ Skipped ${step} → ${e.toStepTitle}` : `↷ Skipped ${step}`;
      case "back":
        return `↩ Sent back to ${e.toStepTitle || "an earlier step"}`;
      case "done":
        return "✓ Run finished";
      case "fail":
        return "✕ Run failed";
      case "cancel":
        return "Run canceled";
      case "ask":
        return e.toStepTitle ? `? Asked you ahead, for ${e.toStepTitle}` : `? Asking you${e.stepTitle ? ` at ${e.stepTitle}` : ""}`;
      case "reply":
        return "↪ Reply sent";
      case "signoff_approved":
        return "✓ Sign-off approved";
      case "land_check":
        return "Land check";
      case "denied":
        return "✕ Denied";
      case "signoff_required":
        return "Sign-off needs you";
      case "started":
        return "Run started";
      case "submitted":
        return "Submitted";
      case "workspace":
        return "Orchestrator started";
      case "stalled":
        return "Stalled";
      case "resume":
        return "Resumed";
      default:
        return e.kind;
    }
  }
  function shortLabel(a) {
    if (a.role === "orchestrator")
      return "Orchestrator";
    if (a.role === "project")
      return "Project finder";
    return a.title || a.id;
  }
  function at(el) {
    return Number(el.dataset.at || 0);
  }
  function mountRunChat(section, opts) {
    const scroller = section.querySelector("#chat-scroll");
    const log = section.querySelector("#chat-log");
    const tabs = section.querySelector("#agent-tabs");
    const jump = section.querySelector("#jump-latest");
    const status = section.querySelector("#stream-status");
    const dot = section.querySelector("#stream-dot");
    const activity = section.querySelector("#show-activity");
    const transcriptLink = section.querySelector("#open-transcript");
    const fmt = opts.formatTime ?? ((d) => d.toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" }));
    const agents = new Map;
    let selected = "";
    let following = true;
    let unseen = 0;
    let stream = null;
    let finished = false;
    let lastState = null;
    let order = 0;
    const setStatus = (text, live) => {
      if (status)
        status.textContent = text;
      if (dot) {
        dot.classList.toggle("on", live === true);
        dot.classList.toggle("off", live === false);
      }
    };
    const atEnd = () => !scroller || scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight <= NEAR_END;
    const toEnd = () => {
      if (scroller)
        scroller.scrollTop = scroller.scrollHeight;
    };
    const showJump = () => {
      if (!jump)
        return;
      jump.hidden = following;
      jump.textContent = unseen > 0 ? `${unseen} new · Jump to latest ↓` : "Jump to latest ↓";
    };
    scroller?.addEventListener("scroll", () => {
      following = atEnd();
      if (following)
        unseen = 0;
      showJump();
    });
    jump?.addEventListener("click", () => {
      following = true;
      unseen = 0;
      toEnd();
      showJump();
    });
    activity?.addEventListener("change", () => {
      section.classList.toggle("show-activity", activity.checked);
      if (following)
        toEnd();
    });
    const visible = (el) => {
      if (!selected)
        return true;
      if (el.dataset.agent)
        return el.dataset.agent === selected;
      return el.classList.contains("ci-move");
    };
    const relink = () => {
      if (!log)
        return;
      let prevAgent = "";
      for (const child of Array.from(log.children)) {
        const el = child;
        if (el.hidden)
          continue;
        const agent = el.classList.contains("ci-block") ? el.dataset.agent || "" : "";
        el.classList.toggle("cont", agent !== "" && agent === prevAgent);
        prevAgent = agent;
      }
    };
    const place = (el) => {
      if (!log)
        return;
      el.dataset.order = String(++order);
      el.hidden = !visible(el);
      const t = at(el);
      let after = log.lastElementChild;
      while (after && at(after) > t)
        after = after.previousElementSibling;
      if (after)
        after.after(el);
      else
        log.prepend(el);
    };
    const agentLabel = (id) => {
      const a = agents.get(id);
      if (!a)
        return id;
      return shortLabel(a);
    };
    const header = (agent, when) => {
      const who = document.createElement("div");
      who.className = "ci-who";
      const name = document.createElement("span");
      name.className = "ci-agent";
      const a = agents.get(agent);
      if (a?.role === "orchestrator")
        name.classList.add("orchestrator");
      const link = document.createElement("a");
      link.href = a?.url || "#";
      link.textContent = agentLabel(agent);
      name.append(link);
      who.append(name);
      if (when) {
        const t = document.createElement("time");
        t.dateTime = when.toISOString();
        t.textContent = fmt(when);
        who.append(t);
      }
      return who;
    };
    const added = (n) => {
      relink();
      if (n === 0)
        return;
      if (following) {
        toEnd();
      } else {
        unseen += n;
        showJump();
      }
    };
    const onBlocks = (b) => {
      if (!log)
        return;
      for (const el of Array.from(log.querySelectorAll(".ci-block, .ci-earlier"))) {
        if (el.dataset.agent !== b.agentId)
          continue;
        if (b.reset || el.classList.contains("ci-block") && Number(el.dataset.seq) >= b.from)
          el.remove();
      }
      let fresh = 0;
      let prevAt = 0;
      for (const blk of b.blocks) {
        const el = document.createElement("div");
        el.className = "ci ci-block";
        el.dataset.agent = b.agentId;
        el.dataset.seq = String(blk.seq);
        el.dataset.kind = blk.kind;
        const when = blk.at ? new Date(blk.at) : null;
        const t = when ? when.getTime() : prevAt;
        prevAt = t;
        el.dataset.at = String(t);
        el.append(header(b.agentId, when));
        const body = document.createElement("div");
        body.innerHTML = blk.html;
        el.append(...Array.from(body.childNodes));
        place(el);
        fresh++;
      }
      if (b.truncated && b.blocks.length > 0) {
        const first = b.blocks[0];
        const el = document.createElement("p");
        el.className = "ci ci-earlier";
        el.dataset.agent = b.agentId;
        el.dataset.at = String(first?.at ? new Date(first.at).getTime() - 1 : 0);
        const a = document.createElement("a");
        a.href = b.url;
        a.textContent = `Earlier from ${agentLabel(b.agentId)}: open the full transcript ↗`;
        el.append(a);
        place(el);
      }
      added(b.reset ? 0 : fresh);
      if (b.reset && following)
        toEnd();
    };
    const onEvent = (e) => {
      if (!log || log.querySelector(`[data-event-id="${e.id}"]`))
        return;
      const el = document.createElement("div");
      el.dataset.eventId = String(e.id);
      el.dataset.at = String(new Date(e.at).getTime());
      const html = document.createElement("div");
      html.innerHTML = e.html;
      if (e.transition) {
        el.className = `ci ci-move mv-${e.kind}`;
        const mv = document.createElement("div");
        mv.className = "mv";
        const title = document.createElement("span");
        title.className = "mv-title";
        title.textContent = moveTitle(e);
        const text = document.createElement("span");
        text.className = "mv-text";
        text.append(...Array.from(html.childNodes));
        const t = document.createElement("time");
        t.dateTime = e.at;
        t.className = "ev-time";
        t.textContent = fmt(new Date(e.at));
        mv.append(title, text, t);
        el.append(mv);
      } else {
        el.className = `ci ci-event${e.kind === "status" ? " status" : ""}`;
        const t = document.createElement("time");
        t.dateTime = e.at;
        t.className = "ev-time";
        t.textContent = fmt(new Date(e.at));
        el.append(t, ...Array.from(html.childNodes));
      }
      place(el);
      added(e.kind === "status" && !section.classList.contains("show-activity") ? 0 : 1);
      if (e.transition)
        opts.onRunChange?.(lastState ?? {});
    };
    const renderTabs = () => {
      if (!tabs)
        return;
      const make = (id, label, running) => {
        const b = document.createElement("button");
        b.type = "button";
        b.className = "agent-tab";
        b.setAttribute("role", "tab");
        b.dataset.agent = id;
        b.setAttribute("aria-selected", String(id === selected));
        if (id) {
          const d = document.createElement("span");
          d.className = running ? "ag-dot on" : "ag-dot";
          b.append(d);
        }
        b.append(label);
        return b;
      };
      const list = [make("", "All agents", false)];
      for (const a of agents.values()) {
        const b = make(a.id, shortLabel(a), a.status === "running");
        b.title = `${a.title || a.id} · ${a.provider}${a.model ? ` · ${a.model}` : ""} · ${a.status}`;
        list.push(b);
      }
      tabs.replaceChildren(...list);
    };
    const select = (agent) => {
      selected = agents.has(agent) ? agent : "";
      for (const b of Array.from(tabs?.querySelectorAll(".agent-tab") ?? [])) {
        b.setAttribute("aria-selected", String((b.dataset.agent || "") === selected));
      }
      for (const child of Array.from(log?.children ?? [])) {
        const el = child;
        el.hidden = !visible(el);
      }
      const a = agents.get(selected);
      if (transcriptLink) {
        const target = a ?? Array.from(agents.values()).find((x) => x.role === "orchestrator");
        if (target) {
          transcriptLink.href = target.url;
          transcriptLink.hidden = false;
          transcriptLink.textContent = `Open ${a ? `${shortLabel(a)}'s` : "the orchestrator's"} full transcript ↗`;
        }
      }
      relink();
      following = true;
      unseen = 0;
      toEnd();
      showJump();
    };
    tabs?.addEventListener("click", (ev) => {
      const b = ev.target?.closest(".agent-tab");
      if (b)
        select(b.dataset.agent || "");
    });
    const onAgents = (list) => {
      agents.clear();
      for (const a of list)
        agents.set(a.id, a);
      renderTabs();
      if (selected && !agents.has(selected))
        select("");
      for (const el of Array.from(log?.querySelectorAll(".ci-block .ci-agent a") ?? [])) {
        const id = el.closest(".ci-block")?.dataset.agent || "";
        if (agents.has(id))
          el.textContent = agentLabel(id);
      }
    };
    const onRun = (s) => {
      const changed = lastState !== null && (lastState.status !== s.status || lastState.statusLabel !== s.statusLabel || lastState.step !== s.step || lastState.currentActivity !== s.currentActivity);
      lastState = s;
      if (changed)
        opts.onRunChange?.(s);
    };
    stream = openSSEStream(`/api/workflow-runs/${encodeURIComponent(opts.run)}/stream`, {
      events: ["run", "agents", "run_event", "blocks", "ready", "done"],
      onOpen: () => setStatus("Live", true),
      onError: () => {
        if (!finished)
          setStatus("Reconnecting…", false);
      },
      on: {
        run: onRun,
        agents: (d) => onAgents(d.agents),
        run_event: onEvent,
        blocks: onBlocks,
        ready: (s) => {
          onRun(s);
          setStatus(s.terminal ? "Run finished" : "Live", !s.terminal);
          following = true;
          toEnd();
        },
        done: (s) => {
          finished = true;
          onRun(s);
          setStatus("Run finished", false);
          stream?.close();
        }
      }
    });
    return {
      get stream() {
        return stream;
      },
      get following() {
        return following;
      },
      get selected() {
        return selected;
      },
      select,
      jumpToLatest: () => jump?.click(),
      close: () => {
        finished = true;
        stream?.close();
      }
    };
  }

  // internal/web/ts/workflows_run.ts
  var mainEl = document.querySelector("main[data-run-id]");
  var run = mainEl?.dataset.runId ?? "";
  var $ = (s) => document.querySelector(s);
  var err = (m) => {
    const e = $("#error");
    if (!e)
      return;
    e.hidden = !m;
    e.textContent = m || "";
  };
  var sending = false;
  var refreshVersion = 0;
  var replyAttachments = null;
  var drafts = new Map;
  var approvalWaits = () => $("#signoff-environment")?.dataset.state === "unread";
  async function post(path, body) {
    const res = await fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body)
    });
    if (!res.ok)
      throw new Error(await res.text());
  }
  function bind() {
    const resumeBtn = $("#resume");
    if (resumeBtn) {
      resumeBtn.onclick = async (event) => {
        const button = event.currentTarget;
        if (button.disabled)
          return;
        button.disabled = true;
        try {
          await post(`/api/workflow-runs/${run}/resume`, {});
          await refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          button.disabled = false;
        }
      };
    }
    for (const [id, body] of [
      ["#retry", {}],
      ["#retry-without-environment", { withoutEnvironment: true }]
    ]) {
      const retryBtn = $(id);
      if (!retryBtn)
        continue;
      retryBtn.onclick = async (event) => {
        const button = event.currentTarget;
        if (button.disabled)
          return;
        button.disabled = true;
        err("");
        try {
          const res = await fetch(`/api/workflow-runs/${run}/retry`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(body)
          });
          if (!res.ok)
            throw new Error(await res.text());
          const data = await res.json();
          location.href = "/workflow-runs/" + data.id;
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          button.disabled = false;
        }
      };
    }
    const startAnywayBtn = $("#start-anyway");
    if (startAnywayBtn) {
      startAnywayBtn.onclick = async (ev) => {
        if (!confirm("Start this run anyway despite its blocked dependency?"))
          return;
        const btn = ev.currentTarget;
        btn.disabled = true;
        try {
          await post(`/api/workflow-runs/${run}/start-anyway`, {});
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          btn.disabled = false;
        }
      };
    }
    const startNowBtn = $("#start-now");
    if (startNowBtn) {
      startNowBtn.onclick = async (ev) => {
        const btn = ev.currentTarget;
        btn.disabled = true;
        try {
          await post(`/api/workflow-runs/${run}/start`, {});
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          btn.disabled = false;
        }
      };
    }
    const cancelBtn = $("#cancel");
    if (cancelBtn) {
      cancelBtn.onclick = async () => {
        if (!confirm("Cancel this run? Its orchestrator is stopped; the worktree stays."))
          return;
        try {
          await post(`/api/workflow-runs/${run}/cancel`, {});
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
        }
      };
    }
    document.querySelectorAll("[data-withdraw-standing]").forEach((btn) => {
      btn.onclick = async () => {
        btn.disabled = true;
        try {
          await post(`/api/workflow-standing-inputs/${btn.dataset.withdrawStanding ?? ""}/withdraw`, {});
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          btn.disabled = false;
        }
      };
    });
    document.querySelectorAll("[data-close-live-check]").forEach((form) => {
      form.onsubmit = async (ev) => {
        ev.preventDefault();
        const value = (name) => form.querySelector(`[name=${name}]`)?.value.trim() ?? "";
        const btn = form.querySelector("button");
        if (btn)
          btn.disabled = true;
        try {
          await post(`/api/live-checks/${form.dataset.closeLiveCheck ?? ""}/close`, { result: value("result"), link: value("link") });
          refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          if (btn)
            btn.disabled = false;
        }
      };
    });
    document.querySelectorAll("[data-delete-secret]").forEach((btn) => {
      btn.onclick = async () => {
        if (!confirm("Delete this secret? Agents on the run's host can no longer fetch it."))
          return;
        btn.disabled = true;
        try {
          await post(`/api/workflow-runs/${run}/secrets/${btn.dataset.deleteSecret ?? ""}/delete`, {});
          await refresh(true);
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          btn.disabled = false;
        }
      };
    });
    const reply = $("#ask textarea:not([data-secret-id])");
    const send = $("#send");
    const approveBtn = $("#approve-signoff");
    const prefill = $("#ask-prefill");
    const dismissBtn = prefill?.querySelector("[data-dismiss-prefill]");
    if (prefill && dismissBtn) {
      dismissBtn.onclick = async () => {
        dismissBtn.disabled = true;
        err("");
        try {
          await post(`/api/workflow-prefills/${encodeURIComponent(dismissBtn.dataset.dismissPrefill ?? "")}/dismiss`, {});
          if (reply && reply.value === (prefill.dataset.prefillText ?? ""))
            reply.value = "";
          prefill.remove();
          await refresh();
        } catch (e) {
          err(e instanceof Error ? e.message : String(e));
          dismissBtn.disabled = false;
        }
      };
    }
    if (!reply || !send) {
      replyAttachments = null;
      return;
    }
    if (globalThis.imageAttachments && !reply.dataset.attachments) {
      reply.dataset.attachments = "on";
      replyAttachments = globalThis.imageAttachments(reply, reply.closest("section") || reply.parentElement || undefined, {
        panel: $("#reply-attachments") ?? undefined
      });
    }
    reply.onkeydown = (e) => {
      if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && !e.isComposing) {
        e.preventDefault();
        send.click();
      }
    };
    const secretInputs = () => [
      ...document.querySelectorAll("#ask [data-secret-id]")
    ];
    const hideSecretsConfirm = () => {
      const box = $("#secrets-confirm");
      if (box)
        box.hidden = true;
    };
    const storeBtn = $("#store-secrets");
    const storeApproveBtn = $("#store-secrets-approve");
    const holdKind = $("#hold-kind");
    const holdRun = $("#hold-run");
    if (holdKind && holdRun) {
      const showRun = () => {
        holdRun.hidden = holdKind.value === "";
      };
      holdKind.onchange = showRun;
      showRun();
    }
    const signoffHold = () => {
      if (!holdKind?.value)
        return "";
      const id = /[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}|^[0-9a-f]{8}[0-9a-f-]*$/i.exec(holdRun?.value.trim() ?? "")?.[0];
      if (!id)
        return null;
      return holdKind.value === "watch" ? `land after run ${id}'s watch ends` : `land after run ${id} lands`;
    };
    const submitReply = async (approve, withoutSecrets = false) => {
      if (sending)
        return;
      const raw = reply.value.trim();
      const hasFiles = Boolean(replyAttachments?.hasFiles());
      if (!approve && !raw && !hasFiles) {
        reply.focus();
        return;
      }
      const action = send.dataset.runAction ?? "reply";
      const hold = approve ? signoffHold() : "";
      if (hold === null) {
        err("Name the run this one should land after: paste its id or link.");
        $("#hold-run")?.focus();
        return;
      }
      if (action === "reply" && !withoutSecrets && holdForSecrets(approve))
        return;
      hideSecretsConfirm();
      err("");
      const savedNote = $("#input-saved");
      if (savedNote)
        savedNote.hidden = true;
      sending = send.disabled = reply.readOnly = true;
      if (approveBtn)
        approveBtn.disabled = true;
      replyAttachments?.setDisabled(true);
      try {
        const text = replyAttachments ? await replyAttachments.prompt(raw) : raw;
        if (action === "follow-up") {
          const modelSel = $("#follow-up-model");
          const val = modelSel?.value ?? "";
          const slash = val.indexOf("/");
          const body = slash > 0 ? { text, provider: val.slice(0, slash), model: val.slice(slash + 1) } : { text };
          const res = await fetch(`/api/workflow-runs/${run}/follow-up`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(body)
          });
          if (!res.ok)
            throw new Error(await res.text());
          const data = await res.json();
          location.href = "/workflow-runs/" + data.id;
          return;
        }
        const body = approve ? { text, approve: true, ...hold ? { hold } : {} } : { text };
        await post(`/api/workflow-runs/${run}/${action}`, body);
        reply.value = "";
        replyAttachments?.clear();
        if (action === "input" && savedNote)
          savedNote.hidden = false;
        await refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
      } finally {
        sending = send.disabled = reply.readOnly = false;
        if (approveBtn)
          approveBtn.disabled = approvalWaits();
        replyAttachments?.setDisabled(false);
      }
    };
    send.onclick = () => void submitReply(false);
    if (approveBtn)
      approveBtn.onclick = () => void submitReply(true);
    const holdForSecrets = (approve) => {
      const inputs = secretInputs().filter((i) => !i.disabled);
      if (!inputs.length)
        return false;
      const storeLabel = storeBtn?.textContent?.trim() || "Store secrets";
      if (inputs.some((i) => i.value)) {
        hideSecretsConfirm();
        err(`Press "${storeLabel}" to store the secret values you entered, or clear them to send a plain reply.`);
        return true;
      }
      err("");
      const names = inputs.map((i) => i.dataset.secretName || i.labels?.[0]?.textContent?.trim() || "a secret");
      let box = $("#secrets-confirm");
      if (!box) {
        box = document.createElement("div");
        box.id = "secrets-confirm";
        box.className = "secrets-confirm";
        box.setAttribute("role", "alert");
        const msg = document.createElement("p");
        msg.className = "secrets-confirm-text";
        const store = document.createElement("button");
        store.type = "button";
        store.id = "secrets-confirm-store";
        store.className = "btn primary sm";
        const without = document.createElement("button");
        without.type = "button";
        without.id = "secrets-confirm-send";
        without.className = "btn sm";
        without.textContent = "Send without them";
        const actions = document.createElement("div");
        actions.className = "secrets-confirm-actions";
        actions.append(store, without);
        box.append(msg, actions);
        (reply.closest(".reply-host") ?? reply).before(box);
      }
      const msg = box.querySelector(".secrets-confirm-text");
      if (msg) {
        msg.textContent = `${inputs.length} requested secret(s) are still empty: ${names.join(", ")}. Send the reply without them?`;
      }
      const store = box.querySelector("#secrets-confirm-store");
      const without = box.querySelector("#secrets-confirm-send");
      if (store) {
        store.textContent = inputs.length === 1 ? "Store secret" : "Store secrets";
        store.onclick = () => {
          hideSecretsConfirm();
          inputs[0]?.scrollIntoView?.({ block: "center" });
          inputs[0]?.focus();
        };
      }
      if (without)
        without.onclick = () => void submitReply(approve, true);
      box.hidden = false;
      store?.focus();
      return true;
    };
    document.querySelectorAll("[data-toggle-secret]").forEach((btn) => {
      btn.onclick = () => {
        const inp = document.getElementById(btn.dataset.toggleSecret ?? "");
        if (!inp)
          return;
        let show;
        if (inp instanceof HTMLTextAreaElement) {
          show = inp.classList.toggle("masked") === false;
        } else if (inp instanceof HTMLInputElement) {
          show = inp.type === "password";
          inp.type = show ? "text" : "password";
        } else {
          return;
        }
        btn.textContent = show ? "Hide" : "Show";
      };
    });
    const submitSecrets = async (approve) => {
      if (sending)
        return;
      const inputs = secretInputs();
      if (!inputs.length)
        return;
      hideSecretsConfirm();
      const secrets = [];
      for (const inp of inputs) {
        if (!inp.value) {
          err("Enter a value for every requested secret before storing.");
          inp.focus();
          return;
        }
        secrets.push({ id: inp.dataset.secretId ?? "", value: inp.value });
      }
      const raw = reply.value.trim();
      err("");
      const savedNote = $("#input-saved");
      if (savedNote)
        savedNote.hidden = true;
      sending = send.disabled = reply.readOnly = true;
      if (approveBtn)
        approveBtn.disabled = true;
      if (storeBtn)
        storeBtn.disabled = true;
      if (storeApproveBtn)
        storeApproveBtn.disabled = true;
      inputs.forEach((i) => {
        i.readOnly = true;
      });
      replyAttachments?.setDisabled(true);
      try {
        const text = raw && replyAttachments ? await replyAttachments.prompt(raw) : raw;
        const body = approve ? { secrets, text, approve: true } : { secrets, text };
        await post(`/api/workflow-runs/${run}/secrets`, body);
        inputs.forEach((i) => {
          i.value = "";
        });
        reply.value = "";
        replyAttachments?.clear();
        await refresh(true);
      } catch (e) {
        err(e instanceof Error ? e.message : String(e));
      } finally {
        sending = send.disabled = reply.readOnly = false;
        if (approveBtn)
          approveBtn.disabled = approvalWaits();
        if (storeBtn)
          storeBtn.disabled = false;
        if (storeApproveBtn)
          storeApproveBtn.disabled = approvalWaits();
        inputs.forEach((i) => {
          i.readOnly = false;
        });
        replyAttachments?.setDisabled(false);
      }
    };
    if (storeBtn)
      storeBtn.onclick = () => void submitSecrets(false);
    if (storeApproveBtn)
      storeApproveBtn.onclick = () => void submitSecrets(true);
    if (typeof window.dictation === "function" && !reply.dataset.dictating && reply.parentElement?.dataset.dictation) {
      reply.dataset.dictating = "on";
      window.dictation({
        text: reply,
        tokenPath: reply.parentElement.dataset.dictation,
        mic: document.getElementById("dictate"),
        row: send.parentElement,
        label: () => send.textContent ?? "",
        send: () => send.click(),
        active: () => reply.isConnected && !sending,
        onstart: () => err(""),
        warn: (msg) => err(msg)
      });
    }
  }
  function keepOpen(cur, next) {
    const mine = cur.querySelectorAll("details");
    const theirs = next.querySelectorAll("details");
    if (mine.length !== theirs.length)
      return;
    mine.forEach((d, i) => {
      const n = theirs[i];
      if (n)
        n.open = d.open;
    });
  }
  function syncEnvironment(next) {
    const cur = $("#signoff-environment");
    const now = next.getElementById("signoff-environment");
    const buttons = ["approve-signoff", "store-secrets-approve"].map((id) => ({
      mine: document.getElementById(id),
      theirs: next.getElementById(id)
    }));
    if (cur?.outerHTML !== now?.outerHTML) {
      if (cur && now)
        cur.replaceWith(now);
      else if (now)
        $("#note")?.after(now);
      else
        cur?.remove();
    }
    if (sending)
      return;
    for (const { mine, theirs } of buttons) {
      if (mine)
        mine.disabled = theirs ? theirs.disabled : approvalWaits();
    }
  }
  async function refresh(all) {
    if (sending && !all)
      return;
    const version = ++refreshVersion;
    try {
      const res = await fetch(location.href, { cache: "no-store" });
      if (!res.ok)
        return;
      const next = new DOMParser().parseFromString(await res.text(), "text/html");
      if (version !== refreshVersion || sending && !all)
        return;
      globalThis.localTime?.scan(next);
      document.title = next.title;
      const reply = $("#ask textarea:not([data-secret-id])");
      const nextReply = next.getElementById("ask")?.querySelector("textarea:not([data-secret-id])");
      const listening = Boolean(reply && reply.classList.contains("listening"));
      const hasFiles = Boolean(replyAttachments?.hasFiles());
      const hasSecretInput = [
        ...document.querySelectorAll("#ask [data-secret-id]")
      ].some((i) => i.value || document.activeElement === i);
      const untouchedDraft = Boolean(reply && reply.value && reply.value === $("#ask-prefill")?.dataset.prefillText && document.activeElement !== reply);
      const writing = hasSecretInput || Boolean(reply && (reply.value && !untouchedDraft || hasFiles || document.activeElement === reply));
      const sameAsk = Boolean(reply && nextReply && reply.id === nextReply.id) && ($("#note")?.innerHTML ?? "") === (next.getElementById("note")?.innerHTML ?? "") && ($("#ask-prefill")?.outerHTML ?? "") === (next.getElementById("ask-prefill")?.outerHTML ?? "") && ($("#ask .card-head")?.innerHTML ?? "") === (next.querySelector("#ask .card-head")?.innerHTML ?? "");
      const keep = listening || hasSecretInput && !all || sameAsk && !all || reply?.id === nextReply?.id && writing && !all;
      if (keep && sameAsk)
        syncEnvironment(next);
      for (const id of ["live", "run-side", "steps", "run-secrets"].concat(keep ? [] : ["ask"])) {
        const n = next.getElementById(id);
        const cur = document.getElementById(id);
        if (n && cur)
          keepOpen(cur, n);
        if (n && cur && n.innerHTML !== cur.innerHTML) {
          if (id === "ask") {
            if (reply)
              drafts.set(reply.id, untouchedDraft ? "" : reply.value);
            if (nextReply)
              nextReply.value = drafts.get(nextReply.id) || nextReply.value;
            replyAttachments?.clear();
            replyAttachments = null;
          }
          cur.replaceWith(n);
        }
      }
      bind();
    } catch {}
  }
  bind();
  var accessSection = $("#run-access");
  var access = accessSection ? mountAccess(accessSection) : null;
  var accessSoon;
  var chat = null;
  var soon;
  var chatSection = $("#chat");
  if (chatSection && run && typeof EventSource !== "undefined") {
    chat = mountRunChat(chatSection, {
      run,
      onRunChange: () => {
        clearTimeout(soon);
        soon = setTimeout(() => void refresh(), 250);
        if (access) {
          clearTimeout(accessSoon);
          accessSoon = setTimeout(() => void access.reload(), 1000);
        }
      },
      formatTime: globalThis.localTime ? (d) => globalThis.localTime?.format("time", d) ?? "" : undefined
    });
  }
  var ticks = 0;
  setInterval(() => {
    ticks++;
    if (chat?.stream?.readyState === 1 && ticks % 5 !== 0)
      return;
    refresh();
  }, 4000);
})();

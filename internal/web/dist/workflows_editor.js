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

  // internal/web/ts/lib/pdwaccess.ts
  var standingName = (a) => a.standing_full ? "standing PDW" : "standing read-only PDW";
  function standingLinkHTML(a) {
    const text = a.standing_read ? a.covered_by === "standing" ? `Standing ${a.standing_full ? "full PDW access" : "read-only PDW"} for every V2 workflow is saved as on and covers this workflow's new runs; PDW settings shows whether the secret broker enforces it yet.` : "Standing read-only PDW for every V2 workflow is saved as on; this workflow's runs follow the grant above instead." : "To let every V2 workflow, current and future, read PDW without approving each run, choose standing read-only access.";
    return `<p class="hint" id="pdw-standing-link">${esc(text)} <a href="/settings/pdw">PDW settings</a></p>`;
  }
  var UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
  var DAY = 24 * 3600 * 1000;
  var MAX_DAYS = 90;
  function localInput(d) {
    const p = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
  }
  var when = (iso) => iso ? new Date(iso).toLocaleString() : "";
  function relative(iso, now) {
    const ms = new Date(iso).getTime() - now.getTime();
    const abs = Math.abs(ms);
    const n = abs >= 2 * DAY ? `${Math.round(abs / DAY)} days` : abs >= 2 * 3600000 ? `${Math.round(abs / 3600000)} hours` : `${Math.max(1, Math.round(abs / 60000))} minutes`;
    return ms >= 0 ? `in ${n}` : `${n} ago`;
  }
  var approvalText = (a) => a === "none" ? "no further approval" : a === "per_use" ? "approval for every use" : "PDW approved by you for each run";
  function fallbackGrants(a) {
    const broader = a.broader_grants || [];
    const repos = a.fixed_repo ? broader.filter((g) => g.principal_kind === "repo") : [];
    if (repos.length)
      return repos;
    return broader.filter((g) => g.principal_kind === "account_default");
  }
  var rank = { none: 0, per_run: 1, per_use: 2 };
  function terms(g, a) {
    const cat = a.catalog_approval || "per_run";
    const approval = g.approval && (rank[g.approval] ?? 0) > (rank[cat] ?? 0) ? g.approval : cat;
    const access = g.access === "read" || a.declared_access === "read" ? "read-only" : "read and write";
    return `${access}, ${approval === "per_run" ? "PDW approved by you for each run" : approval === "none" ? "no further approval" : approvalText(approval)}${g.expires_at ? `, until ${when(g.expires_at)}` : ""}`;
  }
  function disagree(gs, a) {
    return new Set(gs.map((g) => terms(g, a).replace(/, until .*$/, ""))).size > 1;
  }
  function grantName(g) {
    return g.principal_kind === "account_default" ? "the account-wide grant" : `the grant of the repository ${g.principal}`;
  }
  function grantsName(gs, a) {
    if (gs.length === 1 && gs[0])
      return grantName(gs[0]);
    if (!disagree(gs, a))
      return `the ${gs.length} grants of this repository (${gs.map((g) => g.principal).join(", ")}), which agree`;
    return `one of the ${gs.length} grants of this repository, which differ: ${gs.map((g) => `${g.principal} (${terms(g, a)})`).join(" or ")}. The secret broker uses whichever it reads first, so which one applies is not fixed`;
  }
  var settle = "Revoke all but one of them, or give this workflow a grant of its own below, to make it certain.";
  function broaderText(g, fixed) {
    const who = g.principal_kind === "account_default" ? "Every workflow of the account" : fixed ? `This workflow's repository (${g.principal})` : `Runs that work in the repository ${g.principal}`;
    const access = g.access === "read" ? "read-only" : "read and write";
    const ends = g.expires_at ? `until ${when(g.expires_at)}` : "no expiry";
    return `${who}: ${access}, ${ends}${g.approval ? `, ${approvalText(g.approval)}` : ""}`;
  }
  function afterText(a) {
    const fb = fallbackGrants(a);
    const own = a.state === "granted" ? "When its own grant ends or you revoke it" : "Without a grant of its own";
    if (fb.length > 1 && disagree(fb, a)) {
      return `${own}, its runs fall back to ${grantsName(fb, a)}. ${settle} None of these grants is changed here.`;
    }
    if (fb.length) {
      const one = fb[0];
      return `${own}, its runs fall back to ${grantsName(fb, a)} (${terms(one, a)}), which this page never changes: they keep PDW through it.`;
    }
    if (!a.fixed_repo && (a.broader_grants || []).some((g) => g.principal_kind === "repo")) {
      return `${own}, only runs that work in a repository granted above keep PDW; the rest ${a.standing_read ? `follow ${standingName(a)} (PDW settings)` : "get none"}.`;
    }
    if (a.standing_read) {
      return `${own}, its new runs follow ${standingName(a)} for every V2 workflow (PDW settings): ${a.standing_full && (a.declared_by_default || a.declared_access !== "read") ? "full access where the secret broker enforces it" : "read-only"}, no further approval.`;
    }
    return a.state === "granted" ? "It covers runs that asked for PDW as they started. When it ends or you revoke it, no other grant covers them: their next PDW request is refused." : "No other grant covers its runs.";
  }
  function pdwAccessHTML(s, now) {
    const a = s.access;
    const head = `<h3 style="margin:0 0 .35rem;font-size:.95rem">PDW access</h3>`;
    const wrap = (body) => `<div style="margin-top:1rem;padding-top:.8rem;border-top:1px solid var(--line)" id="pdw-access-section">${head}${body}${s.error ? `<p class="banner" role="alert" id="pdw-access-error">${esc(s.error)}</p>` : ""}${s.notice ? `<p class="meta" role="status" id="pdw-access-status">${esc(s.notice)}</p>` : ""}</div>`;
    if (!s.loaded)
      return wrap(`<p class="meta">Loading what PDW access this workflow has…</p>`);
    if (!a || !a.v2)
      return wrap(`<p class="hint">Save this workflow as a V2 workflow to give its runs PDW through the proxy.</p>`);
    const parts = [];
    if (a.state === "setup_needed") {
      parts.push(`<p class="banner note" id="pdw-setup-needed"><b>PDW is not set up for this account yet.</b> Granting access below sets it up first: it adds PDW to the account's secret catalog (sensitivity high, delivered only through the gateway's /pdw/ proxy). <b>Account policy:</b> the choice under Before each run becomes the account's PDW approval policy, for every workflow granted PDW from now on, and later grants can only make it stricter. <b>This workflow only:</b> read-only access and the end date. Nothing else changes.</p>`);
    } else if (a.state === "granted" && a.grant_superseded_at) {
      parts.push(`<p id="pdw-grant-now"><span class="badge">moved to standing read</span> Its own read-only grant was moved to standing read ${esc(when(a.grant_superseded_at))}: it decides only for runs that started before. Revoking standing read in PDW settings restores it.</p>`);
    } else if (a.state === "granted" && a.grant_expires_at) {
      parts.push(`<p id="pdw-grant-now"><span class="status st-done">${a.grant_access === "read" ? "read-only" : "read and write"}</span> until <b>${esc(when(a.grant_expires_at))}</b> (${esc(relative(a.grant_expires_at, now))})${a.grant_granted_by ? `, granted by ${esc(a.grant_granted_by)}` : ""}${a.grant_granted_at ? ` on ${esc(when(a.grant_granted_at))}` : ""}.</p>`);
    } else if (a.state === "granted") {
      parts.push(`<p id="pdw-grant-now"><span class="status st-done">${a.grant_access === "read" ? "read-only" : "read and write"}</span> with no expiry${a.grant_granted_by ? `, granted by ${esc(a.grant_granted_by)}` : ""}.</p>`);
    } else if (a.state === "expired") {
      parts.push(`<p id="pdw-grant-now"><span class="badge">expired</span> Its read-only grant ended ${esc(when(a.grant_expires_at))} (${esc(relative(a.grant_expires_at || "", now))}). Renew it below.</p>`);
    } else {
      parts.push(`<p id="pdw-grant-now" class="meta">This workflow has no PDW grant of its own.</p>`);
    }
    const broader = a.broader_grants || [];
    if (broader.length) {
      parts.push(`<div class="meta" id="pdw-broader"><p style="margin:.3rem 0">Broader grants that also reach it (granting or revoking here never changes them${a.covered_by === "workflow" ? "; while this workflow's own grant lasts, it decides for its runs" : ""}):</p><ul style="margin:.2rem 0 .4rem 1.1rem;padding:0">${broader.map((g) => `<li>${esc(broaderText(g, !!a.fixed_repo))}</li>`).join("")}</ul></div>`);
    }
    const scope = a.effective_access === "read" ? "read-only PDW: PDW's read tools (sql, search, context and the like) through the gateway's /pdw/ proxy; writes, proposals and notifications are refused" : a.effective_access === "write" ? "read and write PDW through the gateway's /pdw/ proxy (PDW's own review still decides every change)" : "";
    const fallback = fallbackGrants(a);
    const through = a.covered_by === "workflow" ? "this workflow's own grant" : a.covered_by === "standing" ? `${standingName(a)} for every V2 workflow (PDW settings)` : fallback.length ? grantsName(fallback, a) : "a broader grant";
    const delivery = a.effective_delivery === "proxy" ? `Delivery: proxy, only through the gateway's /pdw/ route (${a.covered_by === "workflow" && a.grant_delivery ? "pinned on the grant" : "the account's PDW policy"}).` : a.effective_delivery ? `Delivery: ${a.effective_delivery}.` : "";
    const before = a.effective_approval === "per_run" ? "the run starts, but its PDW requests are refused until you approve PDW for it here; its agent may need to retry them after" : a.effective_approval === "none" ? "no further approval; it gets PDW as it starts" : a.effective_approval ? esc(approvalText(a.effective_approval)) : "depends on which of the grants above applies";
    const runs = a.coverage_ambiguous ? `<p class="banner note" id="pdw-runs"><b>Coverage is ambiguous.</b> Runs get PDW through ${esc(through)}. ${scope ? `Either way: ${esc(scope)}. ` : ""}${esc(delivery)} <b>Before each run:</b> ${before}. ${esc(settle)}</p>` : a.runs_get_pdw ? `<p id="pdw-runs"><b>Runs get</b> ${esc(scope)}, through ${esc(through)}. Each run has its own short-lived PDW token, kept in the secret broker; none enters its container. ${esc(delivery)} <b>Before each run:</b> ${before}.</p>` : a.covered_by === "repo" ? `<p id="pdw-runs">Runs get PDW only when they work in a repository granted above.</p>` : `<p id="pdw-runs"><b>Runs get no PDW</b>${a.state === "expired" ? " since the grant expired" : ""}.</p>`;
    parts.push(runs);
    if (a.declared_access !== "read" && a.declared_access !== "write") {
      parts.push(`<p class="banner note" id="pdw-undeclared">This workflow opts out of PDW (No PDW under Runs ask for PDW above), so its runs ask for none and no grant gives them any. To give them PDW wherever a grant allows it, choose <b>Default (as PDW settings say)</b> there and save.</p>`);
    } else if (a.standing_full && a.declared_access === "read" && !a.declared_by_default) {
      parts.push(`<p class="hint" id="pdw-own-read">This workflow says read-only itself, so standing full access does not change it. To let its new runs follow PDW settings, choose <b>Default (as PDW settings say)</b> under Runs ask for PDW above and save.</p>`);
    } else if (a.declared_by_default && a.effective_access === "write") {
      parts.push(`<p class="hint" id="pdw-default">It names no PDW access, so its new runs get the full access PDW settings gives. To keep them read-only, choose <b>Read-only</b> under Runs ask for PDW above and save.</p>`);
    } else if (a.declared_by_default) {
      parts.push(`<p class="hint" id="pdw-default">Its runs ask for read-only PDW by default, as every V2 workflow's do, and their agents read the start-here skill through it at startup; they get it only where a grant here allows it. To opt out, choose <b>No PDW</b> under Runs ask for PDW above and save.</p>`);
    } else if (a.declared_access === "write" && a.effective_access === "read") {
      parts.push(`<p class="hint">The workflow asks for read and write; the grant keeps it read-only.</p>`);
    }
    parts.push(`<p class="hint" id="pdw-after">${esc(afterText(a))}</p>`);
    parts.push(standingLinkHTML(a));
    const refreshRow = `<div style="display:flex;gap:.4rem;align-items:center;flex-wrap:wrap;margin:.4rem 0 .2rem"><b>PDW waiting for your approval</b><span class="grow"></span><button type="button" class="btn sm ghost" id="pdw-refresh">Refresh</button></div>`;
    const refreshHint = `<p class="hint" id="pdw-refresh-hint">This list does not update by itself: press Refresh to see runs that asked since the page loaded.</p>`;
    if (!s.pending.length && (a.effective_approval === "per_run" || a.effective_approval === null || a.pending_approvals > 0)) {
      parts.push(`<div id="pdw-pending">${refreshRow}<p class="meta" style="margin:.2rem 0">No run is waiting.</p>${refreshHint}</div>`);
    }
    if (s.pending.length) {
      parts.push(`<div id="pdw-pending">${refreshRow}<p class="hint" style="margin:.2rem 0">These runs are already running; their PDW requests are refused until you approve. After you approve, an agent may need to retry its PDW request.</p><ul style="list-style:none;margin:0;padding:0">${s.pending.map((p) => `<li style="display:flex;gap:.4rem;align-items:center;flex-wrap:wrap;padding:.3rem 0;border-top:1px solid var(--line)"><a href="/workflow-runs/${esc(p.runID)}">${esc(p.title || p.runID)}</a><span class="meta">asked ${esc(when(p.requestedAt))}</span><span class="grow"></span><button type="button" class="btn sm primary" data-pdw-approve="${esc(p.id)}">Approve PDW for this run</button><button type="button" class="btn sm ghost" data-pdw-deny="${esc(p.id)}">Deny</button></li>`).join("")}</ul>${refreshHint}</div>`);
    }
    const catalogStrict = a.catalog_approval === "per_run" && a.state !== "setup_needed";
    const verb = a.state === "granted" ? "Renew until" : a.state === "expired" ? "Renew" : a.state === "setup_needed" ? "Set up PDW and grant read-only" : "Grant read-only";
    const max = localInput(new Date(now.getTime() + MAX_DAYS * DAY));
    const min = localInput(new Date(now.getTime() + 5 * 60000));
    const blocked = a.state === "granted" && (a.grant_access !== "read" || !a.grant_expires_at);
    parts.push(blocked ? `<p class="hint" id="pdw-broader-own">This workflow's own grant already allows more than read-only until a date. Revoke it first to replace it with a read-only grant.</p>` : `<div class="fields" id="pdw-grant-form" style="margin-top:.5rem">
    <div><label for="pdw-until">Read-only until</label><input type="datetime-local" id="pdw-until" value="${esc(s.until)}" min="${esc(min)}" max="${esc(max)}"></div>
    <div><label for="pdw-approval">Before each run${a.state === "setup_needed" ? " (becomes the account's PDW policy)" : ""}</label><select id="pdw-approval">
      <option value="per_run"${s.approval === "per_run" ? " selected" : ""}>Ask me to approve PDW for each run</option>
      <option value="none"${s.approval === "none" ? " selected" : ""}${catalogStrict ? " disabled" : ""}>No further approval</option>
    </select></div></div>
    ${catalogStrict ? `<p class="hint">The account's PDW policy asks for approval of each run; a grant never lowers it. Approval does not hold a run back: it starts, and only its PDW requests are refused until you approve.</p>` : `<p class="hint">A stricter approval already set on a grant this replaces, or on a broader grant, still applies.</p>`}
    ${a.state === "setup_needed" ? `<label class="check" style="margin-top:.4rem"><input type="checkbox" id="pdw-setup"${s.setUp ? " checked" : ""}> Set up PDW for this account (first time)</label>` : ""}
    <p class="hint">Up to ${MAX_DAYS} days; renew it after. Nothing is issued now: each run gets its token when it first reaches PDW.</p>`);
    const buttons = [
      blocked ? "" : `<button type="button" class="btn sm primary" id="pdw-grant">${esc(verb)}</button>`,
      a.grant_id ? `<button type="button" class="btn sm ghost" id="pdw-revoke">Revoke</button>` : ""
    ].join("");
    parts.push(`<div style="display:flex;gap:.4rem;margin-top:.5rem">${buttons}</div>`);
    return wrap(parts.join(""));
  }
  var states = new Map;
  function stateOf(workflowID, now) {
    let s = states.get(workflowID);
    if (!s) {
      s = { access: null, pending: [], notice: "", error: "", loaded: false, loading: false, root: null, until: localInput(new Date(now.getTime() + 7 * DAY)), approval: "per_run", setUp: false };
      states.set(workflowID, s);
    }
    return s;
  }
  function rereadPDWAccess(workflowID) {
    const s = states.get(workflowID);
    if (s)
      s.loaded = false;
  }
  async function loadPDWAccess(workflowID) {
    if (!UUID.test(workflowID))
      return { access: null, pending: [] };
    const [rows, pending] = await Promise.all([
      querySQLRows(`SELECT to_jsonb(a) FROM workflow_pdw_access a WHERE workflow_id = '${workflowID}'`),
      querySQLRows(`SELECT id::text, run_id::text, run_title, requested_at FROM secret_approval_status WHERE workflow_id = '${workflowID}' AND catalog_engine = 'pdw' AND actionable ORDER BY requested_at DESC LIMIT 20`)
    ]);
    const raw = rows[0]?.[0];
    const access = raw && typeof raw === "object" ? raw : typeof raw === "string" ? JSON.parse(raw) : null;
    return {
      access,
      pending: pending.map((r) => ({ id: String(r[0]), runID: String(r[1]), title: String(r[2] ?? ""), requestedAt: String(r[3] ?? "") }))
    };
  }
  function mountPDWAccess(root, workflowID, now = () => new Date) {
    if (!root)
      return;
    const s = stateOf(workflowID, now());
    s.root = root;
    const draw = () => {
      const el = s.root;
      if (!el)
        return;
      el.innerHTML = pdwAccessHTML(s, now());
      wire(el);
    };
    const refresh = async () => {
      s.loading = true;
      try {
        const got = await loadPDWAccess(workflowID);
        s.access = got.access;
        s.pending = got.pending;
        if (s.access?.grant_approval === "per_run" || s.access?.catalog_approval === "per_run")
          s.approval = "per_run";
        else if (s.access?.catalog_approval === "none" && !s.access.grant_approval)
          s.approval = "none";
      } catch (e) {
        s.error = e instanceof Error ? e.message : String(e);
      }
      s.loading = false;
      s.loaded = true;
      draw();
    };
    const act = async (fn, done) => {
      s.error = "";
      s.notice = "";
      let ok = false;
      try {
        await fn();
        ok = true;
      } catch (e) {
        s.error = e instanceof Error ? e.message : String(e);
      }
      s.loaded = false;
      await refresh();
      if (ok) {
        s.notice = typeof done === "string" ? done : done();
        draw();
      }
    };
    const wire = (root) => {
      const until = root.querySelector("#pdw-until");
      if (until)
        until.onchange = () => s.until = until.value;
      const approval = root.querySelector("#pdw-approval");
      if (approval)
        approval.onchange = () => s.approval = approval.value;
      const setUp = root.querySelector("#pdw-setup");
      if (setUp)
        setUp.onchange = () => s.setUp = setUp.checked;
      const grant = root.querySelector("#pdw-grant");
      if (grant) {
        grant.onclick = () => {
          const at = new Date(s.until);
          if (!s.until || Number.isNaN(at.getTime())) {
            s.error = "Choose when the grant ends.";
            draw();
            return;
          }
          if (s.access?.state === "setup_needed" && !s.setUp) {
            s.error = "Tick Set up PDW for this account to set it up first.";
            draw();
            return;
          }
          grant.disabled = true;
          const renew = s.access?.state === "granted" || s.access?.state === "expired";
          act(() => fetchJSON("PUT", `/api/workflows/${workflowID}/pdw-access`, {
            expires_at: at.toISOString(),
            approval: s.approval,
            set_up: s.access?.state === "setup_needed" && s.setUp
          }), `${renew ? "Renewed" : "Granted"}: read-only PDW until ${at.toLocaleString()}.`);
        };
      }
      const reload = root.querySelector("#pdw-refresh");
      if (reload) {
        reload.onclick = () => {
          reload.disabled = true;
          s.error = "";
          s.notice = "";
          refresh().then(() => {
            s.notice = `Refreshed at ${now().toLocaleTimeString()}.`;
            draw();
          });
        };
      }
      const revoke = root.querySelector("#pdw-revoke");
      if (revoke) {
        revoke.onclick = () => {
          const fb = s.access ? fallbackGrants(s.access) : [];
          if (!confirm(`Revoke this workflow's PDW grant? ${s.access && fb.length ? `Its runs fall back to ${grantsName(fb, s.access)}. Those grants stay as they are.` : "Its runs' next PDW request is refused. Broader grants stay as they are."}`))
            return;
          revoke.disabled = true;
          act(() => fetchJSON("DELETE", `/api/workflows/${workflowID}/pdw-access`), () => {
            const a = s.access;
            const fb = a?.runs_get_pdw ? fallbackGrants(a) : [];
            return a && fb.length ? `Revoked this workflow's own PDW grant. Its runs still get PDW through ${grantsName(fb, a)}.${a.coverage_ambiguous ? ` ${settle}` : " It stays as it is."}` : "Revoked this workflow's own PDW grant. No other grant covers its runs: their next PDW request is refused.";
          });
        };
      }
      root.querySelectorAll("[data-pdw-approve],[data-pdw-deny]").forEach((b) => {
        b.onclick = () => {
          const approve = b.dataset.pdwApprove !== undefined;
          const id = approve ? b.dataset.pdwApprove : b.dataset.pdwDeny;
          if (!id || !UUID.test(id))
            return;
          b.disabled = true;
          act(() => fetchJSON("POST", `/api/secret-approvals/${id}/${approve ? "approve" : "deny"}`, {}), approve ? "Approved PDW for that run." : "Denied PDW for that run.");
        };
      });
    };
    draw();
    if (!s.loaded && !s.loading)
      refresh();
  }

  // internal/web/ts/workflows_editor.ts
  var dataEl = document.getElementById("workflow-editor-data");
  var data = JSON.parse(dataEl?.textContent || "{}");
  var saved = data.workflow;
  var allRepos = data.repos || [];
  var hosts = data.hosts || [];
  var emailOn = !!data.emailOn;
  var mailbox = data.mailbox || "";
  var recentEmail = data.emails || [];
  var otherEmailWorkflows = data.others || [];
  var providers = data.providers || [];
  var apiKeys = data.apiKeys || [];
  var revealedAPIKey = null;
  var apiKeyNotice = "";
  var typingDir = false;
  var repoLabel = (r) => `${r.project || r.directory.split("/").pop()} · ${r.directory}`;
  var wf = structuredClone(saved);
  var sel = "__trigger";
  var json = false;
  var dirty = false;
  var $ = (s, el = document) => el.querySelector(s);
  var $$ = (s, el = document) => [...el.querySelectorAll(s)];
  var escMap2 = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
  var esc2 = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => escMap2[c] ?? c);
  var vars = (s) => esc2(s).replace(/\{\{(input|repo|branch|run|[a-z][a-z0-9_]*_model)\}\}/g, (m) => `<span class="var">${m}</span>`);
  var V = (n) => "{{" + n + "}}";
  function modelTokenChips(groups) {
    return `<div class="model-token-chips" data-model-token-chips><p class="meta">Model groups · <button type="button" class="btn sm" data-model-groups-open>Edit groups</button></p><div class="vars">${groups.map((g) => `<button type="button" data-var="${esc2(V(g.token))}" title="${esc2(g.name)}">${esc2(V(g.token))}</button>`).join("")}</div></div>`;
  }
  function modelGroups() {
    const live = window.modelGroups?.groups() || [];
    return live.length ? live : data.modelGroups || [];
  }
  function groupNamed(token, groups) {
    return groups.find((g) => g.token === token || g.token_aliases?.includes(token));
  }
  function agentModel(o, groups) {
    if (o.modelGroup)
      return `model group ${groupNamed(o.modelGroup, groups)?.name || o.modelGroup}`;
    return [o.provider, o.model, o.thinking, o.serviceTier].filter(Boolean).join(" · ");
  }
  function setAgentModel(o, token) {
    delete o.modelGroup;
    delete o.model;
    delete o.thinking;
    delete o.serviceTier;
    o.provider = token ? "" : "claude";
    if (token)
      o.modelGroup = token;
  }
  function agentModelSelect(o, pre, groups) {
    const list = [["", "A fixed model"], ...groups.map((g) => [g.token, `Model group: ${g.name}`])];
    const chosen = o.modelGroup && groupNamed(o.modelGroup, groups);
    if (o.modelGroup && !chosen)
      list.push([o.modelGroup, `${o.modelGroup} (no such group)`]);
    return `<label>Runs on</label><select data-agent-model="${pre}">${opts(list, chosen ? chosen.token : o.modelGroup || "")}</select>${o.modelGroup ? `<p class="hint">Each time it starts, it gets the group's best model with quota on the run's host. With none, the run waits and starts by itself when quota returns. <button type="button" class="btn sm" data-model-groups-open>Edit groups</button></p>` : ""}`;
  }
  var KIND = { step: "Step", gate: "Gate", signoff: "Sign-off" };
  var KIND_DESC = {
    step: "Instructions to the orchestrator. It moves on when it decides the step is done.",
    gate: "Instructions for deciding whether to move on or send the work back.",
    signoff: "The orchestrator may write Zach a note and wait for his reply."
  };
  var THINKING = ["", "low", "medium", "high", "xhigh", "max"];
  var TIERS = [
    ["", "Normal"],
    ["priority", "Fast"],
    ["ultrafast", "Ultrafast"]
  ];
  var isCodex = (o) => (o.provider || "").trim() === "codex";
  var opts = (list, cur) => list.map(([v, l]) => `<option value="${esc2(v)}"${v === cur ? " selected" : ""}>${esc2(l)}</option>`).join("");
  var pdwOpts = (pdw) => opts([
    ["", "Default (as PDW settings say)"],
    ["read", "Read-only"],
    ["write", "Read and write"],
    ["none", "No PDW"]
  ], pdw || "");
  var tierSelect = (o) => isCodex(o) ? opts(TIERS, o.serviceTier || "") : `<option value="">codex only</option>`;
  var RESOURCES = [
    { key: "cpus", label: "CPUs", min: 0.25, step: "any" },
    { key: "memoryMB", label: "Memory (MB)", min: 512, step: "1" },
    { key: "diskGB", label: "Disk (GB)", min: 1, step: "1" }
  ];
  function resourceFields(r, defaults) {
    return `<div class="fields" id="container-resources" style="row-gap:.6rem">${RESOURCES.map((f) => `<div><label for="resource-${f.key}">${f.label}</label><input id="resource-${f.key}" data-r="${f.key}" type="number" min="${f.min}" step="${f.step}" value="${esc2(r?.[f.key])}" placeholder="${esc2(defaults[f.key])} (default)"></div>`).join("")}</div>`;
  }
  function setResource(d, key, value) {
    const r = { ...d.resources };
    if (value.trim() === "")
      delete r[key];
    else
      r[key] = Number(value);
    if (Object.keys(r).length)
      d.resources = r;
    else
      delete d.resources;
  }
  var err = (m) => {
    const e = $("#error");
    if (!e)
      return;
    e.hidden = !m;
    e.textContent = m || "";
  };
  var def = () => wf.definition;
  function markDirty(re) {
    dirty = true;
    const saveBtn = $("#save");
    const discardBtn = $("#discard");
    const savedEl = $("#saved");
    if (saveBtn)
      saveBtn.disabled = false;
    if (discardBtn)
      discardBtn.disabled = false;
    if (savedEl) {
      savedEl.textContent = "Unsaved changes";
      savedEl.style.color = "var(--orange)";
    }
    if (re)
      render();
  }
  function head() {
    const nameEl = $("#wf-name");
    const descEl = $("#wf-desc");
    const savedEl = $("#saved");
    const saveBtn = $("#save");
    const discardBtn = $("#discard");
    if (nameEl)
      nameEl.value = wf.name;
    if (descEl)
      descEl.value = wf.description;
    if (savedEl) {
      savedEl.textContent = dirty ? "Unsaved changes" : `v${wf.version} · saved`;
      savedEl.style.color = dirty ? "var(--orange)" : "";
    }
    if (saveBtn)
      saveBtn.disabled = !dirty;
    if (discardBtn)
      discardBtn.disabled = !dirty;
    $("#v-vis")?.classList.toggle("on", !json);
    $("#v-json")?.classList.toggle("on", json);
  }
  function fixedCards() {
    const d = def();
    const p = d.project;
    const o = d.orchestrator;
    const card = (id, kind, ttl, body) => `<div class="node fixed click${sel === id ? " sel" : ""}" data-id="${id}"><div class="nh"><div><div class="kind">${kind}</div><div class="ttl">${ttl}</div></div></div><div class="nb">${body}</div></div>`;
    return card("__trigger", "Trigger", (d.trigger === "task" ? "Task in Intelligence" : d.trigger === "email" ? "Email" : d.trigger === "voice_memo" ? "Voice memo" : "By hand") + (d.apiTrigger ? " + API" : ""), (d.trigger === "task" ? "A task submitted on the Workflows page. It becomes " + V("input") + "." : d.trigger === "email" ? esc2(emailSummary(d.email)) + (mailbox ? ` to <b>${esc2(mailbox)}</b>` : "") + ". The email becomes " + V("input") + "." : d.trigger === "voice_memo" ? "A new PDW recording matching the filter. The first 1000 transcript characters become " + V("input") + " with instructions for fetching the full transcript." : "Someone presses Run and types what it should do.") + (d.apiTrigger ? " Also starts via <code>POST /api/workflow-api/runs</code>." : "") + (isV2(d) ? ` Runs in its own V2 container on <b class="mono">${esc2(d.host || "any container host")}</b>.` : ` Runs on <b class="mono">${esc2(d.host || "no host yet")}</b>.`) + ` Priority: <b>${esc2(d.priority || "automatic (" + (d.trigger === "email" || d.trigger === "voice_memo" ? "immediate" : "normal") + ")")}</b>.`) + `<div class="link"></div>` + card("__project", "Before the orchestrator", "Find the project", p.mode === "fixed" ? `Always ${esc2(allRepos.find((r) => r.directory === p.directory)?.project || "")} <span class="mono">${esc2(p.directory)}</span>.` : p.mode === "map" ? `Mapped from input keys (${(p.routes || []).length} ${(p.routes || []).length === 1 ? "route" : "routes"}${p.treeSource?.directory ? " · Git-verified tree" : ""}). Fails closed on unmapped or mixed keys.` : `An agent (${esc2(agentModel(p, modelGroups()))}) picks one of the host's repositories, or none. Then the worktree is made.`) + `<div class="link"></div>` + card("__orch", "In the worktree", "Orchestrator", `Runs on ${esc2(agentModel(o, modelGroups()))}. ` + "Does no work itself: it gets the steps one at a time, starts sub-agents, and decides when to move on.") + `<div class="link"><button class="add" data-insert="0" title="Add a step here">+</button></div>`;
  }
  function stepCards() {
    return def().steps.map((s, i) => `<div class="node click k-${s.kind}${sel === s.id ? " sel" : ""}" data-id="${esc2(s.id)}" draggable="true">
      <div class="nh"><span class="grip" title="Drag to reorder">⋮⋮</span><div style="min-width:0"><div class="kind">${KIND[s.kind] || s.kind} ${i + 1}</div><div class="ttl">${esc2(s.title)}</div></div>
      <span class="grow-r"><button class="btn ghost sm" data-del="${esc2(s.id)}" title="Remove">✕</button></span></div>
      <div class="nb"><div class="instr">${vars(s.instructions)}</div></div></div>
    ${i < def().steps.length - 1 ? `<div class="link"><button class="add" data-insert="${i + 1}" title="Add a step here">+</button></div>` : ""}`).join("") + `<p class="hint" style="margin:.8rem 0 0 .2rem">After the last step, <code>next</code> finishes the run.</p>
    <div style="margin-top:.6rem;display:flex;gap:.4rem">${Object.keys(KIND).map((k) => `<button class="btn sm ghost" data-append="${k}">+ ${KIND[k]}</button>`).join("")}</div>`;
  }
  function isV2(d) {
    return d.runtime === "v2" || d.runtime === "container";
  }
  function repoPicker(p) {
    if (isV2(def())) {
      return `<label>The repository's URL</label><input data-p="directory" value="${esc2(p.directory)}" placeholder="https://github.com/owner/repo">
    <p class="hint">A V2 run clones it in its own container, on the run's branch.</p>`;
    }
    const host = def().host ?? "";
    const repos = allRepos.filter((r) => r.hosts.includes(host));
    const known = repos.some((r) => r.directory === p.directory);
    const other = typingDir || Boolean(p.directory && !known);
    const options = repos.map((r) => [r.directory, repoLabel(r)]);
    if (!repos.length) {
      return `<label>Its main checkout on the host</label><input data-p="directory" value="${esc2(p.directory)}" placeholder="/path/to/the/repository">
    <p class="hint">${esc2(host || "This workflow's host")} has not reported a repository yet: type its directory.</p>`;
    }
    return `<label>The repository</label><select id="repo-pick">
      ${!p.directory && !other ? `<option value="" selected disabled>Pick a repository</option>` : ""}
      ${opts(options, other ? "" : p.directory || "")}<option value="__other"${other ? " selected" : ""}>Another directory…</option></select>
    ${other ? `<label>Its main checkout on the host</label><input data-p="directory" value="${esc2(p.directory)}" placeholder="/path/to/the/repository">` : ""}
    <p class="hint">The repositories ${esc2(host)} reported. Each run makes a worktree of it there.</p>`;
  }
  function projectRoutesPanel(p) {
    const routes = Array.isArray(p.routes) ? p.routes : [];
    const ts = p.treeSource || { directory: "", path: "" };
    const host = def().host ?? "";
    const v2 = isV2(def());
    const hostRepos = v2 ? allRepos : allRepos.filter((r) => r.hosts.includes(host));
    const dl = `<datalist id="host-repos-list">${hostRepos.map((r) => `<option value="${esc2(r.directory)}">${esc2(repoLabel(r))}</option>`).join("")}</datalist>`;
    const dirField = v2 ? (rt, i) => `<label>The repository's URL</label>
      <input class="mono" data-route-i="${i}" data-route-f="directory" value="${esc2(rt.directory || "")}" placeholder="https://github.com/owner/repo">` : (rt, i) => `<label>Repository directory on host</label>
      <input class="mono" data-route-i="${i}" data-route-f="directory" value="${esc2(rt.directory || "")}" placeholder="/path/to/repo" list="host-repos-list">`;
    const rows = routes.map((rt, i) => `<div style="border:1px solid var(--line);border-radius:var(--radius);padding:.6rem .7rem;margin-top:.55rem;background:var(--bg-subtle)" data-route-card="${i}">
      <div style="display:flex;align-items:center;gap:.4rem;margin-bottom:.35rem">
        <b style="font-size:12.5px">Route ${i + 1}</b>
        <span class="grow"></span>
        <button type="button" class="btn ghost sm" data-route-del="${i}" title="Remove route">✕</button>
      </div>
      <label style="margin-top:.2rem">Repository label (optional)</label>
      <input data-route-i="${i}" data-route-f="slug" value="${esc2(rt.slug || "")}" placeholder="org/repo">
      ${dirField(rt, i)}
      <label>Keys (comma or newline separated)</label>
      <textarea class="mono" data-route-i="${i}" data-route-f="keys" style="min-height:4rem;font-size:12px" placeholder="key-uuid-1, key-uuid-2">${esc2((rt.keys || []).join(", "))}</textarea>
    </div>`).join("");
    const treeHint = v2 ? `When set, runs must include <code>contract_tree</code> and <code>outline_commit_sha</code>. Before a V2 run starts, Intelligence reads the outline on a host of yours with this checkout (the workflow's host when it has one), checks that it matches the current tip of origin's default branch, verifies every node and parent link, and pins the repository the tree routes to on the run. The outline and its checkout never reach the run's container. A run that waits on others is routed when it is released. When unset, only direct keys in <code>routes</code> match. Two spellings of one repository are one repository.` : `When set, runs must include <code>contract_tree</code> and <code>outline_commit_sha</code>; Intelligence checks via the host (without changing the checkout; refreshes the origin tracking ref) that the outline at <code>outline_commit_sha</code> matches the current tip of origin's default branch and verifies every node and parent link before routing. When unset, only direct keys in <code>routes</code> match (no hierarchy is trusted).`;
    const treeBox = `<div style="border:1px solid var(--line);border-radius:var(--radius);padding:.6rem .7rem;margin-top:.7rem;background:var(--bg-subtle)" id="tree-source-box">
      <b style="font-size:12.5px">Git tree verification (optional)</b>
      <label style="margin-top:.35rem">${v2 ? "Outline repository directory on a host" : "Outline repository directory on host"}</label>
      <input class="mono" data-ts="directory" value="${esc2(ts.directory || "")}" placeholder="/path/to/demo-contracts" list="host-repos-list">
      <label>Outline file path (repo-relative)</label>
      <input class="mono" data-ts="path" value="${esc2(ts.path || "")}" placeholder="outliner/outline.md">
      <p class="hint">${treeHint}</p>
    </div>`;
    return `${dl}${rows || `<p class="hint">No routes yet. Add at least one route below.</p>`}
    <div style="margin-top:.6rem"><button type="button" class="btn sm" id="add-project-route">+ Add route</button></div>
    ${treeBox}
    <p class="hint">Refuses unmapped keys, multi-repository batches, unverified ancestor chains, and caller-supplied repository fields (HTTP 400) before creating a run.</p>`;
  }
  function emailSummary(f) {
    if (!f)
      return "Email";
    const p = [];
    if (f.from?.length)
      p.push("from " + f.from.join(", "));
    if (f.to)
      p.push("to " + f.to);
    if (f.subject)
      p.push(`subject has “${f.subject}”`);
    if (f.words)
      p.push(`has “${f.words}”`);
    if (f.without)
      p.push(`without “${f.without}”`);
    if (f.attachment)
      p.push("with an attachment");
    return "Email " + (p.join(", ") || "(nothing chosen yet)");
  }
  var lower = (s) => String(s || "").trim().toLowerCase();
  var senders = (f) => (f.from || []).map(lower).filter(Boolean);
  function matchEmail(f, m) {
    if (!f)
      return [false, "choose a sender, a To address or words"];
    const has = (h, n) => String(h || "").toLowerCase().includes(n.toLowerCase());
    const from = lower(m.from);
    const list = senders(f);
    const dom = from.slice(from.lastIndexOf("@"));
    if (m.bulk)
      return [false, "a newsletter: never starts a run"];
    if (list.length && !list.includes(from) && !list.includes(dom))
      return [false, "not from these senders"];
    if (list.length && !m.verified)
      return [false, "forged sender: Gmail could not verify it"];
    if (lower(f.to) && !(m.to || []).includes(lower(f.to)))
      return [false, "not sent to " + lower(f.to)];
    if (f.subject?.trim() && !has(m.subject, f.subject.trim()))
      return [false, `subject doesn't have “${f.subject.trim()}”`];
    if (f.words?.trim() && !has((m.subject || "") + `
` + (m.body || ""), f.words.trim())) {
      return [false, `doesn't have “${f.words.trim()}”`];
    }
    if (f.without?.trim() && has((m.subject || "") + `
` + (m.body || ""), f.without.trim())) {
      return [false, `has “${f.without.trim()}”`];
    }
    if (f.attachment && !(m.attachments || []).length)
      return [false, "no attachment"];
    if (!list.length && !lower(f.to) && !f.subject?.trim() && !f.words?.trim()) {
      return [false, "choose a sender, a To address or words"];
    }
    return [true, ""];
  }
  function score(f, m) {
    if (!f)
      return 0;
    const n = [senders(f).length, lower(f.to), f.subject?.trim(), f.words?.trim(), f.without?.trim(), f.attachment].filter(Boolean).length;
    return n + (senders(f).includes(lower(m.from)) ? 1 : 0);
  }
  var showAll = false;
  function previewHTML(f) {
    if (!emailOn) {
      return `<p class="hint">Email triggers are off on this server: it needs GOOGLE_OAUTH_CLIENT_JSON and CONNECTIONS_KEY.</p>`;
    }
    if (!mailbox) {
      return `<p class="hint">No mailbox is connected yet. <a href="/workflows/email">Connect Gmail</a>, and its last 30 days of email show here.</p>`;
    }
    if (!recentEmail.length)
      return `<p class="hint">No email from ${esc2(mailbox)} yet.</p>`;
    const rows = recentEmail.map((m) => {
      const [ok, why] = matchEmail(f, m);
      const other = ok ? otherEmailWorkflows.find((o) => matchEmail(o.definition.email, m)[0]) : undefined;
      let clash = "";
      if (other) {
        const mine = score(f, m);
        const theirs = score(other.definition.email, m);
        clash = mine > theirs ? `also matches “${esc2(other.name)}”; this one is narrower, so it starts` : mine < theirs ? `goes to “${esc2(other.name)}”, which is narrower` : `also matches “${esc2(other.name)}”: add a field to tell them apart`;
      }
      return { m, ok: ok && !(other && score(f, m) < score(other.definition.email, m)), why, clash };
    });
    const n = rows.filter((r) => r.ok).length;
    const list = rows.filter((r) => showAll || r.ok || r.clash).slice(0, 60).map(({ m, ok, why, clash }) => `<li class="${ok ? "" : "no"}">
      <span class="ic">${ok ? "✓" : "–"}</span><div style="min-width:0"><div><b>${esc2(m.name || m.from)}</b> <span class="meta">${esc2(m.from)}</span></div>
      <div class="subj">${esc2(m.subject || "(no subject)")}${(m.attachments || []).length ? " \uD83D\uDCCE" : ""}</div>
      ${!ok && why ? `<div class="meta">${esc2(why)}</div>` : ""}${clash ? `<div style="color:var(--orange)">${clash}</div>` : ""}</div></li>`).join("");
    return `<div class="preview"><div class="ph"><b>${n} ${n === 1 ? "email matches" : "emails match"}</b><span class="meta">of ${recentEmail.length} recent</span>
      <span class="grow"></span><a href="#" id="preview-all">${showAll ? "Only matches" : "Show all"}</a></div>
    <ul>${list || `<li class="no"><span></span><span class="meta">None of the recent email matches.</span></li>`}</ul></div>
    <p class="hint">Recent email to ${esc2(mailbox)}, matched as you type. Replies in a run's thread go to that run instead.</p>`;
  }
  function voiceMemoPanel(f = {}) {
    const statusHTML = $("#voice-poll-status")?.innerHTML ?? "";
    return `${statusHTML}<p class="hint">Matches every field, ignoring case. Leave all fields empty for every new recording. Most filled fields wins; ties use the oldest workflow. Only the first 1000 transcript characters enter a run.</p>${[
      ["title", "Title contains"],
      ["words", "Title or transcript contains"],
      ["without", "Does not contain"]
    ].map(([k, l]) => `<label>${l}</label><input data-vm="${k}" value="${esc2(f[k] || "")}">`).join("")}`;
  }
  function emailPanel(f) {
    return `${mailbox ? `<p class="hint">Email to <b>${esc2(mailbox)}</b> that matches every field you fill in starts a run.</p>` : ""}
    <label>From</label><input data-e="from" value="${esc2((f.from || []).join(", "))}" placeholder="christina@example.com, @example.org">
    <p class="hint">Any of these, separated by commas. <code>@domain</code> is anyone there. Forged senders never match.</p>
    <label>To</label><input data-e="to" value="${esc2(f.to || "")}" placeholder="bot+receipts@example.com">
    <p class="hint">An address with a <code>+tag</code> lets you choose this workflow when you send.</p>
    <div class="fields">
      <div><label>Subject has</label><input data-e="subject" value="${esc2(f.subject || "")}"></div>
      <div><label>Has the words</label><input data-e="words" value="${esc2(f.words || "")}"></div>
      <div><label>Doesn't have</label><input data-e="without" value="${esc2(f.without || "")}"></div></div>
    <label class="check" style="margin-top:.8rem"><input type="checkbox" data-e="attachment"${f.attachment ? " checked" : ""}> Has an attachment</label>
    <label>Replies in the same thread</label><select data-e="replies">${opts([
      ["run", "go to the run the thread started"],
      ["new", "start a new run"],
      ["ignore", "are ignored"]
    ], f.replies || "run")}</select>
    <p class="hint">When the run asks you a question, your emailed reply is the answer. A reply after the run is over starts a new run.</p>
    <label>Which email this takes</label><div id="preview">${previewHTML(f)}</div>`;
  }
  function apiKeysPanel(enabled) {
    const fmtTime = (iso) => iso ? esc2(new Date(iso).toLocaleString()) : "never";
    const rows = apiKeys.length ? apiKeys.map((k) => `<li data-api-key-id="${esc2(k.id)}" style="padding:.55rem 0;border-top:1px solid var(--line);display:flex;flex-direction:column;gap:.2rem">
    <div style="display:flex;align-items:center;gap:.45rem;flex-wrap:wrap">
      <b>${esc2(k.name)}</b>
      ${k.revokedAt ? `<span class="badge">revoked</span>` : `<span class="status st-done">active</span>`}
      <span class="grow"></span>
      ${k.revokedAt ? "" : `<button type="button" class="btn ghost sm" data-revoke-api-key="${esc2(k.id)}">Revoke</button>`}
    </div>
    <div class="meta" style="display:flex;flex-wrap:wrap;gap:.2rem .7rem">
      <span class="mono">${esc2(k.prefix)}…</span>
      <span>Created ${fmtTime(k.createdAt)}</span>
      <span>Last used ${fmtTime(k.lastUsedAt)}</span>
      ${k.revokedAt ? `<span>Revoked ${fmtTime(k.revokedAt)}</span>` : ""}
    </div>
  </li>`).join("") : `<li class="meta" style="padding:.4rem 0">No API keys yet.</li>`;
    const reveal = revealedAPIKey ? `<div class="banner note" id="api-key-reveal" style="margin:.7rem 0">
    <p style="margin:0 0 .4rem"><b>Copy this API key now</b> — it will not be shown again.</p>
    <div style="display:flex;gap:.4rem;align-items:center;flex-wrap:wrap">
      <input type="text" class="mono" id="api-key-secret" readonly value="${esc2(revealedAPIKey.key)}" style="flex:1;min-width:12rem">
      <button type="button" class="btn sm" id="api-key-copy">Copy</button>
      <button type="button" class="btn sm ghost" id="api-key-hide">Done — hide key</button>
    </div>
  </div>` : "";
    const stateNote = enabled ? !saved.definition.apiTrigger ? `<p class="banner note">Save the workflow to enable API triggering for these keys.</p>` : "" : `<p class="banner note">API triggering is disabled for this workflow. New runs and retries are refused (403); existing runs remain readable and controllable until their key is revoked.</p>`;
    return `<div style="margin-top:1rem;padding-top:.8rem;border-top:1px solid var(--line)" id="api-keys-section">
    <h3 style="margin:0 0 .35rem;font-size:.95rem">API keys</h3>
    <p class="hint" style="margin-top:0">Trigger with <code>POST ${esc2(location.origin)}/api/workflow-api/runs</code> and <code>Authorization: Bearer &lt;key&gt;</code>. Each key is scoped to this workflow only.</p>
    ${stateNote}${reveal}
    ${enabled ? `<div style="display:flex;gap:.4rem;align-items:center;margin:.6rem 0">
      <input type="text" id="api-key-name" placeholder="Key name (e.g. ci-prod)" maxlength="100" style="flex:1;min-width:0">
      <button type="button" class="btn sm primary" id="api-key-create">Issue key</button>
    </div>` : ""}
    ${apiKeyNotice ? `<p class="meta" id="api-key-status">${esc2(apiKeyNotice)}</p>` : `<p class="meta" id="api-key-status" hidden></p>`}
    <ul style="list-style:none;margin:.4rem 0 0;padding:0">${rows}</ul>
  </div>`;
  }
  function inspector() {
    const d = def();
    const chips = `<div class="vars">${["input", "repo", "branch", "run"].map(V).map((v) => `<button type="button" data-var="${v}">${v}</button>`).join("")}</div>`;
    const agentFields = (o, pre) => {
      const ag = (o.provider || "").trim() === "antigravity";
      const choose = agentModelSelect(o, pre, modelGroups());
      if (o.modelGroup)
        return choose;
      return `${choose}<div class="fields">
      <div><label>Provider</label><input data-${pre}="provider" value="${esc2(o.provider)}" list="providers"></div>
      <div><label>Model</label><input data-${pre}="model" value="${esc2(o.model)}" placeholder="provider default"></div>
      <div><label>Thinking</label><select data-${pre}="thinking"${ag ? " disabled" : ""}>${ag ? `<option value="">in model ID</option>` : opts(THINKING.map((t) => [t, t || "default"]), o.thinking || "")}</select></div>
      <div><label>Speed</label><select data-${pre}="serviceTier"${isCodex(o) ? "" : " disabled"} title="Codex service tier. Faster tiers use more of the plan.">${tierSelect(o)}</select></div></div>
      <datalist id="providers">${providers.map((p) => `<option>${esc2(p)}</option>`).join("")}</datalist>`;
    };
    const panel = (ttl, sub, body) => `<div class="card-head"><h2>${ttl}</h2>${sub ? `<span class="meta grow">${sub}</span>` : ""}</div><div class="card-body">${body}</div>`;
    if (sel === "__trigger") {
      const hostOpts = hosts.map((h) => [h, h]);
      if (d.host && !hosts.includes(d.host))
        hostOpts.push([d.host, d.host + " (not in this account)"]);
      if (isV2(d))
        hostOpts.unshift(["", "Any container host of the pool"]);
      return panel("Trigger", "", `<label>Starts when</label><select data-d="trigger">${opts([
        ["task", "A task is submitted on the Workflows page"],
        ["manual", "Someone presses Run"],
        ["email", "An email arrives"],
        ["voice_memo", "A voice memo is transcribed in PDW"]
      ], d.trigger)}</select>
    ${d.trigger === "email" ? emailPanel(d.email || {}) : d.trigger === "voice_memo" ? voiceMemoPanel(d.voiceMemo) : `<p class="hint">What was submitted is ${V("input")} in the instructions.</p>`}
    <label style="display:flex;align-items:center;gap:.45rem;margin-top:.7rem;font-weight:500"><input type="checkbox" id="api-trigger-toggle"${d.apiTrigger ? " checked" : ""}> Allow triggering via API</label>
    <p class="hint">Works alongside the trigger above (task, manual, email or voice memo). Disabling stops new API starts and retries; existing runs remain readable until their key is revoked.</p>
    <label>Priority</label><select data-d="priority">${opts([
        ["", "Automatic — follow the trigger"],
        ["normal", "Normal — wait for host capacity"],
        ["immediate", "Immediate — skip the queue"]
      ], d.priority || "")}</select>
    <p class="hint">Automatic uses Immediate for email and voice memos, Normal otherwise. Immediate starts ahead of waiting runs, even when the host is busy. It can increase host load. Startup retries still wait for a ready host. Save to apply to future runs.</p>
    <label style="display:flex;align-items:center;gap:.45rem;margin-top:.7rem;font-weight:500"><input type="checkbox" id="runtime-v2-toggle"${isV2(d) ? " checked" : ""}> Run in a V2 container (runtime v2)</label>
    <p class="hint">Each run gets its own container on a container host of the pool, from the published runtime image, and its project finder, orchestrator and sub-agents all run in it, with model calls through the Agent API gateway. The host below pins it; leave it empty for any container host. The server must have WORKFLOW_CONTAINER_RUNTIME on. Off: runs use the host's Paseo (V1).</p>
    ${isV2(d) ? `<label>Container size</label>
    ${resourceFields(d.resources, data.resourceDefaults)}
    <p class="hint">What each run's container gets; leave one blank for its default. 1024 MB is 1 GB. CPUs and memory are its limits, and a run waits until a host has all three free. A run no host of the pool could ever fit is refused when it starts. Save to apply to future runs.</p>
    <label>Sign-off</label><select data-d="signoff">${opts([
        ["", "Risk — Zach signs off only risky changes"],
        ["none", "None — approve every sign-off step"],
        ["always", "Always — Zach signs off every run"]
      ], d.signoff || "")}</select>
    <p class="hint">At a sign-off step, Risk reads the run's change: migrations, auth, session or crypto code, deploy config, dependencies, CI, AGENTS.md and files that decide what a public repository shows need Zach, as does anything the content check finds risky; the rest is approved automatically and the run goes on. A run waiting for Zach holds no room, and he gets one digest of them at most every 2 hours. A step's Require explicit browser sign-off approval always needs him.</p>
    <label>Runs ask for PDW</label><select data-d="pdw">${pdwOpts(d.pdw)}</select>
    <p class="hint">Saved with the workflow. By default a V2 workflow's runs get read-only PDW, or full access while <a href="/settings/pdw">PDW settings</a> gives it; Read-only keeps them read-only whatever is set there. Their agents read the start-here skill through it at startup. A run gets PDW only where PDW access below (or a broader grant) allows it.</p>
    ${isV2(saved.definition) ? `<div id="pdw-access"></div>` : `<p class="hint">Save this workflow as V2 to grant it PDW access.</p>`}` : ""}
    <label>Runs on</label><select data-d="host">${d.host || isV2(d) ? "" : `<option value="" selected disabled>Pick a host</option>`}${opts(hostOpts, d.host || "")}</select>
    <p class="hint">${isV2(d) ? "A V2 run's container goes on this host, or on any container host of the pool when none is picked." : "Every run of this workflow happens on this host: its project is found among the host's repositories, and its worktree and agents are made there."}</p>
    ${d.apiTrigger || apiKeys.length > 0 ? apiKeysPanel(!!d.apiTrigger) : ""}`);
    }
    if (sel === "__project") {
      const p = d.project;
      return panel("Find the project", "Runs before the orchestrator, which lives in the worktree", `<label>The project is</label>
      <select data-p="mode">${opts([
        ["match", "Picked by an agent (or none)"],
        ["fixed", "Always one repository"],
        ["map", "Mapped from input keys (deterministic)"]
      ], p.mode)}</select>
      ${p.mode === "fixed" ? repoPicker(p) : p.mode === "map" ? projectRoutesPanel(p) : `${agentFields(p, "p")}<label>What the agent is told</label><textarea data-p="instructions" class="prompt">${esc2(p.instructions)}</textarea>
           <p class="hint">It also gets the task, the host's repositories, and how to answer.</p>`}
      <p class="hint">Then Intelligence makes a git worktree of the repository (or uses the home directory, for none) and starts the orchestrator in it.</p>`);
    }
    if (sel === "__orch") {
      const o = d.orchestrator;
      return panel("Orchestrator", "", `<p class="muted" style="margin-top:0">One per run, in the worktree. It gets one step at a time and decides when each is done. It never does the work itself.</p>
      ${agentFields(o, "o")}<label>Its standing instructions</label><textarea data-o="instructions" class="prompt" style="min-height:16rem">${esc2(o.instructions)}</textarea>
      <p class="hint">It also gets the run, the list of steps, the <code>intelligence workflow</code> commands (next, back, skip, ask, fail, answer) and the first step.</p>`);
    }
    const s = d.steps.find((x) => x.id === sel);
    if (!s)
      return panel("Steps", "", `<p class="muted">Select a step to edit it, or add one with +.</p>`);
    const i = d.steps.indexOf(s);
    return panel(`${KIND[s.kind]} ${i + 1}`, KIND_DESC[s.kind] ?? "", `<label>Title</label><input data-s="title" value="${esc2(s.title)}">
    <p class="hint mono">id: ${esc2(s.id)} · <code>intelligence workflow back ${esc2(s.id)}</code> returns here</p>
    <label>Kind</label><select data-s="kind">${opts(Object.entries(KIND), s.kind)}</select>
    ${s.kind === "signoff" ? `<label class="check" style="margin-top:.7rem"><input type="checkbox" data-s="requireHumanSignoff"${s.requireHumanSignoff ? " checked" : ""}> Require explicit browser sign-off approval (blocks API/email/plain-text replies and skips)</label>` : ""}
    <label>Instructions to the orchestrator</label><textarea data-s="instructions" class="prompt">${esc2(s.instructions)}</textarea>${chips}${modelTokenChips(modelGroups())}
    <p class="hint">${s.kind === "gate" ? "Say what to check and which step to send work back to." : s.kind === "signoff" ? "Say when to skip it, and what the note should hold. Zach replies on the run's page; his reply goes to the orchestrator." : "Say when the step is done."}</p>`);
  }
  function render() {
    const d = def();
    if (d.trigger === "email" && !d.email)
      d.email = { from: [], replies: "run" };
    if (d.trigger !== "email")
      delete d.email;
    if (d.trigger === "voice_memo" && !d.voiceMemo)
      d.voiceMemo = {};
    if (d.trigger !== "voice_memo")
      delete d.voiceMemo;
    head();
    const editorEl = $("#editor");
    if (!editorEl)
      return;
    if (json) {
      editorEl.innerHTML = `<div class="card" data-submit="#json-apply"><div class="card-head"><h2>As JSON</h2><span class="meta grow">What <code>PUT /api/workflows/{id}</code> takes as <code>definition</code>.</span><button class="btn sm" id="json-apply" title="⌘/Ctrl Enter">Apply</button></div>
      <div class="card-body"><textarea class="json" id="json" spellcheck="false">${esc2(JSON.stringify(def(), null, 2))}</textarea></div></div>`;
      const applyBtn = $("#json-apply");
      if (applyBtn) {
        applyBtn.onclick = () => {
          try {
            const jsonEl = $("#json");
            wf.definition = JSON.parse(jsonEl?.value ?? "{}");
            json = false;
            err("");
            markDirty(true);
          } catch (e) {
            err("JSON: " + (e instanceof Error ? e.message : String(e)));
          }
        };
      }
      return;
    }
    editorEl.innerHTML = `<div class="builder"><div class="pipe" id="pipe">${fixedCards()}${stepCards()}</div><aside class="inspector card" id="inspector">${inspector()}</aside></div>`;
    bind();
  }
  function newStep(kind) {
    let n = 1;
    let id;
    do {
      id = kind + "-" + n++;
    } while (def().steps.some((s) => s.id === id));
    return {
      id,
      kind,
      title: { step: "New step", gate: "New gate", signoff: "Zach's sign-off" }[kind],
      instructions: {
        step: `Have sub-agents …

Move on when …`,
        gate: `Have a fresh sub-agent check …

If it falls short, send it back to … with what is missing. Otherwise move on.`,
        signoff: `If …, skip this step.

Otherwise write Zach a note in Markdown with …, ask him, and do what his reply says.`
      }[kind]
    };
  }
  function insert(at, kind) {
    const s = newStep(kind);
    def().steps.splice(at, 0, s);
    sel = s.id;
    markDirty(true);
  }
  async function refreshAPIKeys() {
    const q = `SELECT id::text, name, key_prefix, created_at, last_used_at, revoked_at FROM workflow_api_keys WHERE workflow_id = '${wf.id}' ORDER BY created_at DESC, id DESC`;
    const res = await fetch("/api/sql", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ query: q, limit: 500 })
    });
    if (!res.ok)
      throw new Error(await res.text());
    const out = await res.json();
    apiKeys = (out.rows || []).map(([id, name, prefix, createdAt, lastUsedAt, revokedAt]) => ({
      id,
      name,
      prefix,
      createdAt,
      lastUsedAt,
      revokedAt
    }));
  }
  function bindRuntime() {
    const toggle = $("#runtime-v2-toggle");
    if (!toggle)
      return;
    toggle.onchange = () => {
      if (toggle.checked)
        def().runtime = "v2";
      else {
        delete def().runtime;
        delete def().signoff;
        delete def().pdw;
        delete def().resources;
      }
      markDirty(true);
    };
    $$("#inspector [data-r]").forEach((el) => {
      el.oninput = () => {
        setResource(def(), el.dataset.r, el.value);
        markDirty(false);
      };
    });
  }
  function bindAPIKeys() {
    const toggle = $("#api-trigger-toggle");
    if (toggle) {
      toggle.onchange = () => {
        if (toggle.checked)
          def().apiTrigger = true;
        else
          delete def().apiTrigger;
        markDirty(true);
      };
    }
    const createBtn = $("#api-key-create");
    const nameInput = $("#api-key-name");
    if (createBtn && nameInput) {
      const create = async () => {
        const name = nameInput.value.trim();
        if (!name) {
          apiKeyNotice = "Enter a name for this API key.";
          render();
          $("#api-key-name")?.focus();
          return;
        }
        createBtn.disabled = true;
        try {
          const res = await fetch("/api/workflows/" + wf.id + "/api-keys", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ name })
          });
          if (!res.ok) {
            const b = await res.json().catch(() => null);
            throw new Error(b?.error || await res.text());
          }
          revealedAPIKey = await res.json();
          apiKeyNotice = `Issued API key “${revealedAPIKey.name}”.`;
          await refreshAPIKeys();
          render();
        } catch (e) {
          apiKeyNotice = e instanceof Error ? e.message : String(e);
          render();
        }
      };
      createBtn.onclick = () => void create();
      nameInput.onkeydown = (e) => {
        if (e.key === "Enter") {
          e.preventDefault();
          create();
        }
      };
    }
    const copyBtn = $("#api-key-copy");
    if (copyBtn) {
      copyBtn.onclick = async () => {
        const secretEl = $("#api-key-secret");
        try {
          await navigator.clipboard.writeText(secretEl?.value ?? "");
          copyBtn.textContent = "Copied";
        } catch {
          secretEl?.select();
        }
      };
    }
    const hideBtn = $("#api-key-hide");
    if (hideBtn) {
      hideBtn.onclick = () => {
        revealedAPIKey = null;
        render();
      };
    }
    $$("[data-revoke-api-key]").forEach((btn) => {
      btn.onclick = async () => {
        const keyID = btn.dataset.revokeApiKey ?? "";
        if (!confirm("Revoke this API key? Callers using it will lose access immediately."))
          return;
        btn.disabled = true;
        try {
          const res = await fetch("/api/workflows/" + wf.id + "/api-keys/" + encodeURIComponent(keyID), {
            method: "DELETE"
          });
          if (!res.ok) {
            const b = await res.json().catch(() => null);
            throw new Error(b?.error || await res.text());
          }
          if (revealedAPIKey?.id === keyID)
            revealedAPIKey = null;
          apiKeyNotice = "API key revoked.";
          await refreshAPIKeys();
          render();
        } catch (e) {
          apiKeyNotice = e instanceof Error ? e.message : String(e);
          render();
        }
      };
    });
  }
  function bind() {
    const modelGroupsButton = $("#inspector [data-model-groups-open]");
    if (modelGroupsButton)
      modelGroupsButton.onclick = () => window.modelGroups?.open();
    const agentModelEl = $("#inspector [data-agent-model]");
    if (agentModelEl) {
      agentModelEl.onchange = () => {
        setAgentModel(agentModelEl.dataset.agentModel === "p" ? def().project : def().orchestrator, agentModelEl.value);
        markDirty(true);
      };
    }
    bindAPIKeys();
    bindRuntime();
    mountPDWAccess($("#pdw-access"), wf.id);
    $$("#pipe .node").forEach((el) => {
      el.onclick = (e) => {
        if (e.target instanceof Element && e.target.closest("[data-del]"))
          return;
        sel = el.dataset.id ?? "__trigger";
        render();
      };
      if (el.classList.contains("fixed"))
        return;
      el.ondragstart = (e) => {
        e.dataTransfer?.setData("text/plain", el.dataset.id ?? "");
        el.classList.add("dragging");
      };
      el.ondragend = () => el.classList.remove("dragging");
      el.ondragover = (e) => {
        e.preventDefault();
        const r = el.getBoundingClientRect();
        $$("#pipe .node").forEach((x) => x.classList.remove("drop-before", "drop-after"));
        el.classList.add(e.clientY < r.top + r.height / 2 ? "drop-before" : "drop-after");
      };
      el.ondragleave = () => el.classList.remove("drop-before", "drop-after");
      el.ondrop = (e) => {
        e.preventDefault();
        const steps = def().steps;
        const dragId = e.dataTransfer?.getData("text/plain") ?? "";
        const from = steps.findIndex((s) => s.id === dragId);
        if (from < 0 || steps[from]?.id === el.dataset.id) {
          render();
          return;
        }
        const before = el.classList.contains("drop-before");
        const [s] = steps.splice(from, 1);
        if (!s)
          return;
        const to = steps.findIndex((x) => x.id === el.dataset.id);
        steps.splice(before ? to : to + 1, 0, s);
        markDirty(true);
      };
    });
    $$("[data-del]").forEach((b) => {
      b.onclick = () => {
        def().steps = def().steps.filter((s) => s.id !== b.dataset.del);
        if (sel === b.dataset.del)
          sel = "__orch";
        markDirty(true);
      };
    });
    $$("[data-append]").forEach((b) => {
      b.onclick = () => insert(def().steps.length, b.dataset.append);
    });
    $$("[data-insert]").forEach((b) => {
      b.onclick = (e) => {
        e.stopPropagation();
        const m = $("#menu");
        if (!m)
          return;
        const r = b.getBoundingClientRect();
        m.innerHTML = Object.keys(KIND).map((k) => `<button data-k="${k}"><b>${KIND[k]}</b><span class="d">${KIND_DESC[k]}</span></button>`).join("");
        m.style.left = Math.max(8, Math.min(r.right + 8 + scrollX, innerWidth - 280)) + "px";
        m.style.top = r.top - 10 + scrollY + "px";
        m.hidden = false;
        $$("button", m).forEach((x) => {
          x.onclick = () => {
            m.hidden = true;
            insert(Number(b.dataset.insert), x.dataset.k);
          };
        });
      };
    });
    const on = (attr, target) => {
      $$(`#inspector [data-${attr}]`).forEach((el) => {
        const isCheck = el instanceof HTMLInputElement && el.type === "checkbox";
        const structural = el.tagName === "SELECT" || isCheck;
        el.addEventListener(structural ? "change" : "input", () => {
          const obj = target();
          const key = el.dataset[attr];
          if (!obj || !key)
            return;
          if (isCheck) {
            if (el.checked)
              obj[key] = true;
            else
              delete obj[key];
          } else {
            obj[key] = el.value;
          }
          if (key === "kind" && el.value !== "signoff")
            delete obj.requireHumanSignoff;
          if (attr === "p" && key === "mode") {
            const p = obj;
            if (el.value === "map") {
              delete p.directory;
              delete p.modelGroup;
              delete p.provider;
              delete p.model;
              delete p.thinking;
              delete p.serviceTier;
              delete p.instructions;
              if (!Array.isArray(p.routes) || !p.routes.length)
                p.routes = [{ slug: "", directory: "", keys: [] }];
            } else {
              delete p.routes;
              delete p.treeSource;
              if (el.value === "fixed") {
                delete p.modelGroup;
                delete p.provider;
                delete p.model;
                delete p.thinking;
                delete p.serviceTier;
                delete p.instructions;
              } else {
                delete p.directory;
                if (!p.provider && !p.modelGroup)
                  p.provider = "claude";
                if (!p.instructions)
                  p.instructions = "";
              }
            }
          }
          if (key === "serviceTier" && !el.value)
            delete obj.serviceTier;
          if (key === "provider") {
            const tierEl = $(`#inspector [data-${attr}="serviceTier"]`);
            if (tierEl) {
              if (!isCodex(obj))
                delete obj.serviceTier;
              tierEl.disabled = !isCodex(obj);
              tierEl.innerHTML = tierSelect(obj);
            }
            const thinkingEl = $(`#inspector [data-${attr}="thinking"]`);
            if (thinkingEl) {
              const ag = el.value.trim() === "antigravity";
              if (ag)
                obj.thinking = "";
              thinkingEl.disabled = ag;
              thinkingEl.innerHTML = ag ? `<option value="">in model ID</option>` : opts(THINKING.map((t) => [t, t || "default"]), String(obj.thinking || ""));
            }
          }
          if (structural) {
            markDirty(true);
            return;
          }
          markDirty(false);
          const s = def().steps.find((x) => x.id === sel);
          const card = s ? $(`#pipe .node[data-id="${CSS.escape(s.id)}"]`) : null;
          if (s && card) {
            const ttl = $(".ttl", card);
            const instr = $(".instr", card);
            if (ttl)
              ttl.textContent = s.title;
            if (instr)
              instr.innerHTML = vars(s.instructions);
          }
        });
      });
    };
    const pick = $("#repo-pick");
    if (pick) {
      pick.onchange = () => {
        typingDir = pick.value === "__other";
        def().project.directory = typingDir ? allRepos.some((r) => r.directory === def().project.directory) ? "" : def().project.directory : pick.value;
        markDirty(true);
      };
    }
    const addRouteBtn = $("#add-project-route");
    if (addRouteBtn) {
      addRouteBtn.onclick = () => {
        const p = def().project;
        if (!Array.isArray(p.routes))
          p.routes = [];
        p.routes.push({ slug: "", directory: "", keys: [] });
        markDirty(true);
      };
    }
    $$("#inspector [data-route-del]").forEach((btn) => {
      btn.onclick = () => {
        const idx = Number(btn.dataset.routeDel);
        const routes = def().project.routes;
        if (Array.isArray(routes))
          routes.splice(idx, 1);
        markDirty(true);
      };
    });
    $$("#inspector [data-route-i]").forEach((el) => {
      el.addEventListener("input", () => {
        const idx = Number(el.dataset.routeI);
        const field = el.dataset.routeF;
        const rt = def().project.routes?.[idx];
        if (!rt)
          return;
        if (field === "keys") {
          rt.keys = el.value.split(/[\n,]+/).map((s) => s.trim()).filter(Boolean);
        } else if (field === "slug") {
          const v = el.value.trim();
          if (v)
            rt.slug = v;
          else
            delete rt.slug;
        } else if (field === "directory") {
          rt.directory = el.value;
        }
        markDirty(false);
        const card = $(`#pipe .node[data-id="__project"] .nb`);
        if (card) {
          const p = def().project;
          const n = (p.routes || []).length;
          card.textContent = `Mapped from input keys (${n} ${n === 1 ? "route" : "routes"}${p.treeSource?.directory ? " · Git-verified tree" : ""}). Fails closed on unmapped or mixed keys.`;
        }
      });
    });
    $$("#inspector [data-ts]").forEach((el) => {
      el.addEventListener("input", () => {
        const p = def().project;
        const dir = $("#inspector [data-ts='directory']")?.value.trim() || "";
        const rel = $("#inspector [data-ts='path']")?.value.trim() || "";
        if (!dir && !rel)
          delete p.treeSource;
        else
          p.treeSource = { directory: dir, path: rel };
        markDirty(false);
        const card = $(`#pipe .node[data-id="__project"] .nb`);
        if (card) {
          const n = (p.routes || []).length;
          card.textContent = `Mapped from input keys (${n} ${n === 1 ? "route" : "routes"}${p.treeSource?.directory ? " · Git-verified tree" : ""}). Fails closed on unmapped or mixed keys.`;
        }
      });
    });
    $$("#inspector [data-e]").forEach((el) => {
      const isCheck = el instanceof HTMLInputElement && el.type === "checkbox";
      el.addEventListener(isCheck || el.tagName === "SELECT" ? "change" : "input", () => {
        const f = def().email;
        const k = el.dataset.e;
        if (!f || !k)
          return;
        const val = k === "from" ? el.value.split(",").map((s) => s.trim()).filter(Boolean) : isCheck ? el.checked : el.value;
        f[k] = val;
        if (!val || Array.isArray(val) && !val.length)
          delete f[k];
        markDirty(false);
        const prev = $("#preview");
        if (prev)
          prev.innerHTML = previewHTML(f);
        bindPreview();
        const card = $(`#pipe .node[data-id="__trigger"] .nb`);
        if (card?.firstChild)
          card.firstChild.textContent = emailSummary(f);
      });
    });
    $$("#inspector [data-vm]").forEach((el) => {
      el.oninput = () => {
        const vm = def().voiceMemo;
        const k = el.dataset.vm;
        if (vm && k)
          vm[k] = el.value;
        markDirty(false);
      };
    });
    bindPreview();
    on("d", def);
    on("p", () => def().project);
    on("o", () => def().orchestrator);
    on("s", () => def().steps.find((x) => x.id === sel));
    $$("#inspector [data-var]").forEach((b) => {
      b.onclick = () => {
        const t = $("#inspector textarea.prompt");
        const v = b.dataset.var ?? "";
        if (!t)
          return;
        const a = t.selectionStart;
        const z = t.selectionEnd;
        t.value = t.value.slice(0, a) + v + t.value.slice(z);
        t.focus();
        t.selectionStart = t.selectionEnd = a + v.length;
        t.dispatchEvent(new Event("input"));
      };
    });
  }
  function bindPreview() {
    const a = $("#preview-all");
    if (a) {
      a.onclick = (e) => {
        e.preventDefault();
        showAll = !showAll;
        const prev = $("#preview");
        if (prev)
          prev.innerHTML = previewHTML(def().email);
        bindPreview();
      };
    }
  }
  document.addEventListener("click", (e) => {
    const target = e.target;
    const menu = $("#menu");
    if (menu && (!(target instanceof Element) || !target.closest("#menu") && !target.closest("[data-insert]"))) {
      menu.hidden = true;
    }
  });
  var nameInput = $("#wf-name");
  if (nameInput)
    nameInput.oninput = () => {
      wf.name = nameInput.value;
      markDirty(false);
    };
  var descInput = $("#wf-desc");
  if (descInput)
    descInput.oninput = () => {
      wf.description = descInput.value;
      markDirty(false);
    };
  var visBtn = $("#v-vis");
  if (visBtn)
    visBtn.onclick = (e) => {
      e.preventDefault();
      json = false;
      render();
    };
  var jsonBtn = $("#v-json");
  if (jsonBtn)
    jsonBtn.onclick = (e) => {
      e.preventDefault();
      json = true;
      render();
    };
  var discardBtn = $("#discard");
  if (discardBtn) {
    discardBtn.onclick = () => {
      wf = structuredClone(saved);
      dirty = false;
      err("");
      render();
    };
  }
  async function save() {
    const res = await fetch("/api/workflows/" + wf.id, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: wf.name, description: wf.description, definition: def() })
    });
    if (!res.ok) {
      err(await res.text());
      return false;
    }
    const out = await res.json();
    wf.version = out.version;
    Object.assign(saved, structuredClone(wf));
    rereadPDWAccess(wf.id);
    dirty = false;
    err("");
    const crumb = $("#crumb");
    if (crumb)
      crumb.textContent = wf.name;
    document.title = wf.name + " · Intelligence";
    render();
    return true;
  }
  var saveBtn = $("#save");
  if (saveBtn)
    saveBtn.onclick = () => void save();
  $("#make-variant")?.addEventListener("click", async () => {
    if (dirty && !(confirm("Save this version first, then make a variant of it?") && await save()))
      return;
    const name = prompt("Name the variant. Then choose its orchestrator model and its trigger.", saved.name + " (variant)");
    if (!name)
      return;
    const d = structuredClone(saved.definition);
    if (d.trigger === "email" || d.trigger === "voice_memo") {
      d.trigger = "manual";
      delete d.email;
      delete d.voiceMemo;
    }
    const res = await fetch("/api/workflows", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name, description: saved.description, definition: d, variantOf: saved.id })
    });
    if (!res.ok) {
      err(await res.text());
      return;
    }
    location.href = "/workflows/" + (await res.json()).id;
  });
  $("#detach-variant")?.addEventListener("click", async () => {
    if (!confirm("Detach “" + saved.name + "” from “" + (saved.variantOfName ?? "") + "”? It keeps its current steps and prompt, and stops getting the changes made there.")) {
      return;
    }
    const res = await fetch("/api/workflows/" + wf.id, {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: saved.name, description: saved.description, definition: saved.definition, variantOf: "" })
    });
    if (!res.ok) {
      err(await res.text());
      return;
    }
    dirty = false;
    location.reload();
  });
  var deleteBtn = $("#delete");
  if (deleteBtn) {
    deleteBtn.onclick = async () => {
      if (!confirm("Delete the workflow “" + saved.name + "”? Its past runs stay readable; it cannot be run again."))
        return;
      const res = await fetch("/api/workflows/" + wf.id, { method: "DELETE" });
      if (!res.ok) {
        err(await res.text());
        return;
      }
      dirty = false;
      location.href = "/workflows";
    };
  }
  var runBtn = $("#run");
  if (runBtn) {
    runBtn.onclick = async () => {
      if (dirty && !(confirm("Save this version first, then run it?") && await save()))
        return;
      const dlg = $("#start");
      if (dlg) {
        dlg.returnValue = "";
        const box = $("#s-environment");
        if (box)
          box.hidden = !isV2(saved.definition);
        const without = $("#s-without-environment");
        if (without)
          without.checked = false;
        dlg.showModal();
      }
    };
  }
  var sInput = $("#s-input");
  var runImages = sInput && globalThis.imageAttachments ? globalThis.imageAttachments(sInput) : null;
  var modalSecretsList = $("#s-secrets-list");
  var modalSecretSeq = 0;
  function makeModalSecretValueEl(id, multiline) {
    if (multiline) {
      const el = document.createElement("textarea");
      el.id = id;
      el.dataset.adhocValue = "true";
      el.setAttribute("autocorrect", "off");
      el.setAttribute("autocapitalize", "off");
      el.spellcheck = false;
      el.className = "secret-multiline masked";
      el.rows = 3;
      el.autocomplete = "off";
      el.placeholder = "Secret value (several lines allowed)";
      return el;
    }
    const el = document.createElement("input");
    el.id = id;
    el.dataset.adhocValue = "true";
    el.setAttribute("autocorrect", "off");
    el.setAttribute("autocapitalize", "off");
    el.spellcheck = false;
    el.type = "password";
    el.autocomplete = "new-password";
    el.placeholder = "Secret value";
    return el;
  }
  $("#add-s-secret")?.addEventListener("click", () => {
    if (!modalSecretsList)
      return;
    const id = "modal-secret-" + ++modalSecretSeq;
    const row = document.createElement("div");
    row.className = "adhoc-secret-row";
    row.dataset.adhocRow = "true";
    const head = document.createElement("div");
    head.className = "adhoc-secret-head";
    const nameInput = document.createElement("input");
    nameInput.type = "text";
    nameInput.dataset.adhocName = "true";
    nameInput.placeholder = "Secret name (e.g. Stripe API key)";
    nameInput.autocomplete = "off";
    const mlLabel = document.createElement("label");
    mlLabel.className = "adhoc-secret-ml";
    const mlCheck = document.createElement("input");
    mlCheck.type = "checkbox";
    mlCheck.dataset.adhocMultiline = "true";
    mlLabel.append(mlCheck, " Multiline");
    const rmBtn = document.createElement("button");
    rmBtn.type = "button";
    rmBtn.className = "btn sm ghost";
    rmBtn.textContent = "Remove";
    rmBtn.onclick = () => {
      const v = row.querySelector("[data-adhoc-value]");
      if (v)
        v.value = "";
      row.remove();
    };
    head.append(nameInput, mlLabel, rmBtn);
    const valRow = document.createElement("div");
    valRow.className = "secret-input-row";
    const valInput = makeModalSecretValueEl(id, false);
    const toggleBtn = document.createElement("button");
    toggleBtn.type = "button";
    toggleBtn.className = "btn sm ghost";
    toggleBtn.textContent = "Show";
    toggleBtn.onclick = () => {
      const cur = row.querySelector("[data-adhoc-value]");
      if (!cur)
        return;
      if (cur instanceof HTMLTextAreaElement) {
        toggleBtn.textContent = cur.classList.toggle("masked") ? "Show" : "Hide";
      } else {
        const show = cur.type === "password";
        cur.type = show ? "text" : "password";
        toggleBtn.textContent = show ? "Hide" : "Show";
      }
    };
    mlCheck.onchange = () => {
      const prev = row.querySelector("[data-adhoc-value]");
      const curVal = prev ? prev.value : "";
      const next = makeModalSecretValueEl(id, mlCheck.checked);
      next.value = curVal;
      if (prev)
        prev.replaceWith(next);
      toggleBtn.textContent = "Show";
    };
    valRow.append(valInput, toggleBtn);
    row.append(head, valRow);
    modalSecretsList.append(row);
    nameInput.focus();
  });
  var starting = false;
  var startForm = $("#start form");
  startForm?.addEventListener("submit", async (e) => {
    const submitter = e.submitter;
    if (submitter?.value === "cancel")
      return;
    e.preventDefault();
    if (!sInput)
      return;
    const input = sInput.value.trim();
    const sErr = $("#s-error");
    if (!input || starting)
      return;
    const secrets = [];
    try {
      modalSecretsList?.querySelectorAll("[data-adhoc-row]").forEach((row) => {
        const name = (row.querySelector("[data-adhoc-name]")?.value || "").trim();
        const val = row.querySelector("[data-adhoc-value]")?.value || "";
        const ml = !!row.querySelector("[data-adhoc-multiline]")?.checked;
        if (!name && !val)
          return;
        if (!name || !val)
          throw new Error("Each added secret needs both a name and a value (or remove the row).");
        secrets.push({ name, value: val, multiline: ml });
      });
    } catch (ex) {
      if (sErr) {
        sErr.textContent = ex instanceof Error ? ex.message : String(ex);
        sErr.hidden = false;
      }
      return;
    }
    starting = true;
    const button = $("#start form .primary");
    if (button)
      button.disabled = true;
    try {
      const sSummary = ($("#s-summary")?.value || "").trim();
      const payload = {
        workflowId: wf.id,
        input: runImages ? await runImages.prompt(input) : input
      };
      if (sSummary)
        payload.summary = sSummary;
      if (secrets.length > 0)
        payload.secrets = secrets;
      if ($("#s-without-environment")?.checked)
        payload.withoutEnvironment = true;
      const res = await fetch("/api/workflow-runs", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload)
      });
      if (!res.ok)
        throw new Error(await res.text());
      modalSecretsList?.querySelectorAll("[data-adhoc-value]").forEach((el) => {
        el.value = "";
      });
      location.href = "/workflow-runs/" + (await res.json()).id;
    } catch (ex) {
      if (sErr) {
        sErr.textContent = ex instanceof Error ? ex.message : String(ex);
        sErr.hidden = false;
      }
    } finally {
      starting = false;
      if (button)
        button.disabled = false;
    }
  });
  var startDlg = $("#start");
  if (typeof window.dictation === "function" && startDlg && startForm?.dataset.dictation) {
    const start = startForm.querySelector('[value="ok"]');
    const error = $("#s-error");
    const clearWarning = () => {
      if (error) {
        error.textContent = "";
        error.hidden = true;
      }
    };
    startDlg.addEventListener("toggle", clearWarning);
    window.dictation({
      text: sInput,
      tokenPath: startForm.dataset.dictation,
      mic: document.getElementById("dictate"),
      row: startForm.querySelector(".form-actions"),
      label: () => start?.textContent ?? "",
      send: () => startForm.requestSubmit(start),
      active: () => startDlg.open,
      onstart: clearWarning,
      warn: (msg) => {
        if (error) {
          error.textContent = msg;
          error.hidden = false;
        }
      }
    });
  }
  window.addEventListener("beforeunload", (e) => {
    if (dirty)
      e.preventDefault();
  });
  document.addEventListener("modelgroupschange", () => {
    if (!json)
      render();
  });
  render();
})();

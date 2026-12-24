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

  // internal/web/ts/lib/pdwstanding.ts
  var when = (iso) => iso ? new Date(iso).toLocaleString() : "";
  var approvalText = (a) => a === "none" ? "no further approval" : a === "per_use" ? "approval of every use" : "your approval of each run";
  function who(e) {
    if (e.principal_kind === "repo")
      return `Runs in the repository ${e.principal}`;
    return e.workflow_name ? `Workflow ${e.workflow_name}` : `Workflow ${e.principal}`;
  }
  function terms(e) {
    const access = e.access === "read" ? "read-only" : "read and write";
    return `${access}, ${approvalText(e.effective_approval)}${e.expires_at ? `, until ${when(e.expires_at)}` : ", no expiry"}`;
  }
  var actionText = {
    standing_read_enabled: "Turned standing read-only PDW on",
    standing_read_revoked: "Revoked standing read-only PDW",
    grant_superseded: "Moved a workflow grant to standing read",
    grant_restored: "Restored a workflow grant",
    standing_full_enabled: "Allowed full PDW access",
    standing_full_revoked: "Returned standing PDW to read-only"
  };
  function auditHTML(events) {
    if (!events.length)
      return `<p class="meta" id="pdw-audit-empty">No changes yet.</p>`;
    return `<ul class="pdw-list" id="pdw-audit-list">${events.map((e) => `<li><b>${esc(actionText[e.action] || e.action)}</b><span class="meta">${esc(when(e.at))} by ${esc(e.actor)}</span><span class="pdw-why">${esc(e.scope)}</span></li>`).join("")}</ul>`;
  }
  function statusHTML(r) {
    const saved = r.state !== "on" ? "off" : r.blocked_reason ? "on (saved), but not in effect: see below" : "on (saved)";
    let broker;
    if (r.broker_enforces_standing) {
      broker = `enforced: a secret broker that knows standing read (${esc(r.broker_version || "unknown version")}) reported in ${esc(when(r.broker_seen_at))}. A broker of an older release that still serves runs does not report, and keeps asking for approval of each run.`;
    } else if (r.broker_seen_at) {
      broker = `not confirmed: the secret broker last reported in ${esc(when(r.broker_seen_at))}${r.broker_version ? ` (${esc(r.broker_version)})` : ""} without enforcing it now. Until one does, runs keep asking for approval of each run, as before.`;
    } else {
      broker = "not confirmed: no secret broker has reported that it enforces standing read. An older broker ignores it, so runs keep asking for approval of each run, as before.";
    }
    let issuer;
    if (!r.issuer_sealed) {
      issuer = "none: the secret broker holds no PDW issuer for this account, so no run can get a PDW token even where access is allowed.";
    } else {
      const n = r.children_since_issuer ?? 0;
      issuer = `sealed ${esc(when(r.issuer_sealed_at))}. Since then it minted ${n} run token${n === 1 ? "" : "s"}${r.last_child_minted_at ? `, the last ${esc(when(r.last_child_minted_at))}` : ""}. Whether it can mint for a given workflow is known only when one of its runs asks: PDW decides which workflows the issuer may act for.`;
      const un = r.unasserted_workflows || [];
      issuer += " Where PDW declines to let it assert a workflow, the run still gets an ordinary agent token, with the run's own access, so this is not a limit on which workflows reach PDW.";
      if (un.length)
        issuer += ` It minted without asserting ${un.map((w) => esc(w)).join(", ")}: those runs reach PDW as plain agent tokens.`;
    }
    return `<dl class="pdw-facts" id="pdw-standing-status-grid" style="margin:.2rem 0 .5rem"><dt><b>Saved policy</b></dt><dd id="pdw-saved">${saved}</dd><dt><b>Secret broker</b></dt><dd id="pdw-broker">${broker}</dd><dt><b>PDW issuer</b></dt><dd id="pdw-issuer">${issuer}</dd></dl>`;
  }
  var approvalRank = { none: 0, per_run: 1, per_use: 2 };
  function overrideHTML(r) {
    const head = `<p id="pdw-standing-status"><span class="badge">on, not in effect</span> Standing read is saved (turned on by ${esc(r.granted_by || "")} ${esc(when(r.granted_at))}), but runs do not get it now.`;
    if (r.blocked_reason === "account_grant") {
      const grants = r.account_grants || [];
      const items = grants.map((g) => {
        const approval = g.approval && (approvalRank[g.approval] ?? 0) > (approvalRank[r.catalog_approval] ?? 0) ? g.approval : r.catalog_approval;
        return `<li data-account-grant="${esc(g.id)}">Every run of the account: ${g.access === "read" ? "read-only" : "read and write (no access limit set on the grant; a workflow that asks for read still gets read)"}, ${esc(approvalText(approval))}, ${g.expires_at ? `until ${esc(when(g.expires_at))}` : "no expiry"}, granted by ${esc(g.granted_by)}</li>`;
      }).join("");
      return `${head} An account-wide PDW grant decides for every run instead, and it ranks above standing read:</p><ul class="pdw-list" id="pdw-standing-override">${items}</ul><p class="hint">Standing read takes effect again for new runs once that grant ends or is revoked (it is not changed here).</p>`;
    }
    return `${head} The account's PDW policy asks for approval of every use, which standing read never lowers, and one PDW token cannot be approved per use: runs get no PDW through it.</p><p class="hint" id="pdw-standing-override">Standing read takes effect again once the account's PDW policy asks for approval per run or none.</p>`;
  }
  function fullHTML(s) {
    const r = s.row;
    if (!r || r.state !== "on")
      return "";
    const back = `<button type="button" class="btn sm" id="pdw-full-revoke">Return to read-only</button></div>`;
    if (r.blocked_reason) {
      if (r.full_state !== "on")
        return "";
      const decides = r.blocked_reason === "account_grant" ? "the account-wide grant above decides for every run" : "the account's PDW policy asks for approval of every use";
      return `<div id="pdw-full"><p id="pdw-full-status"><span class="badge">full access on, not in effect</span> Full access is saved (turned on by ${esc(r.full_access_by || "")} ${esc(when(r.full_access_at))}), but no run gets it while ${decides}. It applies again, to V2 runs that started since then, once standing read is in effect again.</p>
    ${back}`;
    }
    const broker = r.broker_enforces_full ? "The secret broker enforces it." : "<b>Not confirmed:</b> no secret broker that enforces full access has reported in the last 5 minutes. Until one does, runs get read-only.";
    const keep = r.read_workflows.length ? ` These workflows say read-only themselves and keep it: ${r.read_workflows.map((w) => esc(w)).join(", ")}.` : "";
    if (r.full_state === "on") {
      return `<div id="pdw-full"><p id="pdw-full-status"><span class="status st-done">full access saved</span> V2 runs that started since ${esc(when(r.full_access_at))} have the same PDW tools as V1 runs, unless a grant above decides for them or their workflow says read-only. Turned on by ${esc(r.full_access_by || "")}. <span id="pdw-full-broker">${broker}</span>${keep}</p>
    ${back}`;
    }
    const moved = r.superseded.length ? ` So do the workflows whose own read-only grants you moved to standing read: ${r.superseded.map((g) => esc(g.workflow_name || g.principal)).join(", ")}.` : "";
    return `<div id="pdw-full"><p id="pdw-full-status" style="margin:.8rem 0 .3rem"><b>Full access, the same as V1 runs</b> <span class="badge">off</span></p>
    <div id="pdw-full-review" class="banner note"><b>You are about to allow</b> full PDW access for V2 runs that start from now on: every PDW tool and every connected tool, writes and proposals included. PDW's own review and approval rules decide each mutation, as they do for V1 runs; a connected tool that writes without PDW's review acts at once.
    <p style="margin:.4rem 0 0">Workflows whose Runs ask for PDW is Default or Read and write get it.${moved}${keep} Grants above keep deciding for their runs, and runs already started stay read-only. No run can approve a mutation, manage tokens or use another run's access. <span id="pdw-full-broker">${broker}</span></p></div>
    <label class="check" style="margin-top:.5rem"><input type="checkbox" id="pdw-full-confirm"${s.fullConfirmed ? " checked" : ""}> I understand that new V2 runs can use every PDW tool, writes included, without asking me first.</label>
    <div style="margin-top:.5rem"><button type="button" class="btn sm primary" id="pdw-full-enable"${s.fullConfirmed ? "" : " disabled"}>Allow full PDW access</button></div></div>`;
  }
  function standingHTML(s) {
    const r = s.row;
    if (!r) {
      return `<p class="banner note" id="pdw-standing-setup">PDW is not set up for this account yet. Give a V2 workflow PDW access from its page (Trigger, PDW access) first; that adds PDW to the account's secret catalog.</p>`;
    }
    const parts = [];
    parts.push(statusHTML(r));
    if (r.state === "on" && r.blocked_reason) {
      parts.push(overrideHTML(r));
    } else if (r.state === "on") {
      parts.push(`<p id="pdw-standing-status"><span class="status st-done">on</span> Saved: every V2 workflow's runs that started since ${esc(when(r.granted_at))} read PDW with no further approval, unless a grant below decides for them. Turned on by ${esc(r.granted_by || "")}.</p>`);
    } else {
      parts.push(`<p id="pdw-standing-status"><span class="badge">off</span> V2 runs get PDW only where a workflow, repository or account-wide grant allows it. The account's PDW policy asks for ${esc(approvalText(r.catalog_approval))}.</p>`);
    }
    if (r.exceptions.length) {
      const choose = r.state === "off" && !r.blocked_reason;
      parts.push(`<div id="pdw-exceptions"><p style="margin:.5rem 0 .2rem"><b>Grants that keep deciding for their runs</b> (${r.state === "on" ? "exceptions to standing read" : "they stay as they are unless you move one below"}):</p><ul class="pdw-list">${r.exceptions.map((e) => {
        const label = `${esc(who(e))}: ${esc(terms(e))}`;
        if (!choose)
          return `<li data-grant="${esc(e.id)}">${label}</li>`;
        if (!e.selectable)
          return `<li data-grant="${esc(e.id)}">${label}<span class="pdw-why">Stays: ${esc(e.reason)}.</span></li>`;
        return `<li data-grant="${esc(e.id)}"><label class="check"><input type="checkbox" data-move="${esc(e.id)}"${s.selected.has(e.id) ? " checked" : ""}> Move to standing read: ${label}</label><span class="pdw-why">Unticked, it keeps deciding for its runs. Ticked, its runs that start after you confirm read with no further approval; earlier runs keep this grant.</span></li>`;
      }).join("")}</ul></div>`);
    }
    if (r.superseded.length) {
      parts.push(`<div id="pdw-superseded"><p style="margin:.5rem 0 .2rem"><b>Workflow grants moved to standing read</b> (they still decide for runs that started before; revoking standing read restores them):</p><ul class="pdw-list">${r.superseded.map((g) => `<li>${esc(who(g))}: ${g.access === "read" ? "read-only" : "read and write"}, ${esc(approvalText(g.approval))}, moved ${esc(when(g.superseded_at))} by ${esc(g.superseded_by)}</li>`).join("")}</ul></div>`);
    }
    if (r.state === "on") {
      parts.push(fullHTML(s));
      parts.push(`<div style="display:flex;gap:.4rem;margin-top:.6rem"><button type="button" class="btn sm" id="pdw-standing-revoke">Revoke standing read</button></div>`);
      return parts.join("");
    }
    if (r.blocked_reason === "account_grant") {
      parts.push(`<p class="banner note" id="pdw-standing-blocked">An account-wide PDW grant already decides for every run, so standing read would never apply. Revoke it first (it is not changed here), then come back.</p>`);
      return parts.join("");
    }
    if (r.blocked_reason) {
      parts.push(`<p class="banner note" id="pdw-standing-blocked">The account's PDW policy asks for approval of every use, so standing read cannot apply.</p>`);
      return parts.join("");
    }
    const moving = r.exceptions.filter((e) => s.selected.has(e.id));
    parts.push(`<div id="pdw-standing-review" class="banner note" style="margin-top:.6rem"><b>You are about to allow</b> read-only PDW, with no further approval, for every V2 workflow of this account, now and later, for runs that start from now on.
    ${moving.length ? `It also moves ${moving.length === 1 ? "this grant" : `these ${moving.length} grants`} to standing read: ${moving.map((e) => esc(who(e))).join(", ")}.` : "No grant is moved."}
    ${r.exceptions.length - moving.length ? ` ${r.exceptions.length - moving.length} other grant${r.exceptions.length - moving.length === 1 ? " keeps" : "s keep"} deciding for their runs.` : ""}
    Write access, other secrets, SSH and runs already started are not changed.
    <p style="margin:.4rem 0 0" id="pdw-standing-assertion"><b>The issuer does not limit which workflows read.</b> When PDW declines to let the issuer assert a workflow's identity, the secret broker still mints that run an ordinary agent token (without the workflow's identity, and read-only by the proxy), so the issuer's list of workflows it may act for is not a project or workflow access restriction: every V2 workflow covered here can read. What limits it is this choice, the read-only proxy and the grants above.</p></div>
    <label class="check" style="margin-top:.5rem"><input type="checkbox" id="pdw-standing-confirm"${s.confirmed ? " checked" : ""}> I understand that every current and future V2 workflow's new runs can read my PDW data without asking me first.</label>
    <div style="display:flex;gap:.4rem;margin-top:.5rem"><button type="button" class="btn sm primary" id="pdw-standing-enable"${s.confirmed ? "" : " disabled"}>Allow standing read-only PDW</button></div>`);
    return parts.join("");
  }
  async function loadStanding() {
    const [rows, events] = await Promise.all([
      querySQLRows(`SELECT to_jsonb(s) || to_jsonb(f) FROM pdw_standing_read s JOIN pdw_standing_full f USING (account_id)`),
      querySQLRows(`SELECT at, actor, action, scope FROM secret_policy_events ORDER BY at DESC, id DESC LIMIT 50`)
    ]);
    const raw = rows[0]?.[0];
    const row = raw && typeof raw === "object" ? raw : typeof raw === "string" ? JSON.parse(raw) : null;
    return { row, events: events.map((e) => ({ at: String(e[0] ?? ""), actor: String(e[1] ?? ""), action: String(e[2] ?? ""), scope: String(e[3] ?? "") })) };
  }
  function mountStanding(root, audit, progress) {
    const s = { row: null, selected: new Set, confirmed: false, fullConfirmed: false, events: [] };
    const say = (text, warn = false) => {
      if (!progress)
        return;
      progress.textContent = text;
      progress.className = warn ? "progress warn" : "meta";
    };
    const draw = () => {
      root.innerHTML = standingHTML(s);
      if (audit)
        audit.innerHTML = auditHTML(s.events);
      wire();
    };
    const reload = async () => {
      try {
        const got = await loadStanding();
        s.row = got.row;
        s.events = got.events;
        const ids = new Set((s.row?.exceptions || []).map((e) => e.id));
        s.selected = new Set([...s.selected].filter((id) => ids.has(id)));
      } catch (e) {
        say(e instanceof Error ? e.message : String(e), true);
      }
      s.confirmed = false;
      s.fullConfirmed = false;
      draw();
    };
    const saveFull = async (button, method, body, done) => {
      button.disabled = true;
      say("Saving…");
      try {
        await fetchJSON(method, "/api/pdw/standing-read", { access: "full", ...body });
        say(done);
      } catch (e) {
        say(`${e instanceof Error ? e.message : String(e)} Nothing was changed.`, true);
      }
      await reload();
    };
    const wire = () => {
      root.querySelectorAll("[data-move]").forEach((box) => {
        box.onchange = () => {
          const id = box.dataset.move || "";
          if (box.checked)
            s.selected.add(id);
          else
            s.selected.delete(id);
          s.confirmed = false;
          draw();
        };
      });
      const confirmBox = root.querySelector("#pdw-standing-confirm");
      if (confirmBox) {
        confirmBox.onchange = () => {
          s.confirmed = confirmBox.checked;
          draw();
        };
      }
      const enable = root.querySelector("#pdw-standing-enable");
      if (enable && s.row) {
        const row = s.row;
        enable.onclick = async () => {
          if (!s.confirmed)
            return;
          enable.disabled = true;
          say("Saving…");
          try {
            await fetchJSON("POST", "/api/pdw/standing-read", {
              confirm: true,
              review_token: row.review_token,
              transition_grant_ids: [...s.selected]
            });
            s.selected.clear();
            say("Standing read-only PDW is on for V2 runs that start from now on.");
          } catch (e) {
            say(`${e instanceof Error ? e.message : String(e)} Nothing was changed.`, true);
          }
          await reload();
        };
      }
      const fullBox = root.querySelector("#pdw-full-confirm");
      if (fullBox) {
        fullBox.onchange = () => {
          s.fullConfirmed = fullBox.checked;
          draw();
        };
      }
      const allowFull = root.querySelector("#pdw-full-enable");
      if (allowFull) {
        allowFull.onclick = async () => {
          if (s.fullConfirmed)
            await saveFull(allowFull, "POST", { confirm: true, review_token: s.row?.full_review_token || "" }, "Full PDW access is saved for V2 runs that start from now on.");
        };
      }
      const endFull = root.querySelector("#pdw-full-revoke");
      if (endFull) {
        endFull.onclick = () => saveFull(endFull, "DELETE", { grant_id: s.row?.grant_id || "" }, "Standing PDW is read-only again, from each run's next request.");
      }
      const revoke = root.querySelector("#pdw-standing-revoke");
      if (revoke) {
        revoke.onclick = async () => {
          if (!confirm("Revoke standing read-only PDW? The next PDW request of every run it covered is refused, and the workflow grants moved to it come back as they were."))
            return;
          revoke.disabled = true;
          say("Revoking…");
          try {
            await fetchJSON("DELETE", "/api/pdw/standing-read", { grant_id: s.row?.grant_id || "" });
            say("Revoked standing read-only PDW.");
          } catch (e) {
            say(e instanceof Error ? e.message : String(e), true);
          }
          await reload();
        };
      }
    };
    reload();
  }

  // internal/web/ts/pdw_settings.ts
  var root = document.getElementById("pdw-standing");
  if (root)
    mountStanding(root, document.getElementById("pdw-audit"), document.getElementById("pdw-standing-progress"));
})();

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

  // internal/web/ts/lib/proxysecrets.ts
  var HOUR = 3600000;
  var MAX_GRANT_DAYS = 7;
  var rank = { none: 0, per_run: 1, per_use: 2 };
  var stricter = (a, b) => b && (rank[b] ?? 0) > (rank[a] ?? 0) ? b : a;
  var approvalText = (a) => a === "per_use" ? "you approve every request" : a === "none" ? "no approval" : "you approve it once for each run";
  var when = (iso) => iso ? new Date(iso).toLocaleString() : "";
  function localInput(d) {
    const p = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
  }
  function headerTemplate(name, scheme) {
    const n = name.trim() || "Authorization";
    return `${n}: ${scheme ? scheme + " " : ""}{{value}}`;
  }
  function specApproval(s) {
    const least = s.sensitivity === "spend" ? "per_use" : "per_run";
    return stricter(least, s.approval || least);
  }
  function registerReviewHTML(s) {
    const rows = [
      ["Name", s.name],
      ["Vaultwarden item", `${s.vault_item_id} (field ${s.field || "password"})`],
      ["Sent only to", `https://${s.host}${s.path_prefix} and below`],
      ["Methods", s.methods.join(", ")],
      ["Header", headerTemplate(s.header_name, s.header_scheme)],
      ["Sensitivity", s.sensitivity || "high"],
      ["Approval", approvalText(specApproval(s))],
      ["Delivery", "proxy only: the gateway adds it to matching requests; the value never enters a run"],
      ["One delivery lasts", `${s.max_lease_minutes || 60} minutes at most`]
    ];
    return `<p><b>This adds one entry to your secret catalog</b> and grants it to nothing yet:</p>
<dl class="ps-terms">${rows.map(([k, v]) => `<dt>${esc(k)}</dt><dd>${esc(v)}</dd>`).join("")}</dl>
<p class="meta">Nothing reads Vaultwarden now: the item id is a reference, not proof the broker can read it. The first run that asks for it finds out.</p>`;
  }
  function reachText(a) {
    if (a.project_mode === "fixed" && a.fixed_repo)
      return `every run of this workflow, all in its fixed project ${a.fixed_repo}`;
    if (a.project_mode === "map") {
      const repos = a.project_repos || [];
      return `every run of this workflow, in any of its ${repos.length} mapped repositories (${repos.join(", ")})`;
    }
    return "every run of this workflow, in whatever repository an agent picks for it";
  }
  function grantName(g) {
    return g.principal_kind === "account_default" ? "the account-wide grant" : `the grant of the repository ${g.principal}`;
  }
  function broaderTerms(g, a) {
    const approval = stricter(a.catalog_approval, g.approval);
    const delivery = g.delivery && g.delivery !== "proxy" ? `, delivered as ${g.delivery} (the value enters the run)` : "";
    return `${approvalText(approval)}${delivery}${g.expires_at ? `, until ${when(g.expires_at)}` : ", no expiry"}`;
  }
  function fallbackGrants(a) {
    const broader = a.broader_grants || [];
    const repos = a.fixed_repo ? broader.filter((g) => g.principal_kind === "repo") : [];
    return repos.length ? repos : broader.filter((g) => g.principal_kind === "account_default");
  }
  function enforcementText(leaseSeconds) {
    const mins = Math.max(1, Math.round(leaseSeconds / 60));
    return `How soon that takes effect depends on what is deployed: a secret broker and gateway that decide every request refuse the next one; an older gateway may reuse a delivery it already holds until its lease ends (up to ${mins} minutes). A request already sent finishes. This page cannot tell which releases are deployed.`;
  }
  function afterText(a) {
    const fb = fallbackGrants(a);
    if (fb.length) {
      return `its runs fall back to ${fb.map((g) => `${grantName(g)} (${broaderTerms(g, a)})`).join(" or ")}, which this page never changes`;
    }
    if (!a.fixed_repo && (a.broader_grants || []).some((g) => g.principal_kind === "repo")) {
      return "only its runs that work in a repository granted elsewhere keep it; the rest are refused";
    }
    return "no other grant covers its runs: their next request for it is refused";
  }
  function warnings(e, a, brokerConfigured) {
    const out = [];
    if (!brokerConfigured)
      out.push("This server sends no secret requests to a secret broker (BROKER_SOCKET is unset), so no run gets this secret until the broker is set up.");
    if (!a.declared)
      out.push(`This workflow does not declare ${e.name}: add it to the workflow's secrets (V2 editor) or its runs never ask for it, and the grant reaches nothing.`);
    out.push("The Vaultwarden item id is only a reference: nothing here proves the broker can read it.");
    return out;
  }
  function grantApproval(a, f) {
    let ap = stricter(a.catalog_approval, f.approval || null);
    if (a.state === "granted")
      ap = stricter(ap, a.grant_approval);
    for (const g of a.broader_grants || [])
      ap = stricter(ap, g.approval);
    return ap;
  }
  function grantBlocked(e, a) {
    if (!e.eligible)
      return `This secret cannot be granted here: ${e.ineligible_reason || "its policy is broader than this page allows"}.`;
    if (!a.v2)
      return "Only a V2 workflow can be granted a proxy secret.";
    if (a.state === "broader")
      return "This workflow already has a broader grant of this secret (no expiry, or a delivery other than proxy). Revoke it first.";
    return "";
  }
  function grantReviewHTML(e, a, f, now, brokerConfigured) {
    const approval = grantApproval(a, f);
    const hours = Math.max(1, Math.round((f.until.getTime() - now.getTime()) / HOUR));
    const changes = [];
    if (a.grant_id && (a.state === "granted" || a.state === "expired")) {
      changes.push(`Ends its current grant (${a.state === "granted" ? `until ${when(a.grant_expires_at)}` : "expired"}) and replaces it.`);
    }
    changes.push(`Grants <b>${esc(e.name)}</b> to the workflow <b>${esc(a.workflow_name)}</b> until <b>${esc(when(f.until.toISOString()))}</b> (about ${hours} hours).`);
    changes.push(`Each run waits for approval: ${esc(approvalText(approval))}${approval !== (f.approval || a.catalog_approval) ? " (a stricter policy already applies)" : ""}.`);
    changes.push(`Delivered by proxy only: requests to https://${esc(e.host || "")}${esc(e.path_prefix)} with ${esc(e.methods.join(", "))}, header ${esc(e.header_template || "")}. The value never enters a run.`);
    const broader = a.broader_grants || [];
    const notes = [
      `A workflow grant is not access to one run or one repository: it reaches ${esc(reachText(a))}.`,
      broader.length ? `Broader grants that also reach it, unchanged: ${broader.map((g) => esc(`${grantName(g)} (${broaderTerms(g, a)})`)).join("; ")}. While this grant lasts it decides for this workflow's runs.` : "No broader grant reaches it.",
      "The grant names the workflow, not one version of it: later edits change what it reaches without a new review (a new project changes the repositories its runs work in; taking the secret off its secrets list stops its runs asking).",
      "Runs already going are covered from their next request, if they asked for this secret when they started. A per-run approval belongs to the run and this secret, not to a grant: a run you already approved under another grant is not asked again.",
      `When this grant ends, at its expiry or when you revoke it, only this grant ends: the broker decides each run's next request again, and ${esc(afterText(a))}.`,
      esc(enforcementText(e.max_lease_seconds))
    ];
    const warn = warnings(e, a, brokerConfigured);
    return `<p><b>What will change</b></p><ul class="ps-changes">${changes.map((c) => `<li>${c}</li>`).join("")}</ul>
<p><b>What it means</b></p><ul class="ps-notes">${notes.map((n) => `<li>${n}</li>`).join("")}</ul>
${warn.length ? `<ul class="ps-warn">${warn.map((w) => `<li>${esc(w)}</li>`).join("")}</ul>` : ""}`;
  }
  function revokeReviewHTML(a, leaseSeconds) {
    return `<p>Ends exactly this grant of <b>${esc(a.catalog_name)}</b> to <b>${esc(a.workflow_name)}</b>${a.grant_expires_at ? ` (until ${esc(when(a.grant_expires_at))})` : ""}, and nothing else: a grant that replaced it meanwhile, and any account-wide or repository grant, stay as they are.</p>
<p>The broker then decides each run's next request again: ${esc(afterText(a))}. ${esc(enforcementText(leaseSeconds))}</p>`;
  }
  function grantLine(g) {
    const who = g.principal_kind === "workflow" ? `workflow ${g.workflow_name || g.principal}` : g.principal_kind === "repo" ? `repository ${g.principal} (every run in it)` : "the whole account (every run)";
    return `${who}: ${approvalText(g.approval)}${g.delivery && g.delivery !== "proxy" ? `, delivered as ${g.delivery}` : ""}${g.expires_at ? `, until ${when(g.expires_at)}` : ", no expiry"}`;
  }
  function entryHTML(e, rows, now) {
    const v2 = rows.filter((a) => a.v2);
    const own = rows.filter((a) => a.grant_id && (a.state === "granted" || a.state === "expired" || a.state === "broader"));
    const policy = `<dl class="ps-terms">
<dt>Vaultwarden item</dt><dd class="mono">${esc(e.vault_item_id)} · ${esc(e.field)}</dd>
<dt>Sent only to</dt><dd class="mono">https://${esc(e.host || "?")}${esc(e.path_prefix)}</dd>
<dt>Methods</dt><dd>${esc(e.methods.join(", ") || "any")}</dd>
<dt>Header</dt><dd class="mono">${esc(e.header_template || "")}</dd>
<dt>Policy</dt><dd>${esc(e.sensitivity)}, ${esc(approvalText(e.approval))}, delivered ${e.delivery_default === "proxy" ? "by proxy only" : esc(e.delivery_default)}, a delivery lasts ${Math.round(e.max_lease_seconds / 60)} minutes at most</dd>
<dt>Declared by</dt><dd>${e.declared_by.length ? esc(e.declared_by.map((w) => w.name).join(", ")) : `<span class="meta">no V2 workflow lists it under secrets yet</span>`}</dd>
</dl>`;
    const grants = e.live_grants.length ? `<p class="meta">Live grants:</p><ul class="ps-grants">${e.live_grants.map((g) => `<li>${esc(grantLine(g))}</li>`).join("")}</ul>` : `<p class="meta">Not granted to anything.</p>`;
    const mine = own.length ? `<ul class="ps-own">${own.map((a) => `<li><span>${esc(a.workflow_name)}: ${a.state === "expired" ? "expired" : a.state === "broader" ? "broader grant" : `until ${esc(when(a.grant_expires_at))}`}</span> <button type="button" class="btn ghost sm" data-revoke="${esc(a.grant_id)}" data-workflow="${esc(a.workflow_id)}">Revoke…</button></li>`).join("")}</ul>` : "";
    if (!e.eligible) {
      return `${policy}${grants}${mine}<p class="banner note" data-ineligible>This secret cannot be granted here: ${esc(e.ineligible_reason || "")}. Its existing grants are listed above.</p>`;
    }
    const max = new Date(now.getTime() + MAX_GRANT_DAYS * 24 * HOUR);
    const opts = v2.map((a) => `<option value="${esc(a.workflow_id)}">${esc(a.workflow_name)}${a.declared ? "" : " (does not declare it)"}</option>`).join("");
    const form = v2.length ? `<div class="ps-grant" role="group" aria-label="Grant to a workflow" data-grant="${esc(e.catalog_id)}">
<label>V2 workflow <select data-field="workflow" autocomplete="off">${opts}</select></label>
<label>Until <input type="datetime-local" data-field="until" autocomplete="off" required value="${localInput(new Date(now.getTime() + 24 * HOUR))}" min="${localInput(now)}" max="${localInput(max)}"></label>
<label>Approval <select data-field="approval" autocomplete="off"><option value="">${esc(approvalText(e.approval))} (the secret's)</option><option value="per_use">you approve every request</option></select></label>
<button type="button" class="btn sm" data-review-grant>Review grant…</button>
<div class="ps-review" hidden></div>
</div>` : `<p class="meta">No V2 workflow to grant it to yet.</p>`;
    return `${policy}${grants}${mine}${form}`;
  }
  function readSpec(box) {
    const v = (n) => (box.querySelector(`[data-field="${n}"]`)?.value || "").trim();
    const methods = Array.from(box.querySelectorAll('input[data-field="methods"]:checked')).map((i) => i.value);
    return {
      name: v("name"),
      vault_item_id: v("vault_item_id"),
      field: v("field"),
      host: v("host"),
      path_prefix: v("path_prefix"),
      methods,
      header_name: v("header_name"),
      header_scheme: v("header_scheme"),
      sensitivity: v("sensitivity"),
      approval: v("approval"),
      max_lease_minutes: Number(v("max_lease_minutes")) || 60
    };
  }
  function clearRegister(box) {
    for (const el of Array.from(box.querySelectorAll("[data-field]"))) {
      if (el instanceof HTMLInputElement && el.type === "checkbox")
        el.checked = el.defaultChecked;
      else if (el instanceof HTMLSelectElement)
        el.selectedIndex = Math.max(0, Array.from(el.options).findIndex((o) => o.defaultSelected));
      else
        el.value = el.defaultValue;
    }
  }
  async function load() {
    const [p, a] = await Promise.all([
      querySQLRows("SELECT to_jsonb(x) FROM proxy_secret_policy x ORDER BY name", { limit: 500, redirectOnUnauthorized: true }),
      querySQLRows("SELECT to_jsonb(x) FROM proxy_secret_workflow_access x ORDER BY catalog_name, workflow_name, workflow_id", { limit: 5000, redirectOnUnauthorized: true })
    ]);
    return { policies: p.map((r) => r[0]), access: a.map((r) => r[0]) };
  }
  var errText = (err) => err instanceof APIError ? err.message : "the request failed; try again";
  function mountProxySecrets(root, now = () => new Date) {
    const broker = root.dataset.broker === "configured";
    const list = root.querySelector("#ps-list");
    const status = root.querySelector("#ps-status");
    const reg = root.querySelector("#ps-register");
    const regReview = root.querySelector("#ps-register-review");
    let state = { policies: [], access: [] };
    const reviewed = new Map;
    let pendingSpec = null;
    const say = (msg, error = false) => {
      if (!status)
        return;
      status.textContent = msg;
      status.classList.toggle("ps-error", error);
    };
    const render = () => {
      if (!list)
        return;
      reviewed.clear();
      if (!state.policies.length) {
        list.innerHTML = `<p class="meta" id="ps-empty">No static secrets in the catalog yet. Register one above.</p>`;
        return;
      }
      list.innerHTML = state.policies.map((e) => `<section class="card ps-entry" data-entry="${esc(e.catalog_id)}"><div class="card-head"><h2 class="mono">${esc(e.name)}</h2>${e.eligible ? `<span class="badge">proxy</span>` : `<span class="badge orange">not grantable here</span>`}</div><div class="card-body">${entryHTML(e, state.access.filter((a) => a.catalog_id === e.catalog_id), now())}</div></section>`).join("");
    };
    const reload = async () => {
      try {
        state = await load();
        render();
      } catch (err) {
        say(`Could not load proxy secrets: ${errText(err)}`, true);
      }
    };
    reg?.querySelector("#ps-register-review-btn")?.addEventListener("click", () => {
      const spec = readSpec(reg);
      if (!spec.methods.length) {
        say("Choose at least one method.", true);
        return;
      }
      pendingSpec = spec;
      if (regReview) {
        regReview.innerHTML = `${registerReviewHTML(spec)}<div class="form-actions"><button type="button" class="btn primary sm" data-confirm-register>Confirm and register</button> <button type="button" class="btn ghost sm" data-cancel-register>Back</button></div>`;
        regReview.hidden = false;
      }
      say("");
    });
    reg?.addEventListener("input", () => {
      pendingSpec = null;
      if (regReview)
        regReview.hidden = true;
    });
    regReview?.addEventListener("click", async (ev) => {
      const t = ev.target;
      if (t.closest("[data-cancel-register]")) {
        pendingSpec = null;
        regReview.hidden = true;
        return;
      }
      if (!t.closest("[data-confirm-register]") || !pendingSpec)
        return;
      const spec = pendingSpec;
      pendingSpec = null;
      try {
        const p = await fetchJSON("POST", "/api/proxy-secrets", spec);
        regReview.hidden = true;
        if (reg)
          clearRegister(reg);
        say(`Registered ${p.name}. It is granted to nothing yet.`);
        await reload();
      } catch (err) {
        say(`Not registered: ${errText(err)}`, true);
      }
    });
    const reviewGrant = (form) => {
      const catalog = form.dataset.grant || "";
      const e = state.policies.find((p) => p.catalog_id === catalog);
      const field = (n) => form.querySelector(`[data-field="${n}"]`);
      const wf = field("workflow")?.value || "";
      const a = state.access.find((x) => x.catalog_id === catalog && x.workflow_id === wf);
      const box = form.querySelector(".ps-review");
      if (!e || !a || !box)
        return;
      const untilRaw = field("until")?.value || "";
      const until = new Date(untilRaw);
      const f = { until, approval: field("approval")?.value || "" };
      const blocked = grantBlocked(e, a);
      const t = now();
      let problem = blocked;
      if (!problem && (!untilRaw || isNaN(until.getTime()) || until <= t))
        problem = "Choose when the grant ends, in the future.";
      if (!problem && until.getTime() - t.getTime() > MAX_GRANT_DAYS * 24 * HOUR)
        problem = `A grant from here lasts at most ${MAX_GRANT_DAYS} days; renew it after.`;
      if (problem) {
        box.innerHTML = `<p class="banner" role="alert">${esc(problem)}</p>`;
        box.hidden = false;
        return;
      }
      reviewed.set(catalog, { access: a, form: f });
      box.innerHTML = `${grantReviewHTML(e, a, f, t, broker)}<div class="form-actions"><button type="button" class="btn primary sm" data-confirm-grant>Confirm grant</button> <button type="button" class="btn ghost sm" data-cancel-grant>Back</button></div>`;
      box.hidden = false;
    };
    list?.addEventListener("input", (ev) => {
      const form = ev.target.closest("[data-grant]");
      if (!form)
        return;
      reviewed.delete(form.dataset.grant || "");
      const box = form.querySelector(".ps-review");
      if (box)
        box.hidden = true;
    });
    list?.addEventListener("click", async (ev) => {
      const t = ev.target;
      const card = t.closest("[data-entry]");
      const catalog = card?.dataset.entry || "";
      const toReview = t.closest("[data-review-grant]");
      if (toReview) {
        const form = toReview.closest("[data-grant]");
        if (form)
          reviewGrant(form);
        return;
      }
      if (t.closest("[data-cancel-grant]")) {
        reviewed.delete(catalog);
        const box = t.closest(".ps-review");
        if (box)
          box.hidden = true;
        return;
      }
      if (t.closest("[data-confirm-grant]")) {
        const r = reviewed.get(catalog);
        if (!r)
          return;
        reviewed.delete(catalog);
        try {
          await fetchJSON("POST", `/api/proxy-secrets/${encodeURIComponent(catalog)}/grants`, {
            workflow_id: r.access.workflow_id,
            expires_at: r.form.until.toISOString(),
            approval: r.form.approval,
            review_digest: r.access.review_digest
          });
          say(`Granted ${r.access.catalog_name} to ${r.access.workflow_name}.`);
        } catch (err) {
          say(`Not granted: ${errText(err)}`, true);
        }
        await reload();
        return;
      }
      const revoke = t.closest("[data-revoke]");
      if (revoke) {
        const a = state.access.find((x) => x.catalog_id === catalog && x.grant_id === revoke.dataset.revoke);
        if (!a)
          return;
        const li = revoke.closest("li");
        const box = document.createElement("div");
        box.className = "ps-review";
        const lease = state.policies.find((p) => p.catalog_id === catalog)?.max_lease_seconds ?? 3600;
        box.innerHTML = `${revokeReviewHTML(a, lease)}<div class="form-actions"><button type="button" class="btn danger sm" data-confirm-revoke="${esc(a.grant_id)}">Confirm revoke</button> <button type="button" class="btn ghost sm" data-cancel-revoke>Back</button></div>`;
        li?.querySelector(".ps-review")?.remove();
        li?.appendChild(box);
        return;
      }
      if (t.closest("[data-cancel-revoke]")) {
        t.closest(".ps-review")?.remove();
        return;
      }
      const confirm = t.closest("[data-confirm-revoke]");
      if (confirm) {
        const grant = confirm.dataset.confirmRevoke || "";
        try {
          await fetchJSON("DELETE", `/api/proxy-secrets/${encodeURIComponent(catalog)}/grants/${encodeURIComponent(grant)}`);
          say("Revoked this grant. The broker decides each run's next request again: it follows any grant that still covers it, or is refused.");
        } catch (err) {
          say(`Not revoked: ${errText(err)}`, true);
        }
        await reload();
      }
    });
    const forget = () => {
      pendingSpec = null;
      reviewed.clear();
      if (reg)
        clearRegister(reg);
      if (regReview)
        regReview.hidden = true;
    };
    window.addEventListener("pagehide", forget);
    window.addEventListener("pageshow", (ev) => {
      if (ev.persisted) {
        forget();
        reload();
      }
    });
    reload();
    return { reload };
  }

  // internal/web/ts/proxy_secrets.ts
  var root = document.getElementById("proxy-secrets");
  if (root)
    mountProxySecrets(root);
})();

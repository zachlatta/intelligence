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
  function addDevboxRepo(idOrHost, req) {
    return fetchJSON("POST", `/api/devboxes/${encodeURIComponent(idOrHost)}/repos`, req, OPTS);
  }
  function verifyDevbox(idOrHost) {
    return fetchJSON("POST", `/api/devboxes/${encodeURIComponent(idOrHost)}/verify`, {}, OPTS);
  }
  async function allowDevboxWork(req) {
    await fetchJSON("POST", "/api/devbox/allowed-work", req, OPTS);
  }
  async function disallowDevboxWork(workflowId, repository) {
    const path = [workflowId, ...repository.split("/")].map(encodeURIComponent).join("/");
    await fetchJSON("DELETE", `/api/devbox/allowed-work/${path}`, undefined, OPTS);
  }
  function proposeDevbox(req = {}) {
    return fetchJSON("POST", "/api/devbox/proposals", req, OPTS);
  }
  function saveDevboxQuoteDefaults(req) {
    return fetchJSON("POST", "/api/devbox/quote-defaults", req, OPTS);
  }
  function approveDevboxProposal(proposalId, req = {}) {
    return fetchJSON("POST", `/api/devbox/proposals/${encodeURIComponent(proposalId)}/approve`, req, OPTS);
  }
  async function denyDevboxProposal(proposalId) {
    await fetchJSON("POST", `/api/devbox/proposals/${encodeURIComponent(proposalId)}/deny`, {}, OPTS);
  }

  // internal/web/ts/hosts/devbox_work.ts
  function mountDevboxWork(section) {
    const panel = section.querySelector("#devbox-work");
    if (!panel)
      return;
    const error = panel.querySelector("[data-devbox-work-error]");
    const change = async (button, save) => {
      if (button?.disabled)
        return;
      if (button)
        button.disabled = true;
      if (error)
        error.hidden = true;
      try {
        await save();
        location.reload();
      } catch (e) {
        if (error) {
          error.textContent = e instanceof Error ? e.message : String(e);
          error.hidden = false;
        }
        if (button)
          button.disabled = false;
      }
    };
    panel.addEventListener("click", (e) => {
      const target = e.target;
      const button = target?.closest("button[data-devbox-disallow]");
      if (!button)
        return;
      change(button, () => disallowDevboxWork(button.dataset.devboxDisallow ?? "", button.dataset.repository ?? ""));
    });
    const form = panel.querySelector("form[data-devbox-allow]");
    form?.addEventListener("submit", (e) => {
      e.preventDefault();
      const workflowId = form.querySelector("[name=workflow]")?.value ?? "";
      const repository = (form.querySelector("[name=repository]")?.value ?? "").trim();
      change(form.querySelector("button[type=submit]"), () => allowDevboxWork({ workflowId, repository }));
    });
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
  function gb(bytes) {
    const b = typeof bytes === "number" && Number.isFinite(bytes) ? bytes : null;
    if (b === null || b < 0)
      return "–";
    if (b >= 1024 ** 4)
      return `${(b / 1024 ** 4).toFixed(2)} TB`;
    if (b >= 1024 ** 3)
      return `${(b / 1024 ** 3).toFixed(1)} GB`;
    if (b >= 1024 ** 2)
      return `${Math.round(b / 1024 ** 2)} MB`;
    return `${Math.round(b / 1024)} KB`;
  }

  // internal/web/ts/hosts/devboxes.ts
  var PROVISION = [
    ["order", "Order"],
    ["robot_ready", "Robot delivery"],
    ["rescue", "Rescue"],
    ["install", "Install"],
    ["reboot", "Reboot"],
    ["unlock", "Unlock"],
    ["connect", "Connect"],
    ["repos", "Repos"],
    ["verify", "Verify"]
  ];
  var TEARDOWN = [
    ["draining", "Draining"],
    ["wiping", "Wiping"],
    ["deleting", "Deleting"],
    ["deleted", "Deleted"]
  ];
  var PROVISIONING = new Set(["provisioning", "bootstrapping", "verifying"]);
  var TEARING_DOWN = new Set(["draining", "wiping", "deleting", "deleted"]);
  function durationText(ms) {
    const s = Math.max(0, Math.floor(ms / 1000));
    if (s < 60)
      return `${s}s`;
    const m = Math.floor(s / 60);
    if (m < 60)
      return `${m}m`;
    const h = Math.floor(m / 60);
    if (h < 24)
      return `${h}h ${String(m % 60).padStart(2, "0")}m`;
    return `${Math.floor(h / 24)}d ${h % 24}h`;
  }
  function t(iso) {
    if (!iso)
      return null;
    const v = Date.parse(iso);
    return Number.isFinite(v) ? v : null;
  }
  function usd(v) {
    return `$${(Number.isFinite(v) ? v : 0).toFixed(2)}`;
  }
  function price(v) {
    return `$${(Number.isFinite(v) ? v : 0).toFixed(4).replace(/0{1,2}$/, "")}`;
  }
  function askedText(q) {
    return [
      `≥${q.minRamGiB} GB`,
      q.minCpus > 0 ? `≥${q.minCpus} threads` : "",
      `≤${price(q.maxHourlyUsd)}/h`,
      (q.locations ?? []).join(", "),
      q.preferFast ? "fastest CPU" : ""
    ].filter(Boolean).join(" · ");
  }
  function words(s) {
    return s.replace(/_/g, " ");
  }
  function bar(fraction, level) {
    const w = Math.round(Math.max(0, Math.min(1, fraction)) * 100);
    return `<span class="dbx-bar" data-level="${level}"><i style="width:${w}%"></i></span>`;
  }
  function live(cls, at, mode, template) {
    return `<span class="${cls}" data-at="${at}" data-mode="${mode}" data-template="${esc(template)}"></span>`;
  }
  function fillLive(root, now) {
    for (const el of root.querySelectorAll("[data-at][data-mode]")) {
      const at = Number(el.dataset.at);
      const ms = el.dataset.mode === "since" ? now - at : at - now;
      el.textContent = (el.dataset.template ?? "{}").replace("{}", durationText(ms));
    }
  }
  function chain(steps, at, failed, all) {
    return steps.map((_, i) => {
      if (all || i < at)
        return "done";
      if (i === at)
        return failed ? "failed" : "current";
      return "todo";
    });
  }
  function stepsHTML(name, steps, status, events) {
    const items = steps.map(([key, label], i) => {
      const ev = [...events].reverse().find((e) => name === "provision" ? e.step === key : e.step === "" && e.state === key);
      const when = ev ? new Date(ev.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" }) : "";
      const title = [label, when, ev?.detail ?? ""].filter(Boolean).join(" · ");
      return `<li data-step="${key}" data-status="${status[i]}" title="${esc(title)}"><span class="dbx-dot" aria-hidden="true"></span>${esc(label)}</li>`;
    });
    return `<ol class="dbx-steps" data-chain="${name}" aria-label="${name === "provision" ? "Provisioning" : "Teardown"} steps">${items.join("")}</ol>`;
  }
  function provisionStatus(b) {
    const idx = PROVISION.findIndex(([k]) => k === b.step);
    if (PROVISIONING.has(b.state))
      return chain(PROVISION, Math.max(idx, 0), false, false);
    if (b.state === "failed")
      return chain(PROVISION, Math.max(idx, 0), true, false);
    return chain(PROVISION, PROVISION.length, false, true);
  }
  function teardownStatus(b) {
    const idx = TEARDOWN.findIndex(([k]) => k === b.state);
    return chain(TEARDOWN, idx, false, b.state === "deleted");
  }
  function metricsHTML(b) {
    if (PROVISIONING.has(b.state))
      return "";
    if (!b.active || !b.minute) {
      return b.active ? `<p class="dbx-metrics"><span class="meta">no resource reading yet</span></p>` : "";
    }
    const parts = [];
    if (b.cpu_avg_pct != null)
      parts.push(`CPU ${Math.round(b.cpu_avg_pct)}%`);
    if (b.mem_used_pct != null)
      parts.push(`MEM ${Math.round(b.mem_used_pct)}% of ${gb(b.mem_total)}`);
    if (b.load1 != null)
      parts.push(`LD ${b.load1.toFixed(2)}`);
    if (b.cpus > 0)
      parts.push(`${b.cpus} CPUs`);
    const minute = t(b.minute);
    const age = minute === null ? "" : ` · ${live("dbx-reading", minute, "since", "reading {} ago")}`;
    return `<p class="dbx-metrics"><span class="dbx-m">${esc(parts.join(" · "))}</span>${age}` + `<a href="/resources#${encodeURIComponent(b.host_name)}">Monitoring →</a></p>`;
  }
  function plural(n, one, many = one + "s") {
    return `${n} ${n === 1 ? one : many}`;
  }
  function workHTML(b) {
    if (!b.active || PROVISIONING.has(b.state))
      return "";
    const parts = [plural(b.active_runs, "active run")];
    if (b.agents > 0)
      parts.push(`${b.running_agents} of ${plural(b.agents, "agent")} running`);
    if (b.burst_moves > 0)
      parts.push(`${plural(b.burst_moves, "run")} burst-moved here`);
    const runs = b.runs.map((r) => {
      const moved = b.burst_runs.find((m) => m.id === r.id);
      const from = moved?.from_host ? ` <span class="meta">from ${esc(moved.from_host)}</span>` : "";
      return `<li><span class="status st-${esc(r.status)}">${esc(r.status)}</span><a href="/workflow-runs/${encodeURIComponent(r.id)}">${esc(r.title || r.id)}</a>${from}</li>`;
    });
    return `<div class="dbx-work"><p>${esc(parts.join(" · "))}</p>${runs.length ? `<ul class="dbx-runs">${runs.join("")}</ul>` : ""}</div>`;
  }
  function timersHTML(b) {
    const out = [];
    if (b.state === "ready" || b.state === "draining") {
      const idle = t(b.idle_since);
      if (idle !== null) {
        const ends = idle + b.idle_timeout_min * 60000;
        out.push(`<span class="dbx-idle">${live("", idle, "since", "idle {}")} · ${live("", ends, "until", "tears down in {}")}</span>`);
      } else {
        out.push(`<span class="dbx-idle">busy · idle teardown after ${esc(durationText(b.idle_timeout_min * 60000))} idle</span>`);
      }
    }
    if (b.active && !TEARING_DOWN.has(b.state) || b.state === "draining") {
      const hard = t(b.hard_expires_at);
      if (hard !== null) {
        const warned = b.hard_cap_warned_at ? " is-warn" : "";
        out.push(`<span class="dbx-hardcap${warned}">${live("", hard, "until", "hard cap in {}")}</span>`);
      }
    }
    return out.length ? `<p class="dbx-timers">${out.join("")}</p>` : "";
  }
  function costHTML(b) {
    const frac = b.spend_cap_usd > 0 ? b.accrued_usd / b.spend_cap_usd : 0;
    const level = frac >= 0.9 ? "full" : frac >= 0.6 ? "near" : "ok";
    return `<p class="dbx-cost">${bar(frac, level)}<span>${usd(b.accrued_usd)} of ${usd(b.spend_cap_usd)} cap · ${usd(b.hourly_usd)}/h</span></p>`;
  }
  function ageHTML(b) {
    const created = t(b.created_at);
    if (created === null)
      return "";
    const deleted = t(b.deleted_at);
    if (deleted !== null) {
      return `<span class="dbx-age">${live("", deleted, "since", "deleted {} ago")} after ${esc(durationText(deleted - created))}</span>`;
    }
    return `<span class="dbx-age">${live("", created, "since", "age {}")}</span>`;
  }
  function nowHTML(b) {
    if (!PROVISIONING.has(b.state) || !b.step)
      return "";
    const label = PROVISION.find(([k]) => k === b.step)?.[1] ?? b.step;
    const ev = [...b.events].reverse().find((e) => e.step === b.step);
    const at = t(b.step_at);
    const detail = ev?.detail ? `: ${ev.detail}` : "";
    const since = at === null ? "" : ` (${live("", at, "since", "{}")})`;
    return `<p class="dbx-now">${esc(label + detail)}${since}</p>`;
  }
  function reasonHTML(b) {
    if (!b.delete_reason || b.state === "failed")
      return "";
    const wiped = b.wipe_method ? ` · wiped ${b.wipe_method}` : "";
    return `<span class="dbx-reason">teardown: ${esc(words(b.delete_reason) + wiped)}</span>`;
  }
  function readinessHTML(b) {
    const report = b.readiness_json;
    const canVerify = b.active && (b.state === "verifying" || b.state === "ready" || b.state === "draining");
    if (!report && !canVerify)
      return "";
    const checks = report?.checks ?? [];
    const items = checks.map((c) => {
      const status = c.ok ? "ok" : "fail";
      const info = c.error || c.detail || (c.ok ? "ok" : "failed");
      return `<li class="dbx-check" data-ok="${c.ok ? "true" : "false"}" title="${esc(info)}">` + `<span class="dbx-check-mark" aria-hidden="true">${c.ok ? "✓" : "✕"}</span>` + `<b>${esc(c.name)}</b>` + `<span class="dbx-check-detail">${esc(status === "ok" && !c.detail ? "ok" : info)}</span></li>`;
    });
    const checkedAt = t(b.readiness_checked_at);
    const age = checkedAt === null ? "" : ` <span class="meta">${live("", checkedAt, "since", "checked {} ago")}</span>`;
    const btn = canVerify ? `<button type="button" class="dbx-verify-btn" data-devbox-id="${esc(b.id)}">Re-check readiness</button>` : "";
    const heading = `<div class="dbx-subhead"><span>Readiness${age}</span>${btn}</div>`;
    const list = items.length ? `<ul class="dbx-checks">${items.join("")}</ul>` : `<p class="meta">Waiting for first readiness check…</p>`;
    return `<div class="dbx-readiness">${heading}${list}</div>`;
  }
  function sshHTML(b) {
    if (!b.ssh_fingerprint)
      return "";
    return `<p class="dbx-ssh"><span class="meta">SSH host key</span> <code>${esc(b.ssh_fingerprint)}</code></p>`;
  }
  function reposHTML(b) {
    const requested = Array.isArray(b.repos) ? b.repos : [];
    const reported = Array.isArray(b.reported_repos) ? b.reported_repos : [];
    const canAdd = b.active && b.state !== "wiping" && b.state !== "deleting";
    if (requested.length === 0 && reported.length === 0 && !canAdd)
      return "";
    const reqBadges = requested.map((r) => {
      const label = r.directory ? `${r.repo} (${r.directory})` : r.repo;
      return `<li class="dbx-repo-item"><code>${esc(label)}</code></li>`;
    });
    const repBadges = reported.map((dir) => `<li class="dbx-repo-item is-reported"><code>${esc(dir)}</code></li>`);
    const listHTML = [
      reqBadges.length ? `<div class="dbx-repo-group"><span class="meta">Requested:</span><ul class="dbx-repo-list">${reqBadges.join("")}</ul></div>` : "",
      repBadges.length ? `<div class="dbx-repo-group"><span class="meta">Reported:</span><ul class="dbx-repo-list">${repBadges.join("")}</ul></div>` : ""
    ].filter(Boolean).join("");
    const formHTML = canAdd ? `<form class="dbx-add-repo" data-devbox-id="${esc(b.id)}">` + `<input type="text" name="repo" placeholder="owner/repo" aria-label="Repository to clone" required>` + `<input type="text" name="directory" placeholder="optional /path" aria-label="Target directory (optional)">` + `<button type="submit">Add repo</button>` + `<span class="dbx-repo-msg" role="status"></span>` + `</form>` : "";
    return `<div class="dbx-repos">${listHTML}${formHTML}</div>`;
  }
  function historyHTML(b) {
    if (b.events.length === 0)
      return "";
    const rows = [...b.events].reverse().map((e) => {
      const when = new Date(e.at).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });
      const what = e.step ? PROVISION.find(([k]) => k === e.step)?.[1] ?? e.step : words(e.state);
      const err = e.error ? ` <span class="dbx-ev-err">${esc(e.error)}</span>` : "";
      return `<li><time datetime="${esc(e.at)}">${esc(when)}</time><b>${esc(what)}</b>${e.detail ? ` <span class="meta">${esc(words(e.detail))}</span>` : ""}${err}</li>`;
    });
    return `<details class="dbx-history" data-history="${esc(b.id)}"><summary>History (${plural(b.events.length, "event")})</summary><ol>${rows.join("")}</ol></details>`;
  }
  function boxHTML(b) {
    const teardown = TEARING_DOWN.has(b.state) ? stepsHTML("teardown", TEARDOWN, teardownStatus(b), b.events) : "";
    const err = b.last_error ? `<p class="dbx-error" role="alert">${esc(b.last_error)}</p>` : "";
    const hostLink = b.active ? `<a class="dbx-name" href="#host-${encodeURIComponent(b.host_name)}">${esc(b.host_name)}</a>` : `<span class="dbx-name">${esc(b.host_name)}</span>`;
    return `<article class="dbx" data-devbox="${esc(b.id)}" data-state="${esc(b.state)}">` + `<div class="dbx-head"><span class="dbx-state" data-state="${esc(b.state)}">${esc(b.state)}</span>${hostLink}` + `<span class="meta">${esc(words(b.provider))}</span>${ageHTML(b)}${reasonHTML(b)}</div>` + stepsHTML("provision", PROVISION, provisionStatus(b), b.events) + teardown + nowHTML(b) + err + readinessHTML(b) + sshHTML(b) + reposHTML(b) + metricsHTML(b) + workHTML(b) + timersHTML(b) + costHTML(b) + historyHTML(b) + `</article>`;
  }
  function proposalHTML(p) {
    const expires = t(p.expires_at);
    const spec = p.spec_json;
    const size = [spec?.cpus ? `${spec.cpus}c` : "", spec?.ramGiB ? `${spec.ramGiB} GB` : "", `${usd(p.hourly_usd)}/h`].filter(Boolean).join(" · ");
    const limits = `about ${usd(p.est_total_usd)}, capped at ${usd(p.spend_cap_usd)}; stops after ${p.idle_timeout_min}m idle, ${durationText(p.hard_lifetime_min * 60000)} at most`;
    const repos = (p.repos ?? []).map((r) => r.directory ? `${r.repo} (${r.directory})` : r.repo);
    const id = esc(p.id);
    return `<article class="dbx dbx-proposal" data-proposal="${id}" data-state="proposed">` + `<div class="dbx-head"><span class="dbx-state" data-state="proposed">proposed</span><span class="dbx-name">Burst devbox</span>` + `<span class="meta">${esc(words(p.provider))}</span>` + (expires !== null ? live("dbx-age meta", expires, "until", "expires in {}") : "") + `</div>` + `<p class="dbx-now"><b>${esc(size)}</b> · ${esc(limits)}</p>` + (spec?.limits ? `<p class="dbx-asked meta">Asked for ${esc(askedText(spec.limits))}</p>` : "") + (p.trigger_reason ? `<p class="dbx-reason">${esc(p.trigger_reason)}</p>` : "") + (repos.length ? `<p class="meta">Repositories: ${esc(repos.join(", "))}</p>` : "") + `<div class="dbx-actions"><button type="button" class="btn sm primary dbx-approve" data-proposal-id="${id}">Approve</button>` + `<button type="button" class="btn sm dbx-deny" data-proposal-id="${id}">Deny</button>` + `<span class="dbx-proposal-msg meta" role="status"></span></div>` + `</article>`;
  }
  function proposalFromResponse(r, createdAt) {
    return {
      id: r.proposalId,
      provider: r.provider,
      spec_json: {
        provider: r.provider,
        productId: "",
        location: "",
        cpus: r.cpus,
        ramGiB: r.ramGiB,
        diskGB: 0,
        hourlyUsd: r.hourlyUsd,
        monthlyUsd: 0,
        bootEstMin: 0,
        limits: r.limits ?? null
      },
      hourly_usd: r.hourlyUsd,
      est_hours: r.hourlyUsd > 0 ? r.estTotalUsd / r.hourlyUsd : 0,
      est_total_usd: r.estTotalUsd,
      idle_timeout_min: r.idleTimeoutMin,
      hard_lifetime_min: r.hardLifetimeMin,
      spend_cap_usd: r.spendCapUsd,
      trigger_reason: r.triggerReason,
      repos: r.repos ?? [],
      created_at: createdAt,
      expires_at: r.expiresAt
    };
  }
  var PROPOSE_FORM = `<input type="text" name="repo" placeholder="owner/repo (optional)" aria-label="Repository to clone (optional)" autocomplete="off">` + `<input type="text" name="directory" placeholder="/path (optional)" aria-label="Target directory (optional)" autocomplete="off">` + `<div class="dbx-why"><input type="text" name="reason" maxlength="140" placeholder="Why? For example: a test, or big work planned" ` + `aria-label="Why you want this devbox" aria-describedby="dbx-why-help" autocomplete="off">` + `<span id="dbx-why-help" class="meta">A short reason is needed when nothing is waiting and no machine is full.</span></div>` + `<div class="dbx-specs" role="group" aria-label="Specs and price">` + `<label>RAM ≥ <input type="number" name="min_ram_gib" min="1" step="1" inputmode="numeric" aria-label="Minimum RAM (GiB)"> GiB</label>` + `<label>Threads ≥ <input type="number" name="min_cpus" min="1" step="1" inputmode="numeric" aria-label="Minimum CPU threads"></label>` + `<label>Max $ <input type="number" name="max_hourly_usd" min="0" step="any" inputmode="decimal" aria-label="Maximum price (USD per hour)">/h</label>` + `<span class="dbx-per-lifetime meta"></span>` + `<span class="dbx-locs" role="group" aria-label="Locations"></span>` + `<label><input type="checkbox" name="prefer_fast"> Fastest CPU under the ceiling</label>` + `<label><input type="checkbox" name="save_default"> Save as my default</label>` + `<button type="button" class="btn sm dbx-reset-defaults" hidden>Reset to server defaults</button>` + `</div>` + `<button type="submit" class="btn sm primary">Propose burst devbox</button>` + `<span class="dbx-propose-msg meta" role="status"></span>` + `<div class="dbx-nomatch" role="status" hidden></div>`;
  var KNOWN_LOCATIONS = ["fsn1", "nbg1", "hel1"];
  function noMatchHTML(r) {
    const note = r.note || "No auction listing matches these specs right now";
    const asked = r.limits ? ` (${askedText(r.limits)})` : "";
    const closest = r.closest ?? [];
    if (closest.length === 0) {
      return `<p>${esc(note)}${esc(asked)}, and none comes close. Try a higher price or more locations.</p>`;
    }
    const items = closest.map((c) => `<li><b>${esc(`${c.ramGiB} GB · ${c.cpus} threads`)}</b> · ${esc(c.location)} · ${esc(price(c.hourlyUsd))}/h ` + `<button type="button" class="btn sm dbx-use-specs" data-ram="${c.ramGiB}" data-cpus="${c.cpus}" ` + `data-price="${c.hourlyUsd}" data-location="${esc(c.location)}">Use these specs</button></li>`);
    return `<p>${esc(note)}${esc(asked)}. The closest listings:</p><ul>${items.join("")}</ul>`;
  }
  function monthHTML(p) {
    if (p.month_budget_usd <= 0)
      return p.month_spent_usd > 0 ? esc(`This month: ${usd(p.month_spent_usd)}`) : "";
    return `<span>This month: ${esc(usd(p.month_spent_usd))} <a href="/settings#devboxes" title="Change the limit in Settings">of ${esc(usd(p.month_budget_usd))} budget</a></span>`;
  }
  function mountDevboxes(section, opts = {}) {
    const now = opts.now ?? (() => Date.now());
    const list = section.querySelector("[data-dbx-list]") ?? section;
    const month = section.querySelector("[data-dbx-month]");
    let form = section.querySelector("form.dbx-propose");
    if (!form) {
      form = document.createElement("form");
      form.className = "dbx-propose";
      form.setAttribute("aria-label", "Propose a burst devbox");
      form.innerHTML = PROPOSE_FORM;
      form.hidden = true;
      if (list !== section && list.parentNode)
        list.parentNode.insertBefore(form, list);
      else
        section.prepend(form);
    }
    const proposeForm = form;
    let proposing = false;
    let defaults = null;
    const input = (name) => proposeForm.querySelector(`input[name="${name}"]`);
    const noMatch = proposeForm.querySelector(".dbx-nomatch");
    const locBox = proposeForm.querySelector(".dbx-locs");
    let locsTouched = false;
    let fastTouched = false;
    const perLifetime = () => {
      const out = proposeForm.querySelector(".dbx-per-lifetime");
      if (!out || !defaults)
        return;
      const typed = Number((input("max_hourly_usd")?.value ?? "").trim());
      const hourly = typed > 0 ? typed : defaults.defaults.maxHourlyUsd;
      const hours = defaults.hard_lifetime_min / 60;
      out.textContent = `${usd(hourly * hours)} per ${durationText(defaults.hard_lifetime_min * 60000).replace(/ 00m$/, "")}`;
    };
    const showDefaults = (d) => {
      if (!d?.defaults)
        return;
      defaults = d;
      const q = d.defaults;
      const ram = input("min_ram_gib");
      const cpus = input("min_cpus");
      const max = input("max_hourly_usd");
      if (ram)
        ram.placeholder = String(q.minRamGiB);
      if (cpus)
        cpus.placeholder = String(q.minCpus);
      if (max) {
        max.placeholder = String(q.maxHourlyUsd);
        max.max = String(d.max_hourly_limit_usd);
        max.title = `At most ${price(d.max_hourly_limit_usd)}/h`;
      }
      const all = d.locations?.length ? d.locations : KNOWN_LOCATIONS;
      if (locBox && locBox.dataset.locations !== all.join(",")) {
        locBox.dataset.locations = all.join(",");
        locBox.innerHTML = all.map((l) => `<label><input type="checkbox" name="location" value="${esc(l)}"> ${esc(l)}</label>`).join("");
        locsTouched = false;
      }
      if (!locsTouched) {
        for (const box of proposeForm.querySelectorAll('input[name="location"]'))
          box.checked = q.locations.includes(box.value);
      }
      const fast = input("prefer_fast");
      if (fast && !fastTouched)
        fast.checked = q.preferFast;
      const reset = proposeForm.querySelector("button.dbx-reset-defaults");
      if (reset)
        reset.hidden = !d.saved;
      perLifetime();
    };
    const checkedLocations = () => [...proposeForm.querySelectorAll('input[name="location"]')].filter((b) => b.checked).map((b) => b.value);
    const readQuote = () => {
      const q = {};
      const d = defaults?.defaults;
      const whole = (name, what) => {
        const v = (input(name)?.value ?? "").trim();
        if (!v)
          return null;
        const n = Number(v);
        return Number.isInteger(n) && n > 0 ? n : `${what} must be a whole number above 0.`;
      };
      const ram = whole("min_ram_gib", "Minimum RAM");
      if (typeof ram === "string")
        return ram;
      if (ram !== null)
        q.minRamGiB = ram;
      const cpus = whole("min_cpus", "Minimum CPU threads");
      if (typeof cpus === "string")
        return cpus;
      if (cpus !== null)
        q.minCpus = cpus;
      const maxRaw = (input("max_hourly_usd")?.value ?? "").trim();
      if (maxRaw) {
        const n = Number(maxRaw);
        const limit = defaults?.max_hourly_limit_usd ?? 0;
        if (!(n > 0) || limit > 0 && n > limit) {
          return limit > 0 ? `Maximum price must be above $0 and at most ${price(limit)}/h.` : "Maximum price must be above $0.";
        }
        q.maxHourlyUsd = n;
      }
      const locs = checkedLocations();
      if (proposeForm.querySelector('input[name="location"]') && locs.length === 0)
        return "Pick at least one location.";
      const sameLocs = d ? locs.length === d.locations.length && locs.every((l) => d.locations.includes(l)) : locs.length === 0;
      if (!sameLocs)
        q.locations = locs;
      const fast = input("prefer_fast")?.checked ?? false;
      if (fast !== (d?.preferFast ?? false))
        q.preferFast = fast;
      return { quote: q, save: { ...defaults?.saved_fields ?? {}, ...q } };
    };
    const onFormInput = (ev) => {
      const el = ev.target;
      if (el?.name === "location")
        locsTouched = true;
      if (el?.name === "prefer_fast")
        fastTouched = true;
      if (el?.name === "max_hourly_usd")
        perLifetime();
      if (el?.name === "reason")
        el.removeAttribute("aria-invalid");
    };
    const resetDefaults = async (btn) => {
      const msgEl = proposeForm.querySelector(".dbx-propose-msg");
      const say = (msg, err) => {
        if (!msgEl)
          return;
        msgEl.textContent = msg;
        msgEl.classList.toggle("is-err", err);
      };
      btn.disabled = true;
      try {
        locsTouched = false;
        fastTouched = false;
        showDefaults(await saveDevboxQuoteDefaults({}));
        say("Back to the server defaults.", false);
      } catch (err) {
        say(err instanceof Error ? err.message.trim() : String(err), true);
      } finally {
        btn.disabled = false;
      }
    };
    const onUseSpecs = (ev) => {
      const reset = ev.target?.closest("button.dbx-reset-defaults");
      if (reset) {
        resetDefaults(reset);
        return;
      }
      const btn = ev.target?.closest("button.dbx-use-specs");
      if (!btn)
        return;
      const set = (name, v) => {
        const el = input(name);
        if (el && v)
          el.value = v;
      };
      set("min_ram_gib", btn.dataset.ram);
      set("min_cpus", btn.dataset.cpus);
      set("max_hourly_usd", btn.dataset.price);
      const where = proposeForm.querySelector(`input[name="location"][value="${CSS.escape(btn.dataset.location ?? "")}"]`);
      if (where && !where.checked) {
        where.checked = true;
        locsTouched = true;
      }
      perLifetime();
      proposeForm.querySelector('button[type="submit"]')?.focus();
    };
    let last = null;
    const repoDrafts = new Map;
    const decisionMsgs = new Map;
    const captureDrafts = () => {
      for (const form of list.querySelectorAll("form.dbx-add-repo")) {
        const id = form.dataset.devboxId;
        if (!id)
          continue;
        const repo = form.querySelector('input[name="repo"]')?.value ?? "";
        const directory = form.querySelector('input[name="directory"]')?.value ?? "";
        const prev = repoDrafts.get(id);
        if (repo || directory || prev?.msg) {
          repoDrafts.set(id, { repo, directory, msg: prev?.msg, err: prev?.err });
        }
      }
    };
    const restoreDrafts = () => {
      for (const form of list.querySelectorAll("form.dbx-add-repo")) {
        const id = form.dataset.devboxId;
        if (!id)
          continue;
        const d = repoDrafts.get(id);
        if (!d)
          continue;
        const repoIn = form.querySelector('input[name="repo"]');
        const dirIn = form.querySelector('input[name="directory"]');
        const msgEl = form.querySelector(".dbx-repo-msg");
        if (repoIn)
          repoIn.value = d.repo;
        if (dirIn)
          dirIn.value = d.directory;
        if (msgEl && d.msg) {
          msgEl.textContent = d.msg;
          msgEl.classList.toggle("is-err", Boolean(d.err));
        }
      }
    };
    const onSubmit = async (ev) => {
      const form = ev.target?.closest("form.dbx-add-repo");
      if (!form)
        return;
      ev.preventDefault();
      const id = form.dataset.devboxId ?? "";
      const repoIn = form.querySelector('input[name="repo"]');
      const dirIn = form.querySelector('input[name="directory"]');
      const btn = form.querySelector('button[type="submit"]');
      const msgEl = form.querySelector(".dbx-repo-msg");
      const repo = (repoIn?.value ?? "").trim();
      const directory = (dirIn?.value ?? "").trim();
      if (!id || !repo)
        return;
      if (btn)
        btn.disabled = true;
      if (msgEl) {
        msgEl.textContent = "Adding…";
        msgEl.classList.remove("is-err");
      }
      try {
        const resp = await addDevboxRepo(id, directory ? { repo, directory } : { repo });
        const msg = resp.commandId ? `Queued clone for ${resp.repo}` : `Added ${resp.repo}`;
        repoDrafts.set(id, { repo: "", directory: "", msg, err: false });
        if (repoIn)
          repoIn.value = "";
        if (dirIn)
          dirIn.value = "";
        if (msgEl) {
          msgEl.textContent = msg;
          msgEl.classList.remove("is-err");
        }
      } catch (err) {
        const msg = err instanceof Error ? err.message : String(err);
        repoDrafts.set(id, { repo, directory, msg, err: true });
        if (msgEl) {
          msgEl.textContent = msg;
          msgEl.classList.add("is-err");
        }
      } finally {
        if (btn)
          btn.disabled = false;
      }
    };
    const decide = async (btn, approve) => {
      const id = btn.dataset.proposalId ?? "";
      if (!id)
        return;
      const card = btn.closest(".dbx-proposal");
      const buttons = card ? [...card.querySelectorAll("button.dbx-approve, button.dbx-deny")] : [btn];
      const say = (msg) => {
        decisionMsgs.set(id, msg);
        const out = card?.querySelector(".dbx-proposal-msg");
        if (out)
          out.textContent = msg;
      };
      for (const b of buttons)
        b.disabled = true;
      say(approve ? "Approving…" : "Denying…");
      try {
        if (approve) {
          const r = await approveDevboxProposal(id);
          say(`Approved: provisioning ${r.hostName}`);
        } else {
          await denyDevboxProposal(id);
          say("Denied");
        }
      } catch (err) {
        say(err instanceof Error ? err.message : String(err));
      } finally {
        for (const b of buttons)
          b.disabled = false;
      }
    };
    const onClick = async (ev) => {
      const decision = ev.target?.closest("button.dbx-approve, button.dbx-deny");
      if (decision) {
        await decide(decision, decision.classList.contains("dbx-approve"));
        return;
      }
      const btn = ev.target?.closest("button.dbx-verify-btn");
      if (!btn)
        return;
      const id = btn.dataset.devboxId ?? "";
      if (!id)
        return;
      btn.disabled = true;
      const orig = btn.textContent ?? "Re-check readiness";
      btn.textContent = "Checking…";
      try {
        await verifyDevbox(id);
      } catch (err) {
        btn.title = err instanceof Error ? err.message : String(err);
      } finally {
        btn.disabled = false;
        btn.textContent = orig;
      }
    };
    const onPropose = async (ev) => {
      ev.preventDefault();
      if (proposing)
        return;
      const repoIn = proposeForm.querySelector('input[name="repo"]');
      const dirIn = proposeForm.querySelector('input[name="directory"]');
      const btn = proposeForm.querySelector('button[type="submit"]');
      const msgEl = proposeForm.querySelector(".dbx-propose-msg");
      const say = (msg, err) => {
        if (!msgEl)
          return;
        msgEl.textContent = msg;
        msgEl.classList.toggle("is-err", err);
      };
      const repo = (repoIn?.value ?? "").trim();
      const directory = (dirIn?.value ?? "").trim();
      if (directory && !repo) {
        say("Name a repository for that directory, or leave both empty.", true);
        return;
      }
      const read = readQuote();
      if (typeof read === "string") {
        say(read, true);
        return;
      }
      const reasonIn = input("reason");
      const reason = (reasonIn?.value ?? "").trim();
      const save = input("save_default");
      proposing = true;
      if (btn)
        btn.disabled = true;
      proposeForm.setAttribute("aria-busy", "true");
      if (noMatch)
        noMatch.hidden = true;
      try {
        if (save?.checked) {
          say("Saving your default specs…", false);
          showDefaults(await saveDevboxQuoteDefaults(read.save));
          save.checked = false;
        }
        say("Quoting a server… this can take a few seconds.", false);
        const req = repo ? { repos: [directory ? { repo, directory } : { repo }] } : {};
        if (Object.keys(read.quote).length > 0)
          req.quote = read.quote;
        if (reason)
          req.reason = reason;
        const r = await proposeDevbox(req);
        if (!r.proposalId && Array.isArray(r.matches) && r.matches.length === 0) {
          say("", false);
          if (noMatch) {
            noMatch.innerHTML = noMatchHTML(r);
            noMatch.hidden = false;
          }
          return;
        }
        if (repoIn)
          repoIn.value = "";
        if (dirIn)
          dirIn.value = "";
        if (reasonIn)
          reasonIn.value = "";
        say(`Proposed ${r.cpus}c · ${r.ramGiB} GB at ${usd(r.hourlyUsd)}/h. Approve it below to provision it.`, false);
        const base = last ?? { configured: true, month_spent_usd: 0, month_budget_usd: 0, proposals: [], boxes: [] };
        const proposals = Array.isArray(base.proposals) ? base.proposals : [];
        if (!proposals.some((pr) => pr.id === r.proposalId)) {
          render({ ...base, proposals: [proposalFromResponse(r, new Date(now()).toISOString()), ...proposals] });
        }
      } catch (err) {
        say(err instanceof Error ? err.message.trim() : String(err), true);
        if (err instanceof APIError && err.status === 422) {
          reasonIn?.setAttribute("aria-invalid", "true");
          reasonIn?.focus();
        }
      } finally {
        proposing = false;
        if (btn)
          btn.disabled = false;
        proposeForm.removeAttribute("aria-busy");
      }
    };
    list.addEventListener("submit", onSubmit);
    list.addEventListener("click", onClick);
    proposeForm.addEventListener("submit", onPropose);
    proposeForm.addEventListener("input", onFormInput);
    proposeForm.addEventListener("change", onFormInput);
    proposeForm.addEventListener("click", onUseSpecs);
    const render = (p) => {
      captureDrafts();
      const boxes = Array.isArray(p.boxes) ? p.boxes : [];
      const proposals = Array.isArray(p.proposals) ? p.proposals : [];
      section.hidden = !p.configured && boxes.length === 0 && proposals.length === 0;
      proposeForm.hidden = !p.configured;
      showDefaults(p.propose_defaults);
      if (month) {
        const frac = p.month_budget_usd > 0 ? p.month_spent_usd / p.month_budget_usd : 0;
        month.innerHTML = monthHTML(p) + (p.month_budget_usd > 0 ? bar(frac, frac >= 0.8 ? "full" : frac >= 0.5 ? "near" : "ok") : "");
      }
      const open = new Set([...list.querySelectorAll("details[data-history]")].filter((d) => d.open).map((d) => d.dataset.history));
      const n = now();
      list.innerHTML = proposals.map((pr) => proposalHTML(pr)).join("") + (boxes.length ? boxes.map((b) => boxHTML(b)).join("") : `<p class="dbx-empty">No devboxes in the last 24 hours.</p>`);
      for (const pr of proposals) {
        const msg = decisionMsgs.get(pr.id);
        const out = list.querySelector(`.dbx-proposal[data-proposal="${CSS.escape(pr.id)}"] .dbx-proposal-msg`);
        if (msg && out)
          out.textContent = msg;
      }
      for (const d of list.querySelectorAll("details[data-history]")) {
        if (open.has(d.dataset.history))
          d.open = true;
      }
      restoreDrafts();
      fillLive(list, n);
    };
    const update = (p) => {
      last = p;
      render(p);
    };
    const tick = () => fillLive(list, now());
    let stream = openSSEStream(opts.url ?? "/api/devboxes/stream", {
      events: ["devboxes"],
      on: { devboxes: update }
    });
    const timer = setInterval(tick, 1000);
    return {
      update,
      tick,
      stop: () => {
        clearInterval(timer);
        list.removeEventListener("submit", onSubmit);
        list.removeEventListener("click", onClick);
        proposeForm.removeEventListener("submit", onPropose);
        proposeForm.removeEventListener("input", onFormInput);
        proposeForm.removeEventListener("change", onFormInput);
        proposeForm.removeEventListener("click", onUseSpecs);
        stream?.close();
        stream = null;
      }
    };
  }

  // internal/web/ts/hosts/tree.ts
  var PAGE = 100;
  var KEY = "hosts-tree";
  var kept = { open: new Set, closed: new Set, shown: new Map };
  var wanted = null;
  var following = false;
  var bodyOf = (d) => d.querySelector(":scope > .lazy-body");
  var isListed = (body) => body.dataset.listed === "1";
  var foldsIn = (root) => root.querySelectorAll("details[id]");
  var rowsOf = (d) => d.querySelectorAll(":scope > .lazy-body > details.ws").length;
  function newBody() {
    const body = document.createElement("div");
    body.className = "lazy-body";
    return body;
  }
  function listURL(d) {
    const host = "/hosts/" + encodeURIComponent(d.dataset.host ?? "");
    if (d.dataset.lazy === "idle")
      return host + "/idle-workspaces";
    if (d.dataset.lazy === "older")
      return host + "/older-workspaces";
    return host + "/workspaces/" + encodeURIComponent(d.dataset.workspace ?? "") + "/agents";
  }
  function note(role, text) {
    const p = document.createElement("p");
    p.className = role === "alert" ? "lazy-note err" : "lazy-note";
    p.setAttribute("role", role);
    p.textContent = text;
    return p;
  }
  var inHand = (root) => root.querySelector("button[data-archive][data-armed], button[data-archive]:disabled") !== null;
  function placeNow() {
    if (window.scrollY <= 0)
      return null;
    let place = { id: "", top: 0, y: window.scrollY };
    for (const d of document.querySelectorAll("#tree details[id]")) {
      if (d.getClientRects().length === 0)
        continue;
      const top = d.getBoundingClientRect().top;
      if (top > 60)
        break;
      place = { id: d.id, top, y: window.scrollY };
    }
    return place;
  }
  function goTo(place) {
    if (!place)
      return;
    const at = place.id ? document.getElementById(place.id) : null;
    if (at)
      window.scrollBy(0, at.getBoundingClientRect().top - place.top);
    else
      window.scrollTo(0, place.y);
  }
  function changing(change) {
    const place = wanted ?? placeNow();
    change();
    goTo(place);
  }
  function settle(root) {
    const stale = [];
    for (const d of foldsIn(root)) {
      const cur = document.getElementById(d.id);
      if (cur instanceof HTMLDetailsElement) {
        d.open = cur.open;
        if (d.open && d.dataset.lazy) {
          if (d.dataset.lazy === "older")
            kept.shown.set(d.id, rowsOf(cur));
          let body = bodyOf(cur);
          const list = cur.querySelector(":scope > ul");
          if (!body && list) {
            body = newBody();
            body.dataset.listed = "1";
            body.append(list);
          }
          if (body) {
            for (const row of foldsIn(body))
              if (root.querySelector("#" + CSS.escape(row.id)))
                row.remove();
            d.append(body);
          }
        }
      } else if (kept.open.has(d.id))
        d.open = true;
      else if (kept.closed.has(d.id))
        d.open = false;
      kept.open.delete(d.id);
      kept.closed.delete(d.id);
      if (d.open && d.dataset.lazy)
        stale.push(d);
    }
    return stale;
  }
  var loads = new WeakMap;
  async function load(d, through = "") {
    const turn = (loads.get(d) ?? 0) + 1;
    loads.set(d, turn);
    const over = () => !d.isConnected || loads.get(d) !== turn;
    const body = bodyOf(d) ?? newBody();
    if (!body.parentElement)
      d.append(body);
    const listed = isListed(body);
    if (!listed)
      body.replaceChildren(note("status", "Loading…"));
    body.setAttribute("aria-busy", "true");
    let url = listURL(d);
    if (d.dataset.lazy === "older") {
      const q = new URLSearchParams;
      const shown = Math.max(rowsOf(d), kept.shown.get(d.id) ?? 0);
      if (shown > PAGE)
        q.set("limit", String(shown));
      if (through)
        q.set("through", through);
      if (q.toString())
        url += "?" + q;
    }
    let inside = [];
    try {
      const res = await fetch(url, { cache: "no-store" });
      if (res.status === 401 && !listed) {
        location.href = "/login?next=" + encodeURIComponent(location.pathname);
        return;
      }
      if (!res.ok)
        throw new Error("status " + res.status);
      const html = await res.text();
      if (over())
        return;
      if (!inHand(body)) {
        const next = document.createElement("template");
        next.innerHTML = html;
        changing(() => {
          inside = settle(next.content);
          body.replaceChildren(next.content);
          body.dataset.listed = "1";
        });
        kept.shown.delete(d.id);
      }
    } catch {
      if (over() || listed)
        return;
      if (!d.open) {
        body.remove();
        return;
      }
      const again = document.createElement("button");
      again.type = "button";
      again.className = "btn ghost sm";
      again.textContent = "Try again";
      again.addEventListener("click", () => {
        d.querySelector("summary")?.focus();
        load(d, through);
      });
      const failed = note("alert", "Could not load this list. ");
      failed.append(again);
      body.replaceChildren(failed);
    } finally {
      if (!over())
        body.removeAttribute("aria-busy");
    }
    await Promise.all(inside.map((f) => load(f)));
  }
  async function showMore(button) {
    const d = button.closest("details[data-lazy=older]");
    const line = button.parentElement;
    if (!d || !line || button.disabled)
      return;
    button.disabled = true;
    line.querySelector("[role]")?.remove();
    try {
      const res = await fetch(listURL(d) + "?offset=" + rowsOf(d), { cache: "no-store" });
      if (!res.ok)
        throw new Error("status " + res.status);
      const next = document.createElement("template");
      next.innerHTML = await res.text();
      if (!button.isConnected)
        return;
      for (const row of foldsIn(next.content))
        if (document.getElementById(row.id))
          row.remove();
      const first = next.content.querySelector("summary");
      const inside = settle(next.content);
      line.replaceWith(next.content);
      first?.focus({ preventScroll: true });
      for (const f of inside)
        load(f);
    } catch {
      button.disabled = false;
      const failed = document.createElement("span");
      failed.setAttribute("role", "alert");
      failed.textContent = " Could not load more.";
      line.append(failed);
    }
  }
  async function follow() {
    let id = location.hash.slice(1);
    try {
      id = decodeURIComponent(id);
    } catch {}
    if (!id.startsWith("ws-") || document.getElementById(id))
      return;
    for (const row of document.querySelectorAll("details[data-lazy=older]")) {
      const before = "ws-" + (row.dataset.host ?? "") + "-";
      if (!id.startsWith(before))
        continue;
      const host = row.parentElement?.closest("details");
      if (host)
        host.open = true;
      following = true;
      try {
        const loaded = load(row, id.slice(before.length));
        row.open = true;
        await loaded;
      } finally {
        following = false;
      }
      const at = document.getElementById(id);
      if (!at)
        continue;
      wanted = null;
      at.scrollIntoView();
      return;
    }
  }
  function toggled(d) {
    const body = bodyOf(d);
    if (d.open && !body)
      load(d);
    if (!d.open && body && !isListed(body) && body.querySelector("[role=alert]"))
      body.remove();
  }
  function keep() {
    const open = new Set(kept.open);
    const closed = new Set(kept.closed);
    const shown = new Map(kept.shown);
    for (const d of document.querySelectorAll("#tree details[id]")) {
      if (d.open)
        open.add(d.id);
      else if (!d.dataset.lazy)
        closed.add(d.id);
      if (d.dataset.lazy === "older" && rowsOf(d))
        shown.set(d.id, rowsOf(d));
    }
    try {
      sessionStorage.setItem(KEY, JSON.stringify({ open: [...open], closed: [...closed], shown: [...shown], place: wanted ?? placeNow() }));
    } catch {}
  }
  async function restore() {
    try {
      const was = JSON.parse(sessionStorage.getItem(KEY) ?? "null");
      if (!was)
        return false;
      kept = { open: new Set(was.open), closed: new Set(was.closed), shown: new Map(was.shown) };
      wanted = was.place;
    } catch {
      return false;
    }
    const stale = [];
    for (const d of document.querySelectorAll("#tree details[id]")) {
      if (kept.open.delete(d.id))
        d.open = true;
      if (kept.closed.delete(d.id))
        d.open = false;
      if (d.open && d.dataset.lazy)
        stale.push(d);
    }
    goTo(wanted);
    await Promise.all(stale.map((d) => load(d)));
    if (document.readyState !== "complete")
      await new Promise((ok) => addEventListener("load", ok, { once: true }));
    for (let i = 0;i < 2; i++) {
      goTo(wanted);
      await new Promise((ok) => requestAnimationFrame(ok));
    }
    goTo(wanted);
    wanted = null;
    return true;
  }
  var reloaded = () => {
    const nav = performance.getEntriesByType?.("navigation")[0];
    return nav?.type === "reload" || nav?.type === "back_forward";
  };
  async function mountTree(again = reloaded()) {
    kept = { open: new Set, closed: new Set, shown: new Map };
    wanted = null;
    document.addEventListener("toggle", (e) => {
      if (e.target instanceof HTMLDetailsElement && e.target.dataset.lazy)
        toggled(e.target);
    }, true);
    document.addEventListener("click", (e) => {
      const button = e.target instanceof Element ? e.target.closest("button[data-more]") : null;
      if (button)
        showMore(button);
    });
    for (const moves of ["wheel", "touchstart", "pointerdown", "keydown"]) {
      document.addEventListener(moves, () => wanted = null, { passive: true });
    }
    addEventListener("pagehide", keep);
    addEventListener("hashchange", () => void follow());
    if (!again || !await restore())
      await follow();
    for (const d of document.querySelectorAll("details[data-lazy][open]"))
      toggled(d);
  }
  async function refreshTree() {
    const busy = () => wanted !== null || following || inHand(document) || document.querySelector("form.admission-form:not([hidden])") !== null;
    if (busy())
      return;
    try {
      const res = await fetch(location.href, { cache: "no-store" });
      if (!res.ok)
        return;
      const next = new DOMParser().parseFromString(await res.text(), "text/html").getElementById("tree");
      const tree = document.getElementById("tree");
      if (!next || !tree || busy())
        return;
      let stale = [];
      changing(() => {
        for (const d of tree.querySelectorAll("details.ws[open]")) {
          if (!next.querySelector("#" + CSS.escape(d.id)))
            kept.open.add(d.id);
        }
        stale = settle(next);
        tree.replaceWith(next);
      });
      for (const d of stale)
        load(d);
    } catch {}
  }

  // internal/web/ts/hosts.ts
  var devboxes = document.getElementById("devboxes");
  if (devboxes) {
    mountDevboxes(devboxes);
    mountDevboxWork(devboxes);
    if (location.hash === "#devboxes") {
      const seen = new MutationObserver(() => {
        if (!devboxes.hidden) {
          seen.disconnect();
          devboxes.scrollIntoView({ block: "start" });
        }
      });
      seen.observe(devboxes, { attributes: true, attributeFilter: ["hidden"] });
    }
  }
  document.getElementById("sign-out")?.addEventListener("click", async () => {
    await fetch("/api/session", { method: "DELETE" });
    await clearOfflineData();
    location.href = "/login";
  });
  document.addEventListener("click", async (e) => {
    const target = e.target;
    if (!(target instanceof Element))
      return;
    const toggle = target.closest("button.admission-toggle");
    if (toggle) {
      const form = toggle.closest(".admission")?.querySelector("form.admission-form");
      if (form)
        form.hidden = !form.hidden;
      return;
    }
    const cancel = target.closest("button.admission-cancel");
    if (cancel) {
      const form = cancel.closest("form.admission-form");
      if (form)
        form.hidden = true;
      return;
    }
    const reset = target.closest("button.admission-reset");
    if (reset) {
      const host = reset.dataset.admissionReset ?? "";
      const status = reset.closest("form")?.querySelector(".admission-status");
      reset.disabled = true;
      try {
        const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/admission", { method: "DELETE" });
        if (!res.ok)
          throw new Error(await res.text());
        location.reload();
      } catch (err) {
        if (status) {
          status.className = "admission-status err";
          status.textContent = err instanceof Error ? err.message : String(err);
        }
        reset.disabled = false;
      }
    }
  });
  document.addEventListener("submit", async (e) => {
    const target = e.target;
    if (!(target instanceof Element))
      return;
    const form = target.closest("form.admission-form");
    if (!form)
      return;
    e.preventDefault();
    const host = form.dataset.admissionForm ?? "";
    const status = form.querySelector(".admission-status");
    const fieldVal = (name) => {
      const el = form.elements.namedItem(name);
      if (el instanceof HTMLInputElement || el instanceof HTMLTextAreaElement || el instanceof HTMLSelectElement) {
        return el.value.trim();
      }
      return "";
    };
    const optNum = (name) => {
      const raw = fieldVal(name);
      return raw === "" ? null : Number(raw);
    };
    const gib = optNum("reservedMemoryGiB");
    const minDiskGiB = optNum("minDiskFreeGiB");
    const body = {
      maxConcurrentRuns: optNum("maxConcurrentRuns"),
      cpuPct: optNum("cpuPct"),
      memPct: optNum("memPct"),
      memPeakPct: optNum("memPeakPct"),
      loadPerCpu: optNum("loadPerCpu"),
      reservedMemoryBytes: gib === null ? null : Math.round(gib * 1073741824),
      reservedCpus: optNum("reservedCpus"),
      minDiskFreeBytes: minDiskGiB === null ? null : Math.round(minDiskGiB * 1073741824),
      note: fieldVal("note")
    };
    if (status) {
      status.className = "admission-status";
      status.textContent = "Saving…";
    }
    try {
      const res = await fetch("/api/hosts/" + encodeURIComponent(host) + "/admission", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body)
      });
      if (!res.ok)
        throw new Error(await res.text());
      location.reload();
    } catch (err) {
      if (status) {
        status.className = "admission-status err";
        status.textContent = err instanceof Error ? err.message : String(err);
      }
    }
  });
  mountTree();
  setInterval(() => void refreshTree(), 15000);
})();

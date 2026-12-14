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

  // internal/web/ts/api/devboxes.ts
  var OPTS = { redirectOnUnauthorized: true };
  function addDevboxRepo(idOrHost, req) {
    return fetchJSON("POST", `/api/devboxes/${encodeURIComponent(idOrHost)}/repos`, req, OPTS);
  }
  function verifyDevbox(idOrHost) {
    return fetchJSON("POST", `/api/devboxes/${encodeURIComponent(idOrHost)}/verify`, {}, OPTS);
  }
  function proposeDevbox(req = {}) {
    return fetchJSON("POST", "/api/devbox/proposals", req, OPTS);
  }
  function approveDevboxProposal(proposalId, req = {}) {
    return fetchJSON("POST", `/api/devbox/proposals/${encodeURIComponent(proposalId)}/approve`, req, OPTS);
  }
  async function denyDevboxProposal(proposalId) {
    await fetchJSON("POST", `/api/devbox/proposals/${encodeURIComponent(proposalId)}/deny`, {}, OPTS);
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
    return `<article class="dbx dbx-proposal" data-proposal="${id}" data-state="proposed">` + `<div class="dbx-head"><span class="dbx-state" data-state="proposed">proposed</span><span class="dbx-name">Burst devbox</span>` + `<span class="meta">${esc(words(p.provider))}</span>` + (expires !== null ? live("dbx-age meta", expires, "until", "expires in {}") : "") + `</div>` + `<p class="dbx-now"><b>${esc(size)}</b> · ${esc(limits)}</p>` + (p.trigger_reason ? `<p class="dbx-reason">${esc(p.trigger_reason)}</p>` : "") + (repos.length ? `<p class="meta">Repositories: ${esc(repos.join(", "))}</p>` : "") + `<div class="dbx-actions"><button type="button" class="btn sm primary dbx-approve" data-proposal-id="${id}">Approve</button>` + `<button type="button" class="btn sm dbx-deny" data-proposal-id="${id}">Deny</button>` + `<span class="dbx-proposal-msg meta" role="status"></span></div>` + `</article>`;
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
        bootEstMin: 0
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
  var PROPOSE_FORM = `<input type="text" name="repo" placeholder="owner/repo (optional)" aria-label="Repository to clone (optional)" autocomplete="off">` + `<input type="text" name="directory" placeholder="/path (optional)" aria-label="Target directory (optional)" autocomplete="off">` + `<button type="submit" class="btn sm primary">Propose burst devbox</button>` + `<span class="dbx-propose-msg meta" role="status"></span>`;
  function monthHTML(p) {
    if (p.month_budget_usd <= 0)
      return p.month_spent_usd > 0 ? `This month: ${usd(p.month_spent_usd)}` : "";
    return `This month: ${usd(p.month_spent_usd)} of ${usd(p.month_budget_usd)} budget`;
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
      proposing = true;
      if (btn)
        btn.disabled = true;
      proposeForm.setAttribute("aria-busy", "true");
      say("Quoting a server… this can take a few seconds.", false);
      try {
        const r = await proposeDevbox(repo ? { repos: [directory ? { repo, directory } : { repo }] } : {});
        if (repoIn)
          repoIn.value = "";
        if (dirIn)
          dirIn.value = "";
        say(`Proposed ${r.cpus}c · ${r.ramGiB} GB at ${usd(r.hourlyUsd)}/h. Approve it below to provision it.`, false);
        const base = last ?? { configured: true, month_spent_usd: 0, month_budget_usd: 0, proposals: [], boxes: [] };
        const proposals = Array.isArray(base.proposals) ? base.proposals : [];
        if (!proposals.some((pr) => pr.id === r.proposalId)) {
          render({ ...base, proposals: [proposalFromResponse(r, new Date(now()).toISOString()), ...proposals] });
        }
      } catch (err) {
        say(err instanceof Error ? err.message.trim() : String(err), true);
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
    const render = (p) => {
      captureDrafts();
      const boxes = Array.isArray(p.boxes) ? p.boxes : [];
      const proposals = Array.isArray(p.proposals) ? p.proposals : [];
      section.hidden = !p.configured && boxes.length === 0 && proposals.length === 0;
      proposeForm.hidden = !p.configured;
      if (month) {
        const frac = p.month_budget_usd > 0 ? p.month_spent_usd / p.month_budget_usd : 0;
        month.innerHTML = esc(monthHTML(p)) + (p.month_budget_usd > 0 ? bar(frac, frac >= 0.8 ? "full" : frac >= 0.5 ? "near" : "ok") : "");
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
        stream?.close();
        stream = null;
      }
    };
  }

  // internal/web/ts/hosts.ts
  var devboxes = document.getElementById("devboxes");
  if (devboxes) {
    mountDevboxes(devboxes);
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
  setInterval(async () => {
    if (document.querySelector("button[data-archive][data-armed], button[data-archive]:disabled, form.admission-form:not([hidden])")) {
      return;
    }
    try {
      const res = await fetch(location.href, { cache: "no-store" });
      if (!res.ok)
        return;
      const next = new DOMParser().parseFromString(await res.text(), "text/html").getElementById("tree");
      const tree = document.getElementById("tree");
      if (!next || !tree)
        return;
      for (const d of next.querySelectorAll("details[id]")) {
        const cur = document.getElementById(d.id);
        if (cur instanceof HTMLDetailsElement)
          d.open = cur.open;
      }
      tree.replaceWith(next);
    } catch {}
  }, 15000);
})();

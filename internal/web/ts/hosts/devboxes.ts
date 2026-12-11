// The Devboxes section of /hosts (#devboxes): each active burst devbox and each one from the last
// 24 hours, live. GET /api/devboxes/stream sends the whole picture (`event: devboxes`, the same
// payload as GET /api/devboxes) at once and again whenever it changes: a state change, a
// provisioning step, an hourly accrual, a resource report from a box, or a run starting or ending.
// Between events a one-second timer only moves the countdowns; nothing here polls.

import { addDevboxRepo, approveDevboxProposal, denyDevboxProposal, proposeDevbox, verifyDevbox } from "../api/devboxes";
import { openSSEStream, type SSEStream } from "../api/sse";
import type {
  DevboxesPayload,
  DevboxesSSEEventMap,
  DevboxEventView,
  DevboxProposalView,
  DevboxView,
  ProposeDevboxResponse,
} from "../api/types.gen";
import { esc, gb } from "../lib/format";

export interface DevboxesOptions {
  /** The clock, for tests; default Date.now. */
  now?: () => number;
  /** The stream URL; default /api/devboxes/stream. */
  url?: string;
}

export interface DevboxesController {
  /** Renders a payload as the stream would. */
  update: (p: DevboxesPayload) => void;
  /** Moves the countdowns and ages; never fetches. */
  tick: () => void;
  stop: () => void;
}

const PROVISION: readonly [string, string][] = [
  ["order", "Order"],
  ["robot_ready", "Robot delivery"],
  ["rescue", "Rescue"],
  ["install", "Install"],
  ["reboot", "Reboot"],
  ["unlock", "Unlock"],
  ["connect", "Connect"],
  ["repos", "Repos"],
  ["verify", "Verify"],
];
const TEARDOWN: readonly [string, string][] = [
  ["draining", "Draining"],
  ["wiping", "Wiping"],
  ["deleting", "Deleting"],
  ["deleted", "Deleted"],
];
const PROVISIONING = new Set(["provisioning", "bootstrapping", "verifying"]);
const TEARING_DOWN = new Set(["draining", "wiping", "deleting", "deleted"]);

/** A duration as the section shows it: 45s, 12m, 1h 05m, 1d 2h. Negative is 0s. */
export function durationText(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h ${String(m % 60).padStart(2, "0")}m`;
  return `${Math.floor(h / 24)}d ${h % 24}h`;
}

function t(iso: string | null | undefined): number | null {
  if (!iso) return null;
  const v = Date.parse(iso);
  return Number.isFinite(v) ? v : null;
}

function usd(v: number): string {
  return `$${(Number.isFinite(v) ? v : 0).toFixed(2)}`;
}

function words(s: string): string {
  return s.replace(/_/g, " ");
}

function bar(fraction: number, level: string): string {
  const w = Math.round(Math.max(0, Math.min(1, fraction)) * 100);
  return `<span class="dbx-bar" data-level="${level}"><i style="width:${w}%"></i></span>`;
}

/** A live relative time: data-at with a template whose {} the tick fills. */
function live(cls: string, at: number, mode: "since" | "until", template: string): string {
  return `<span class="${cls}" data-at="${at}" data-mode="${mode}" data-template="${esc(template)}"></span>`;
}

function fillLive(root: ParentNode, now: number): void {
  for (const el of root.querySelectorAll<HTMLElement>("[data-at][data-mode]")) {
    const at = Number(el.dataset.at);
    const ms = el.dataset.mode === "since" ? now - at : at - now;
    el.textContent = (el.dataset.template ?? "{}").replace("{}", durationText(ms));
  }
}

/** Where each step of a chain stands: done, current, failed or todo. */
function chain(steps: readonly [string, string][], at: number, failed: boolean, all: boolean): string[] {
  return steps.map((_, i) => {
    if (all || i < at) return "done";
    if (i === at) return failed ? "failed" : "current";
    return "todo";
  });
}

function stepsHTML(name: string, steps: readonly [string, string][], status: string[], events: DevboxEventView[]): string {
  const items = steps.map(([key, label], i) => {
    const ev = [...events].reverse().find((e) => (name === "provision" ? e.step === key : e.step === "" && e.state === key));
    const when = ev ? new Date(ev.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" }) : "";
    const title = [label, when, ev?.detail ?? ""].filter(Boolean).join(" · ");
    return `<li data-step="${key}" data-status="${status[i]}" title="${esc(title)}"><span class="dbx-dot" aria-hidden="true"></span>${esc(label)}</li>`;
  });
  return `<ol class="dbx-steps" data-chain="${name}" aria-label="${name === "provision" ? "Provisioning" : "Teardown"} steps">${items.join("")}</ol>`;
}

function provisionStatus(b: DevboxView): string[] {
  const idx = PROVISION.findIndex(([k]) => k === b.step);
  if (PROVISIONING.has(b.state)) return chain(PROVISION, Math.max(idx, 0), false, false);
  if (b.state === "failed") return chain(PROVISION, Math.max(idx, 0), true, false);
  // Past provisioning: every step is behind it, whether or not each was reported.
  return chain(PROVISION, PROVISION.length, false, true);
}

function teardownStatus(b: DevboxView): string[] {
  const idx = TEARDOWN.findIndex(([k]) => k === b.state);
  return chain(TEARDOWN, idx, false, b.state === "deleted");
}

function metricsHTML(b: DevboxView): string {
  if (PROVISIONING.has(b.state)) return "";
  if (!b.active || !b.minute) {
    return b.active ? `<p class="dbx-metrics"><span class="meta">no resource reading yet</span></p>` : "";
  }
  const parts: string[] = [];
  if (b.cpu_avg_pct != null) parts.push(`CPU ${Math.round(b.cpu_avg_pct)}%`);
  if (b.mem_used_pct != null) parts.push(`MEM ${Math.round(b.mem_used_pct)}% of ${gb(b.mem_total)}`);
  if (b.load1 != null) parts.push(`LD ${b.load1.toFixed(2)}`);
  if (b.cpus > 0) parts.push(`${b.cpus} CPUs`);
  const minute = t(b.minute);
  const age = minute === null ? "" : ` · ${live("dbx-reading", minute, "since", "reading {} ago")}`;
  return `<p class="dbx-metrics"><span class="dbx-m">${esc(parts.join(" · "))}</span>${age}` +
    `<a href="/resources#${encodeURIComponent(b.host_name)}">Monitoring →</a></p>`;
}

function plural(n: number, one: string, many = one + "s"): string {
  return `${n} ${n === 1 ? one : many}`;
}

function workHTML(b: DevboxView): string {
  if (!b.active || PROVISIONING.has(b.state)) return "";
  const parts = [plural(b.active_runs, "active run")];
  if (b.agents > 0) parts.push(`${b.running_agents} of ${plural(b.agents, "agent")} running`);
  if (b.burst_moves > 0) parts.push(`${plural(b.burst_moves, "run")} burst-moved here`);
  const runs = b.runs.map((r) => {
    const moved = b.burst_runs.find((m) => m.id === r.id);
    const from = moved?.from_host ? ` <span class="meta">from ${esc(moved.from_host)}</span>` : "";
    return `<li><span class="status st-${esc(r.status)}">${esc(r.status)}</span><a href="/workflow-runs/${encodeURIComponent(r.id)}">${esc(r.title || r.id)}</a>${from}</li>`;
  });
  return `<div class="dbx-work"><p>${esc(parts.join(" · "))}</p>${runs.length ? `<ul class="dbx-runs">${runs.join("")}</ul>` : ""}</div>`;
}

function timersHTML(b: DevboxView): string {
  const out: string[] = [];
  if (b.state === "ready" || b.state === "draining") {
    const idle = t(b.idle_since);
    if (idle !== null) {
      const ends = idle + b.idle_timeout_min * 60000;
      out.push(`<span class="dbx-idle">${live("", idle, "since", "idle {}")} · ${live("", ends, "until", "tears down in {}")}</span>`);
    } else {
      out.push(`<span class="dbx-idle">busy · idle teardown after ${esc(durationText(b.idle_timeout_min * 60000))} idle</span>`);
    }
  }
  if ((b.active && !TEARING_DOWN.has(b.state)) || b.state === "draining") {
    const hard = t(b.hard_expires_at);
    if (hard !== null) {
      const warned = b.hard_cap_warned_at ? " is-warn" : "";
      out.push(`<span class="dbx-hardcap${warned}">${live("", hard, "until", "hard cap in {}")}</span>`);
    }
  }
  return out.length ? `<p class="dbx-timers">${out.join("")}</p>` : "";
}

function costHTML(b: DevboxView): string {
  const frac = b.spend_cap_usd > 0 ? b.accrued_usd / b.spend_cap_usd : 0;
  const level = frac >= 0.9 ? "full" : frac >= 0.6 ? "near" : "ok";
  return `<p class="dbx-cost">${bar(frac, level)}<span>${usd(b.accrued_usd)} of ${usd(b.spend_cap_usd)} cap · ${usd(b.hourly_usd)}/h</span></p>`;
}

function ageHTML(b: DevboxView): string {
  const created = t(b.created_at);
  if (created === null) return "";
  const deleted = t(b.deleted_at);
  if (deleted !== null) {
    return `<span class="dbx-age">${live("", deleted, "since", "deleted {} ago")} after ${esc(durationText(deleted - created))}</span>`;
  }
  return `<span class="dbx-age">${live("", created, "since", "age {}")}</span>`;
}

function nowHTML(b: DevboxView): string {
  if (!PROVISIONING.has(b.state) || !b.step) return "";
  const label = PROVISION.find(([k]) => k === b.step)?.[1] ?? b.step;
  const ev = [...b.events].reverse().find((e) => e.step === b.step);
  const at = t(b.step_at);
  const detail = ev?.detail ? `: ${ev.detail}` : "";
  const since = at === null ? "" : ` (${live("", at, "since", "{}")})`;
  return `<p class="dbx-now">${esc(label + detail)}${since}</p>`;
}

function reasonHTML(b: DevboxView): string {
  if (!b.delete_reason || b.state === "failed") return "";
  const wiped = b.wipe_method ? ` · wiped ${b.wipe_method}` : "";
  return `<span class="dbx-reason">teardown: ${esc(words(b.delete_reason) + wiped)}</span>`;
}

function readinessHTML(b: DevboxView): string {
  const report = b.readiness_json;
  const canVerify = b.active && (b.state === "verifying" || b.state === "ready" || b.state === "draining");
  if (!report && !canVerify) return "";
  const checks = report?.checks ?? [];
  const items = checks.map((c) => {
    const status = c.ok ? "ok" : "fail";
    const info = c.error || c.detail || (c.ok ? "ok" : "failed");
    return `<li class="dbx-check" data-ok="${c.ok ? "true" : "false"}" title="${esc(info)}">` +
      `<span class="dbx-check-mark" aria-hidden="true">${c.ok ? "✓" : "✕"}</span>` +
      `<b>${esc(c.name)}</b>` +
      `<span class="dbx-check-detail">${esc(status === "ok" && !c.detail ? "ok" : info)}</span></li>`;
  });
  const checkedAt = t(b.readiness_checked_at);
  const age = checkedAt === null ? "" : ` <span class="meta">${live("", checkedAt, "since", "checked {} ago")}</span>`;
  const btn = canVerify ? `<button type="button" class="dbx-verify-btn" data-devbox-id="${esc(b.id)}">Re-check readiness</button>` : "";
  const heading = `<div class="dbx-subhead"><span>Readiness${age}</span>${btn}</div>`;
  const list = items.length ? `<ul class="dbx-checks">${items.join("")}</ul>` : `<p class="meta">Waiting for first readiness check…</p>`;
  return `<div class="dbx-readiness">${heading}${list}</div>`;
}

function sshHTML(b: DevboxView): string {
  if (!b.ssh_fingerprint) return "";
  return `<p class="dbx-ssh"><span class="meta">SSH host key</span> <code>${esc(b.ssh_fingerprint)}</code></p>`;
}

function reposHTML(b: DevboxView): string {
  const requested = Array.isArray(b.repos) ? b.repos : [];
  const reported = Array.isArray(b.reported_repos) ? b.reported_repos : [];
  const canAdd = b.active && b.state !== "wiping" && b.state !== "deleting";
  if (requested.length === 0 && reported.length === 0 && !canAdd) return "";
  const reqBadges = requested.map((r) => {
    const label = r.directory ? `${r.repo} (${r.directory})` : r.repo;
    return `<li class="dbx-repo-item"><code>${esc(label)}</code></li>`;
  });
  const repBadges = reported.map((dir) => `<li class="dbx-repo-item is-reported"><code>${esc(dir)}</code></li>`);
  const listHTML = [
    reqBadges.length ? `<div class="dbx-repo-group"><span class="meta">Requested:</span><ul class="dbx-repo-list">${reqBadges.join("")}</ul></div>` : "",
    repBadges.length ? `<div class="dbx-repo-group"><span class="meta">Reported:</span><ul class="dbx-repo-list">${repBadges.join("")}</ul></div>` : "",
  ].filter(Boolean).join("");
  const formHTML = canAdd
    ? `<form class="dbx-add-repo" data-devbox-id="${esc(b.id)}">` +
      `<input type="text" name="repo" placeholder="owner/repo" aria-label="Repository to clone" required>` +
      `<input type="text" name="directory" placeholder="optional /path" aria-label="Target directory (optional)">` +
      `<button type="submit">Add repo</button>` +
      `<span class="dbx-repo-msg" role="status"></span>` +
      `</form>`
    : "";
  return `<div class="dbx-repos">${listHTML}${formHTML}</div>`;
}

function historyHTML(b: DevboxView): string {
  if (b.events.length === 0) return "";
  const rows = [...b.events].reverse().map((e) => {
    const when = new Date(e.at).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });
    const what = e.step ? PROVISION.find(([k]) => k === e.step)?.[1] ?? e.step : words(e.state);
    const err = e.error ? ` <span class="dbx-ev-err">${esc(e.error)}</span>` : "";
    return `<li><time datetime="${esc(e.at)}">${esc(when)}</time><b>${esc(what)}</b>${e.detail ? ` <span class="meta">${esc(words(e.detail))}</span>` : ""}${err}</li>`;
  });
  return `<details class="dbx-history" data-history="${esc(b.id)}"><summary>History (${plural(b.events.length, "event")})</summary><ol>${rows.join("")}</ol></details>`;
}

export function boxHTML(b: DevboxView): string {
  const teardown = TEARING_DOWN.has(b.state) ? stepsHTML("teardown", TEARDOWN, teardownStatus(b), b.events) : "";
  const err = b.last_error ? `<p class="dbx-error" role="alert">${esc(b.last_error)}</p>` : "";
  const hostLink = b.active ? `<a class="dbx-name" href="#host-${encodeURIComponent(b.host_name)}">${esc(b.host_name)}</a>` : `<span class="dbx-name">${esc(b.host_name)}</span>`;
  return `<article class="dbx" data-devbox="${esc(b.id)}" data-state="${esc(b.state)}">` +
    `<div class="dbx-head"><span class="dbx-state" data-state="${esc(b.state)}">${esc(b.state)}</span>${hostLink}` +
    `<span class="meta">${esc(words(b.provider))}</span>${ageHTML(b)}${reasonHTML(b)}</div>` +
    stepsHTML("provision", PROVISION, provisionStatus(b), b.events) + teardown + nowHTML(b) + err +
    readinessHTML(b) + sshHTML(b) + reposHTML(b) +
    metricsHTML(b) + workHTML(b) + timersHTML(b) + costHTML(b) + historyHTML(b) +
    `</article>`;
}

/** A pending proposal: what the box would be and cost, why, and Approve and Deny. */
export function proposalHTML(p: DevboxProposalView): string {
  const expires = t(p.expires_at);
  const spec = p.spec_json;
  const size = [spec?.cpus ? `${spec.cpus}c` : "", spec?.ramGiB ? `${spec.ramGiB} GB` : "", `${usd(p.hourly_usd)}/h`].filter(Boolean).join(" · ");
  const limits = `about ${usd(p.est_total_usd)}, capped at ${usd(p.spend_cap_usd)}; stops after ${p.idle_timeout_min}m idle, ${durationText(p.hard_lifetime_min * 60000)} at most`;
  const repos = (p.repos ?? []).map((r) => r.directory ? `${r.repo} (${r.directory})` : r.repo);
  const id = esc(p.id);
  return `<article class="dbx dbx-proposal" data-proposal="${id}" data-state="proposed">` +
    `<div class="dbx-head"><span class="dbx-state" data-state="proposed">proposed</span><span class="dbx-name">Burst devbox</span>` +
    `<span class="meta">${esc(words(p.provider))}</span>` +
    (expires !== null ? live("dbx-age meta", expires, "until", "expires in {}") : "") + `</div>` +
    `<p class="dbx-now"><b>${esc(size)}</b> · ${esc(limits)}</p>` +
    (p.trigger_reason ? `<p class="dbx-reason">${esc(p.trigger_reason)}</p>` : "") +
    (repos.length ? `<p class="meta">Repositories: ${esc(repos.join(", "))}</p>` : "") +
    `<div class="dbx-actions"><button type="button" class="btn sm primary dbx-approve" data-proposal-id="${id}">Approve</button>` +
    `<button type="button" class="btn sm dbx-deny" data-proposal-id="${id}">Deny</button>` +
    `<span class="dbx-proposal-msg meta" role="status"></span></div>` +
    `</article>`;
}

/** The pending proposal a Propose answer describes, to show before the stream sends its own copy. */
export function proposalFromResponse(r: ProposeDevboxResponse, createdAt: string): DevboxProposalView {
  return {
    id: r.proposalId,
    provider: r.provider,
    spec_json: {
      provider: r.provider, productId: "", location: "", cpus: r.cpus, ramGiB: r.ramGiB, diskGB: 0,
      hourlyUsd: r.hourlyUsd, monthlyUsd: 0, bootEstMin: 0,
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
    expires_at: r.expiresAt,
  };
}

/** The form that asks for a burst devbox now. It sits outside the list the stream re-renders. */
const PROPOSE_FORM =
  `<input type="text" name="repo" placeholder="owner/repo (optional)" aria-label="Repository to clone (optional)" autocomplete="off">` +
  `<input type="text" name="directory" placeholder="/path (optional)" aria-label="Target directory (optional)" autocomplete="off">` +
  `<button type="submit" class="btn sm primary">Propose burst devbox</button>` +
  `<span class="dbx-propose-msg meta" role="status"></span>`;

function monthHTML(p: DevboxesPayload): string {
  if (p.month_budget_usd <= 0) return p.month_spent_usd > 0 ? `This month: ${usd(p.month_spent_usd)}` : "";
  return `This month: ${usd(p.month_spent_usd)} of ${usd(p.month_budget_usd)} budget`;
}

export function mountDevboxes(section: HTMLElement, opts: DevboxesOptions = {}): DevboxesController {
  const now = opts.now ?? (() => Date.now());
  const list = section.querySelector<HTMLElement>("[data-dbx-list]") ?? section;
  const month = section.querySelector<HTMLElement>("[data-dbx-month]");

  let form = section.querySelector<HTMLFormElement>("form.dbx-propose");
  if (!form) {
    form = document.createElement("form");
    form.className = "dbx-propose";
    form.setAttribute("aria-label", "Propose a burst devbox");
    form.innerHTML = PROPOSE_FORM;
    form.hidden = true;
    if (list !== section && list.parentNode) list.parentNode.insertBefore(form, list);
    else section.prepend(form);
  }
  const proposeForm = form;
  let proposing = false;
  // the last payload the stream sent, to re-render with a new proposal before its next event
  let last: DevboxesPayload | null = null;

  const repoDrafts = new Map<string, { repo: string; directory: string; msg?: string; err?: boolean }>();
  // what Approve or Deny last said for each proposal, kept across the stream's re-renders
  const decisionMsgs = new Map<string, string>();

  const captureDrafts = (): void => {
    for (const form of list.querySelectorAll<HTMLFormElement>("form.dbx-add-repo")) {
      const id = form.dataset.devboxId;
      if (!id) continue;
      const repo = form.querySelector<HTMLInputElement>('input[name="repo"]')?.value ?? "";
      const directory = form.querySelector<HTMLInputElement>('input[name="directory"]')?.value ?? "";
      const prev = repoDrafts.get(id);
      if (repo || directory || prev?.msg) {
        repoDrafts.set(id, { repo, directory, msg: prev?.msg, err: prev?.err });
      }
    }
  };

  const restoreDrafts = (): void => {
    for (const form of list.querySelectorAll<HTMLFormElement>("form.dbx-add-repo")) {
      const id = form.dataset.devboxId;
      if (!id) continue;
      const d = repoDrafts.get(id);
      if (!d) continue;
      const repoIn = form.querySelector<HTMLInputElement>('input[name="repo"]');
      const dirIn = form.querySelector<HTMLInputElement>('input[name="directory"]');
      const msgEl = form.querySelector<HTMLElement>(".dbx-repo-msg");
      if (repoIn) repoIn.value = d.repo;
      if (dirIn) dirIn.value = d.directory;
      if (msgEl && d.msg) {
        msgEl.textContent = d.msg;
        msgEl.classList.toggle("is-err", Boolean(d.err));
      }
    }
  };

  const onSubmit = async (ev: Event): Promise<void> => {
    const form = (ev.target as HTMLElement | null)?.closest<HTMLFormElement>("form.dbx-add-repo");
    if (!form) return;
    ev.preventDefault();
    const id = form.dataset.devboxId ?? "";
    const repoIn = form.querySelector<HTMLInputElement>('input[name="repo"]');
    const dirIn = form.querySelector<HTMLInputElement>('input[name="directory"]');
    const btn = form.querySelector<HTMLButtonElement>('button[type="submit"]');
    const msgEl = form.querySelector<HTMLElement>(".dbx-repo-msg");
    const repo = (repoIn?.value ?? "").trim();
    const directory = (dirIn?.value ?? "").trim();
    if (!id || !repo) return;
    if (btn) btn.disabled = true;
    if (msgEl) {
      msgEl.textContent = "Adding…";
      msgEl.classList.remove("is-err");
    }
    try {
      const resp = await addDevboxRepo(id, directory ? { repo, directory } : { repo });
      const msg = resp.commandId ? `Queued clone for ${resp.repo}` : `Added ${resp.repo}`;
      repoDrafts.set(id, { repo: "", directory: "", msg, err: false });
      if (repoIn) repoIn.value = "";
      if (dirIn) dirIn.value = "";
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
      if (btn) btn.disabled = false;
    }
  };

  const decide = async (btn: HTMLButtonElement, approve: boolean): Promise<void> => {
    const id = btn.dataset.proposalId ?? "";
    if (!id) return;
    const card = btn.closest<HTMLElement>(".dbx-proposal");
    const buttons = card ? [...card.querySelectorAll<HTMLButtonElement>("button.dbx-approve, button.dbx-deny")] : [btn];
    const say = (msg: string): void => {
      decisionMsgs.set(id, msg);
      const out = card?.querySelector<HTMLElement>(".dbx-proposal-msg");
      if (out) out.textContent = msg;
    };
    for (const b of buttons) b.disabled = true;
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
      for (const b of buttons) b.disabled = false;
    }
  };

  const onClick = async (ev: Event): Promise<void> => {
    const decision = (ev.target as HTMLElement | null)?.closest<HTMLButtonElement>("button.dbx-approve, button.dbx-deny");
    if (decision) {
      await decide(decision, decision.classList.contains("dbx-approve"));
      return;
    }
    const btn = (ev.target as HTMLElement | null)?.closest<HTMLButtonElement>("button.dbx-verify-btn");
    if (!btn) return;
    const id = btn.dataset.devboxId ?? "";
    if (!id) return;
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

  const onPropose = async (ev: Event): Promise<void> => {
    ev.preventDefault();
    if (proposing) return;
    const repoIn = proposeForm.querySelector<HTMLInputElement>('input[name="repo"]');
    const dirIn = proposeForm.querySelector<HTMLInputElement>('input[name="directory"]');
    const btn = proposeForm.querySelector<HTMLButtonElement>('button[type="submit"]');
    const msgEl = proposeForm.querySelector<HTMLElement>(".dbx-propose-msg");
    const say = (msg: string, err: boolean): void => {
      if (!msgEl) return;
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
    if (btn) btn.disabled = true;
    proposeForm.setAttribute("aria-busy", "true");
    say("Quoting a server… this can take a few seconds.", false);
    try {
      const r = await proposeDevbox(repo ? { repos: [directory ? { repo, directory } : { repo }] } : {});
      if (repoIn) repoIn.value = "";
      if (dirIn) dirIn.value = "";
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
      if (btn) btn.disabled = false;
      proposeForm.removeAttribute("aria-busy");
    }
  };

  list.addEventListener("submit", onSubmit);
  list.addEventListener("click", onClick);
  proposeForm.addEventListener("submit", onPropose);

  const render = (p: DevboxesPayload): void => {
    captureDrafts();
    const boxes = Array.isArray(p.boxes) ? p.boxes : [];
    const proposals = Array.isArray(p.proposals) ? p.proposals : [];
    section.hidden = !p.configured && boxes.length === 0 && proposals.length === 0;
    proposeForm.hidden = !p.configured;
    if (month) {
      const frac = p.month_budget_usd > 0 ? p.month_spent_usd / p.month_budget_usd : 0;
      month.innerHTML = esc(monthHTML(p)) + (p.month_budget_usd > 0 ? bar(frac, frac >= 0.8 ? "full" : frac >= 0.5 ? "near" : "ok") : "");
    }
    const open = new Set([...list.querySelectorAll<HTMLDetailsElement>("details[data-history]")].filter((d) => d.open).map((d) => d.dataset.history));
    const n = now();
    list.innerHTML = proposals.map((pr) => proposalHTML(pr)).join("") + (boxes.length
      ? boxes.map((b) => boxHTML(b)).join("")
      : `<p class="dbx-empty">No devboxes in the last 24 hours.</p>`);
    for (const pr of proposals) {
      const msg = decisionMsgs.get(pr.id);
      const out = list.querySelector<HTMLElement>(`.dbx-proposal[data-proposal="${CSS.escape(pr.id)}"] .dbx-proposal-msg`);
      if (msg && out) out.textContent = msg;
    }
    for (const d of list.querySelectorAll<HTMLDetailsElement>("details[data-history]")) {
      if (open.has(d.dataset.history)) d.open = true;
    }
    restoreDrafts();
    fillLive(list, n);
  };
  const update = (p: DevboxesPayload): void => {
    last = p;
    render(p);
  };
  const tick = (): void => fillLive(list, now());

  let stream: SSEStream<DevboxesSSEEventMap> | null = openSSEStream<DevboxesSSEEventMap>(opts.url ?? "/api/devboxes/stream", {
    events: ["devboxes"],
    on: { devboxes: update },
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
    },
  };
}

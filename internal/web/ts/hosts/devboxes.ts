// The Devboxes section of /hosts (#devboxes): each active burst devbox and each one from the last
// 24 hours, live. GET /api/devboxes/stream sends the whole picture (`event: devboxes`, the same
// payload as GET /api/devboxes) at once and again whenever it changes: a state change, a
// provisioning step, an hourly accrual, a resource report from a box, or a run starting or ending.
// Between events a one-second timer only moves the countdowns; nothing here polls.

import { openSSEStream, type SSEStream } from "../api/sse";
import type { DevboxesPayload, DevboxesSSEEventMap, DevboxEventView, DevboxView } from "../api/types.gen";
import { esc } from "../grimm/dom";
import { gb } from "../grimm/hosts";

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
];
const TEARDOWN: readonly [string, string][] = [
  ["draining", "Draining"],
  ["wiping", "Wiping"],
  ["deleting", "Deleting"],
  ["deleted", "Deleted"],
];
const PROVISIONING = new Set(["provisioning", "bootstrapping"]);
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
    metricsHTML(b) + workHTML(b) + timersHTML(b) + costHTML(b) + historyHTML(b) +
    `</article>`;
}

function monthHTML(p: DevboxesPayload): string {
  if (p.month_budget_usd <= 0) return p.month_spent_usd > 0 ? `This month: ${usd(p.month_spent_usd)}` : "";
  return `This month: ${usd(p.month_spent_usd)} of ${usd(p.month_budget_usd)} budget`;
}

export function mountDevboxes(section: HTMLElement, opts: DevboxesOptions = {}): DevboxesController {
  const now = opts.now ?? (() => Date.now());
  const list = section.querySelector<HTMLElement>("[data-dbx-list]") ?? section;
  const month = section.querySelector<HTMLElement>("[data-dbx-month]");

  const update = (p: DevboxesPayload): void => {
    const boxes = Array.isArray(p.boxes) ? p.boxes : [];
    section.hidden = !p.configured && boxes.length === 0;
    if (month) {
      const frac = p.month_budget_usd > 0 ? p.month_spent_usd / p.month_budget_usd : 0;
      month.innerHTML = esc(monthHTML(p)) + (p.month_budget_usd > 0 ? bar(frac, frac >= 0.8 ? "full" : frac >= 0.5 ? "near" : "ok") : "");
    }
    const open = new Set([...list.querySelectorAll<HTMLDetailsElement>("details[data-history]")].filter((d) => d.open).map((d) => d.dataset.history));
    const n = now();
    list.innerHTML = boxes.length
      ? boxes.map((b) => boxHTML(b)).join("")
      : `<p class="dbx-empty">No devboxes in the last 24 hours.</p>`;
    for (const d of list.querySelectorAll<HTMLDetailsElement>("details[data-history]")) {
      if (open.has(d.dataset.history)) d.open = true;
    }
    fillLive(list, n);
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
      stream?.close();
      stream = null;
    },
  };
}

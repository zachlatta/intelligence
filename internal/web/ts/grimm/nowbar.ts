// The chat header's Now running bar and reconnect banner, so the human never has to ask Grimm
// "status?", "eta?" or "ping": the stream's `now` event (grimm_now_running and
// grimm_session_connection, the same views /api/sql reads) carries what is working, each run's
// step, elapsed time, display-safe ETA and what it waits on, and whether a message would reach
// Grimm now. It costs no manager turn. The Needs you count comes from the tray (grimm_runs.ts).
//
// On a phone the bar folds to one line (tap to open the list); it hides when nothing runs and
// nothing needs the human. The banner shows only while a message cannot reach Grimm.

import type { GrimmNowRunningItem, GrimmSessionConnection, GrimmStreamNowEvent } from "../api/types.gen";

const COLLAPSE_KEY = "grimm-now-collapsed";

interface NowState {
  items: GrimmNowRunningItem[];
  connection: GrimmSessionConnection | null;
  needs: number;
  streamDown: boolean;
  bound: boolean;
}

const N: NowState = { items: [], connection: null, needs: 0, streamDown: false, bound: false };

const escMap: Record<string, string> = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
function esc(s: unknown): string {
  return String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] || c);
}

/** Short elapsed time: 45s, 12m, 1h 5m. */
export function shortElapsed(fromIso: string | null | undefined, nowMs: number): string {
  if (!fromIso) return "";
  const s = Math.max(0, Math.floor((nowMs - new Date(fromIso).getTime()) / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
}

/** "~20m" until an ETA, or "" when it is unknown or past. */
export function etaIn(etaIso: string | null | undefined, nowMs: number): string {
  if (!etaIso) return "";
  const ms = new Date(etaIso).getTime() - nowMs;
  if (!(ms > 0)) return "";
  const m = Math.max(1, Math.round(ms / 60000));
  if (m < 60) return `~${m}m`;
  const h = Math.floor(m / 60);
  return m % 60 ? `~${h}h ${m % 60}m` : `~${h}h`;
}

const WAIT_LABEL: Record<string, string> = {
  queued: "queued",
  waiting_dependency: "waiting on a dependency",
  dependency_blocked: "dependency blocked",
  waiting: "waiting on you",
  stalled: "stalled",
  finding_project: "finding its project",
};

/** One line for an item: what it is, where it is, how long, and when it should be done. */
export function itemParts(it: GrimmNowRunningItem, nowMs: number): { title: string; meta: string[]; wait: string } {
  const meta: string[] = [];
  if (it.kind === "worker") {
    if (it.role && it.role !== "worker") meta.push(it.role);
    meta.push(it.status === "starting" ? "starting" : shortElapsed(it.since, nowMs));
    return { title: it.title, meta: meta.filter(Boolean), wait: "" };
  }
  // A run waiting to start has no step yet; one that went back to waiting keeps the step it is on.
  if (it.step && it.step_count && (it.step_since || !it.wait_kind)) meta.push(`${it.step}/${it.step_count}` + (it.step_title ? ` ${it.step_title}` : ""));
  const elapsed = shortElapsed(it.since, nowMs);
  if (elapsed) meta.push(elapsed);
  const eta = etaIn(it.eta, nowMs);
  if (eta) meta.push(`ETA ${eta}${it.eta_estimated ? " (est.)" : ""}`);
  let wait = "";
  if (it.wait_kind) {
    wait = WAIT_LABEL[it.wait_kind] || it.wait_kind.replace(/_/g, " ");
    if (it.wait_reason && it.wait_kind !== "waiting") {
      // "waiting on Build (running)" already says it waits; do not say it twice.
      wait = /^waiting on /i.test(it.wait_reason) ? it.wait_reason : wait + ": " + it.wait_reason;
    }
  } else if (it.wait_reason) {
    wait = "waiting on " + it.wait_reason;
  }
  return { title: it.title, meta, wait };
}

/** The bar's one-line summary: "2 workers · 3 runs (1 queued) · next ETA ~20m". */
export function nowSummary(items: GrimmNowRunningItem[], nowMs: number): string {
  const workers = items.filter((i) => i.kind === "worker").length;
  const runs = items.filter((i) => i.kind === "run");
  const parts: string[] = [];
  if (workers) parts.push(`${workers} worker${workers === 1 ? "" : "s"}`);
  if (runs.length) {
    const waiting = runs.filter((r) => ["queued", "waiting_dependency", "dependency_blocked"].includes(r.wait_kind)).length;
    parts.push(`${runs.length} run${runs.length === 1 ? "" : "s"}` + (waiting ? ` (${waiting} waiting)` : ""));
    let soonest = "";
    let soonestMs = Infinity;
    for (const r of runs) {
      const ms = r.eta ? new Date(r.eta).getTime() : NaN;
      if (ms > nowMs && ms < soonestMs) { soonestMs = ms; soonest = r.eta || ""; }
    }
    const eta = etaIn(soonest, nowMs);
    if (eta) parts.push(`next ETA ${eta}`);
  }
  return parts.join(" · ");
}

/** The banner's text, or "" while messages reach Grimm. */
export function connectionText(c: GrimmSessionConnection | null, streamDown: boolean): string {
  if (streamDown) return "Reconnecting to Intelligence… what you send now is kept and sent when it is back.";
  if (!c || !c.state || c.state === "ok") return "";
  const queued = c.queued_messages > 0;
  const tail = queued
    ? ` — your message${c.queued_messages > 1 ? "s are" : " is"} queued, no need to send again.`
    : " — anything you send now is queued until it is back.";
  const host = c.host || "the host";
  switch (c.state) {
    case "host_offline":
      return `Reconnecting to ${host}` + tail;
    case "paseo_down":
      return `Reconnecting to Paseo on ${host}` + tail;
    case "reconnecting":
      return "Reconnecting to Grimm" + tail;
    case "restarting":
      return "Grimm failed to start and is starting again" + tail;
    case "retrying":
      return "A message did not reach Grimm, resending it" + tail;
    default:
      return "";
  }
}

function phone(): boolean {
  return typeof matchMedia === "function" && matchMedia("(max-width: 780px)").matches;
}

function collapsed(): boolean {
  try {
    const v = localStorage.getItem(COLLAPSE_KEY);
    if (v === "1") return true;
    if (v === "0") return false;
  } catch { /* storage off */ }
  return phone();
}

function setCollapsed(on: boolean): void {
  try { localStorage.setItem(COLLAPSE_KEY, on ? "1" : "0"); } catch { /* storage off */ }
  render();
}

function itemHTML(it: GrimmNowRunningItem, nowMs: number): string {
  const p = itemParts(it, nowMs);
  const attr = it.kind === "worker"
    ? `data-worker="${esc(it.title)}"`
    : `data-run="${esc(it.run_id)}"`;
  const cls = "g-now-item g-now-" + esc(it.kind) + (it.wait_kind ? " is-" + esc(it.wait_kind) : "");
  const label = it.kind === "worker" ? `Open ${it.title}` : `Open run ${it.title}`;
  return `<li class="${cls}"><button type="button" ${attr} title="${esc(label)}"><span class="g-now-dot" aria-hidden="true"></span>`
    + `<span class="g-now-title">${esc(p.title)}</span>`
    + (p.meta.length ? `<span class="g-now-meta" data-since="${esc(it.since || "")}">${esc(p.meta.join(" · "))}</span>` : "")
    + (p.wait ? `<span class="g-now-wait">${esc(p.wait)}</span>` : "")
    + `</button></li>`;
}

/** Draws the banner and the bar from the last `now` event and Needs you count. */
export function render(nowMs: number = Date.now()): void {
  const conn = document.getElementById("g-reconnect");
  if (conn) {
    const text = connectionText(N.connection, N.streamDown);
    if (conn.textContent !== text) conn.textContent = text;
    conn.hidden = !text;
    conn.dataset.state = N.streamDown ? "stream" : (N.connection?.state || "ok");
  }
  const bar = document.getElementById("g-now");
  if (!bar) return;
  const empty = N.items.length === 0 && N.needs === 0;
  bar.hidden = empty;
  if (empty) return;
  const fold = collapsed();
  bar.classList.toggle("is-collapsed", fold);
  const toggle = document.getElementById("g-now-toggle");
  if (toggle) toggle.setAttribute("aria-expanded", fold ? "false" : "true");
  const summary = document.getElementById("g-now-summary");
  if (summary) {
    const s = nowSummary(N.items, nowMs) || "Nothing running";
    if (summary.textContent !== s) summary.textContent = s;
  }
  const needs = document.getElementById("g-now-needs");
  if (needs) {
    needs.hidden = N.needs === 0;
    const n = document.getElementById("g-now-needs-n");
    if (n && n.textContent !== String(N.needs)) n.textContent = String(N.needs);
    needs.setAttribute("aria-label", `Needs you: ${N.needs}`);
  }
  const list = document.getElementById("g-now-list");
  if (list) {
    list.hidden = fold || N.items.length === 0;
    const html = N.items.map((it) => itemHTML(it, nowMs)).join("");
    if (list.dataset.html !== html) {
      list.innerHTML = html;
      list.dataset.html = html;
    }
  }
}

/** The stream's `now` event. */
export function nowUpdate(d: GrimmStreamNowEvent): void {
  N.items = d.items || [];
  N.connection = d.connection || null;
  render();
}

/** The tray's Needs you count changed. */
export function nowSetNeeds(n: number): void {
  if (N.needs === n) return;
  N.needs = n;
  render();
}

/** The page's own stream to the server dropped (true) or came back (false). */
export function nowSetStreamDown(down: boolean): void {
  if (N.streamDown === down) return;
  N.streamDown = down;
  render();
}

/** Keeps elapsed times and ETAs current (every second, with the page's other clocks). */
export function nowTick(): void {
  if (N.items.length) render();
}

/** Wires the toggle, the Needs you button and the items. */
export function bindNow(handlers: { openWorker: (name: string) => void; openNeeds: () => void }): void {
  if (N.bound) return;
  N.bound = true;
  document.getElementById("g-now-toggle")?.addEventListener("click", () => setCollapsed(!collapsed()));
  document.getElementById("g-now-needs")?.addEventListener("click", () => handlers.openNeeds());
  document.getElementById("g-now-list")?.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    const btn = target && typeof target.closest === "function" ? target.closest("button") as HTMLElement | null : null;
    if (!btn) return;
    if (btn.dataset.worker) handlers.openWorker(btn.dataset.worker);
    else if (btn.dataset.run) window.location.assign("/workflow-runs/" + encodeURIComponent(btn.dataset.run));
  });
  document.addEventListener("grimm-needs", (e) => {
    const n = (e as CustomEvent<number>).detail;
    nowSetNeeds(typeof n === "number" ? n : 0);
  });
}

/** For tests: forget everything. */
export function resetNow(): void {
  N.items = []; N.connection = null; N.needs = 0; N.streamDown = false; N.bound = false;
}

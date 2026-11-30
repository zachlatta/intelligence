// The Fleet tab's DOM: a host strip and a quota strip on top, then one section per state group with
// a row per run or worker. Rendering is keyed (KeyedPool): an event that changes one row touches
// only that row's node; the others keep their nodes, open timelines and listeners.

import { esc, since } from "./dom";
import { KeyedPool } from "./keyed";
import { buildFleet, fleetHosts, fleetQuota, fleetRowSig, type FleetGroupId, type FleetHost, type FleetQuota, type FleetRow } from "./fleet";
import type { GrimmHostRow, GrimmQuotaCandidate, GrimmSession, GrimmWorker, GrimmWorkflowItem } from "./types";
import type { FleetTimeline } from "./fleet";

export interface FleetViewEls {
  list: HTMLElement;
  hosts?: HTMLElement | null;
  quota?: HTMLElement | null;
  count?: HTMLElement | null;
  empty?: HTMLElement | null;
}

export interface FleetRenderInput {
  session: GrimmSession;
  workers: readonly GrimmWorker[];
  runs: readonly GrimmWorkflowItem[];
  quota: readonly GrimmQuotaCandidate[];
  hostReading: GrimmHostRow | null;
  events: FleetTimeline;
  now?: Date;
}

interface FleetGroupView {
  id: FleetGroupId;
  label: string;
  rows: FleetRow[];
}

function fleetRowHTML(row: FleetRow, open: boolean): string {
  const last = row.events[row.events.length - 1];
  const events = row.events.slice().reverse();
  const meta = [
    `<span class="g-fl-sub">${esc(row.sub)}</span>`,
    row.stage ? `<span class="g-fl-stage" title="Stage ${esc(row.stage)}">${row.kind === "run" ? "Stage " : ""}${esc(row.stage)}</span>` : "",
    row.host ? `<code class="g-fl-host">${esc(row.host)}</code>` : "",
    row.since ? `<span class="g-fl-elapsed">${row.sinceLabel ? esc(row.sinceLabel) + " " : ""}<span class="g-since" data-since="${esc(row.since)}">${esc(since(row.since))}</span>${row.sinceLabel ? " ago" : ""}</span>` : "",
  ].join("");
  return `<div class="g-fl-top"><span class="g-fl-title">${esc(row.title)}</span><span class="g-fl-badge g-fl-b-${esc(row.statusCls || "muted")}"><i></i>${esc(row.status)}</span></div>` +
    `<div class="g-fl-meta">${meta}</div>` +
    (row.waitsOn ? `<div class="g-fl-wait"><span class="g-fl-wait-k">Waits on</span> ${esc(row.waitsOn)}</div>` : "") +
    (events.length
      ? `<details class="g-fl-tl"${open ? " open" : ""}><summary><span class="g-fl-tl-n">Updates (${events.length})</span><span class="g-fl-tl-last">${esc(last?.text || "")}</span></summary>` +
        `<ol class="g-fl-tl-list">${events.map((e) => `<li class="${e.level ? "is-" + esc(e.level) : ""}"><time>${esc(fleetClock(e.at))}</time> ${esc(e.text)}</li>`).join("")}</ol></details>`
      : "") +
    ((row.worker || row.href)
      ? `<div class="g-fl-acts">${row.worker ? `<button type="button" class="btn sm ghost g-fl-open" data-worker="${esc(row.worker)}">Updates &amp; log</button>` : ""}` +
        `${row.href ? `<a class="btn sm ghost g-fl-link" href="${esc(row.href)}">${row.href.startsWith("/workflow-proposals/") ? "Proposal" : "Run"} ↗</a>` : ""}</div>`
      : "");
}

function fleetClock(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? "" : d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
}

function fleetHostsHTML(hosts: readonly FleetHost[]): string {
  if (!hosts.length) return "";
  return hosts.map((h) => `<span class="g-fl-hostchip${h.level ? " is-" + esc(h.level) : ""}" title="${esc(h.host)}${h.detail ? " · " + esc(h.detail) : ""}">` +
    `<i></i><code>${esc(h.host)}</code>${h.detail ? `<span class="g-fl-hostd">${esc(h.detail)}</span>` : ""}` +
    `<span class="g-fl-hostn">${h.active} active</span></span>`).join("");
}

function fleetQuotaHTML(q: { top: FleetQuota[]; more: number }): string {
  if (!q.top.length) return `<span class="g-fl-q muted">No eligible plans</span>`;
  return q.top.map((p) => `<span class="g-fl-q p-${esc(p.provider)}${p.next ? " next" : ""}"><span class="g-fl-qn">${esc(p.label)}</span>` +
    `<span class="g-fl-qbar"><i style="width:${Math.max(0, Math.min(100, p.pct ?? 0))}%"></i></span><b>${p.pct == null ? "n/a" : p.pct.toFixed(0) + "%"}</b></span>`).join("") +
    (q.more ? `<button type="button" class="g-fl-qmore" id="g-fleet-quota-more">+${q.more}</button>` : "");
}

export class FleetView {
  readonly els: FleetViewEls;
  readonly open = new Set<string>();
  readonly rows: KeyedPool<FleetRow>;
  readonly groups: KeyedPool<FleetGroupView>;
  renders = 0;
  private hostsHTML = "";
  private quotaHTML = "";

  constructor(els: FleetViewEls) {
    this.els = els;
    this.rows = new KeyedPool<FleetRow>({
      key: (r) => r.key,
      sig: (r) => fleetRowSig(r) + (this.open.has(r.key) ? "|open" : ""),
      create: (r) => {
        const node = document.createElement("article");
        node.addEventListener("toggle", (e) => {
          const det = e.target as HTMLDetailsElement | null;
          if (!det || !det.classList || !det.classList.contains("g-fl-tl")) return;
          const key = node.dataset.key || r.key;
          if (det.open) this.open.add(key); else this.open.delete(key);
        }, true);
        return node;
      },
      update: (node, r) => {
        node.className = `g-fl-row g-fl-k-${r.kind} g-fl-st-${r.statusCls || "muted"}`;
        node.dataset.group = r.group;
        node.innerHTML = fleetRowHTML(r, this.open.has(r.key));
      },
    });
    this.groups = new KeyedPool<FleetGroupView>({
      key: (g) => "g:" + g.id,
      sig: (g) => `${g.label}|${g.rows.length}`,
      create: (g) => {
        const node = document.createElement("section");
        node.className = `g-fl-group g-fl-g-${g.id}`;
        node.innerHTML = `<h3 class="g-fl-ghead"><span class="g-fl-glabel"></span><span class="g-fl-gcount"></span></h3><div class="g-fl-rows"></div>`;
        return node;
      },
      update: (node, g) => {
        const label = node.querySelector(".g-fl-glabel");
        const count = node.querySelector(".g-fl-gcount");
        if (label) label.textContent = g.label;
        if (count) count.textContent = String(g.rows.length);
      },
    });
  }

  render(input: FleetRenderInput): FleetGroupView[] {
    this.renders++;
    const groups = buildFleet({ session: input.session, workers: input.workers, runs: input.runs, events: input.events, now: input.now });
    this.groups.begin();
    this.rows.begin();
    this.groups.place(this.els.list, groups);
    for (const g of groups) {
      const node = this.groups.node("g:" + g.id);
      const box = node ? node.querySelector(".g-fl-rows") : null;
      if (box) this.rows.place(box, g.rows);
    }
    this.rows.end();
    this.groups.end();
    for (const key of [...this.open]) if (!this.rows.node(key)) this.open.delete(key);

    if (this.els.empty) this.els.empty.hidden = groups.some((g) => g.rows.some((r) => r.kind !== "manager"));
    if (this.els.count) {
      const active = groups.filter((g) => g.id !== "done" && g.id !== "idle").reduce((n, g) => n + g.rows.filter((r) => r.kind !== "manager").length, 0);
      const needs = groups.find((g) => g.id === "needs")?.rows.length || 0;
      const failed = groups.find((g) => g.id === "failed")?.rows.length || 0;
      const text = active ? String(active) : "";
      if (this.els.count.textContent !== text) this.els.count.textContent = text;
      this.els.count.hidden = !active;
      this.els.count.classList.toggle("is-waiting", needs > 0 || failed > 0);
    }
    if (this.els.hosts) {
      const html = fleetHostsHTML(fleetHosts(groups, input.session.host || "", input.hostReading));
      if (html !== this.hostsHTML) { this.els.hosts.innerHTML = html; this.hostsHTML = html; }
      this.els.hosts.hidden = !html;
    }
    if (this.els.quota) {
      const html = fleetQuotaHTML(fleetQuota(input.quota));
      if (html !== this.quotaHTML) { this.els.quota.innerHTML = html; this.quotaHTML = html; }
    }
    return groups;
  }

  // tick refreshes elapsed times in place, without rendering any row.
  tick(): void {
    for (const span of this.els.list.querySelectorAll<HTMLElement>(".g-since[data-since]")) {
      const t = since(span.dataset.since);
      if (span.textContent !== t) span.textContent = t;
    }
  }
}

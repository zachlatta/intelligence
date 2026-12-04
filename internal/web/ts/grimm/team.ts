// The Team panel: the session's workers as a tree (each worker's sub-workers indented under it),
// then the archived ones. Rendering is keyed by worker name: a state event that changes one worker
// updates that worker's card in place, and every other card keeps its node.

import { $, PROVIDER, el, esc, provClass, since } from "./dom";
import { workerActivity } from "./fleet";
import { KeyedPool } from "./keyed";
import { S } from "./state";
import { renderFocusHead } from "./focus";
import { allDescendants, countTree, treeLine } from "./tree";
import type { GrimmWorker } from "./types";

export function activityLine(w: GrimmWorker): string {
  return workerActivity(w);
}

function workerCardHTML(w: GrimmWorker): string {
  const status = w.status;
  const running = status === "running";
  const act = running ? activityLine(w) : "";
  const tree = treeLine(w, S.workers);
  return `<div class="g-card-top"><span class="g-card-name">${esc(w.name)}</span><span class="g-card-role">${esc(w.role)}</span><span class="g-status ${esc(status)}">${esc(status)}</span></div>
    <div class="g-card-spec"><span class="g-dot ${provClass(w.provider)}"></span>${esc(PROVIDER[w.provider] || w.provider)} · ${esc(w.model)} · ${esc(String(w.login || "").split("@")[0])}${running && w.turn_at ? ` · <span class="g-since" data-since="${esc(w.turn_at)}">${since(w.turn_at)}</span>` : ""}</div>
    ${tree ? `<div class="g-card-tree">${esc(tree)}</div>` : ""}${act ? `<div class="g-card-act">${esc(act)}</div>` : ""}${w.task ? `<div class="g-card-task">${esc(w.task.replace(/\s+/g, " ").slice(0, 220))}</div>` : ""}`;
}

// workerCardSig changes whenever the card's rendering would (its elapsed time ticks in place), its
// tree line included: a sub-worker's change re-renders its parent's card.
function workerCardSig(w: GrimmWorker): string {
  return JSON.stringify([w.name, w.role, w.status, w.provider, w.model, w.login, w.turn_at, w.task, w.status === "running" ? activityLine(w) : "", treeLine(w, S.workers)]);
}

function fillWorkerCard(node: HTMLElement, w: GrimmWorker): void {
  node.className = `g-card ${provClass(w.provider)}`;
  node.innerHTML = workerCardHTML(w);
  node.dataset.worker = w.name;
  node.tabIndex = 0;
  node.setAttribute("role", "button");
  node.setAttribute("aria-label", `${w.name}, ${w.role}, ${w.status}`);
}

export function workerCard(w: GrimmWorker): HTMLDivElement {
  const node = el("div");
  fillWorkerCard(node, w);
  return node;
}

// Worker trees: a worker with a hire budget can hire sub-workers (parent names who hired it; null
// is the manager). The live team renders as a tree, each worker's sub-workers indented under it in
// a collapsible .g-subtree.
const collapsedTrees = new Set<string>();
export function liveChildrenOf(live: GrimmWorker[]): Map<string, GrimmWorker[]> {
  const names = new Set(live.map((w) => w.name));
  const kids = new Map<string, GrimmWorker[]>();
  for (const w of live) {
    const p = w.parent && names.has(w.parent) ? w.parent : "";
    let arr = kids.get(p);
    if (!arr) { arr = []; kids.set(p, arr); }
    arr.push(w);
  }
  return kids;
}
export function subtreeOf(kids: Map<string, GrimmWorker[]>, name: string): GrimmWorker[] {
  const out: GrimmWorker[] = [];
  const walk = (n: string): void => {
    for (const c of kids.get(n) || []) { out.push(c); walk(c.name); }
  };
  walk(name);
  return out;
}
export function liveDescendants(name: string): GrimmWorker[] {
  return subtreeOf(liveChildrenOf(S.workers.filter((w) => w.status !== "archived")), name);
}

// subtreeToggleText is the toggle's live rollup of a subtree: how many live sub-workers, how many
// working, idle and failed, how many archived and how many need the human, so a collapsed tree
// still says how it is doing.
function subtreeToggleText(kids: Map<string, GrimmWorker[]>, name: string, open: boolean): string {
  const live = subtreeOf(kids, name);
  const c = countTree(live);
  const archived = allDescendants(name, S.workers).filter((w) => w.status === "archived").length;
  const parts = [`${open ? "▾" : "▸"} ${live.length} sub-worker${live.length === 1 ? "" : "s"}`, `${c.working} working`];
  if (c.idle) parts.push(`${c.idle} idle`);
  if (c.failed) parts.push(`${c.failed} failed`);
  if (archived) parts.push(`${archived} archived`);
  if (c.attention) parts.push(`${c.attention} needs you`);
  return parts.join(" · ");
}

function toggleTree(name: string): void {
  if (collapsedTrees.has(name)) collapsedTrees.delete(name); else collapsedTrees.add(name);
  renderTeam();
}

// workerNode builds one worker's tree node afresh: its card, and when it has live sub-workers a
// toggle and the .g-subtree under it.
export function workerNode(w: GrimmWorker, kids: Map<string, GrimmWorker[]>): HTMLDivElement {
  const node = el("div", "g-node");
  node.append(workerCard(w));
  const children = kids.get(w.name) || [];
  if (!children.length) return node;
  const open = !collapsedTrees.has(w.name);
  const btn = el("button", "g-subtree-toggle", subtreeToggleText(kids, w.name, open));
  btn.type = "button";
  btn.setAttribute("aria-expanded", String(open));
  btn.addEventListener("click", (e) => {
    e.stopPropagation();
    toggleTree(w.name);
  });
  node.append(btn);
  const sub = el("div", "g-subtree");
  sub.dataset.parent = w.name;
  sub.hidden = !open;
  for (const c of children) sub.append(workerNode(c, kids));
  node.append(sub);
  return node;
}

// ---------- keyed roster ----------
// The live tree: one .g-node per worker, holding its card, then its toggle and .g-subtree while it
// has live sub-workers. The archived list: one card per worker.
interface TeamNodeParts {
  card: HTMLElement;
  toggle: HTMLButtonElement | null;
  sub: HTMLElement | null;
}
const teamParts = new WeakMap<HTMLElement, TeamNodeParts>();

export const livePool = new KeyedPool<GrimmWorker>({
  key: (w) => w.name,
  sig: workerCardSig,
  create: () => {
    const node = el("div", "g-node");
    const card = el("div");
    node.append(card);
    teamParts.set(node, { card, toggle: null, sub: null });
    return node;
  },
  update: (node, w) => {
    const parts = teamParts.get(node);
    if (parts) fillWorkerCard(parts.card, w);
  },
});

export const archivedPool = new KeyedPool<GrimmWorker>({
  key: (w) => w.name,
  sig: workerCardSig,
  create: (w) => workerCard(w),
  update: (node, w) => fillWorkerCard(node, w),
});

function placeTree(container: Element, list: GrimmWorker[], kids: Map<string, GrimmWorker[]>): void {
  livePool.place(container, list);
  for (const w of list) {
    const node = livePool.node(w.name);
    const parts = node ? teamParts.get(node) : undefined;
    if (!node || !parts) continue;
    const children = kids.get(w.name) || [];
    if (!children.length) {
      if (parts.toggle) { parts.toggle.remove(); parts.toggle = null; }
      if (parts.sub) {
        // its sub-workers moved elsewhere already; drop the empty container
        parts.sub.remove(); parts.sub = null;
      }
      continue;
    }
    const open = !collapsedTrees.has(w.name);
    if (!parts.toggle) {
      const btn = el("button", "g-subtree-toggle");
      btn.type = "button";
      const name = w.name;
      btn.addEventListener("click", (e) => {
        e.stopPropagation();
        toggleTree(name);
      });
      parts.toggle = btn;
      node.append(btn);
    }
    const text = subtreeToggleText(kids, w.name, open);
    if (parts.toggle.textContent !== text) parts.toggle.textContent = text;
    if (parts.toggle.getAttribute("aria-expanded") !== String(open)) parts.toggle.setAttribute("aria-expanded", String(open));
    if (!parts.sub) {
      const sub = el("div", "g-subtree");
      sub.dataset.parent = w.name;
      parts.sub = sub;
      node.append(sub);
    }
    if (parts.sub.hidden !== !open) parts.sub.hidden = !open;
    placeTree(parts.sub, children, kids);
  }
}

export function renderTeam(): void {
  const live = S.workers.filter((w) => w.status !== "archived");
  const arch = S.workers.filter((w) => w.status === "archived");
  const r = $("#g-roster");
  if (r) {
    const kids = liveChildrenOf(live);
    livePool.begin();
    placeTree(r, kids.get("") || [], kids);
    livePool.end();
    if (!live.length) r.append(el("p", "muted small", arch.length ? "No active workers. Archived ones are below." : "No workers yet. Grimm hires them when it needs them."));
  }
  const archWrap = $("#g-archived"); if (archWrap) archWrap.hidden = !arch.length;
  const archCount = $("#g-archived-count"); if (archCount) archCount.textContent = `(${arch.length})`;
  const ra = $("#g-roster-archived");
  if (ra) {
    archivedPool.begin();
    archivedPool.place(ra, arch);
    archivedPool.end();
  }
  const working = live.filter((w) => w.status === "running" || w.status === "starting").length;
  const nested = live.filter((w) => w.parent && live.some((p) => p.name === w.parent)).length;
  const teamSummary = $("#g-team-summary");
  if (teamSummary) teamSummary.textContent = live.length ? `${working} working · ${live.length - working} idle${nested ? ` · ${nested} sub-worker${nested === 1 ? "" : "s"}` : ""}` : "";
  if (S.focus) renderFocusHead();
}

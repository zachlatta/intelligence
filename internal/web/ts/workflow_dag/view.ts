// The interactive workflow graph: an SVG of the model's layout with pan, zoom, fit, hover and
// selection highlighting of upstream and downstream paths, a detail panel with jump actions, and
// live refresh through /api/sql. mountDag builds it into any element; /workflows and Grimm both
// use it (through window.workflowDag, set by workflow_dag.ts).

import { querySQL } from "../api/client";
import {
  EDGES_SQL,
  NODES_SQL,
  STATE_META,
  buildGraph,
  edgePath,
  filterToSession,
  layout,
  nodeSummary,
  pathOf,
  rowsOf,
  stateLabel,
  stepText,
  truncate,
  urgency,
  wrapLines,
  type DagGraph,
  type DagNode,
  type Layout,
  type SQLResult,
} from "./model";

export interface DagAction {
  label: string;
  href?: string;
  run?: () => void;
  primary?: boolean;
}

export interface DagUpdate {
  count: number; // unfinished nodes (not settled upstreams)
  needsYou: number;
  sessionCount: number; // unfinished nodes linked to the current session
  graph: DagGraph;
}

export interface DagOptions {
  fetchSQL?: (sql: string) => Promise<SQLResult>;
  /** Milliseconds between refreshes (0: never); a function is read before each wait. */
  pollMs?: number | (() => number);
  currentSession?: string;
  scope?: "all" | "session";
  /** Plain wheel and two-finger scroll pan (a full-screen map); otherwise they scroll the page. */
  wheelPan?: boolean;
  expandable?: boolean;
  actions?: (n: DagNode) => DagAction[];
  onUpdate?: (u: DagUpdate) => void;
  emptyText?: string;
  sessionEmptyText?: string;
}

export interface DagController {
  refresh(): Promise<void>;
  select(key: string | null): void;
  selected(): string | null;
  setScope(scope: "all" | "session"): void;
  scope(): "all" | "session";
  fit(animate?: boolean): void;
  zoomBy(f: number): void;
  transform(): { k: number; x: number; y: number };
  graph(): DagGraph;
  destroy(): void;
}

const SVGNS = "http://www.w3.org/2000/svg";
const escMap: Record<string, string> = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" };
export const esc = (s: unknown): string => String(s ?? "").replace(/[&<>"']/g, (c) => escMap[c] ?? c);

function svg(tag: string, attrs: Record<string, string | number>, text?: string): SVGElement {
  const el = document.createElementNS(SVGNS, tag) as SVGElement;
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, String(v));
  if (text !== undefined) el.textContent = text;
  return el;
}

async function defaultFetchSQL(sql: string): Promise<SQLResult> {
  return querySQL(sql, { limit: 2000, redirectOnUnauthorized: true });
}

export function nodeHref(n: DagNode): string {
  return n.kind === "proposal" ? `/workflow-proposals/${encodeURIComponent(n.id)}` : `/workflow-runs/${encodeURIComponent(n.id)}`;
}

/** primaryAction is what a node most needs: a reply, a review, or a look at the run. */
export function primaryAction(n: DagNode): DagAction {
  if (n.kind === "proposal") return { label: n.ghost ? "Open proposal" : "Review proposal", href: nodeHref(n), primary: true };
  if (n.state === "signoff") return { label: "Review & sign off", href: nodeHref(n) + "#reply", primary: true };
  if (n.state === "secret") return { label: "Provide the secret", href: nodeHref(n) + "#reply", primary: true };
  if (n.state === "ask") return { label: "Read & reply", href: nodeHref(n) + "#reply", primary: true };
  return { label: "Open run", href: nodeHref(n), primary: true };
}

const TONE_LEGEND_ORDER = ["Needs you", "Stalled", "Blocked", "Proposal", "Running", "Queued", "Waiting on dep"];

export function mountDag(container: HTMLElement, opts: DagOptions = {}): DagController {
  const fetchSQL = opts.fetchSQL || defaultFetchSQL;
  const uid = String(++mounts);
  let scope: "all" | "session" = opts.scope || "all";
  let full: DagGraph = buildGraph([], []);
  let g: DagGraph = full;
  let lay: Layout = layout(g);
  let selectedKey: string | null = null;
  let hoverKey: string | null = null;
  let legendFocus: string | null = null;
  let t = { k: 1, x: 24, y: 24 };
  let userMoved = false;
  let loaded = false;
  let destroyed = false;
  let timer: ReturnType<typeof setTimeout> | null = null;
  let inflight: Promise<void> | null = null;
  let lastBounds = "";

  container.classList.add("dag");
  container.innerHTML = `
    <div class="dag-toolbar">
      <div class="dag-legend" role="group" aria-label="Filter by state"></div>
      <span class="dag-grow"></span>
      <span class="dag-live" role="status" aria-live="polite"><i aria-hidden="true"></i><span class="dag-live-text">Loading…</span></span>
      <div class="dag-zoom" role="group" aria-label="Zoom">
        <button type="button" class="dag-btn" data-dag-zoom="out" aria-label="Zoom out" title="Zoom out (−)">−</button>
        <button type="button" class="dag-btn" data-dag-zoom="in" aria-label="Zoom in" title="Zoom in (+)">+</button>
        <button type="button" class="dag-btn dag-btn-text" data-dag-zoom="fit" aria-label="Fit to view" title="Fit to view (0)">Fit</button>
        ${opts.expandable ? `<button type="button" class="dag-btn" data-dag-expand aria-pressed="false" aria-label="Expand the map" title="Expand">⤢</button>` : ""}
      </div>
    </div>
    <div class="dag-stage${opts.wheelPan ? " dag-touch-all" : ""}" tabindex="0" aria-label="Workflow graph: drag to pan, ${opts.wheelPan ? "scroll to pan, ⌘/Ctrl + scroll" : "⌘/Ctrl + scroll"} or pinch to zoom, Tab through nodes">
      <svg class="dag-svg" xmlns="${SVGNS}" role="img" aria-label="Dependency graph of unfinished workflows">
        <defs>
          <marker id="dag-arrow-${uid}" class="dag-arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z"/></marker>
        </defs>
        <g class="dag-viewport"><g class="dag-groups"></g><g class="dag-edges"></g><g class="dag-nodes"></g></g>
      </svg>
      <div class="dag-empty" hidden></div>
      <aside class="dag-detail" hidden aria-label="Selected workflow"></aside>
      <p class="dag-hint">Click a node to see what it waits on</p>
    </div>`;
  const q = <T extends Element>(sel: string): T => container.querySelector(sel) as T;
  const stage = q<HTMLElement>(".dag-stage");
  const viewport = q<SVGGElement>(".dag-viewport");
  const groupsLayer = q<SVGGElement>(".dag-groups");
  const edgesLayer = q<SVGGElement>(".dag-edges");
  const nodesLayer = q<SVGGElement>(".dag-nodes");
  const detail = q<HTMLElement>(".dag-detail");
  const empty = q<HTMLElement>(".dag-empty");
  const legend = q<HTMLElement>(".dag-legend");
  const liveText = q<HTMLElement>(".dag-live-text");
  const live = q<HTMLElement>(".dag-live");
  const nodeEls = new Map<string, SVGGElement>();

  // ---------- transform ----------
  const applyTransform = (): void => {
    viewport.setAttribute("transform", `translate(${t.x.toFixed(1)},${t.y.toFixed(1)}) scale(${t.k.toFixed(4)})`);
    stage.dataset.zoom = String(Math.round(t.k * 100));
  };
  const size = (): { w: number; h: number } => ({ w: stage.clientWidth || 800, h: stage.clientHeight || 420 });
  const smooth = (): void => {
    viewport.classList.add("dag-anim");
    setTimeout(() => viewport.classList.remove("dag-anim"), 320);
  };
  const fit = (animate = true): void => {
    const { w, h } = size();
    const pad = 28;
    if (!lay.width || !lay.height) { t = { k: 1, x: pad, y: pad }; applyTransform(); return; }
    const k = Math.max(0.3, Math.min(1.1, (w - pad * 2) / lay.width, (h - pad * 2) / lay.height));
    t = { k, x: (w - lay.width * k) / 2, y: Math.max(pad, (h - lay.height * k) / 2) };
    if (animate) smooth();
    applyTransform();
  };
  const zoomAt = (f: number, cx: number, cy: number): void => {
    const k = Math.max(0.2, Math.min(2.5, t.k * f));
    const r = k / t.k;
    t = { k, x: cx - (cx - t.x) * r, y: cy - (cy - t.y) * r };
    userMoved = true;
    applyTransform();
  };
  const zoomBy = (f: number): void => {
    const { w, h } = size();
    smooth();
    zoomAt(f, w / 2, h / 2);
  };

  // ---------- highlight ----------
  const applyHighlight = (): void => {
    const focus = hoverKey || selectedKey;
    let on: Set<string> | null = null;
    if (focus && g.nodes.has(focus)) on = pathOf(g, focus);
    else if (legendFocus) on = new Set([...g.nodes.values()].filter((n) => !n.ghost && STATE_META[n.state].legend === legendFocus).map((n) => n.key));
    stage.classList.toggle("has-focus", !!on);
    for (const [k, el] of nodeEls) {
      el.classList.toggle("on-path", !!on && on.has(k));
      el.classList.toggle("is-focus", k === focus);
      el.classList.toggle("is-selected", k === selectedKey);
      el.setAttribute("aria-pressed", k === selectedKey ? "true" : "false");
    }
    for (const el of edgesLayer.querySelectorAll<SVGGElement>(".dag-edge")) {
      const a = el.dataset.from || "", b = el.dataset.to || "";
      el.classList.toggle("on-path", !!on && on.has(a) && on.has(b));
    }
    for (const b of legend.querySelectorAll<HTMLButtonElement>("[data-dag-legend]")) {
      b.setAttribute("aria-pressed", b.dataset.dagLegend === legendFocus ? "true" : "false");
    }
  };

  // ---------- render ----------
  const renderNode = (el: SVGGElement, n: DagNode): void => {
    const p = lay.pos.get(n.key);
    if (!p) return;
    el.replaceChildren();
    const meta = STATE_META[n.state];
    const isSession = !!opts.currentSession && n.sessions.some((s) => s.session_id === opts.currentSession);
    el.setAttribute("class", `dag-node tone-${meta.tone} st-${n.state}${n.ghost ? " is-ghost" : ""}${isSession ? " is-session" : ""}${n.kind === "proposal" ? " is-proposal" : ""}`);
    el.dataset.key = n.key;
    el.dataset.state = n.state;
    el.setAttribute("tabindex", "0");
    el.setAttribute("role", "button");
    const st = stepText(n);
    const labelText = nodeSummary(n);
    el.setAttribute("aria-label", `${stateLabel(n)}: ${labelText}${n.workflowName ? ", " + n.workflowName : ""}${n.host ? ", on " + n.host : ""}${st ? ", " + st : ""}`);
    el.setAttribute("style", `transform: translate(${p.x}px, ${p.y}px)`);
    const w = p.w, h = p.h;
    el.append(svg("rect", { class: "dag-card", x: 0, y: 0, width: w, height: h, rx: 10 }));
    el.append(svg("rect", { class: "dag-bar", x: 0, y: 10, width: 3.5, height: h - 20, rx: 1.75 }));
    el.append(svg("title", {}, `${stateLabel(n)} · ${labelText}`));
    const appendWrappedText = (cls: string, x: number, y: number, lineHeight: number, lines: string[]): void => {
      const txt = svg("text", { class: cls, x, y });
      lines.forEach((line, idx) => {
        const attrs: Record<string, string | number> = { x };
        if (idx > 0) attrs.dy = lineHeight;
        txt.append(svg("tspan", attrs, line));
      });
      el.append(txt);
    };
    if (n.ghost) {
      el.append(svg("circle", { class: "dag-dot", cx: 16, cy: 19, r: 3.5 }));
      el.append(svg("text", { class: "dag-state", x: 26, y: 23 }, `${n.kind === "proposal" ? "Proposal" : "Upstream"} · ${stateLabel(n)}`));
      appendWrappedText("dag-title dag-title-sm", 14, 40, 15, wrapLines(labelText, 36, 2));
      return;
    }
    el.append(svg("circle", { class: "dag-dot", cx: 16, cy: 19, r: 4 }));
    el.append(svg("text", { class: "dag-state", x: 26, y: 23 }, stateLabel(n)));
    if (n.host) {
      const label = truncate(n.host, 16);
      const bw = Math.round(label.length * 6.3 + 14);
      const hb = svg("g", { class: "dag-host" });
      hb.append(svg("rect", { x: w - bw - 10, y: 10, width: bw, height: 18, rx: 9 }));
      hb.append(svg("text", { x: w - 10 - bw / 2, y: 23, "text-anchor": "middle" }, label));
      el.append(hb);
    }
    appendWrappedText("dag-title", 14, 44, 16, wrapLines(labelText, 34, 3));
    const sub = [n.workflowName, st].filter(Boolean).join(" · ");
    el.append(svg("text", { class: "dag-sub", x: 14, y: 94 }, truncate(sub, 42)));
    const segs = n.stepCount;
    if (segs > 0) {
      const bar = svg("g", { class: "dag-steps" });
      const bw = w - 28, gap = segs > 12 ? 1 : 3;
      const sw = (bw - gap * (segs - 1)) / segs;
      const at = n.kind === "run" && ["running", "ask", "signoff", "secret", "stalled"].includes(n.state) ? n.step : -1;
      for (let i = 0; i < segs; i++) {
        const cls = i < at ? "done" : i === at ? "now" : "todo";
        bar.append(svg("rect", { class: cls, x: 14 + i * (sw + gap), y: 102, width: Math.max(1, sw), height: 4, rx: 2 }));
      }
      el.append(bar);
    }
    if (isSession || n.sessions.length) {
      const tag = isSession ? "This session" : n.sessions.length === 1 ? "Grimm" : `Grimm ×${n.sessions.length}`;
      const tw = Math.round(tag.length * 5.9 + 14);
      const tg = svg("g", { class: `dag-tag${isSession ? " dag-tag-session" : ""}` });
      tg.append(svg("rect", { x: 12, y: -8, width: tw, height: 16, rx: 8 }));
      tg.append(svg("text", { x: 12 + tw / 2, y: 3.5, "text-anchor": "middle" }, tag));
      el.append(tg);
    }
  };

  const render = (): void => {
    lay = layout(g, { maxWidth: Math.max(600, size().w / Math.max(0.5, t.k) - 60) });
    // groups
    groupsLayer.replaceChildren();
    for (const gr of lay.groups) {
      const gg = svg("g", { class: "dag-group" });
      gg.append(svg("text", { class: "dag-group-label", x: 0, y: gr.y + 14 }, `${gr.label} · ${gr.keys.filter((k) => !g.nodes.get(k)?.ghost).length}`));
      groupsLayer.append(gg);
    }
    // edges
    edgesLayer.replaceChildren();
    for (const e of g.edges) {
      const a = lay.pos.get(e.from), b = lay.pos.get(e.to);
      if (!a || !b) continue;
      const eg = svg("g", { class: `dag-edge e-${e.state} c-${e.condition}` }) as SVGGElement;
      eg.dataset.from = e.from;
      eg.dataset.to = e.to;
      const d = edgePath(a, b);
      eg.append(svg("path", { class: "dag-edge-hit", d }));
      eg.append(svg("path", { class: "dag-edge-line", d, "marker-end": `url(#dag-arrow-${uid})` }));
      const from = g.nodes.get(e.from), to = g.nodes.get(e.to);
      eg.append(svg("title", {}, `${to?.title || ""} ${e.condition === "on_any_finish" ? "waits for" : "needs success of"} ${from?.title || ""} · ${e.state}`));
      if (e.condition === "on_any_finish" || e.state === "blocked" || e.state === "overridden") {
        const mx = (a.x + a.w + b.x) / 2, my = (a.y + a.h / 2 + b.y + b.h / 2) / 2;
        const label = e.state === "blocked" ? "blocked" : e.state === "overridden" ? "overridden" : "any finish";
        const lw = label.length * 5.6 + 12;
        const lg = svg("g", { class: "dag-edge-label" });
        lg.append(svg("rect", { x: mx - lw / 2, y: my - 8, width: lw, height: 16, rx: 8 }));
        lg.append(svg("text", { x: mx, y: my + 3.5, "text-anchor": "middle" }, label));
        eg.append(lg);
      }
      edgesLayer.append(eg);
    }
    // nodes, kept by key so live moves glide
    for (const [k, el] of nodeEls) {
      if (!g.nodes.has(k)) { el.remove(); nodeEls.delete(k); }
    }
    const ordered = [...g.nodes.values()].sort((a, b) => Number(a.ghost) - Number(b.ghost) || urgency(a) - urgency(b));
    for (const n of ordered) {
      let el = nodeEls.get(n.key);
      if (!el) {
        el = svg("g", {}) as SVGGElement;
        nodeEls.set(n.key, el);
        nodesLayer.append(el);
        el.classList.add("dag-enter");
      }
      renderNode(el, n);
    }
    // legend
    const counts = new Map<string, number>();
    for (const n of g.nodes.values()) if (!n.ghost) counts.set(STATE_META[n.state].legend, (counts.get(STATE_META[n.state].legend) || 0) + 1);
    if (legendFocus && !counts.has(legendFocus)) legendFocus = null;
    legend.innerHTML = TONE_LEGEND_ORDER.filter((l) => counts.has(l)).map((l) => {
      const tone = Object.values(STATE_META).find((m) => m.legend === l)?.tone || "muted";
      return `<button type="button" class="dag-chip tone-${tone}" data-dag-legend="${esc(l)}" aria-pressed="false"><i aria-hidden="true"></i>${esc(l)} <b>${counts.get(l)}</b></button>`;
    }).join("");
    // empty
    const none = g.nodes.size === 0;
    empty.hidden = !loaded || !none;
    if (none) {
      empty.innerHTML = scope === "session" && full.nodes.size
        ? `<p>${esc(opts.sessionEmptyText || "Nothing unfinished is linked to this session.")}</p><button type="button" class="dag-btn dag-btn-text" data-dag-scope="all">Show all workflows</button>`
        : `<p>${esc(opts.emptyText || "Nothing unfinished. New runs and proposals appear here as they start.")}</p>`;
    }
    stage.classList.toggle("is-empty", none);
    const bounds = `${lay.width}x${lay.height}`;
    if (!userMoved && bounds !== lastBounds) fit(lastBounds !== "");
    lastBounds = bounds;
    if (selectedKey && !g.nodes.has(selectedKey)) selectedKey = null;
    renderDetail();
    applyHighlight();
    requestAnimationFrame(() => { for (const el of nodeEls.values()) el.classList.remove("dag-enter"); });
  };

  // ---------- detail ----------
  const relItem = (k: string, edgeState: string, cond: string): string => {
    const n = g.nodes.get(k);
    if (!n) return "";
    const meta = STATE_META[n.state];
    return `<li><button type="button" class="dag-rel tone-${meta.tone}" data-dag-select="${esc(k)}"><i aria-hidden="true"></i><span class="dag-rel-title">${esc(truncate(nodeSummary(n), 80))}</span><span class="dag-rel-meta">${esc(stateLabel(n))}${edgeState ? ` · <span class="dag-edge-chip e-${esc(edgeState)}">${esc(edgeState)}</span>` : ""}${cond === "on_any_finish" ? " · any finish" : ""}</span></button></li>`;
  };
  const renderDetail = (): void => {
    const n = selectedKey ? g.nodes.get(selectedKey) : undefined;
    stage.classList.toggle("has-detail", !!n);
    if (!n) { detail.hidden = true; detail.innerHTML = ""; return; }
    const meta = STATE_META[n.state];
    const st = stepText(n);
    const ups = g.edges.filter((e) => e.to === n.key);
    const downs = g.edges.filter((e) => e.from === n.key);
    const actions: DagAction[] = [...(opts.actions ? opts.actions(n) : [])];
    const prim = primaryAction(n);
    if (actions.some((a) => a.primary)) prim.primary = false;
    actions.push(prim);
    if (n.kind === "run" && prim.href && prim.href.endsWith("#reply")) actions.push({ label: "Open run", href: nodeHref(n) });
    for (const s of n.sessions) {
      if (s.session_id === opts.currentSession) continue;
      actions.push({ label: `Open in Grimm · ${truncate(s.title || "session", 24)}`, href: `/grimm/${encodeURIComponent(s.session_id)}` });
    }
    const fullSummary = n.summary.trim();
    const titleText = n.title.trim() || fullSummary || "Untitled";
    const showSeparateSummary = !!fullSummary && fullSummary !== titleText;
    const lines: string[] = [];
    if (n.state === "queued" && n.queueReason) lines.push(`<p class="dag-d-line"><b>Why queued</b> ${esc(n.queueReason)}</p>`);
    if (n.activity) lines.push(`<p class="dag-d-line"><b>Now</b> ${esc(truncate(n.activity, 220))}</p>`);
    if (["ask", "signoff", "secret"].includes(n.state) && n.note) lines.push(`<blockquote class="dag-d-note">${esc(truncate(n.note, 360))}</blockquote>`);
    if (n.kind === "proposal" && n.note && n.note.trim() !== titleText && n.note.trim() !== fullSummary) lines.push(`<blockquote class="dag-d-note">${esc(truncate(n.note, 280))}</blockquote>`);
    if (n.error) lines.push(`<p class="dag-d-line dag-d-error">${esc(truncate(n.error, 220))}</p>`);
    detail.innerHTML = `
      <div class="dag-d-head">
        <span class="dag-badge tone-${meta.tone}"><i aria-hidden="true"></i>${esc(stateLabel(n))}</span>
        <button type="button" class="dag-btn dag-d-close" data-dag-close aria-label="Close details" title="Close (Esc)">×</button>
      </div>
      <h3 class="dag-d-title"${fullSummary && !showSeparateSummary ? " data-dag-summary" : ""}>${esc(titleText)}</h3>
      ${showSeparateSummary ? `<p class="dag-d-summary" data-dag-summary>${esc(fullSummary)}</p>` : ""}
      <p class="dag-d-meta">${[n.workflowName && esc(n.workflowName), n.host && `<code>${esc(n.host)}</code>`, n.repo && `<code title="${esc(n.repo)}">${esc(n.repo.replace(/\/+$/, "").split("/").pop() || "")}</code>`, n.kind === "proposal" ? "proposal" : ""].filter(Boolean).join(" · ")}</p>
      ${st ? `<p class="dag-d-step">${esc(st)}</p>` : ""}
      ${lines.join("")}
      ${ups.length ? `<div class="dag-d-rel"><h4>Waits on ${ups.length}</h4><ul>${ups.map((e) => relItem(e.from, e.state, e.condition)).join("")}</ul></div>` : ""}
      ${downs.length ? `<div class="dag-d-rel"><h4>Holds up ${downs.length}</h4><ul>${downs.map((e) => relItem(e.to, "", e.condition)).join("")}</ul></div>` : ""}
      <div class="dag-d-actions">${actions.map((a, i) => a.href
        ? `<a class="btn sm${a.primary ? " primary" : ""}" href="${esc(a.href)}" data-dag-action="${i}">${esc(a.label)}</a>`
        : `<button type="button" class="btn sm${a.primary ? " primary" : ""}" data-dag-action="${i}">${esc(a.label)}</button>`).join("")}</div>`;
    detail.hidden = false;
    for (const b of detail.querySelectorAll<HTMLElement>("[data-dag-action]")) {
      const a = actions[Number(b.dataset.dagAction)];
      if (a && a.run) b.addEventListener("click", (ev) => { ev.preventDefault(); a.run?.(); });
    }
  };

  const select = (key: string | null, center = false): void => {
    selectedKey = key && g.nodes.has(key) ? key : null;
    renderDetail();
    applyHighlight();
    if (selectedKey && center) {
      const p = lay.pos.get(selectedKey);
      if (p) {
        const { w, h } = size();
        const sx = p.x * t.k + t.x, sy = p.y * t.k + t.y;
        if (sx < 0 || sy < 0 || sx + p.w * t.k > w || sy + p.h * t.k > h) {
          t = { ...t, x: w / 2 - (p.x + p.w / 2) * t.k, y: h / 2 - (p.y + p.h / 2) * t.k };
          userMoved = true;
          smooth();
          applyTransform();
        }
      }
    }
  };

  // ---------- data ----------
  const project = (): void => {
    g = scope === "session" && opts.currentSession ? filterToSession(full, opts.currentSession) : full;
  };
  const refresh = (): Promise<void> => {
    if (inflight) return inflight;
    inflight = (async () => {
      try {
        const [nr, er] = await Promise.all([fetchSQL(NODES_SQL), fetchSQL(EDGES_SQL)]);
        if (destroyed) return;
        full = buildGraph(rowsOf(nr), rowsOf(er));
        loaded = true;
        project();
        render();
        live.classList.remove("is-error");
        liveText.textContent = `Live · ${new Date().toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" })}`;
        const nodes = [...full.nodes.values()].filter((n) => !n.ghost);
        opts.onUpdate?.({
          count: nodes.length,
          needsYou: nodes.filter((n) => STATE_META[n.state].legend === "Needs you").length,
          sessionCount: opts.currentSession ? nodes.filter((n) => n.sessions.some((s) => s.session_id === opts.currentSession)).length : 0,
          graph: full,
        });
      } catch (e) {
        if (destroyed) return;
        live.classList.add("is-error");
        liveText.textContent = `Could not refresh: ${e instanceof Error ? e.message : String(e)}`;
      } finally {
        inflight = null;
      }
    })();
    return inflight;
  };
  const schedule = (): void => {
    if (destroyed) return;
    const ms = typeof opts.pollMs === "function" ? opts.pollMs() : opts.pollMs ?? 5000;
    if (!ms) return;
    timer = setTimeout(async () => {
      if (!document.hidden) await refresh();
      schedule();
    }, ms);
  };

  // ---------- events ----------
  const keyOfTarget = (target: EventTarget | null): string | null => {
    const el = (target as Element | null)?.closest?.(".dag-node") as SVGGElement | null;
    return el?.dataset.key || null;
  };
  container.addEventListener("click", (e) => {
    const target = e.target as Element;
    const zoom = target.closest<HTMLElement>("[data-dag-zoom]");
    if (zoom) {
      const z = zoom.dataset.dagZoom;
      if (z === "in") zoomBy(1.25);
      else if (z === "out") zoomBy(0.8);
      else { userMoved = false; fit(); }
      return;
    }
    const exp = target.closest<HTMLElement>("[data-dag-expand]");
    if (exp) {
      const on = !container.classList.contains("dag-expanded");
      container.classList.toggle("dag-expanded", on);
      exp.setAttribute("aria-pressed", String(on));
      exp.textContent = on ? "⤡" : "⤢";
      document.documentElement.classList.toggle("dag-lock", on);
      userMoved = false;
      setTimeout(() => fit(), 30);
      return;
    }
    const lg = target.closest<HTMLElement>("[data-dag-legend]");
    if (lg) {
      legendFocus = legendFocus === lg.dataset.dagLegend ? null : lg.dataset.dagLegend || null;
      applyHighlight();
      return;
    }
    const rel = target.closest<HTMLElement>("[data-dag-select]");
    if (rel) { select(rel.dataset.dagSelect || null, true); return; }
    if (target.closest("[data-dag-close]")) { select(null); stage.focus(); return; }
    const sc = target.closest<HTMLElement>("[data-dag-scope]");
    if (sc) { ctl.setScope(sc.dataset.dagScope === "session" ? "session" : "all"); return; }
    const k = keyOfTarget(target);
    if (k && !dragMoved) select(k === selectedKey ? null : k);
  });
  nodesLayer.addEventListener("pointerover", (e) => {
    const k = keyOfTarget(e.target);
    if (k !== hoverKey && !pointers.size) { hoverKey = k; applyHighlight(); }
  });
  nodesLayer.addEventListener("pointerout", (e) => {
    const to = keyOfTarget((e as PointerEvent).relatedTarget);
    if (to !== hoverKey) { hoverKey = to; applyHighlight(); }
  });
  nodesLayer.addEventListener("focusin", (e) => { hoverKey = keyOfTarget(e.target); applyHighlight(); });
  nodesLayer.addEventListener("focusout", () => { hoverKey = null; applyHighlight(); });
  stage.addEventListener("keydown", (e) => {
    const k = keyOfTarget(e.target);
    if (k && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); select(k === selectedKey ? null : k, true); return; }
    if (e.key === "Escape" && (selectedKey || legendFocus)) {
      e.preventDefault();
      e.stopPropagation();
      selectedKey = null; legendFocus = null; renderDetail(); applyHighlight();
      return;
    }
    if ((e.target as Element).closest(".dag-detail")) return;
    const { w, h } = size();
    const pan = (dx: number, dy: number): void => { t = { ...t, x: t.x + dx, y: t.y + dy }; userMoved = true; smooth(); applyTransform(); };
    switch (e.key) {
      case "+": case "=": e.preventDefault(); smooth(); zoomAt(1.25, w / 2, h / 2); break;
      case "-": case "_": e.preventDefault(); smooth(); zoomAt(0.8, w / 2, h / 2); break;
      case "0": e.preventDefault(); userMoved = false; fit(); break;
      case "ArrowLeft": if (!k) { e.preventDefault(); pan(60, 0); } break;
      case "ArrowRight": if (!k) { e.preventDefault(); pan(-60, 0); } break;
      case "ArrowUp": if (!k) { e.preventDefault(); pan(0, 60); } break;
      case "ArrowDown": if (!k) { e.preventDefault(); pan(0, -60); } break;
    }
  });

  // Pan with a drag, pinch with two pointers.
  const pointers = new Map<number, { x: number; y: number }>();
  let dragMoved = false;
  let pinch: { d: number; k: number } | null = null;
  let start: { x: number; y: number; tx: number; ty: number } | null = null;
  const local = (e: PointerEvent): { x: number; y: number } => {
    const r = stage.getBoundingClientRect();
    return { x: e.clientX - r.left, y: e.clientY - r.top };
  };
  // Whenever the set of fingers changes, measure the gesture afresh from where the view is now:
  // one finger pans from its current spot, two pinch from their current spread. Without this, the
  // finger left after a pinch would pan from where the first finger landed before the pinch, and
  // the zoomed view would jump on release.
  const rebase = (): void => {
    const ps = [...pointers.values()];
    start = null;
    pinch = null;
    if (ps.length === 1) {
      const [p] = ps as [{ x: number; y: number }];
      start = { x: p.x, y: p.y, tx: t.x, ty: t.y };
    } else if (ps.length >= 2) {
      const [a, b] = ps as [{ x: number; y: number }, { x: number; y: number }];
      pinch = { d: Math.hypot(a.x - b.x, a.y - b.y) || 1, k: t.k };
    }
  };
  stage.addEventListener("pointerdown", (e) => {
    if ((e.target as Element).closest(".dag-detail, .dag-empty button")) return;
    if (e.button !== undefined && e.button !== 0) return;
    pointers.set(e.pointerId, local(e));
    if (pointers.size === 1) dragMoved = false;
    rebase();
  });
  stage.addEventListener("pointermove", (e) => {
    if (!pointers.has(e.pointerId)) return;
    pointers.set(e.pointerId, local(e));
    if (pointers.size >= 2 && pinch) {
      const [a, b] = [...pointers.values()] as [{ x: number; y: number }, { x: number; y: number }];
      const d = Math.hypot(a.x - b.x, a.y - b.y) || 1;
      zoomAt((pinch.k * d) / pinch.d / t.k, (a.x + b.x) / 2, (a.y + b.y) / 2);
      dragMoved = true;
      return;
    }
    if (!start) return;
    const p = local(e);
    const dx = p.x - start.x, dy = p.y - start.y;
    if (!dragMoved && Math.hypot(dx, dy) < 4) return;
    if (!dragMoved) {
      dragMoved = true;
      stage.classList.add("is-panning");
      try { stage.setPointerCapture(e.pointerId); } catch { /* not capturable */ }
    }
    t = { ...t, x: start.tx + dx, y: start.ty + dy };
    userMoved = true;
    applyTransform();
  });
  const end = (e: PointerEvent): void => {
    if (!pointers.has(e.pointerId)) return;
    pointers.delete(e.pointerId);
    rebase();
    if (!pointers.size) {
      const wasDrag = dragMoved;
      stage.classList.remove("is-panning");
      if (!wasDrag && e.type === "pointerup" && !keyOfTarget(e.target) && !(e.target as Element).closest?.(".dag-detail, .dag-empty")) {
        if (selectedKey || legendFocus) { selectedKey = null; legendFocus = null; renderDetail(); applyHighlight(); }
      }
      setTimeout(() => { dragMoved = false; }, 0);
    }
  };
  stage.addEventListener("pointerup", end);
  stage.addEventListener("pointercancel", end);
  stage.addEventListener("wheel", (e) => {
    if ((e.target as Element).closest(".dag-detail")) return;
    const zoom = e.ctrlKey || e.metaKey;
    if (!zoom && !opts.wheelPan) return;
    e.preventDefault();
    const r = stage.getBoundingClientRect();
    if (zoom) zoomAt(Math.exp(-e.deltaY * 0.01), e.clientX - r.left, e.clientY - r.top);
    else { t = { ...t, x: t.x - e.deltaX, y: t.y - e.deltaY }; userMoved = true; applyTransform(); }
  }, { passive: false });

  let resizeObs: ResizeObserver | null = null;
  if (typeof ResizeObserver !== "undefined") {
    resizeObs = new ResizeObserver(() => { if (!userMoved && loaded) fit(false); });
    resizeObs.observe(stage);
  }

  const ctl: DagController = {
    refresh,
    select: (k) => select(k, true),
    selected: () => selectedKey,
    setScope(s) {
      if (s === scope) return;
      scope = s;
      userMoved = false;
      lastBounds = "";
      project();
      render();
    },
    scope: () => scope,
    fit: (animate = true) => { userMoved = false; fit(animate); },
    zoomBy,
    transform: () => ({ ...t }),
    graph: () => g,
    destroy() {
      destroyed = true;
      if (timer) clearTimeout(timer);
      resizeObs?.disconnect();
      document.documentElement.classList.remove("dag-lock");
    },
  };
  applyTransform();
  void refresh().then(schedule);
  return ctl;
}

let mounts = 0;

// Grimm, the home page. The page reads rows of the grimm_* views (the same ones /api/sql reads):
// the stream (/api/grimm/sessions/{id}/stream, server-sent events woken by the server's change
// hub) pushes them as they change, and a worker's live log streams the same way. Every change
// goes through a JSON route under /api/grimm/.

import {
  $,
  $$,
  ICONS,
  PROVIDER,
  api,
  el,
  errMsg,
  esc,
  formatBytes,
  formatUnifiedDiff,
  parseLineRange,
  provClass,
  renderCodeLines,
  safeRawBlobType,
  shortModelName,
  shortPlanReason,
  shortTime,
  since,
  sql,
  sqlText,
} from "./grimm/dom";
import { cleanUpdateBody, parseFileURL, renderMarkdown, resolveRelativePath } from "./grimm/markdown";
import { describeTool, grimmCalls, statusHTML } from "./grimm/tools";
import type {
  GrimmBusMessage,
  GrimmDirective,
  GrimmLogEntry,
  GrimmMessageAttachment,
  GrimmModelOption,
  GrimmQuotaCandidate,
  GrimmReadFileResult,
  GrimmSession,
  GrimmThreadDelta,
  GrimmThreadItem,
  GrimmWorker,
  GrimmWorktreeDiffFile,
} from "./grimm/types";

interface DraftAttachment {
  file: File;
  name: string;
  isImage: boolean;
  preview: string;
  reference: string | null;
}

interface GrimmState {
  id: string;
  session: GrimmSession;
  workers: GrimmWorker[];
  directives: GrimmDirective[];
  quota: GrimmQuotaCandidate[];
  items: Map<string, GrimmThreadItem>;
  nodes: Map<string, HTMLElement>;
  order: string[];
  bus: GrimmBusMessage[];
  workedOpen: Map<string, boolean>;
  workedNodes: Map<string, HTMLDetailsElement>;
  focus: string | null;
  focusTab: string;
  focusES: EventSource | null;
  focusReconnectTimer: ReturnType<typeof setTimeout> | null;
  focusReconnectDelay: number;
  focusEntries: Map<number, GrimmLogEntry>;
  focusWorker: GrimmWorker | null;
  focusTaskOpen: Map<string, boolean>;
  focusBusOpen: Set<string | number>;
  focusLogOpen: Set<string>;
  es: EventSource | null;
  lastEventId: string;
  hiddenAt: number;
  reconnectTimer: ReturnType<typeof setTimeout> | null;
  reconnectDelay: number;
  optimistic: Map<string, GrimmThreadItem>;
  optimisticWorking: boolean;
  mdTimers: Map<string, ReturnType<typeof setTimeout>>;
  mdParsedText: Map<string, string>;
  mdLastAt: Map<string, number>;
  pinned: boolean;
  ready: boolean;
  gotThread: boolean;
  gotState: boolean;
  unseen: number;
  older: boolean;
  beforeCursor: string;
  detached: boolean;
  jumpingToHash: boolean;
}

let toastTimer: ReturnType<typeof setTimeout> | undefined;
function toast(msg: string, bad?: boolean): void {
  let t = $("#g-toast");
  if (!t) { t = el("div", "g-toast"); t.id = "g-toast"; t.setAttribute("role", "status"); document.body.append(t); }
  t.textContent = msg; t.className = "g-toast " + (bad ? "bad" : "ok"); t.hidden = false;
  clearTimeout(toastTimer); toastTimer = setTimeout(() => { if (t) t.hidden = true; }, 4200);
}

// ---------- state ----------
const root = $("#grimm");
const S: GrimmState = {
  id: root ? root.dataset.session || "" : "",
  session: {}, workers: [], directives: [], quota: [],
  items: new Map(), nodes: new Map(), order: [], bus: [],
  workedOpen: new Map(), workedNodes: new Map(),
  focus: null, focusTab: "updates", focusES: null, focusReconnectTimer: null, focusReconnectDelay: 1000, focusEntries: new Map(), focusWorker: null,
  focusTaskOpen: new Map(), focusBusOpen: new Set(), focusLogOpen: new Set(),
  es: null, lastEventId: "", hiddenAt: 0, reconnectTimer: null, reconnectDelay: 1000,
  optimistic: new Map(), optimisticWorking: false,
  mdTimers: new Map(), mdParsedText: new Map(), mdLastAt: new Map(),
  pinned: true, ready: false, gotThread: false, gotState: false, unseen: 0,
  older: false, beforeCursor: "", detached: false, jumpingToHash: false,
};
let nextClientId = 0;

function workerByName(name: string | null | undefined): GrimmWorker | undefined {
  return S.workers.find((w) => w.name === name);
}
function knownNames(): string[] {
  return S.workers.map((w) => w.name).filter((n) => n.length > 2);
}
function chipHTML(name: string): string {
  const w = workerByName(name);
  return `<span class="g-wchip ${w ? provClass(w.provider) : "p-other"}" data-worker="${esc(name)}"><i></i>${esc(name)}</span>`;
}
function md(src: unknown, names?: string[], worktreeOverride?: string): string {
  const baseDir = worktreeOverride !== undefined ? worktreeOverride : ((S && S.session && (S.session.worktree || S.session.repo)) || "");
  return renderMarkdown(src, names, baseDir, chipHTML);
}
window.grimmMd = md;

function managerWorking(): boolean {
  return !isArchived() && (S.optimisticWorking || ["working", "starting"].includes(S.session.manager_state || ""));
}
function isArchived(): boolean {
  return (S.session.status || root?.dataset.status) === "archived";
}

// ---------- thread ----------
const ATTACH = /\[attachment:([0-9a-f-]{36})\]/g;
const attachmentCache = new Map<string, Promise<unknown[] | null>>();
function attachmentsOf(body: string | undefined): string[] {
  return [...String(body || "").matchAll(ATTACH)].map((m) => m[1] ?? "").filter(Boolean);
}
function humanText(body: string | undefined): string {
  return String(body || "").replace(/\n*Attached (images|files):\n(\[attachment:[0-9a-f-]{36}\]\n?)+\s*$/, "").replace(ATTACH, "").trim();
}
async function loadAttachment(id: string, holder: HTMLElement): Promise<void> {
  if (!attachmentCache.has(id)) {
    attachmentCache.set(id, sql(`SELECT name, media_type, CASE WHEN media_type LIKE 'image/%' AND octet_length(data) <= 4194304 THEN encode(data, 'base64') ELSE '' END
      FROM attachments WHERE id = '${id}'`).then((rows) => rows[0] || null).catch(() => null));
  }
  const row = await attachmentCache.get(id);
  if (!row) { holder.append(el("span", "g-file", "attachment")); return; }
  const name = String(row[0] ?? "");
  const type = String(row[1] ?? "");
  const data = String(row[2] ?? "");
  if (data) {
    const img = el("img"); img.alt = name; img.src = `data:${type};base64,${data}`; img.loading = "lazy";
    img.addEventListener("click", () => {
      const box = el("div", "g-lightbox"); box.setAttribute("role", "dialog"); box.setAttribute("aria-label", name);
      const big = el("img"); big.src = img.src; big.alt = name;
      box.append(big); box.onclick = () => box.remove(); document.body.append(box);
    });
    holder.append(img);
  } else {
    const f = el("span", "g-file"); f.textContent = name; holder.append(f);
  }
}

function renderItem(it: GrimmThreadItem, isLast: boolean): HTMLElement {
  const names = knownNames();
  let node: HTMLElement;
  const data = it.data || {};
  switch (it.kind) {
    case "human": {
      node = el("div", "g-msg human", `<span class="g-avatar h">Z</span><div class="g-msg-body"></div>`);
      const body = $(".g-msg-body", node);
      const text = humanText(it.body);
      if (text && body) {
        const b = el("div", "g-bubble" + (it.delivered_at ? "" : " pending"));
        b.textContent = text;
        b.title = it.delivered_at ? "" : "Waiting for Grimm to start";
        body.append(b);
      }
      const ids = attachmentsOf(it.body);
      if (ids.length && body) {
        const th = el("div", "g-thumbs");
        body.append(th);
        ids.forEach((id) => { void loadAttachment(id, th); });
      }
      break;
    }
    case "assistant_message":
      node = el("div", "g-msg grimm", `<span class="g-avatar g">G</span><div class="g-msg-body"><div class="g-name">Grimm</div><div class="g-md${isLast && managerWorking() ? " cursor" : ""}">${md(it.body, names)}</div><div class="gw-msg-actions" hidden></div></div>`);
      S.mdParsedText.set(it.item_id, it.body || "");
      S.mdLastAt.set(it.item_id, Date.now());
      if (window.grimmRuns && typeof window.grimmRuns.syncMessageActions === "function") {
        window.grimmRuns.syncMessageActions(node, it.body || "", it.item_id);
      }
      break;
    case "reasoning": {
      const full = String(it.body || "").trim();
      const firstLine = (full.split("\n")[0] ?? "").slice(0, 140) || "…";
      node = el("div", "g-think", `<div class="g-think-row" role="button" tabindex="0"><span class="g-think-label">Thinking: ${esc(firstLine)}</span></div><div class="g-think-body">${esc(full)}</div>`);
      if (S.items.get(it.item_id)?._open) node.classList.add("open");
      const toggle = (): void => {
        node.classList.toggle("open");
        const cur = S.items.get(it.item_id); if (cur) cur._open = node.classList.contains("open");
      };
      const row = $(".g-think-row", node);
      if (row) {
        row.addEventListener("click", toggle);
        row.addEventListener("keydown", (e) => { if ((e as KeyboardEvent).key === "Enter" || (e as KeyboardEvent).key === " ") { e.preventDefault(); toggle(); } });
      }
      break;
    }
    case "tool_call": {
      const d = describeTool(it.item || {});
      let label = esc(d.label);
      if (names.length) label = label.replace(new RegExp(`\\b(${names.map((n) => n.replace(/[-]/g, "\\-")).join("|")})\\b`, "g"), (m) => chipHTML(m));
      node = el("div", "g-tool", `<div class="g-tool-row"><span class="g-tool-ico">${ICONS[d.icon] || ICONS.tool}</span><span class="g-tool-label">${label}</span>${statusHTML(d.info.status)}</div>
        <div class="g-tool-detail">${d.info.command ? `<pre class="cmd">${esc(d.info.command)}</pre>` : `<pre class="cmd">${esc(JSON.stringify(d.info.input || d.info.detail || {}, null, 2))}</pre>`}${d.info.output ? `<pre>${esc(d.info.output)}</pre>` : ""}</div>`);
      node.dataset.icon = d.icon || "tool";
      if (S.items.get(it.item_id)?._open) node.classList.add("open");
      const row = $(".g-tool-row", node);
      if (row) {
        row.addEventListener("click", (e) => {
          const target = e.target as Element | null;
          if (target && typeof target.closest === "function" && target.closest(".g-wchip")) return;
          node.classList.toggle("open");
          const cur = S.items.get(it.item_id); if (cur) cur._open = node.classList.contains("open");
        });
      }
      break;
    }
    case "update": {
      const sums = (data.summaries || []).map(esc).join(" · ");
      const cleaned = cleanUpdateBody(it.body);
      node = el("div", "", `<div class="g-update" role="button" tabindex="0"><span class="g-uline">⚡ <b>Update</b> ${sums}</span></div><div class="g-update-detail g-md g-md-compact" hidden>${md(cleaned || it.body, names)}</div>`);
      const toggle = (): void => { const dd = $(".g-update-detail", node); if (dd) dd.hidden = !dd.hidden; };
      const upd = $(".g-update", node);
      if (upd) {
        upd.addEventListener("click", toggle);
        upd.addEventListener("keydown", (e) => { if ((e as KeyboardEvent).key === "Enter" || (e as KeyboardEvent).key === " ") { e.preventDefault(); toggle(); } });
      }
      break;
    }
    case "command":
      node = el("div", "g-command" + (data.status === "error" ? " error" : ""), `<div class="chead"><span>${esc(it.body)}</span>${statusHTML(data.status === "error" ? "error" : "done")}</div>${data.output ? `<pre>${esc(data.output)}</pre>` : ""}`);
      break;
    case "divider":
      node = el("div", "g-divider", esc(it.body));
      break;
    case "workflow_request":
      node = window.grimmRuns ? window.grimmRuns.renderCard(it) : el("div", "g-notice", esc(it.body));
      break;
    case "workflow_ask":
      node = window.grimmRuns ? window.grimmRuns.renderAskCard(it) : el("div", "g-notice", esc(it.body));
      break;
    case "workflow_attach":
      node = window.grimmRuns && typeof window.grimmRuns.renderAttachCard === "function"
        ? window.grimmRuns.renderAttachCard(it)
        : el("div", "g-notice", esc(it.body));
      break;
    case "workflow_steer":
      node = window.grimmRuns && typeof window.grimmRuns.renderSteerCard === "function"
        ? window.grimmRuns.renderSteerCard(it)
        : el("div", "g-notice", esc(it.body));
      break;
    default:
      node = el("div", "g-notice" + (data.level === "error" ? " error" : ""), md(it.body));
  }
  node.dataset.id = it.item_id;
  return node;
}

let lastScrollTop = 0;
let newPillEl: HTMLButtonElement | null = null;
function compareThreadItem(a: { at?: string; item_id: string }, b: { at?: string; item_id: string }): number {
  const xa = a.at || "";
  const ya = b.at || "";
  return xa < ya ? -1 : xa > ya ? 1 : a.item_id < b.item_id ? -1 : a.item_id > b.item_id ? 1 : 0;
}
function syncNewPill(): void {
  const p = newPillEl || $("#g-new-pill");
  if (!p) return;
  if (S.detached) {
    p.hidden = false;
    p.textContent = S.unseen > 0 ? `↓ Jump to latest (${S.unseen} new)` : "↓ Jump to latest";
    return;
  }
  p.hidden = S.pinned || S.unseen <= 0;
  if (!p.hidden) p.textContent = `↓ ${S.unseen} new`;
}
function pinToBottom(): void {
  const t = $("#g-thread");
  if (!t) return;
  S.pinned = true;
  S.unseen = 0;
  syncNewPill();
  t.scrollTop = t.scrollHeight;
  lastScrollTop = t.scrollTop;
}
function finishInitialPin(): void {
  if (S.ready || !S.gotThread || !S.gotState) return;
  const h = (typeof location !== "undefined" && location.hash) || "";
  if (h.startsWith("#item-") && pushState.jumpedHash !== h) {
    if (scrollToHashTarget()) {
      S.ready = true;
      S.pinned = false;
      $("#g-thread")?.classList.remove("g-loading");
      return;
    }
    if (pushState.fetchedHash !== h) {
      void jumpToHashTarget();
      return;
    }
  }
  S.ready = true;
  pinToBottom();
  $("#g-thread")?.classList.remove("g-loading");
}
function nearBottom(): boolean { return S.pinned; }
function scrollBottom(force?: boolean): void { if (force || S.pinned) pinToBottom(); }
function lastAssistantID(): string {
  for (let i = S.order.length - 1; i >= 0; i--) {
    const id = S.order[i];
    if (!id) continue;
    const it = S.items.get(id);
    if (!it) continue;
    if (it.kind === "assistant_message") return it.item_id;
    if (it.kind === "human") return "";
  }
  return "";
}
const MD_THROTTLE_MS = 300;
function flushMarkdown(id: string): void {
  const timer = S.mdTimers.get(id);
  if (timer) { clearTimeout(timer); S.mdTimers.delete(id); }
  const it = S.items.get(id);
  const node = S.nodes.get(id);
  if (!it || !node || it.kind !== "assistant_message") return;
  const m = $(".g-md", node);
  if (!m) return;
  m.innerHTML = md(it.body, knownNames());
  m.classList.toggle("cursor", id === lastAssistantID() && managerWorking());
  S.mdParsedText.set(id, it.body || "");
  S.mdLastAt.set(id, Date.now());
  if (window.grimmRuns && typeof window.grimmRuns.syncMessageActions === "function") {
    window.grimmRuns.syncMessageActions(node, it.body || "", id);
  }
}
function flushAllMarkdown(): void {
  const ids = new Set(S.mdTimers.keys());
  for (const [id, it] of S.items) {
    if (it.kind === "assistant_message" && S.mdParsedText.get(id) !== (it.body || "")) {
      ids.add(id);
    }
  }
  for (const id of ids) flushMarkdown(id);
}
function updateAssistantNode(node: HTMLElement, it: GrimmThreadItem, isLast: boolean): void {
  const m = $(".g-md", node);
  if (!m) return;
  const body = it.body || "";
  const parsed = S.mdParsedText.get(it.item_id) || "";
  const working = managerWorking();
  const sinceLast = Date.now() - (S.mdLastAt.get(it.item_id) || 0);
  if (working && body.startsWith(parsed) && body.length > parsed.length && sinceLast < MD_THROTTLE_MS) {
    let tail = $(".g-stream-tail", m);
    if (!tail) { tail = el("span", "g-stream-tail"); m.append(tail); }
    tail.textContent = body.slice(parsed.length);
    m.classList.toggle("cursor", isLast && working);
    if (!S.mdTimers.has(it.item_id)) {
      S.mdTimers.set(it.item_id, setTimeout(() => flushMarkdown(it.item_id), MD_THROTTLE_MS - sinceLast));
    }
    return;
  }
  const timer = S.mdTimers.get(it.item_id);
  if (timer) { clearTimeout(timer); S.mdTimers.delete(it.item_id); }
  m.innerHTML = md(body, knownNames());
  m.classList.toggle("cursor", isLast && working);
  S.mdParsedText.set(it.item_id, body);
  S.mdLastAt.set(it.item_id, Date.now());
  if (window.grimmRuns && typeof window.grimmRuns.syncMessageActions === "function") {
    window.grimmRuns.syncMessageActions(node, body, it.item_id);
  }
}
function reconcileOptimistic(incoming: GrimmThreadItem[]): void {
  if (!S.optimistic.size || !incoming.length) return;
  for (const it of incoming) {
    if (it.kind !== "human" || S.optimistic.has(it.item_id)) continue;
    for (const [cid, pending] of S.optimistic) {
      if ((pending.messageId && it.item_id === "m" + pending.messageId) || (!pending.messageId && humanText(it.body) === humanText(pending.body))) {
        S.optimistic.delete(cid);
        S.items.delete(cid);
        const idx = S.order.indexOf(cid);
        if (idx >= 0) S.order.splice(idx, 1);
        const oldNode = S.nodes.get(cid);
        if (oldNode) { oldNode.remove(); S.nodes.delete(cid); }
        break;
      }
    }
  }
}
function markSupersededReasoning(): void {
  let seenReply = false;
  for (let i = S.order.length - 1; i >= 0; i--) {
    const id = S.order[i];
    if (!id) continue;
    const it = S.items.get(id);
    if (!it) continue;
    if (it.kind === "assistant_message" && (it.body || "").trim()) { seenReply = true; continue; }
    if (it.kind === "human") { seenReply = false; continue; }
    if (it.kind === "reasoning") {
      const node = S.nodes.get(id);
      if (node) {
        node.classList.toggle("done", seenReply);
        if (seenReply && !it._open) node.classList.remove("open");
      }
    }
  }
}
function applyDeltas(deltas: GrimmThreadDelta[]): void {
  const stick = nearBottom() && !loadingOlder;
  const last = lastAssistantID();
  let drifted = false;
  for (const dl of deltas) {
    if (!dl || !dl.append) continue;
    const it = S.items.get(dl.item_id);
    const node = S.nodes.get(dl.item_id);
    if (!it || !node) { drifted = true; continue; }
    const curBody = it.body || "";
    if (typeof dl.offset === "number" && curBody.length !== dl.offset) {
      drifted = true;
      continue;
    }
    it.body = curBody + dl.append;
    if (it.kind === "assistant_message") {
      updateAssistantNode(node, it, dl.item_id === last);
    } else if (it.kind === "reasoning") {
      const full = String(it.body || "").trim();
      const firstLine = (full.split("\n")[0] ?? "").slice(0, 140) || "…";
      const lbl = $(".g-think-label", node); if (lbl) lbl.textContent = "Thinking: " + firstLine;
      const bdy = $(".g-think-body", node); if (bdy) bdy.textContent = full;
    }
  }
  markSupersededReasoning();
  if (stick) scrollBottom(true);
  if (drifted) void reconcileThread();
}
function reconcileWorkflowAttachments(): { mergedAttachIds: Set<string>; byMsg: Map<string, GrimmMessageAttachment[]> } {
  const mergedAttachIds = new Set<string>();
  const byMsg = new Map<string, GrimmMessageAttachment[]>(); // msgItemId -> [{ proposalId, note }]
  // Partition S.order into manager turns separated by human messages or dividers.
  let turnStart = 0;
  const flushTurn = (from: number, to: number): void => {
    const msgs: { idx: number; it: GrimmThreadItem }[] = [];
    const attaches: { idx: number; it: GrimmThreadItem }[] = [];
    for (let i = from; i < to; i++) {
      const id = S.order[i];
      if (!id) continue;
      const it = S.items.get(id);
      if (!it) continue;
      if (it.kind === "assistant_message") msgs.push({ idx: i, it });
      else if (it.kind === "workflow_attach") attaches.push({ idx: i, it });
    }
    if (!msgs.length || !attaches.length) return;
    for (const a of attaches) {
      const d = a.it.data || {};
      const key = d.itemKey || d.proposalId || d.runId || "";
      if (!key) continue;
      // Attach to the next manager message in this turn, or else the last one before it.
      const nextMsg = msgs.find((m) => m.idx > a.idx) || msgs[msgs.length - 1];
      if (!nextMsg) continue;
      mergedAttachIds.add(a.it.item_id);
      let list = byMsg.get(nextMsg.it.item_id);
      if (!list) {
        list = [];
        byMsg.set(nextMsg.it.item_id, list);
      }
      list.push({ itemKey: key, proposalId: d.proposalId || "", runId: d.runId || "", note: a.it.body || "" });
    }
  };
  for (let i = 0; i < S.order.length; i++) {
    const id = S.order[i];
    const it = id ? S.items.get(id) : undefined;
    if (it && (it.kind === "human" || it.kind === "divider")) {
      flushTurn(turnStart, i);
      turnStart = i + 1;
    }
  }
  flushTurn(turnStart, S.order.length);
  if (window.grimmRuns && typeof window.grimmRuns.setMessageAttachments === "function") {
    for (const id of S.order) {
      const it = S.items.get(id);
      if (it && it.kind === "assistant_message") {
        window.grimmRuns.setMessageAttachments(id, byMsg.get(id) || []);
      }
    }
  }
  return { mergedAttachIds, byMsg };
}
function isWorkStepKind(kind: string | undefined): boolean {
  return kind === "reasoning" || kind === "tool_call";
}
function groupWorkedRuns(): void {
  const box = $("#g-items");
  if (!box) return;
  const working = managerWorking();
  const desired: HTMLElement[] = []; // array of top-level nodes in #g-items
  const usedGroups = new Set<string>();
  let i = 0;
  while (i < S.order.length) {
    const id = S.order[i];
    const it = id ? S.items.get(id) : undefined;
    const node = id ? S.nodes.get(id) : undefined;
    if (!it || !node) { i++; continue; }
    if (isWorkStepKind(it.kind)) {
      const runIds: string[] = [];
      let j = i;
      while (j < S.order.length) {
        const jid = S.order[j];
        const jit = jid ? S.items.get(jid) : undefined;
        const jnode = jid ? S.nodes.get(jid) : undefined;
        if (!jid || !jit || !jnode) { j++; continue; }
        if (!isWorkStepKind(jit.kind)) break;
        runIds.push(jid);
        j++;
      }
      if (runIds.length >= 2) {
        const key = runIds[0]!;
        usedGroups.add(key);
        let hasReplyAfter = false;
        for (let k = j; k < S.order.length; k++) {
          const kid = S.order[k];
          const kit = kid ? S.items.get(kid) : undefined;
          if (kit && kit.kind === "assistant_message" && (kit.body || "").trim()) { hasReplyAfter = true; break; }
          if (kit && kit.kind === "human") break;
        }
        const anyRunning = runIds.some((rid) => {
          const rit = S.items.get(rid);
          return !!(rit && rit.kind === "tool_call" && rit.item && rit.item.status === "running");
        });
        const isActiveRun = !hasReplyAfter && (anyRunning || (working && j === S.order.length));
        let grp = S.workedNodes.get(key);
        if (!grp) {
          const created = el("details", "g-worked", `<summary class="g-worked-sum"><span class="g-worked-label"></span><span class="g-worked-caret" aria-hidden="true">▸</span></summary><div class="g-worked-steps"></div>`);
          created.dataset.workedKey = key;
          created.addEventListener("toggle", () => {
            S.workedOpen.set(key, created.open);
            const caret = $(".g-worked-caret", created);
            if (caret) caret.textContent = created.open ? "▾" : "▸";
          });
          S.workedNodes.set(key, created);
          grp = created;
        }
        const stepsEl = $(".g-worked-steps", grp);
        if (stepsEl) {
          let prevStep: HTMLElement | null = null;
          for (const rid of runIds) {
            const rn = S.nodes.get(rid);
            if (!rn) continue;
            if (rn.parentNode !== stepsEl || (prevStep ? prevStep.nextSibling !== rn : stepsEl.firstChild !== rn)) {
              stepsEl.insertBefore(rn, prevStep ? prevStep.nextSibling : stepsEl.firstChild);
            }
            prevStep = rn;
          }
        }
        const lbl = $(".g-worked-label", grp);
        if (lbl) lbl.textContent = isActiveRun ? `Working (${runIds.length} steps)…` : `Worked (${runIds.length} steps)`;
        grp.classList.toggle("is-active", isActiveRun);
        const manual = S.workedOpen.has(key) ? (S.workedOpen.get(key) ?? null) : null;
        const shouldOpen = manual !== null ? manual : isActiveRun;
        if (grp.open !== shouldOpen) grp.open = shouldOpen;
        const caret = $(".g-worked-caret", grp);
        if (caret) caret.textContent = grp.open ? "▾" : "▸";
        desired.push(grp);
        i = j;
        continue;
      }
    }
    desired.push(node);
    i++;
  }
  for (const [key, grp] of S.workedNodes) {
    if (!usedGroups.has(key)) {
      grp.remove();
      S.workedNodes.delete(key);
    }
  }
  let prevNode: HTMLElement | null = null;
  for (const node of desired) {
    if (node.parentNode !== box || (prevNode ? prevNode.nextSibling !== node : box.firstChild !== node)) {
      box.insertBefore(node, prevNode ? prevNode.nextSibling : box.firstChild);
    }
    prevNode = node;
  }
}
function upsertItems(items: GrimmThreadItem[] | null | undefined, reset?: boolean, preservePlace?: boolean): void {
  const list = items || [];
  const stick = !preservePlace && (reset || (nearBottom() && !loadingOlder));
  const box = $("#g-items");
  if (!box) return;
  if (reset) {
    const open = new Set([...S.items.values()].filter((x) => x._open).map((x) => x.item_id));
    for (const t of S.mdTimers.values()) clearTimeout(t);
    S.mdTimers.clear(); S.mdParsedText.clear(); S.mdLastAt.clear();
    S.workedNodes.clear();
    S.items = new Map(); S.nodes = new Map(); S.order = []; box.innerHTML = "";
    // re-attach any still-in-flight optimistic bubbles
    for (const [cid, p] of S.optimistic) { S.items.set(cid, p); S.order.push(cid); }
    list.forEach((it) => { if (open.has(it.item_id)) it._open = true; });
  }
  reconcileOptimistic(list);
  const addedIds: string[] = [];
  for (const it of list) {
    const prev = S.items.get(it.item_id);
    if (prev && prev._open) it._open = true;
    if (!prev) { S.order.push(it.item_id); addedIds.push(it.item_id); }
    S.items.set(it.item_id, it);
  }
  if (list.length || reset) {
    S.order.sort((a, b) => {
      const x = S.items.get(a);
      const y = S.items.get(b);
      return compareThreadItem({ at: x?.at, item_id: a }, { at: y?.at, item_id: b });
    });
  }
  const { mergedAttachIds, byMsg } = reconcileWorkflowAttachments();
  if (!reset && !preservePlace && !loadingOlder && S.ready && !S.pinned && addedIds.length) {
    const freshCount = addedIds.filter((id) => !mergedAttachIds.has(id)).length;
    if (freshCount > 0) { S.unseen += freshCount; syncNewPill(); }
  }
  const last = lastAssistantID();
  const touched = new Set(list.map((i) => i.item_id));
  if (reset) for (const cid of S.optimistic.keys()) touched.add(cid);
  for (const id of S.order) {
    const it = S.items.get(id);
    if (!it) continue;
    const node = S.nodes.get(id);
    if (mergedAttachIds.has(id)) {
      if (node) { node.remove(); S.nodes.delete(id); }
      continue;
    }
    if (node && !touched.has(id) && it.kind !== "assistant_message") continue;
    if (node && it.kind === "assistant_message" && !touched.has(id)) {
      if (!managerWorking() && S.mdTimers.has(id)) flushMarkdown(id);
      $(".g-md", node)?.classList.toggle("cursor", id === last && managerWorking());
      if (byMsg.has(id) && window.grimmRuns && typeof window.grimmRuns.syncMessageActions === "function") {
        window.grimmRuns.syncMessageActions(node, it.body || "", id);
      }
      continue;
    }
    if (node && it.kind === "assistant_message") {
      updateAssistantNode(node, it, id === last);
      continue;
    }
    if (node && it.kind === "reasoning") {
      const full = String(it.body || "").trim();
      const firstLine = (full.split("\n")[0] ?? "").slice(0, 140) || "…";
      const lbl = $(".g-think-label", node); if (lbl) lbl.textContent = "Thinking: " + firstLine;
      const bdy = $(".g-think-body", node); if (bdy) bdy.textContent = full;
      continue;
    }
    const fresh = renderItem(it, id === last);
    if (node) node.replaceWith(fresh); else box.append(fresh);
    S.nodes.set(id, fresh);
  }
  groupWorkedRuns();
  markSupersededReasoning();
  const emptyEl = $("#g-empty");
  if (emptyEl) emptyEl.hidden = S.items.size > 0;
  if (S.ready && !preservePlace && !scrollToHashTarget() && stick) scrollBottom(true);
}

function applyResetKeepingPlace(kept: GrimmThreadItem[], incoming: GrimmThreadItem[], prevIds: Set<string>): void {
  const keepIds = new Set<string>(S.optimistic.keys());
  for (const it of kept) keepIds.add(it.item_id);
  for (const it of incoming) keepIds.add(it.item_id);
  for (const id of [...S.items.keys()]) {
    if (keepIds.has(id)) continue;
    const t = S.mdTimers.get(id);
    if (t) { clearTimeout(t); S.mdTimers.delete(id); }
    S.mdParsedText.delete(id);
    S.mdLastAt.delete(id);
    S.items.delete(id);
    const n = S.nodes.get(id);
    if (n) { n.remove(); S.nodes.delete(id); }
  }
  S.order = S.order.filter((id) => keepIds.has(id));
  upsertItems(incoming, false, true);
  const { mergedAttachIds } = reconcileWorkflowAttachments();
  const freshCount = incoming.filter((it) => !prevIds.has(it.item_id) && !mergedAttachIds.has(it.item_id)).length;
  if (freshCount > 0) {
    S.unseen += freshCount;
    syncNewPill();
  }
}

// ---------- thread pagination via GET /api/grimm/sessions/{id}/thread ----------
interface GrimmThreadPageResponse {
  items?: GrimmThreadItem[];
  more?: boolean;
  before?: string;
  more_after?: boolean;
}
async function fetchThreadPage(params?: { before?: string; around?: string; limit?: number }): Promise<GrimmThreadPageResponse> {
  const parts: string[] = [];
  if (params?.before) parts.push(`before=${encodeURIComponent(params.before)}`);
  if (params?.around) parts.push(`around=${encodeURIComponent(params.around)}`);
  if (params?.limit) parts.push(`limit=${encodeURIComponent(String(params.limit))}`);
  const suffix = parts.length ? `?${parts.join("&")}` : "";
  const res = await fetch(`/api/grimm/sessions/${encodeURIComponent(S.id)}/thread${suffix}`, {
    headers: { Accept: "application/json" },
  });
  if (!res.ok) {
    let msg = `HTTP ${res.status}`;
    try {
      const errBody = (await res.json()) as { error?: string; message?: string };
      if (errBody?.error || errBody?.message) msg = String(errBody.error || errBody.message);
    } catch { /* ignore */ }
    throw new Error(msg);
  }
  return (await res.json()) as GrimmThreadPageResponse;
}

interface ThreadAnchorSnapshot {
  anchor: Element | null;
  anchorId: string;
  anchorWorkedKey: string;
  anchorOffset: number;
  tTop: number;
  fromBottom: number;
}
function captureThreadAnchor(): ThreadAnchorSnapshot | null {
  const t = $("#g-thread");
  if (!t) return null;
  const box = $("#g-items");
  const hasRect = typeof t.getBoundingClientRect === "function";
  const tTop = hasRect ? t.getBoundingClientRect().top : 0;
  let anchor: Element | null = null;
  if (hasRect && box) {
    for (const ch of box.children) {
      if (ch.getBoundingClientRect().bottom > tTop) { anchor = ch; break; }
    }
    if (!anchor) anchor = box.firstElementChild;
  }
  const anchorEl = anchor as HTMLElement | null;
  return {
    anchor,
    anchorId: anchorEl?.dataset?.id || "",
    anchorWorkedKey: anchorEl?.dataset?.workedKey || "",
    anchorOffset: anchor ? anchor.getBoundingClientRect().top - tTop : 0,
    tTop,
    fromBottom: t.scrollHeight - t.scrollTop,
  };
}
function restoreThreadAnchor(snap: ThreadAnchorSnapshot | null, fallbackFromBottom: boolean): void {
  const t = $("#g-thread");
  if (!t || !snap) return;
  let target: Element | null = snap.anchor && snap.anchor.isConnected ? snap.anchor : null;
  if (!target) {
    const box = $("#g-items");
    if (box) {
      for (const ch of box.children) {
        const node = ch as HTMLElement;
        if ((snap.anchorId && node.dataset?.id === snap.anchorId) ||
            (snap.anchorWorkedKey && node.dataset?.workedKey === snap.anchorWorkedKey)) {
          target = ch;
          break;
        }
      }
    }
  }
  if (target && typeof target.getBoundingClientRect === "function") {
    t.scrollTop += (target.getBoundingClientRect().top - snap.tTop) - snap.anchorOffset;
  } else if (fallbackFromBottom) {
    t.scrollTop = t.scrollHeight - snap.fromBottom;
  }
  lastScrollTop = t.scrollTop;
}

let loadingOlder = false;
async function loadOlder(): Promise<void> {
  if (loadingOlder || !S.older || !S.beforeCursor || !S.id) return;
  loadingOlder = true;
  const btn = $<HTMLButtonElement>("#g-older");
  if (btn) { btn.disabled = true; btn.textContent = "Loading…"; }
  try {
    const data = await fetchThreadPage({ before: S.beforeCursor });
    const items = data.items || [];
    const snap = captureThreadAnchor();
    S.older = !!data.more;
    S.beforeCursor = data.before || "";
    if (btn) btn.hidden = !S.older;
    if (items.length) upsertItems(items, false);
    restoreThreadAnchor(snap, items.length > 0);
  } catch (e) {
    toast("Could not load older messages: " + errMsg(e), true);
  } finally {
    loadingOlder = false;
    if (btn) { btn.disabled = false; btn.textContent = "Load older messages"; btn.hidden = !S.older; }
  }
}

let jumpingToLatest = false;
async function jumpToLatest(): Promise<void> {
  if (!S.detached) { pinToBottom(); return; }
  if (jumpingToLatest || !S.id) return;
  jumpingToLatest = true;
  try {
    const data = await fetchThreadPage();
    S.detached = false;
    S.older = !!data.more;
    S.beforeCursor = data.before || "";
    const btn = $<HTMLButtonElement>("#g-older");
    if (btn) btn.hidden = !S.older;
    upsertItems(data.items || [], true);
    pinToBottom();
  } catch (e) {
    toast("Could not load latest messages: " + errMsg(e), true);
  } finally {
    jumpingToLatest = false;
  }
}

// ---------- header, session picker, end dialog, worker cap popover, and manager ----------
function renderSession(): void {
  const s = S.session;
  if (!s.id) return;
  const archived = s.status === "archived";
  if (root) root.dataset.status = s.status || "active";
  const repoEl = $("#g-repo"); if (repoEl) repoEl.textContent = s.title || s.repo || "";
  const branchEl = $("#g-branch"); if (branchEl) branchEl.textContent = s.branch || "";
  const pickerLabel = $("#g-picker-label");
  if (pickerLabel) pickerLabel.textContent = `${s.title || s.repo}${s.host ? " · " + s.host : ""}`;
  const chipEl = $("#g-chip");
  if (chipEl) chipEl.title = `${s.repo} on ${s.host}\nbranch ${s.branch}${s.workspace_error ? "\nworktree failed: " + s.workspace_error : ""}`;
  const capLiveEl = $("#g-cap-live"); if (capLiveEl) capLiveEl.textContent = String(s.live_workers ?? 0);
  const capMaxEl = $("#g-cap-max"); if (capMaxEl) capMaxEl.textContent = String(s.max_workers ?? "");
  const capBtn = $<HTMLButtonElement>("#g-cap");
  if (capBtn) {
    capBtn.classList.toggle("full", !archived && (s.live_workers || 0) >= (s.max_workers ?? 0));
    capBtn.disabled = archived;
    capBtn.title = archived
      ? `${s.live_workers || 0} live workers of ${s.max_workers} (session ended).`
      : `${s.live_workers || 0} live workers of this session's cap of ${s.max_workers}. Click to change the cap.`;
  }
  const moreCap = $("#g-more-cap");
  if (moreCap) moreCap.hidden = archived;
  const moreCapVal = $("#g-more-cap-val");
  if (moreCapVal) moreCapVal.textContent = `${s.live_workers ?? 0} / ${s.max_workers}`;
  const endSessionBtn = $("#g-end-session"); if (endSessionBtn) endSessionBtn.hidden = archived;
  const archAllBtn = $("#g-archive-all"); if (archAllBtn) archAllBtn.hidden = archived;
  const moreSep = $(".g-more-sep");
  if (moreSep) moreSep.hidden = archived;
  const composerEl = $("#g-composer"); if (composerEl) composerEl.hidden = archived;
  const endedBanner = $("#g-ended-banner"); if (endedBanner) endedBanner.hidden = !archived;
  const dirForm = $("#g-directive-form"); if (dirForm) dirForm.hidden = archived;
  const branchNote = $("#g-ended-branch-note");
  if (branchNote) branchNote.innerHTML = s.branch ? ` Branch <code>${esc(s.branch)}</code> was kept.` : "";
  const sbxEl = $("#g-sandbox");
  const moreSbx = $("#g-more-sandbox");
  const moreSbxVal = $("#g-more-sandbox-val");
  if (sbxEl) {
    const isSbx = !!s.container;
    sbxEl.hidden = !isSbx;
    if (moreSbx) moreSbx.hidden = !isSbx;
    const sbxLabel = $("#g-sandbox-label");
    if (isSbx) {
      const cs = s.container_status || "pending";
      sbxEl.dataset.status = cs;
      const labels: Record<string, string> = {
        pending: "Starting sandbox…",
        creating: "Starting sandbox…",
        running: "Sandboxed",
        failed: "Sandbox failed",
        removing: "Removing sandbox…",
        removed: "Sandbox removed",
        remove_failed: "Sandbox cleanup failed",
      };
      if (sbxLabel) sbxLabel.textContent = labels[cs] || "Sandboxed";
      const parts = [labels[cs] || "Docker sandbox"];
      if (s.container_image) parts.push(`image: ${s.container_image}`);
      if (s.container_id) parts.push(`container: ${String(s.container_id).slice(0, 12)}`);
      if (s.container_error) parts.push(`error: ${s.container_error}`);
      sbxEl.title = parts.join(" · ");
      if (moreSbxVal) moreSbxVal.textContent = labels[cs] || cs;
    } else {
      sbxEl.dataset.status = "";
      if (sbxLabel) sbxLabel.textContent = "";
      sbxEl.title = "";
      if (moreSbxVal) moreSbxVal.textContent = "";
    }
  }
  const endSbxNote = $("#g-end-sandbox-note");
  if (endSbxNote) endSbxNote.hidden = !s.container;
  const mgrProv = s.manager_provider || "claude";
  const mgrModel = s.manager_model || "claude-opus-5-5";
  const mgrThinking = s.manager_thinking ? ` (${s.manager_thinking})` : "";
  const moreModelVal = $("#g-more-model-val");
  if (moreModelVal) moreModelVal.textContent = `${mgrModel}${mgrThinking}`;
  const modelEl = $("#g-model");
  const pickerDot = $("#g-picker-dot");
  const pickerBtn = $("#g-picker-btn");
  const pill = $("#g-pill");
  const pillLabel = $("#g-pill-label");
  const typingEl = $("#g-typing");
  const stopBtn = $("#g-stop");
  if (archived) {
    closeCapPopover(false);
    document.title = `Grimm · ${s.title || s.repo} (ended)`;
    if (pill) {
      pill.dataset.state = "offline";
      pill.title = "This session has ended. Transcripts and roster are read-only.";
    }
    if (pickerDot) pickerDot.dataset.state = "offline";
    if (pickerBtn) pickerBtn.title = "Switch session · Ended";
    if (pillLabel) pillLabel.textContent = "Ended";
    if (modelEl) modelEl.textContent = "";
    if (typingEl) typingEl.hidden = true;
    if (stopBtn) stopBtn.hidden = true;
    const cur = $(`#g-items [data-id="${CSS.escape(lastAssistantID())}"] .g-md`);
    if (cur) cur.classList.remove("cursor");
    return;
  }
  document.title = `Grimm · ${s.title || s.repo}`;
  const rawState = s.manager_state || "offline";
  const st = S.optimisticWorking && rawState !== "working" ? "working" : rawState;
  if (pill) pill.dataset.state = st;
  if (pickerDot) pickerDot.dataset.state = st;
  const working = st === "working" || st === "starting";
  if (modelEl) {
    modelEl.textContent = ` · ${shortModelName(mgrModel, s.manager_thinking)}`;
  }
  const stateLabels: Record<string, string> = {
    idle: "Idle",
    working: "Working",
    starting: s.workspace_id ? "Warming up…" : "Worktree…",
    offline: s.manager_error ? "Error" : "Ready",
  };
  let label = stateLabels[st] || st;
  if (s.container && (s.container_status === "pending" || s.container_status === "creating")) label = "Starting sandbox…";
  if (st === "offline" && !s.workspace_id && !s.workspace_error) label = "Worktree…";
  if (s.workspace_error) label = "Worktree failed";
  if (s.container && s.container_status === "failed") label = "Sandbox failed";
  if (st === "working" && s.manager_turn_at) label += " · " + since(s.manager_turn_at);
  if (s.pending_updates && !working) label += ` · ${s.pending_updates} queued`;
  if (s.host_online === false) label += ` · ${s.host} offline`;
  if (pillLabel) pillLabel.textContent = label;
  if (pickerBtn) pickerBtn.title = `Switch session · ${label}`;
  const mgrAgent = s.manager_agent_id ? " · agent " + String(s.manager_agent_id).slice(0, 8) : "";
  const mgrTurns = s.manager_turns != null ? ` · ${s.manager_turns} turns` : "";
  if (pill) pill.title = `Manager: ${mgrProv}/${mgrModel}${mgrThinking}${s.manager_login ? " on " + s.manager_login : ""}${mgrAgent}${mgrTurns}${s.manager_error ? "\n" + s.manager_error : ""}`;
  if (typingEl) typingEl.hidden = !working;
  const typingLabel = $("#g-typing-label");
  if (typingLabel) typingLabel.textContent = st === "starting" ? "Warming up Grimm…" : "Grimm is working" + (s.manager_turn_at ? " · " + since(s.manager_turn_at) : "");
  if (stopBtn) stopBtn.hidden = st !== "working";
  const lastID = lastAssistantID();
  const curNode = lastID ? S.nodes.get(lastID) : null;
  const cur = curNode ? $(".g-md", curNode) : null;
  if (cur) cur.classList.toggle("cursor", st === "working");
  if (!working) flushAllMarkdown();
}

function openPicker(): void {
  const pop = $("#g-picker-pop"), btn = $("#g-picker-btn");
  if (!pop || !btn) return;
  closeCapPopover(false);
  pop.hidden = false;
  btn.setAttribute("aria-expanded", "true");
  if (matchMedia("(max-width: 780px)").matches) {
    const r = btn.getBoundingClientRect();
    const anchor = r.height > 0 ? r.bottom : ($(".g-bar")?.getBoundingClientRect().bottom || 40);
    pop.style.top = Math.round(anchor + 6) + "px";
  } else {
    pop.style.top = "";
  }
}
function closePicker(refocusBtn?: boolean): void {
  const pop = $("#g-picker-pop"), btn = $("#g-picker-btn");
  if (!pop || pop.hidden) return;
  pop.hidden = true;
  if (btn) {
    btn.setAttribute("aria-expanded", "false");
    if (refocusBtn) btn.focus();
  }
}

let endingSession = false;
let endCheckToken = 0;
let endWtTouched = false;
let endDiffFiles: GrimmWorktreeDiffFile[] = [];

function renderEndDiffFile(idx: number): void {
  const view = $("#g-end-diff-view");
  const filesBox = $("#g-end-diff-files");
  if (!view || !filesBox) return;
  const f = endDiffFiles[idx];
  if (!f) { view.innerHTML = ""; return; }
  $$(".g-end-diff-file", filesBox).forEach((b, i) => {
    b.classList.toggle("active", i === idx);
    b.setAttribute("aria-selected", i === idx ? "true" : "false");
  });
  const stats = f.binary ? '<span class="muted">binary</span>'
    : `${f.additions ? `<span class="g-stat-add">+${f.additions}</span>` : ""}${f.deletions ? `<span class="g-stat-del">−${f.deletions}</span>` : ""}`;
  let body = "";
  if (f.binary) {
    body = '<p class="muted small g-diff-note">Binary file — text diff not shown.</p>';
  } else if (f.diff) {
    body = `<pre class="g-diff-pre">${formatUnifiedDiff(f.diff)}</pre>${f.truncated ? '<p class="muted small g-diff-note">Diff truncated for preview.</p>' : ""}`;
  } else if (f.truncated) {
    body = '<p class="muted small g-diff-note">Diff omitted (preview size limit reached).</p>';
  } else {
    body = '<p class="muted small g-diff-note">Empty file or mode-only change.</p>';
  }
  view.innerHTML = `<div class="g-diff-head"><span class="g-dst st-${esc(f.status === "?" ? "u" : (f.status || "m").toLowerCase())}">${esc(f.status || "M")}</span><code class="g-diff-path">${esc(f.path)}</code><span class="g-diff-stats">${stats}</span></div>${body}`;
}
function renderEndDiff(files: GrimmWorktreeDiffFile[] | undefined): void {
  endDiffFiles = files || [];
  const box = $("#g-end-diff");
  const list = $("#g-end-diff-files");
  const modal = $("#g-end-modal");
  if (!box || !list) return;
  list.innerHTML = "";
  if (!endDiffFiles.length) {
    box.hidden = true;
    modal?.classList.remove("has-diff");
    return;
  }
  endDiffFiles.forEach((f, i) => {
    const stCls = f.status === "?" ? "u" : (f.status || "m").toLowerCase();
    const counts = f.binary ? '<span class="muted">bin</span>'
      : `${f.additions ? `<span class="g-stat-add">+${f.additions}</span>` : ""}${f.deletions ? `<span class="g-stat-del">−${f.deletions}</span>` : ""}`;
    const btn = el("button", "g-end-diff-file", `<span class="g-dst st-${esc(stCls)}">${esc(f.status || "M")}</span><span class="g-df-path">${esc(f.path)}</span><span class="g-df-counts">${counts}</span>`);
    btn.type = "button";
    btn.setAttribute("role", "tab");
    btn.setAttribute("aria-selected", i === 0 ? "true" : "false");
    btn.addEventListener("click", () => renderEndDiffFile(i));
    list.append(btn);
  });
  box.hidden = false;
  modal?.classList.add("has-diff");
  renderEndDiffFile(0);
}
function setEndWtStatus(state: string, text: string): void {
  const st = $("#g-end-wt-status");
  if (!st) return;
  st.dataset.state = state;
  st.textContent = text;
}
async function loadWorktreeDiff(token: number): Promise<void> {
  const chk = $<HTMLInputElement>("#g-end-delete-wt");
  const box = $("#g-end-diff");
  const modal = $("#g-end-modal");
  if (box) box.hidden = true;
  modal?.classList.remove("has-diff");
  endDiffFiles = [];
  if (chk) { chk.checked = false; chk.disabled = false; }

  setEndWtStatus("checking", "Checking worktree for uncommitted changes…");
  let req: Record<string, unknown>;
  try {
    req = await api("POST", `/api/grimm/sessions/${S.id}/worktree-diff`, {});
  } catch (e) {
    if (token !== endCheckToken) return;
    setEndWtStatus("warn", `Could not inspect worktree: ${errMsg(e)}. You can still end the session.`);
    return;
  }
  if (token !== endCheckToken) return;
  const cmdId = typeof req.commandId === "string" ? req.commandId : "";
  if (req.noWorkspace || !cmdId || !/^[0-9a-f-]{36}$/.test(cmdId)) {
    setEndWtStatus("none", "No git worktree has been created for this session yet.");
    if (chk) chk.disabled = true;
    return;
  }
  const deadline = Date.now() + 15000;
  while (Date.now() < deadline) {
    if (token !== endCheckToken) return;
    try {
      const rows = await sql(`SELECT status, result, error FROM commands WHERE id = '${cmdId}'`);
      if (token !== endCheckToken) return;
      const firstRow = rows[0] || [];
      const status = firstRow[0];
      const result = firstRow[1] as { worktreeDiff?: { error?: string; clean?: boolean; files?: GrimmWorktreeDiffFile[]; truncated?: boolean } } | null | undefined;
      const cmdErr = firstRow[2];
      if (status === "succeeded") {
        const wt = (result && result.worktreeDiff) || {};
        if (wt.error) {
          setEndWtStatus("warn", `Could not inspect worktree: ${wt.error}. You can still end the session.`);
          return;
        }
        if (wt.clean) {
          setEndWtStatus("clean", "Worktree is clean (no uncommitted changes).");
          if (chk && !endWtTouched) chk.checked = true;
          return;
        }
        const files = Array.isArray(wt.files) ? wt.files : [];
        const n = files.length;
        setEndWtStatus("dirty", `Worktree has ${n} uncommitted ${n === 1 ? "file" : "files"}${wt.truncated ? " (preview truncated)" : ""}.`);
        renderEndDiff(files);
        return;
      }
      if (status === "failed" || status === "expired") {
        setEndWtStatus("warn", `Could not inspect worktree (${String(cmdErr || status)}). You can still end the session.`);
        return;
      }
    } catch (e) {
      if (token !== endCheckToken) return;
      setEndWtStatus("warn", `Could not read worktree status: ${errMsg(e)}. You can still end the session.`);
      return;
    }
    await new Promise((ok) => setTimeout(ok, 350));
  }
  if (token !== endCheckToken) return;
  setEndWtStatus("warn", "Worktree check timed out (host may be offline). You can still end the session.");
}
function openEndDialog(): void {
  if (isArchived()) return;
  const dlg = $("#g-end-dialog");
  if (!dlg) return;
  closePicker(false);
  closeCapPopover(false);
  const live = S.session.live_workers ?? 0;
  const lead = $("#g-end-lead");
  if (lead) {
    lead.textContent = live === 0
      ? "Stops Grimm's turn (0 live workers), archives its Paseo agent, and removes this session from the active picker."
      : `Stops Grimm's turn and ${live} live ${live === 1 ? "worker" : "workers"}, archives their Paseo agents, and removes this session from the active picker.`;
  }
  const br = $("#g-end-branch");
  if (br) br.textContent = S.session.branch || "grimm/…";
  const errEl = $("#g-end-error"); if (errEl) errEl.textContent = "";
  endWtTouched = false;
  const token = ++endCheckToken;
  dlg.hidden = false;
  $("#g-end-cancel")?.focus();
  void loadWorktreeDiff(token);
}
function closeEndDialog(refocusBtn?: boolean): void {
  if (endingSession) return;
  const dlg = $("#g-end-dialog");
  if (!dlg || dlg.hidden) return;
  endCheckToken++;
  dlg.hidden = true;
  const errEl = $("#g-end-error"); if (errEl) errEl.textContent = "";
  if (refocusBtn) $("#g-end-session")?.focus();
}
async function confirmEndSession(): Promise<void> {
  if (endingSession) return;
  const err = $("#g-end-error");
  const confirmBtn = $<HTMLButtonElement>("#g-end-confirm");
  const cancelBtn = $<HTMLButtonElement>("#g-end-cancel");
  const chk = $<HTMLInputElement>("#g-end-delete-wt");
  if (err) err.textContent = "";
  endingSession = true;
  endCheckToken++;
  if (confirmBtn) { confirmBtn.disabled = true; confirmBtn.textContent = "Ending session…"; }
  if (cancelBtn) cancelBtn.disabled = true;
  if (chk) chk.disabled = true;
  try {
    const r = await api("POST", `/api/grimm/sessions/${S.id}/archive`, { deleteWorktree: !!(chk && chk.checked) });
    location.href = (typeof r.nextUrl === "string" && r.nextUrl) || "/";
  } catch (e) {
    if (err) err.textContent = errMsg(e);
    endingSession = false;
    if (confirmBtn) { confirmBtn.disabled = false; confirmBtn.textContent = "End session"; }
    if (cancelBtn) cancelBtn.disabled = false;
    if (chk && S.session.workspace_id) chk.disabled = false;
  }
}

let capSaving = false;
function capLimit(): number { return +(root?.dataset.capLimit || 0) || 100; }
function openCapPopover(): void {
  const pop = $("#g-cap-pop"), btn = $("#g-cap"), inp = $<HTMLInputElement>("#g-cap-input"), err = $("#g-cap-error");
  if (!pop || !btn || !inp) return;
  if (err) err.textContent = "";
  inp.value = String(S.session.max_workers || 20);
  pop.hidden = false;
  btn.setAttribute("aria-expanded", "true");
  if (matchMedia("(max-width: 780px)").matches) {
    const r = btn.getBoundingClientRect();
    const anchor = r.height > 0 ? r.bottom : ($(".g-bar")?.getBoundingClientRect().bottom || 40);
    pop.style.top = Math.round(anchor + 6) + "px";
  } else {
    pop.style.top = "";
  }
  inp.focus();
  inp.select();
}
function closeCapPopover(refocusBtn?: boolean): void {
  const pop = $("#g-cap-pop"), btn = $("#g-cap");
  if (!pop || pop.hidden) return;
  pop.hidden = true;
  if (btn) btn.setAttribute("aria-expanded", "false");
  const errEl = $("#g-cap-error"); if (errEl) errEl.textContent = "";
  if (refocusBtn && btn) btn.focus();
}
async function saveCapPopover(): Promise<void> {
  if (capSaving) return;
  const pop = $("#g-cap-pop"), inp = $<HTMLInputElement>("#g-cap-input"), err = $("#g-cap-error"), saveBtn = $<HTMLButtonElement>("#g-cap-save");
  if (!pop || pop.hidden || !inp) return;
  const limit = capLimit();
  const raw = inp.value.trim();
  const n = Number(raw);
  if (!raw || !Number.isInteger(n) || n < 1 || n > limit) {
    if (err) err.textContent = `Enter a whole number from 1 to ${limit}.`;
    return;
  }
  if (err) err.textContent = "";
  if (n === Number(S.session.max_workers)) {
    closeCapPopover(false);
    return;
  }
  capSaving = true;
  if (saveBtn) saveBtn.disabled = true;
  try {
    await api("PUT", `/api/grimm/sessions/${S.id}`, { maxWorkers: n });
    S.session.max_workers = n;
    renderSession();
    closeCapPopover(false);
    toast(`Worker cap set to ${n}.`);
  } catch (e) {
    if (err) err.textContent = errMsg(e);
  } finally {
    capSaving = false;
    if (saveBtn) saveBtn.disabled = false;
  }
}

// ---------- team ----------
function activityLine(w: GrimmWorker): string {
  const a = w.activity;
  if (!a || typeof a !== "object") return "";
  if (a.type === "tool_call") return describeTool(a).label;
  if (a.type === "reasoning") return "Thinking…";
  if (a.type === "assistant_message") return String(a.text || "").replace(/\s+/g, " ").slice(0, 200);
  return "";
}
function workerCard(w: GrimmWorker): HTMLDivElement {
  const status = w.status;
  const running = status === "running";
  const act = running ? activityLine(w) : "";
  const node = el("div", `g-card ${provClass(w.provider)}`, `<div class="g-card-top"><span class="g-card-name">${esc(w.name)}</span><span class="g-card-role">${esc(w.role)}</span><span class="g-status ${esc(status)}">${esc(status)}</span></div>
    <div class="g-card-spec"><span class="g-dot ${provClass(w.provider)}"></span>${esc(PROVIDER[w.provider] || w.provider)} · ${esc(w.model)} · ${esc(String(w.login || "").split("@")[0])}${running && w.turn_at ? ` · <span class="g-since" data-since="${esc(w.turn_at)}">${since(w.turn_at)}</span>` : ""}</div>
    ${act ? `<div class="g-card-act">${esc(act)}</div>` : ""}${w.task ? `<div class="g-card-task">${esc(w.task.replace(/\s+/g, " ").slice(0, 220))}</div>` : ""}`);
  node.dataset.worker = w.name;
  node.tabIndex = 0;
  node.setAttribute("role", "button");
  node.setAttribute("aria-label", `${w.name}, ${w.role}, ${status}`);
  return node;
}
// Worker trees: a worker with a hire budget can hire sub-workers (parent names who hired it; null
// is the manager). The live team renders as a tree, each worker's sub-workers indented under it in
// a collapsible .g-subtree.
const collapsedTrees = new Set<string>();
function liveChildrenOf(live: GrimmWorker[]): Map<string, GrimmWorker[]> {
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
function subtreeOf(kids: Map<string, GrimmWorker[]>, name: string): GrimmWorker[] {
  const out: GrimmWorker[] = [];
  const walk = (n: string): void => {
    for (const c of kids.get(n) || []) { out.push(c); walk(c.name); }
  };
  walk(name);
  return out;
}
function liveDescendants(name: string): GrimmWorker[] {
  return subtreeOf(liveChildrenOf(S.workers.filter((w) => w.status !== "archived")), name);
}
function workerNode(w: GrimmWorker, kids: Map<string, GrimmWorker[]>): HTMLDivElement {
  const node = el("div", "g-node");
  node.append(workerCard(w));
  const children = kids.get(w.name) || [];
  if (!children.length) return node;
  const all = subtreeOf(kids, w.name);
  const working = all.filter((c) => c.status === "running" || c.status === "starting").length;
  const open = !collapsedTrees.has(w.name);
  const btn = el("button", "g-subtree-toggle", `${open ? "▾" : "▸"} ${all.length} sub-worker${all.length === 1 ? "" : "s"} · ${working} working`);
  btn.type = "button";
  btn.setAttribute("aria-expanded", String(open));
  btn.addEventListener("click", (e) => {
    e.stopPropagation();
    if (collapsedTrees.has(w.name)) collapsedTrees.delete(w.name); else collapsedTrees.add(w.name);
    renderTeam();
  });
  node.append(btn);
  const sub = el("div", "g-subtree");
  sub.dataset.parent = w.name;
  sub.hidden = !open;
  for (const c of children) sub.append(workerNode(c, kids));
  node.append(sub);
  return node;
}
function renderTeam(): void {
  const live = S.workers.filter((w) => w.status !== "archived");
  const arch = S.workers.filter((w) => w.status === "archived");
  const r = $("#g-roster");
  if (r) {
    r.innerHTML = "";
    if (!live.length) r.append(el("p", "muted small", arch.length ? "No active workers. Archived ones are below." : "No workers yet. Grimm hires them when it needs them."));
    const kids = liveChildrenOf(live);
    for (const w of kids.get("") || []) r.append(workerNode(w, kids));
  }
  const archWrap = $("#g-archived"); if (archWrap) archWrap.hidden = !arch.length;
  const archCount = $("#g-archived-count"); if (archCount) archCount.textContent = `(${arch.length})`;
  const ra = $("#g-roster-archived");
  if (ra) {
    ra.innerHTML = "";
    arch.forEach((w) => ra.append(workerCard(w)));
  }
  const working = live.filter((w) => w.status === "running" || w.status === "starting").length;
  const nested = live.filter((w) => w.parent && live.some((p) => p.name === w.parent)).length;
  const teamSummary = $("#g-team-summary");
  if (teamSummary) teamSummary.textContent = live.length ? `${working} working · ${live.length - working} idle${nested ? ` · ${nested} sub-worker${nested === 1 ? "" : "s"}` : ""}` : "";
  const teamCount = $("#g-team-count");
  if (teamCount) teamCount.textContent = live.length ? String(live.length) : "";
  if (S.focus) renderFocusHead();
}

// ---------- plans ----------
function renderQuota(): void {
  const list = $("#g-quota");
  if (!list) return;
  const cands = S.quota || [];
  if (!cands.length) { list.innerHTML = '<p class="muted small">No plans on this host: add models to a model group on <a href="/usage">Plans</a>.</p>'; return; }
  list.innerHTML = "";
  let shown = false;
  for (const c of cands) {
    const next = !!(c.eligible && !shown); if (next) shown = true;
    const rem = c.remaining_pct == null ? null : +c.remaining_pct;
    const exp = c.expected_remaining_pct == null ? null : +c.expected_remaining_pct;
    const prov = PROVIDER[c.provider] || c.provider;
    const mod = shortModelName(c.model, "").replace(/-(medium|high|low|max|minimal)$/i, "");
    const acctShort = String(c.login || "").split("@")[0] ?? "";
    const scorePart = c.eligible
      ? `score ${c.score == null ? "n/a" : (c.score >= 0 ? "+" : "") + (+c.score).toFixed(1)}${c.spread_penalty ? ` (−${(+c.spread_penalty).toFixed(0)} spread)` : ""}${c.live_workers ? ` · ${c.live_workers} hired` : ""}`
      : (c.reason || "ineligible");
    const tip = `${prov} · ${c.model}${c.thinking ? " (" + c.thinking + ")" : ""} · ${c.login} · ${c.long_window}\nRemaining ${rem == null ? "n/a" : rem.toFixed(0) + "%"}${exp == null ? "" : " (pace " + exp.toFixed(0) + "%)"} · ${scorePart}`;
    const tail = c.eligible
      ? (acctShort ? ` <span class="g-q-sub">${esc(acctShort)}</span>` : "")
      : ` <span class="why">${esc(shortPlanReason(c.reason))}</span>`;
    const node = el("div", `g-q g-qrow ${provClass(c.provider)}${next ? " next" : ""}${c.eligible ? "" : " skip"}`,
      `<span class="g-dot"></span>` +
      `<span class="g-q-nm">${esc(prov)} · ${esc(mod)}${next ? '<span class="g-next">NEXT</span>' : ""}${tail}</span>` +
      `<span class="g-bar-meter"><i style="width:${Math.max(0, Math.min(100, rem ?? 0))}%"></i>${exp == null ? "" : `<b style="left:calc(${Math.max(0, Math.min(100, exp))}% - 1px)"></b>`}</span>` +
      `<span class="g-pct">${rem == null ? "n/a" : rem.toFixed(0) + "%"}</span>`);
    node.title = tip;
    list.append(node);
  }
  const topElig = cands.find((c) => c.eligible && c.remaining_pct != null);
  const moreQuotaVal = $("#g-more-quota-val");
  if (moreQuotaVal) moreQuotaVal.textContent = topElig ? `${Number(topElig.remaining_pct).toFixed(0)}% rem` : "";
  const quotaMeta = $("#g-quota-meta");
  if (quotaMeta) quotaMeta.textContent = `${S.session.host || "host"} · ${shortTime(new Date().toISOString())} · hover a row for score and account`;
}

// ---------- directives, bus ----------
function renderDirectives(): void {
  const ol = $("#g-directives");
  if (!ol) return;
  ol.innerHTML = "";
  const moreDirVal = $("#g-more-directives-val");
  if (moreDirVal) moreDirVal.textContent = S.directives.length ? String(S.directives.length) : "";
  const archived = isArchived();
  for (const d of S.directives) {
    const li = el("li"); li.value = d.seq; li.textContent = d.text;
    if (!archived) {
      const b = el("button", "", "×"); b.type = "button"; b.title = `Remove directive ${d.seq}`; b.setAttribute("aria-label", `Remove directive ${d.seq}`);
      b.addEventListener("click", async () => {
        if (!confirm(`Remove directive ${d.seq}?\n\n${d.text}`)) return;
        try { await api("DELETE", `/api/grimm/sessions/${S.id}/directives/${d.seq}`); } catch (e) { toast(errMsg(e), true); }
      });
      li.append(b);
    }
    ol.append(li);
  }
}
function busLi(m: GrimmBusMessage, openSet?: Set<string | number>): HTMLLIElement {
  const raw = String(m.body || "");
  const isLong = raw.length > 320 || raw.split("\n").length > 6;
  const isOpen = !!(isLong && openSet && openSet.has(m.id));
  const senderHTML = workerByName(m.sender) ? chipHTML(m.sender) : `<b>${esc(m.sender)}</b>`;
  const recipHTML = workerByName(m.recipient) ? chipHTML(m.recipient) : `<b>${esc(m.recipient)}</b>`;
  const li = el("li", `k-${esc(m.kind)}${isLong ? " is-clamped" : ""}${isOpen ? " open" : ""}`,
    `<div class="route">${senderHTML} <span class="g-bus-arrow" aria-hidden="true">→</span> ${recipHTML}<span class="kind">${esc(m.kind)}</span><time class="g-bus-time">${shortTime(m.created_at)}</time></div>` +
    `<div class="body g-md g-md-compact">${md(raw, knownNames())}</div>` +
    (isLong ? `<button type="button" class="g-bus-more">${isOpen ? "Show less" : "Show more"}</button>` : ""));
  const syncMore = (): void => {
    const btn = $(".g-bus-more", li);
    if (btn) btn.textContent = li.classList.contains("open") ? "Show less" : "Show more";
  };
  li.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    if (target && typeof target.closest === "function") {
      if (target.closest("a, pre, code, .g-wchip")) return;
      if (target.closest("button") && !target.closest(".g-bus-more")) return;
    }
    if (!isLong) return;
    const nowOpen = li.classList.toggle("open");
    if (openSet) { if (nowOpen) openSet.add(m.id); else openSet.delete(m.id); }
    syncMore();
  });
  return li;
}
function syncBusSysToggle(): void {
  const ul = $("#g-bus");
  const btn = $("#g-bus-sys-toggle");
  if (!ul || !btn) return;
  const sysCount = S.bus.filter((m) => m.kind === "system").length;
  btn.hidden = sysCount === 0;
  const showing = ul.classList.contains("show-system");
  btn.setAttribute("aria-pressed", showing ? "true" : "false");
  btn.textContent = showing ? `Hide system (${sysCount})` : `Show system (${sysCount})`;
}
function addBus(items: GrimmBusMessage[]): void {
  const ul = $("#g-bus");
  if (!ul) return;
  const stick = ul.scrollHeight - ul.scrollTop - ul.clientHeight < 60;
  for (const m of items) {
    if (S.bus.some((x) => x.id === m.id)) continue;
    S.bus.push(m); ul.append(busLi(m));
  }
  while (S.bus.length > 300) { S.bus.shift(); (ul.firstChild as ChildNode | null)?.remove(); }
  syncBusSysToggle();
  if (stick) ul.scrollTop = ul.scrollHeight;
  if (S.focus && S.focusTab === "updates") renderFocusBody();
}

// ---------- worker focus ----------
function closeFocusMenu(): void {
  const pop = $("#g-focus-more-pop"), btn = $("#g-focus-more-btn");
  if (pop) pop.hidden = true;
  if (btn) btn.setAttribute("aria-expanded", "false");
}
function openFocus(name: string): void {
  if (!workerByName(name)) return;
  if (S.focus !== name) { S.focusEntries = new Map(); S.focusWorker = null; }
  S.focus = name;
  const focusEl = $("#g-focus"); if (focusEl) focusEl.hidden = false;
  closeFocusMenu();
  if (matchMedia("(max-width: 780px)").matches) setTab("team");
  setFocusTab("updates");
  renderFocusHead();
  if (S.focusReconnectTimer) { clearTimeout(S.focusReconnectTimer); S.focusReconnectTimer = null; }
  if (S.focusES) S.focusES.close();
  const es = new EventSource(`/api/grimm/sessions/${S.id}/workers/${encodeURIComponent(name)}/stream`);
  S.focusES = es;
  es.onopen = () => { S.focusReconnectDelay = 1000; };
  es.onerror = () => {
    if (S.focusES !== es || S.focus !== name) return;
    if (es.readyState === 2) {
      const delay = S.focusReconnectDelay;
      S.focusReconnectDelay = Math.min(S.focusReconnectDelay * 2, 15000);
      if (S.focusReconnectTimer) clearTimeout(S.focusReconnectTimer);
      S.focusReconnectTimer = setTimeout(() => {
        S.focusReconnectTimer = null;
        if (S.focus === name) openFocus(name);
      }, delay);
    }
  };
  es.addEventListener("worker", (e) => { S.focusWorker = JSON.parse((e as MessageEvent<string>).data) as GrimmWorker; if (S.focusTab !== "log") renderFocusBody(); });
  es.addEventListener("entries", (e) => {
    const d = JSON.parse((e as MessageEvent<string>).data) as { reset?: boolean; items: GrimmLogEntry[] };
    if (d.reset) S.focusEntries = new Map();
    for (const x of d.items) S.focusEntries.set(x.seq_start, x);
    if (S.focusTab === "log") renderFocusBody();
  });
  const card = document.querySelector<HTMLElement>(`.g-card[data-worker="${CSS.escape(name)}"]`);
  if (card) { card.classList.remove("flash"); void card.offsetWidth; card.classList.add("flash"); }
  if (!matchMedia("(pointer: coarse)").matches) $("#g-focus-input")?.focus({ preventScroll: true });
}
function closeFocus(): void {
  S.focus = null;
  const focusEl = $("#g-focus"); if (focusEl) focusEl.hidden = true;
  if (S.focusReconnectTimer) { clearTimeout(S.focusReconnectTimer); S.focusReconnectTimer = null; }
  closeFocusMenu();
  if (S.focusES) { S.focusES.close(); S.focusES = null; }
}
function renderFocusHead(): void {
  const w = workerByName(S.focus);
  if (!w) return;
  const archived = isArchived();
  const focusName = $("#g-focus-name"); if (focusName) focusName.textContent = w.name;
  const focusSub = $("#g-focus-sub"); if (focusSub) focusSub.textContent = `${w.role} · ${PROVIDER[w.provider] || w.provider} ${w.model} · ${w.login}`;
  const pill = $("#g-focus-status"); if (pill) { pill.className = `g-status ${w.status}`; pill.textContent = w.status; }
  const focusId = $("#g-focus-id"); if (focusId) focusId.textContent = w.agent_id ? w.agent_id.slice(0, 8) : "—";
  const focusForm = $("#g-focus-form"); if (focusForm) focusForm.hidden = archived;
  const focusStop = $<HTMLButtonElement>("#g-focus-stop");
  if (focusStop) { focusStop.hidden = archived; focusStop.disabled = archived || w.status !== "running"; }
  const focusArchive = $<HTMLButtonElement>("#g-focus-archive");
  if (focusArchive) { focusArchive.hidden = archived; focusArchive.disabled = archived || w.status === "archived"; }
}
function setFocusTab(tab: string): void {
  S.focusTab = tab;
  $$<HTMLButtonElement>("#g-focus-tabs button").forEach((b) => b.classList.toggle("active", b.dataset.ftab === tab));
  renderFocusBody(true);
}
function logEntryNode(e: GrimmLogEntry, focusName: string | null): HTMLElement {
  const it = e.item || {};
  const names = knownNames();
  const logKey = `${focusName || ""}:${e.seq_start}`;
  if (e.kind === "assistant_message") {
    return el("div", "g-log-entry g-log-msg g-md g-md-compact", md(e.text || "", names));
  }
  if (e.kind === "user_message") {
    return el("div", "g-log-entry g-log-user", `<div class="g-log-tag">Message</div><div class="g-md g-md-compact">${md(e.text || "", names)}</div>`);
  }
  if (e.kind === "tool_call") {
    const d = describeTool(it);
    const what = d.info.command || d.info.detail.filePath || d.info.detail.query || "";
    const failed = d.info.status === "failed";
    const summary = `${failed ? "✕ " : ""}${d.label || d.info.name}`;
    const det = el("details", `g-log-entry g-log-tool${failed ? " is-err" : ""}`,
      `<summary><span class="g-log-tool-name">${esc(summary)}</span></summary>` +
      `<div class="g-log-tool-body">${what ? `<pre class="cmd">${esc(what)}</pre>` : ""}${d.info.output ? `<pre>${esc(d.info.output)}</pre>` : ""}</div>`);
    if (S.focusLogOpen.has(logKey)) det.open = true;
    det.addEventListener("toggle", () => { if (det.open) S.focusLogOpen.add(logKey); else S.focusLogOpen.delete(logKey); });
    return det;
  }
  if (e.kind === "reasoning") {
    const full = String(e.text || "").trim();
    const first = (full.split("\n")[0] ?? "").slice(0, 120) || "…";
    const det = el("details", "g-log-entry g-log-think", `<summary>Thinking: ${esc(first)}</summary><pre>${esc(full)}</pre>`);
    if (S.focusLogOpen.has(logKey)) det.open = true;
    det.addEventListener("toggle", () => { if (det.open) S.focusLogOpen.add(logKey); else S.focusLogOpen.delete(logKey); });
    return det;
  }
  return el("div", "g-log-entry g-log-think", `[${esc(e.kind)}]`);
}
function renderFocusBody(jump?: boolean): void {
  const body = $("#g-focus-body");
  if (!body) return;
  const w: Partial<GrimmWorker> = S.focusWorker || workerByName(S.focus) || {};
  const stick = jump || body.scrollHeight - body.scrollTop - body.clientHeight < 80;
  if (S.focusTab === "log") {
    const entries = [...S.focusEntries.values()].sort((a, b) => a.seq_start - b.seq_start);
    body.innerHTML = "";
    if (!entries.length) {
      body.append(el("p", "muted", w.agent_id ? "No activity yet." : "Starting…"));
    } else {
      const list = el("div", "g-log-list");
      entries.forEach((e) => list.append(logEntryNode(e, S.focus)));
      body.append(list);
    }
    if (stick) body.scrollTop = body.scrollHeight;
    return;
  }
  // Updates tab: collapsible Task & plan + rich final reply + rich worker bus messages.
  body.innerHTML = "";
  const taskDet = el("details", "g-focus-task",
    `<summary>Task &amp; plan</summary><div class="g-focus-task-body"><div class="g-md g-md-compact">${md(w.task || "No task recorded.", knownNames())}</div>` +
    `<p class="muted small">Hired ${esc(shortTime(w.created_at))} · ${esc(w.provider || "")}/${esc(w.model || "")} · plan ${esc(w.login || "")} (${esc(w.long_window || "")})${w.score == null ? "" : ` · score ${(+w.score).toFixed(1)}`}</p></div>`);
  const wName = w.name || "";
  if (S.focusTaskOpen.get(wName)) taskDet.open = true;
  taskDet.addEventListener("toggle", () => S.focusTaskOpen.set(wName, taskDet.open));
  body.append(taskDet);
  if (w.last_response) {
    const replyBox = el("div", "g-focus-reply", `<div class="g-focus-sec-label">Latest reply</div><div class="g-md g-md-compact">${md(w.last_response, knownNames())}</div>`);
    body.append(replyBox);
  }
  const mine = S.bus.filter((m) => (m.sender === w.name || m.recipient === w.name || m.recipient === "all") && m.kind !== "system");
  if (mine.length) {
    const sec = el("div", "g-focus-bus-sec", `<div class="g-focus-sec-label">Updates (${mine.length})</div>`);
    const ul = el("ul", "g-bus");
    mine.forEach((m) => ul.append(busLi(m, S.focusBusOpen)));
    sec.append(ul);
    body.append(sec);
  } else if (!w.last_response) {
    body.append(el("p", "muted small", "No updates or final reply yet. Switch to Log for live activity."));
  }
  if (jump) body.scrollTop = 0;
}

function openSheet(which: string): void {
  if (!root) return;
  root.dataset.sheet = which;
  const bd = $("#g-sheet-backdrop");
  if (bd) bd.hidden = false;
  const title = $("#g-sheet-title");
  if (title) title.textContent = which === "directives" ? "Standing directives" : "Plans & Quota";
  const closeBtn = $("#g-sheet-close");
  if (closeBtn) closeBtn.focus();
}
function closeSheet(): void {
  if (!root || !root.dataset.sheet) return;
  delete root.dataset.sheet;
  const bd = $("#g-sheet-backdrop");
  if (bd) bd.hidden = true;
}

function setTab(tab: string): void {
  if (root) root.dataset.tab = tab;
  $$<HTMLButtonElement>("#g-tabs button").forEach((b) => b.classList.toggle("active", b.dataset.tab === tab));
}

// Update relative timestamps in place every 1s without rebuilding the #g-roster DOM.
function tickTimes(): void {
  renderSession();
  const roster = $("#g-roster");
  if (!roster) return;
  for (const span of $$(".g-since[data-since]", roster)) {
    const t = since((span as HTMLElement).dataset.since);
    if (span.textContent !== t) span.textContent = t;
  }
}

// ---------- the stream ----------
function scheduleReconnect(): void {
  if (S.reconnectTimer) return;
  const delay = S.reconnectDelay;
  S.reconnectDelay = Math.min(S.reconnectDelay * 2, 15000);
  S.reconnectTimer = setTimeout(() => {
    S.reconnectTimer = null;
    connect(S.lastEventId);
  }, delay);
}
let reconcileInFlight = false;
let reconcileQueued = false;
async function reconcileThread(): Promise<void> {
  if (!S.id || S.detached) return;
  if (reconcileInFlight) { reconcileQueued = true; return; }
  reconcileInFlight = true;
  try {
    const sid = sqlText(S.id);
    const assistantIds: string[] = [];
    for (const [id, it] of S.items) {
      if (it && it.kind === "assistant_message" && /^[mt][0-9.]+$/.test(id)) {
        assistantIds.push(id);
      }
    }
    const idClause = assistantIds.length
      ? ` OR (t.kind = 'assistant_message' AND t.item_id IN (${assistantIds.map(sqlText).join(",")}))`
      : "";
    const q = `SELECT to_jsonb(t) FROM grimm_thread t WHERE t.session_id = ${sid} AND (` +
      `(t.kind = 'assistant_message' AND t.at >= coalesce((SELECT max(h.at) FROM grimm_thread h WHERE h.session_id = ${sid} AND h.kind = 'human'), '-infinity'::timestamptz))` +
      idClause +
      ` OR t.item_id IN (SELECT r.item_id FROM grimm_thread r WHERE r.session_id = ${sid} ORDER BY r.at DESC, r.item_id DESC LIMIT 50)` +
      `) ORDER BY t.at, t.item_id`;
    const rows = await sql(q);
    if (rows && rows.length) {
      const items = rows.map((r) => r[0] as GrimmThreadItem | null | undefined).filter((x): x is GrimmThreadItem => Boolean(x));
      upsertItems(items, false);
      if (!managerWorking()) flushAllMarkdown();
    }
  } catch (_) {
    // Ignore transient network errors; next reconnect/visibility/event will retry.
  } finally {
    reconcileInFlight = false;
    if (reconcileQueued) { reconcileQueued = false; void reconcileThread(); }
  }
}

function connect(resumeId?: string): void {
  if (S.reconnectTimer) { clearTimeout(S.reconnectTimer); S.reconnectTimer = null; }
  if (S.es) { S.es.close(); S.es = null; }
  const qs = resumeId ? `?lastEventId=${encodeURIComponent(resumeId)}` : "";
  const es = new EventSource(`/api/grimm/sessions/${S.id}/stream${qs}`);
  S.es = es;
  const hdrBar = $(".g-bar");
  const track = (e: Event): void => {
    const me = e as MessageEvent<string>;
    if (me && me.lastEventId) S.lastEventId = me.lastEventId;
  };
  let openedOnce = false;
  es.onopen = () => {
    S.reconnectDelay = 1000;
    if (hdrBar) hdrBar.classList.remove("is-disconnected");
    if (openedOnce || (resumeId && S.items.size > 0)) {
      void reconcileThread();
    }
    openedOnce = true;
  };
  es.onerror = () => {
    if (S.es !== es) return;
    if (hdrBar) hdrBar.classList.add("is-disconnected");
    // EventSource permanently closes (readyState === 2) on 502/503/504 during a deploy;
    // reconnect automatically with backoff, preserving S.lastEventId so nothing is duplicated or lost.
    if (es.readyState === 2) {
      scheduleReconnect();
    }
  };
  es.addEventListener("state", (e) => {
    track(e);
    const d = JSON.parse((e as MessageEvent<string>).data) as {
      session: GrimmSession;
      workers: GrimmWorker[];
      directives: GrimmDirective[];
      quota: GrimmQuotaCandidate[];
    };
    const was = S.session.manager_state;
    const wasWorking = was === "working" || was === "starting" || S.optimisticWorking;
    const before = knownNames().join(",");
    const beforeBase = S.session.worktree || S.session.repo || "";
    S.session = d.session; S.workers = d.workers; S.directives = d.directives; S.quota = d.quota;
    const afterBase = S.session.worktree || S.session.repo || "";
    if (S.optimisticWorking) {
      if (S.session.manager_state === "working" || S.session.manager_state === "starting" || (!sending && S.optimistic.size === 0)) {
        S.optimisticWorking = false;
      }
    }
    if (knownNames().join(",") !== before || afterBase !== beforeBase) {
      for (const it of S.items.values()) {
        if (it.kind !== "assistant_message" && it.kind !== "tool_call" && it.kind !== "update" && it.kind !== "notice") continue;
        const node = S.nodes.get(it.item_id);
        if (node) {
          const fresh = renderItem(it, it.item_id === lastAssistantID());
          node.replaceWith(fresh);
          S.nodes.set(it.item_id, fresh);
        }
      }
      if (afterBase !== beforeBase && S.bus.length) {
        const ul = $("#g-bus");
        if (ul) {
          ul.innerHTML = "";
          S.bus.forEach((m) => ul.append(busLi(m)));
        }
      }
    }
    renderSession(); renderTeam(); renderQuota(); renderDirectives();
    if (was !== S.session.manager_state) upsertItems([], false);
    if (wasWorking && !managerWorking()) {
      flushAllMarkdown();
      void reconcileThread();
    }
    S.gotState = true;
    finishInitialPin();
  });
  es.addEventListener("thread", (e) => {
    track(e);
    const d = JSON.parse((e as MessageEvent<string>).data) as {
      items?: GrimmThreadItem[];
      deltas?: GrimmThreadDelta[];
      reset?: boolean;
      more?: boolean;
      before?: string;
    };
    if (S.detached) {
      if (!d.reset && d.items && d.items.length) {
        S.unseen += d.items.length;
        syncNewPill();
      }
      S.gotThread = true;
      finishInitialPin();
      return;
    }
    if ((d.items && d.items.length) || d.reset) {
      if (d.reset && S.ready && !S.pinned && S.items.size > 0) {
        const incoming = d.items || [];
        const snap = captureThreadAnchor();
        const prevIds = new Set(S.items.keys());
        const earliest = incoming.length
          ? incoming.reduce((min, cur) => (compareThreadItem(cur, min) < 0 ? cur : min), incoming[0]!)
          : null;
        const kept: GrimmThreadItem[] = [];
        if (earliest) {
          for (const id of S.order) {
            if (S.optimistic.has(id)) continue;
            const it = S.items.get(id);
            if (it && compareThreadItem(it, earliest) < 0) kept.push(it);
          }
        }
        if (kept.length === 0) {
          S.older = !!d.more;
          S.beforeCursor = d.before || "";
          const olderBtn = $("#g-older");
          if (olderBtn) olderBtn.hidden = !S.older;
        }
        applyResetKeepingPlace(kept, incoming, prevIds);
        restoreThreadAnchor(snap, true);
      } else {
        upsertItems(d.items || [], d.reset);
        if (d.reset) {
          S.older = !!d.more;
          S.beforeCursor = d.before || "";
          const olderBtn = $("#g-older");
          if (olderBtn) olderBtn.hidden = !S.older;
        }
      }
    }
    if (d.deltas && d.deltas.length) {
      applyDeltas(d.deltas);
    }
    S.gotThread = true;
    finishInitialPin();
  });
  es.addEventListener("bus", (e) => {
    track(e);
    const d = JSON.parse((e as MessageEvent<string>).data) as { items?: GrimmBusMessage[] };
    addBus(d.items || []);
  });
  // The page no longer shows the activity feed; still track its ids so a reconnect resumes cleanly.
  es.addEventListener("activity", track);
  es.addEventListener("workflow_runs", (e) => {
    track(e);
    if (window.grimmRuns) window.grimmRuns.update(JSON.parse((e as MessageEvent<string>).data).items || []);
  });
  es.addEventListener("host_resources", (e) => {
    track(e);
    document.dispatchEvent(new CustomEvent("grimm:host-resources", { detail: JSON.parse((e as MessageEvent<string>).data) }));
  });
}

// ---------- composer & inline attachment drafts ----------
const MAX_ATTACHMENTS = 8;
const MAX_FILE_BYTES = 4 * 1024 * 1024;
const MAX_TOTAL_BYTES = 8 * 1024 * 1024;
const drafts: DraftAttachment[] = [];
let checking = 0;
let sending = false;

function draftStorageKey(): string { return S.id ? `grimm:draft:${S.id}` : ""; }
function saveTextDraft(val: string): void {
  try {
    const k = draftStorageKey();
    if (!k) return;
    if (val) sessionStorage.setItem(k, val); else sessionStorage.removeItem(k);
  } catch (_) { /* ignore storage quota/privacy errors */ }
}
function loadTextDraft(): string {
  try {
    const k = draftStorageKey();
    return k ? (sessionStorage.getItem(k) || "") : "";
  } catch (_) { return ""; }
}

function attachStatus(msg: string, isError?: boolean): void {
  const s = $("#g-attach-status");
  if (!s) return;
  s.textContent = msg || "";
  s.classList.toggle("is-error", !!isError);
}
function showAttachCount(): void {
  const n = drafts.length;
  if (!n) { attachStatus(""); return; }
  const noun = drafts.every((d) => d.isImage) ? (n === 1 ? "image" : "images") : (n === 1 ? "file" : "files");
  attachStatus(`${n} ${noun} ready · ${MAX_ATTACHMENTS} max per message`);
}
function fileBadge(name: string): string {
  const dot = name.lastIndexOf(".");
  const ext = dot > 0 ? name.slice(dot + 1).replace(/[^a-zA-Z0-9]/g, "").toUpperCase().slice(0, 4) : "";
  return ext || "FILE";
}
function fileLabel(file: File, detectedType: string): string {
  const raw = (file.name || "").trim();
  if (raw) return raw;
  const extMap: Record<string, string> = { "image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp" };
  const ext = extMap[detectedType || file.type];
  return ext ? `pasted-image.${ext}` : "pasted-file";
}
async function detectImageType(file: File): Promise<string> {
  try {
    const header = new Uint8Array(await file.slice(0, 12).arrayBuffer());
    const at = (off: number, ...bytes: number[]): boolean => bytes.every((b, i) => header[off + i] === b);
    if (at(0, 0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a)) return "image/png";
    if (at(0, 0xff, 0xd8, 0xff)) return "image/jpeg";
    if (at(0, 0x47, 0x49, 0x46, 0x38) && (header[4] === 0x37 || header[4] === 0x39) && header[5] === 0x61) return "image/gif";
    if (at(0, 0x52, 0x49, 0x46, 0x46) && at(8, 0x57, 0x45, 0x42, 0x50)) return "image/webp";
  } catch (_) { /* unreadable */ }
  return "";
}
function renderDrafts(): void {
  const list = $("#g-attach-drafts");
  if (!list) return;
  list.hidden = !drafts.length;
  list.replaceChildren();
  drafts.forEach((d, i) => {
    const li = el("li", "g-attach-draft"); li.title = d.name;
    if (d.isImage && d.preview) {
      const img = el("img"); img.src = d.preview; img.alt = d.name;
      li.append(img);
    } else {
      const box = el("div", "g-attach-draft-file", `<b>${esc(fileBadge(d.name))}</b><span>${esc(d.name)}</span>`);
      li.append(box);
    }
    const rm = el("button", "g-draft-remove", "×");
    rm.type = "button"; rm.disabled = sending;
    rm.setAttribute("aria-label", `Remove ${d.name}`);
    rm.addEventListener("click", () => {
      if (sending) return;
      if (d.preview) URL.revokeObjectURL(d.preview);
      drafts.splice(i, 1);
      renderDrafts();
      showAttachCount();
      const buttons = $$<HTMLButtonElement>(".g-draft-remove", list);
      (buttons[Math.min(i, buttons.length - 1)] || $("#g-attach-btn"))?.focus();
    });
    li.append(rm);
    list.append(li);
  });
  syncComposerState();
}
async function addFiles(fileList: FileList | File[] | null | undefined): Promise<void> {
  const incoming = Array.from(fileList || []);
  if (sending || !incoming.length) return;
  checking++;
  const sendBtn = $<HTMLButtonElement>("#g-send");
  if (sendBtn) sendBtn.disabled = true;
  const errors = new Set<string>();
  try {
    for (const file of incoming) {
      if (drafts.length >= MAX_ATTACHMENTS) {
        errors.add(`Attach at most ${MAX_ATTACHMENTS} files per message.`);
        break;
      }
      if (!file.size || file.size > MAX_FILE_BYTES) {
        errors.add("Files must be nonempty and 4 MiB or smaller.");
        continue;
      }
      const total = drafts.reduce((sum, d) => sum + d.file.size, 0);
      if (total + file.size > MAX_TOTAL_BYTES) {
        errors.add("Total attachments must be 8 MiB or smaller.");
        continue;
      }
      const imgType = await detectImageType(file);
      const isImage = !!imgType;
      const name = fileLabel(file, imgType);
      const preview = isImage ? URL.createObjectURL(file.type === imgType ? file : file.slice(0, file.size, imgType)) : "";
      drafts.push({ file, name, isImage, preview, reference: null });
    }
    renderDrafts();
    if (errors.size) attachStatus(`${drafts.length} ready. ${[...errors].join(" ")}`, true);
    else showAttachCount();
  } finally {
    if (sendBtn) sendBtn.disabled = --checking > 0;
    else checking--;
  }
}
function readFileBase64(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onerror = () => reject(new Error("Could not read file."));
    reader.onload = () => resolve(String(reader.result || "").split(",")[1] || "");
    reader.readAsDataURL(file);
  });
}
async function uploadDrafts(rawText: string, list: DraftAttachment[]): Promise<string> {
  if (!list.length) return rawText;
  const todo = list.filter((d) => !d.reference);
  if (todo.length) {
    attachStatus(todo.length === 1 ? `Uploading ${todo[0]?.isImage ? "image" : "file"}…` : `Uploading ${todo.length} files…`);
    await Promise.all(todo.map(async (d) => {
      const data = await readFileBase64(d.file);
      const res = await api("POST", "/api/attachments", { name: d.name, data });
      d.reference = typeof res.reference === "string" ? res.reference : "";
    }));
  }
  const heading = list.every((d) => d.isImage) ? "Attached images:" : "Attached files:";
  return (rawText ? rawText + "\n\n" : "") + heading + "\n" + list.map((d) => d.reference).join("\n");
}
function setSending(active: boolean): void {
  sending = active;
  const sendBtn = $<HTMLButtonElement>("#g-send"); if (sendBtn) sendBtn.disabled = active || checking > 0;
  const attachBtn = $<HTMLButtonElement>("#g-attach-btn"); if (attachBtn) attachBtn.disabled = active;
  const mic = $<HTMLButtonElement>("#dictate");
  if (mic) mic.disabled = active;
  const input = $<HTMLTextAreaElement>("#g-input"); if (input) input.readOnly = active;
  const draftsList = $("#g-attach-drafts");
  if (draftsList) $$<HTMLButtonElement>(".g-draft-remove", draftsList).forEach((b) => { b.disabled = active; });
}

function syncComposerState(): void {
  const composer = $("#g-composer");
  const input = $<HTMLTextAreaElement>("#g-input");
  if (!composer || !input) return;
  const has = input.value.trim().length > 0 || drafts.length > 0;
  composer.classList.toggle("has-draft", has);
}
function autosize(): void {
  const t = $<HTMLTextAreaElement>("#g-input");
  if (!t) return;
  t.style.height = "auto";
  t.style.height = Math.min(216, t.scrollHeight) + "px";
  syncComposerState();
}
function dropOptimistic(cid: string): void {
  if (!cid) return;
  S.optimistic.delete(cid);
  S.items.delete(cid);
  const idx = S.order.indexOf(cid);
  if (idx >= 0) S.order.splice(idx, 1);
  const oldNode = S.nodes.get(cid);
  if (oldNode) { oldNode.remove(); S.nodes.delete(cid); }
  const emptyEl = $("#g-empty"); if (emptyEl) emptyEl.hidden = S.items.size > 0;
}
function addOptimistic(raw: string): string {
  const cid = `pending-${++nextClientId}`;
  const item: GrimmThreadItem = { item_id: cid, at: new Date().toISOString(), kind: "human", sender: "human", body: raw, data: { clientId: cid }, delivered_at: null };
  S.optimistic.set(cid, item);
  if (S.session.manager_state !== "working" && S.session.manager_state !== "starting") S.optimisticWorking = true;
  upsertItems([item], false);
  renderSession();
  return cid;
}
function reconcileSentMessage(clientId: string, res: Record<string, unknown>, text: string): void {
  const messageId = res && (typeof res.messageId === "string" || typeof res.messageId === "number") ? res.messageId : undefined;
  if (!clientId || !S.optimistic.has(clientId) || !messageId) return;
  if (S.items.has("m" + messageId)) reconcileOptimistic([{ kind: "human", item_id: "m" + messageId, body: text }]);
  else {
    const pending = S.optimistic.get(clientId);
    if (pending) pending.messageId = messageId;
  }
}
async function send(): Promise<void> {
  const input = $<HTMLTextAreaElement>("#g-input");
  if (!input) return;
  const raw = input.value.trim();
  if (sending || checking || (!raw && !drafts.length)) return;
  const refocus = document.activeElement === input || document.activeElement === $("#g-send");
  const sentDrafts = drafts.slice();
  const isLocalCmd = !sentDrafts.length && (raw.startsWith("/") || raw.startsWith("@"));
  if (S.detached) await jumpToLatest();
  input.value = ""; saveTextDraft(""); autosize();
  const clientId = isLocalCmd ? "" : addOptimistic(raw);
  if (sentDrafts.length) { drafts.length = 0; renderDrafts(); }
  setSending(true);
  try {
    const text = await uploadDrafts(raw, sentDrafts);
    if (sentDrafts.length) attachStatus("Sending message…");
    const res = await api("POST", `/api/grimm/sessions/${S.id}/messages`, {
      text,
      deviceId: getDeviceID(),
      subscriptionId: pushState.subId || "",
      isPhone: isPhoneClient(),
    });
    reconcileSentMessage(clientId, res, text);
    for (const d of sentDrafts) if (d.preview) URL.revokeObjectURL(d.preview);
    attachStatus(""); scrollBottom(true);
  } catch (e) {
    dropOptimistic(clientId);
    S.optimisticWorking = false; renderSession();
    if (!input.value) { input.value = raw; saveTextDraft(raw); autosize(); }
    if (sentDrafts.length) { drafts.push(...sentDrafts); renderDrafts(); attachStatus(errMsg(e), true); }
    else toast(errMsg(e), true);
  } finally {
    setSending(false);
    if (refocus && (document.activeElement === document.body || document.activeElement === input)) input.focus();
  }
}

function bindSession(): void {
  const composer = $("#g-composer");
  const input = $<HTMLTextAreaElement>("#g-input");
  const picker = $<HTMLInputElement>("#g-attach-picker");
  if (!composer || !input || !picker) return;

  // restore any unsent text draft for this session
  const saved = loadTextDraft();
  if (saved) { input.value = saved; autosize(); }

  composer.addEventListener("submit", (e) => { e.preventDefault(); void send(); });
  input.addEventListener("keydown", (e) => {
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing && !matchMedia("(pointer: coarse)").matches) { e.preventDefault(); void send(); }
  });
  input.addEventListener("input", () => { autosize(); saveTextDraft(input.value); });

  $("#g-attach-btn")?.addEventListener("click", () => { if (!sending) picker.click(); });
  picker.addEventListener("change", () => { void addFiles(picker.files); picker.value = ""; });
  composer.addEventListener("paste", (e) => {
    const cb = (e as ClipboardEvent).clipboardData;
    if (!cb) return;
    let files = Array.from(cb.items || []).filter((it) => it.kind === "file").map((it) => it.getAsFile()).filter((f): f is File => Boolean(f));
    if (!files.length && cb.files && cb.files.length) files = Array.from(cb.files);
    if (!files.length) return;
    e.preventDefault();
    void addFiles(files);
  });
  let dragDepth = 0;
  composer.addEventListener("dragenter", (e) => {
    const dt = (e as DragEvent).dataTransfer;
    if (!dt?.types.includes("Files")) return;
    e.preventDefault();
    dragDepth++;
    if (!sending) composer.classList.add("is-dragging");
  });
  composer.addEventListener("dragover", (e) => {
    const dt = (e as DragEvent).dataTransfer;
    if (!dt?.types.includes("Files")) return;
    e.preventDefault();
    dt.dropEffect = sending ? "none" : "copy";
  });
  composer.addEventListener("dragleave", () => {
    dragDepth = Math.max(0, dragDepth - 1);
    if (!dragDepth) composer.classList.remove("is-dragging");
  });
  composer.addEventListener("drop", (e) => {
    const dt = (e as DragEvent).dataTransfer;
    if (!dt?.types.includes("Files")) return;
    e.preventDefault();
    dragDepth = 0;
    composer.classList.remove("is-dragging");
    void addFiles(dt.files);
  });
  window.addEventListener("pagehide", () => {
    for (const d of drafts) if (d.preview) URL.revokeObjectURL(d.preview);
    revokeFileBlobURLs();
  });

  $("#g-stop")?.addEventListener("click", async () => { try { await api("POST", `/api/grimm/sessions/${S.id}/manager/interrupt`, {}); } catch (e) { toast(errMsg(e), true); } });
  $("#g-suggest")?.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    const b = target && typeof target.closest === "function" ? target.closest("button") : null;
    if (b && !sending) { input.value = b.textContent || ""; saveTextDraft(input.value); autosize(); input.focus(); }
  });
  $("#g-quota-refresh")?.addEventListener("click", async () => {
    const meta = $("#g-quota-meta"); if (meta) meta.textContent = "Refreshing…";
    try {
      const rows = await sql(`SELECT to_jsonb(q) FROM grimm_quota q WHERE session_id = '${S.id}' ORDER BY eligible DESC, score DESC NULLS LAST, provider, model, login`);
      S.quota = rows.map((r) => r[0] as GrimmQuotaCandidate); renderQuota();
    } catch (e) { toast(errMsg(e), true); }
  });
  $("#g-archive-all")?.addEventListener("click", async () => {
    setBarExpanded(false);
    const live = S.workers.filter((w) => w.status !== "archived");
    if (!live.length) return toast("No workers to archive.");
    if (!confirm(`Archive all ${live.length} worker(s)? Files in the worktree stay.`)) return;
    toast("Archiving… (this takes ~20 s per agent, in parallel)");
    try {
      const r = await api("POST", `/api/grimm/sessions/${S.id}/archive-workers`, {});
      const archived = Array.isArray(r.archived) ? (r.archived as string[]) : [];
      toast(`Archived ${archived.length}: ${archived.join(", ") || "none"}`);
    } catch (e) { toast(errMsg(e), true); }
  });

  // inline worker cap popover/stepper
  $("#g-cap")?.addEventListener("click", () => {
    const pop = $("#g-cap-pop");
    if (pop && pop.hidden) openCapPopover(); else closeCapPopover(false);
  });
  $("#g-cap-dec")?.addEventListener("click", () => {
    const inp = $<HTMLInputElement>("#g-cap-input");
    if (!inp) return;
    const cur = parseInt(inp.value, 10) || S.session.max_workers || 20;
    inp.value = String(Math.max(1, cur - 1));
    const err = $("#g-cap-error"); if (err) err.textContent = "";
    inp.focus();
  });
  $("#g-cap-inc")?.addEventListener("click", () => {
    const inp = $<HTMLInputElement>("#g-cap-input");
    if (!inp) return;
    const cur = parseInt(inp.value, 10) || S.session.max_workers || 20;
    inp.value = String(Math.min(capLimit(), cur + 1));
    const err = $("#g-cap-error"); if (err) err.textContent = "";
    inp.focus();
  });
  $("#g-cap-save")?.addEventListener("click", () => { void saveCapPopover(); });
  $("#g-cap-input")?.addEventListener("keydown", (e) => {
    if (e.key === "Enter") { e.preventDefault(); void saveCapPopover(); }
    else if (e.key === "Escape") { e.preventDefault(); closeCapPopover(true); }
  });
  $("#g-cap-input")?.addEventListener("input", () => { const err = $("#g-cap-error"); if (err) err.textContent = ""; });
  $("#g-cap-pop")?.addEventListener("focusout", (e) => {
    const pop = $("#g-cap-pop");
    if (!pop || pop.hidden) return;
    const next = (e as FocusEvent).relatedTarget as Node | null;
    if (next && $("#g-cap-wrap")?.contains(next)) return;
    // blur outside popover saves valid changes (or closes if unchanged)
    setTimeout(() => {
      const p = $("#g-cap-pop");
      if (!p || p.hidden) return;
      if ($("#g-cap-wrap")?.contains(document.activeElement)) return;
      void saveCapPopover();
    }, 0);
  });
  document.addEventListener("mousedown", (e) => {
    const pop = $("#g-cap-pop");
    if (!pop || pop.hidden) return;
    if (!$("#g-cap-wrap")?.contains(e.target as Node | null)) void saveCapPopover();
  });

  // session picker popover
  $("#g-picker-btn")?.addEventListener("click", () => {
    const pop = $("#g-picker-pop");
    if (pop && pop.hidden) openPicker(); else closePicker(false);
  });
  document.addEventListener("mousedown", (e) => {
    const pop = $("#g-picker-pop");
    if (pop && !pop.hidden && !$("#g-picker-wrap")?.contains(e.target as Node | null)) closePicker(false);
  });

  // end session confirm dialog
  $("#g-end-session")?.addEventListener("click", () => { setBarExpanded(false); openEndDialog(); });
  $("#g-end-cancel")?.addEventListener("click", () => closeEndDialog(true));
  $("#g-end-confirm")?.addEventListener("click", () => { void confirmEndSession(); });
  $("#g-end-delete-wt")?.addEventListener("change", () => { endWtTouched = true; });
  $("#g-end-dialog")?.addEventListener("click", (e) => {
    if (e.target === $("#g-end-dialog")) closeEndDialog(true);
  });

  const thread = $("#g-thread");
  if (thread) {
    thread.classList.add("g-loading");
    const olderBtn = $("#g-older");
    const sentinel = el("div", "g-older-sentinel");
    sentinel.setAttribute("aria-hidden", "true");
    if (typeof thread.insertBefore === "function") {
      thread.insertBefore(sentinel, olderBtn && olderBtn.parentNode === thread ? olderBtn : thread.firstChild);
    }
    newPillEl = el("button", "g-new-pill");
    newPillEl.id = "g-new-pill"; newPillEl.type = "button"; newPillEl.hidden = true;
    newPillEl.setAttribute("aria-live", "polite");
    newPillEl.addEventListener("click", () => { void jumpToLatest(); });
    if (typeof thread.append === "function") thread.append(newPillEl);
    olderBtn?.addEventListener("click", () => { void loadOlder(); });
    thread.addEventListener("scroll", () => {
      if (!S.ready || loadingOlder) { lastScrollTop = thread.scrollTop; return; }
      const cur = thread.scrollTop;
      const dist = thread.scrollHeight - cur - thread.clientHeight;
      if (cur < lastScrollTop && dist > 40) {
        S.pinned = false;
      } else if (!S.detached && !S.pinned && dist <= 40) {
        S.pinned = true;
        S.unseen = 0;
        syncNewPill();
      }
      lastScrollTop = cur;
    }, { passive: true });
    if (typeof ResizeObserver === "function") {
      const ro = new ResizeObserver(() => {
        if (S.ready && S.pinned && !loadingOlder) pinToBottom();
      });
      const itemsEl = $("#g-items");
      const typingEl = $("#g-typing");
      if (itemsEl) ro.observe(itemsEl);
      if (typingEl) ro.observe(typingEl);
      ro.observe(thread);
    }
    if (typeof IntersectionObserver === "function") {
      const io = new IntersectionObserver((entries) => {
        if (entries.some((e) => e.isIntersecting) && S.ready && !S.pinned && S.older && !loadingOlder) {
          void loadOlder();
        }
      }, { root: thread, rootMargin: "120px 0px 0px 0px" });
      io.observe(sentinel);
    }
  }
  $("#g-directive-form")?.addEventListener("submit", async (e) => {
    e.preventDefault();
    const box = $<HTMLInputElement>("#g-directive-input");
    if (!box) return;
    const v = box.value.trim(); if (!v) return;
    try { await api("POST", `/api/grimm/sessions/${S.id}/directives`, { text: v }); box.value = ""; } catch (err) { toast(errMsg(err), true); }
  });
  document.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    if (!target || typeof target.closest !== "function") return;
    const fileLink = target.closest("a.g-file-link") as HTMLElement | null;
    if (fileLink && fileLink.dataset.filePath) {
      e.preventDefault();
      void openFileViewer(fileLink.dataset.filePath, fileLink.dataset.fileHash || "");
      return;
    }
    const chip = target.closest(".g-wchip, .g-card") as HTMLElement | null;
    if (chip && chip.dataset.worker) { e.preventDefault(); openFocus(chip.dataset.worker); }
  });
  document.addEventListener("keydown", (e) => {
    const target = e.target as Element | null;
    const card = target && typeof target.closest === "function" ? target.closest(".g-card") as HTMLElement | null : null;
    if (card && card.dataset.worker && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); openFocus(card.dataset.worker); }
  });
  $("#g-focus-close")?.addEventListener("click", closeFocus);
  $("#g-focus-tabs")?.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    const b = target && typeof target.closest === "function" ? target.closest("button") as HTMLButtonElement | null : null;
    if (b && b.dataset.ftab) setFocusTab(b.dataset.ftab);
  });
  $("#g-focus-form")?.addEventListener("submit", async (e) => {
    e.preventDefault();
    const box = $<HTMLInputElement>("#g-focus-input");
    if (!box) return;
    const v = box.value.trim(); if (!v || !S.focus) return;
    try { await api("POST", `/api/grimm/sessions/${S.id}/workers/${encodeURIComponent(S.focus)}/message`, { text: v }); box.value = ""; toast(`Sent to ${S.focus}.`); } catch (err) { toast(errMsg(err), true); }
  });
  $("#g-focus-stop")?.addEventListener("click", async () => {
    closeFocusMenu();
    if (!S.focus) return;
    try { const r = await api("POST", `/api/grimm/sessions/${S.id}/workers/${encodeURIComponent(S.focus)}/stop`, {}); toast(String(r.message ?? "")); } catch (e) { toast(errMsg(e), true); }
  });
  $("#g-focus-archive")?.addEventListener("click", async () => {
    closeFocusMenu();
    const below = S.focus ? liveDescendants(S.focus).length : 0;
    const name = S.focus; if (!name || !confirm(below ? `Archive ${name}? This also archives its ${below} sub-worker${below === 1 ? "" : "s"}. Files stay.` : `Archive ${name}? Its files stay.`)) return;
    toast(`Archiving ${name}…`);
    try { await api("POST", `/api/grimm/sessions/${S.id}/workers/${encodeURIComponent(name)}/archive`, {}); toast(`Archived ${name}.`); } catch (e) { toast(errMsg(e), true); }
  });
  const focusMoreBtn = $("#g-focus-more-btn"), focusMorePop = $("#g-focus-more-pop"), focusMoreWrap = $("#g-focus-more-wrap");
  if (focusMoreBtn && focusMorePop) {
    focusMoreBtn.addEventListener("click", (e) => {
      e.stopPropagation();
      const open = focusMorePop.hidden;
      focusMorePop.hidden = !open;
      focusMoreBtn.setAttribute("aria-expanded", open ? "true" : "false");
    });
    document.addEventListener("click", (e) => {
      if (!focusMorePop.hidden && focusMoreWrap && !focusMoreWrap.contains(e.target as Node | null)) closeFocusMenu();
    });
  }
  const busSysToggle = $("#g-bus-sys-toggle");
  if (busSysToggle) {
    busSysToggle.addEventListener("click", () => {
      const ul = $("#g-bus");
      if (!ul) return;
      ul.classList.toggle("show-system");
      syncBusSysToggle();
    });
  }
  const sheetClose = $("#g-sheet-close"), sheetBackdrop = $("#g-sheet-backdrop");
  if (sheetClose) sheetClose.addEventListener("click", closeSheet);
  if (sheetBackdrop) sheetBackdrop.addEventListener("click", closeSheet);
  $("#g-tabs")?.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    const b = target && typeof target.closest === "function" ? target.closest("button") as HTMLButtonElement | null : null;
    if (b && b.dataset.tab) setTab(b.dataset.tab);
  });

  // header overflow menu (⋯): New session, Plans & Quota, Directives, worker cap, host resources (mobile), sandbox/model info, Archive all, End session
  const bar = $(".g-bar"), barToggle = $("#g-bar-toggle"), morePop = $("#g-more-pop"), moreWrap = $("#g-more-wrap");
  function setBarExpanded(open: boolean): void {
    if (!bar || !barToggle) return;
    bar.classList.toggle("is-expanded", open);
    barToggle.setAttribute("aria-expanded", open ? "true" : "false");
    if (morePop) morePop.hidden = !open;
  }
  if (barToggle) {
    barToggle.addEventListener("click", (e) => {
      e.stopPropagation();
      setBarExpanded(morePop ? Boolean(morePop.hidden) : !(bar && bar.classList.contains("is-expanded")));
    });
    const moreQuotaBtn = $("#g-more-quota");
    if (moreQuotaBtn) {
      moreQuotaBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        setBarExpanded(false);
        openSheet("quota");
      });
    }
    const moreDirBtn = $("#g-more-directives");
    if (moreDirBtn) {
      moreDirBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        setBarExpanded(false);
        openSheet("directives");
      });
    }
    const moreCapBtn = $("#g-more-cap");
    if (moreCapBtn) {
      moreCapBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        setBarExpanded(false);
        openCapPopover();
      });
    }
    const moreHostBtn = $("#g-more-host");
    if (moreHostBtn) {
      moreHostBtn.addEventListener("click", (e) => {
        e.stopPropagation();
        setBarExpanded(false);
        const hb = $("#g-host .g-host-btn");
        if (hb) hb.click();
      });
    }
    document.addEventListener("click", (e) => {
      if (morePop && morePop.hidden) return;
      if (!morePop && !(bar && bar.classList.contains("is-expanded"))) return;
      if (moreWrap && moreWrap.contains(e.target as Node | null)) return;
      setBarExpanded(false);
    });
    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape" && morePop && !morePop.hidden) {
        e.preventDefault();
        setBarExpanded(false);
        barToggle.focus();
      }
    });
  }

  // mobile visualViewport / virtual-keyboard handling: keep the composer above the keyboard,
  // collapse top chrome while typing, and keep the thread pinned to the latest message
  const mobileMQ = matchMedia("(max-width: 780px)");
  let baselineHeight = window.innerHeight;
  let lastWidth = window.innerWidth;
  function syncMobileViewport(): void {
    if (!mobileMQ.matches) {
      document.body.style.removeProperty("--g-vh");
      document.body.classList.remove("g-kbd");
      setBarExpanded(false);
      return;
    }
    const vv = window.visualViewport;
    const h = vv ? Math.round(vv.height) : window.innerHeight;
    if (window.innerWidth !== lastWidth) {
      lastWidth = window.innerWidth;
      baselineHeight = h;
    } else if (h > baselineHeight) {
      baselineHeight = h;
    }
    document.body.style.setProperty("--g-vh", h + "px");
    const focused = document.activeElement === input;
    const kbdOpen = focused && ((baselineHeight - h > 120) || (window.innerHeight - h > 120) || h <= 500);
    const wasOpen = document.body.classList.contains("g-kbd");
    document.body.classList.toggle("g-kbd", kbdOpen);
    if (kbdOpen) {
      setBarExpanded(false);
      if (vv && vv.offsetTop > 0) window.scrollTo(0, 0);
      if (!wasOpen) scrollBottom(true);
    }
  }
  if (window.visualViewport) {
    window.visualViewport.addEventListener("resize", syncMobileViewport);
    window.visualViewport.addEventListener("scroll", syncMobileViewport);
  }
  window.addEventListener("resize", syncMobileViewport);
  input.addEventListener("focus", () => {
    if (mobileMQ.matches) {
      const stick = nearBottom();
      setTimeout(() => { syncMobileViewport(); if (stick) scrollBottom(true); }, 80);
    }
  });
  input.addEventListener("blur", () => {
    if (mobileMQ.matches) setTimeout(syncMobileViewport, 120);
  });
  syncMobileViewport();

  // dictation (AssemblyAI streaming via /api/dictation/token, when ASSEMBLYAI_API_KEY is configured)
  const mic = $("#dictate");
  if (composer.dataset.dictation && mic && window.dictation) {
    window.dictation({
      text: input,
      tokenPath: composer.dataset.dictation,
      mic,
      row: $("#g-actions"),
      label: () => "Send",
      send: () => send(),
      warn: (msg: string) => toast(msg, true),
      active: () => !sending && ($("#g-cap-pop")?.hidden ?? true) && !S.focus && !$(".g-lightbox") && root?.dataset.tab === "chat",
    });
  }

  document.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      if ($("#g-file-modal")) { closeFileViewer(); return; }
      const lb = $(".g-lightbox");
      if (lb) { lb.remove(); return; }
      if (root && root.dataset.sheet) { closeSheet(); return; }
      const endDlg = $("#g-end-dialog"); if (endDlg && !endDlg.hidden) { closeEndDialog(true); return; }
      const pickerPop = $("#g-picker-pop"); if (pickerPop && !pickerPop.hidden) { closePicker(true); return; }
      const capPop = $("#g-cap-pop"); if (capPop && !capPop.hidden) { closeCapPopover(true); return; }
      const fPop = $("#g-focus-more-pop"); if (fPop && !fPop.hidden) { closeFocusMenu(); return; }
      const target = e.target as Element | null;
      if (S.focus && !(target && typeof target.closest === "function" && target.closest(".g-box"))) { closeFocus(); return; }
    }
    if (e.key === "/" && !isArchived() && (document.activeElement === document.body || !document.activeElement)) { e.preventDefault(); input.focus(); }
  });
  setInterval(tickTimes, 1000);
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden") {
      S.hiddenAt = Date.now();
      return;
    }
    const stale = S.hiddenAt && Date.now() - S.hiddenAt > 10000;
    S.hiddenAt = 0;
    if (!S.es || S.es.readyState === 2 || stale) {
      connect(S.lastEventId);
    }
    void reconcileThread();
  });
  window.addEventListener("online", () => {
    if (!S.es || S.es.readyState === 2) {
      S.reconnectDelay = 1000;
      connect(S.lastEventId);
    }
  });
  window.addEventListener("pageshow", (e) => {
    if (e && e.persisted) {
      connect(S.lastEventId);
      void reconcileThread();
    }
  });
  if (matchMedia("(max-width: 780px)").matches) input.placeholder = "Message Grimm…";
  syncComposerState();
  connect();
  if (!matchMedia("(pointer: coarse)").matches && !isArchived()) input.focus();
}

function bindNew(): void {
  const form = $<HTMLFormElement>("#g-new"); if (!form) return;
  const host = $<HTMLSelectElement>("#g-new-host");
  const list = $("#g-new-repos");
  const repo = $<HTMLInputElement>("#g-new-repo");
  if (!host || !list || !repo) return;
  const modelSel = $<HTMLSelectElement>("#g-new-model");
  const thinkWrap = $("#g-new-thinking-wrap");
  const thinkSel = $<HTMLSelectElement>("#g-new-thinking");
  const sbxCheck = $<HTMLInputElement>("#g-new-sandbox");
  const sbxHint = $("#g-new-sandbox-hint");
  const sbxImgWrap = $("#g-new-sandbox-image-wrap");
  const sbxImg = $<HTMLInputElement>("#g-new-sandbox-image");
  const syncSandbox = (): void => {
    if (!sbxCheck) return;
    const opt = host.selectedOptions[0];
    const avail = opt?.dataset.sandbox === "1";
    const defImg = opt?.dataset.sandboxImage || "intelligence-sandbox:latest";
    const sbxErr = opt?.dataset.sandboxError || "";
    sbxCheck.disabled = !avail;
    if (!avail) sbxCheck.checked = false;
    if (sbxImg) sbxImg.placeholder = defImg;
    if (sbxImgWrap) sbxImgWrap.hidden = !sbxCheck.checked;
    if (sbxHint) {
      if (avail) {
        sbxHint.hidden = true;
        sbxHint.textContent = "";
      } else {
        sbxHint.hidden = false;
        sbxHint.textContent = sbxErr ? `Docker sandbox unavailable on this host (${sbxErr}).` : "Docker sandbox unavailable on this host.";
      }
    }
  };
  if (sbxCheck) sbxCheck.addEventListener("change", () => { if (sbxImgWrap) sbxImgWrap.hidden = !sbxCheck.checked; });
  // The repository is the host's desk checkout unless the user typed another; a host without desk
  // leaves it blank to fill in.
  let auto = "";
  let currentModels: GrimmModelOption[] = [];
  const DEFAULT_THINKING = ["low", "medium", "high", "xhigh", "max"];
  const fillThinking = (): void => {
    if (!modelSel || !thinkWrap || !thinkSel) return;
    const val = modelSel.value;
    const prev = thinkSel.value;
    const picked = val
      ? currentModels.find((m) => `${m.provider}/${m.model}` === val)
      : currentModels.find((m) => m.provider === "claude" && m.model === "claude-opus-5-5");
    let levels: string[] = [];
    let defThinking = "";
    if (!val) {
      levels = picked && Array.isArray(picked.thinking) && picked.thinking.length ? picked.thinking : DEFAULT_THINKING;
      defThinking = picked?.defaultThinking || "";
    } else if (picked && picked.provider !== "antigravity" && Array.isArray(picked.thinking) && picked.thinking.length) {
      levels = picked.thinking;
      defThinking = picked.defaultThinking || "";
    }
    thinkSel.innerHTML = "";
    if (!levels.length) { thinkWrap.hidden = true; return; }
    const defOpt = document.createElement("option");
    defOpt.value = "";
    defOpt.textContent = defThinking ? `Default (${defThinking})` : "Default";
    thinkSel.append(defOpt);
    for (const lv of levels) {
      const o = document.createElement("option");
      o.value = lv; o.textContent = lv;
      thinkSel.append(o);
    }
    thinkSel.value = levels.includes(prev) ? prev : "";
    thinkWrap.hidden = false;
  };
  const fill = (): void => {
    const opt = host.selectedOptions[0];
    list.innerHTML = "";
    for (const r of (opt?.dataset.repos || "").split("\n").filter(Boolean)) { const o = document.createElement("option"); o.value = r; list.append(o); }
    const desk = opt?.dataset.desk || "";
    if (repo.value === auto) { repo.value = desk; auto = desk; }
    repo.placeholder = desk ? desk : "/path/to/repo";
    if (modelSel) {
      try { currentModels = JSON.parse(opt?.dataset.models || "[]") as GrimmModelOption[]; } catch (_) { currentModels = []; }
      modelSel.innerHTML = "";
      const def = document.createElement("option");
      def.value = "";
      def.textContent = "Default (Claude Opus 5.5)";
      modelSel.append(def);
      for (const m of currentModels) {
        const o = document.createElement("option");
        o.value = `${m.provider}/${m.model}`;
        o.textContent = `${PROVIDER[m.provider] || m.provider} · ${m.label || m.model}`;
        modelSel.append(o);
      }
      fillThinking();
    }
    syncSandbox();
  };
  host.addEventListener("change", fill);
  if (modelSel) modelSel.addEventListener("change", fillThinking);
  fill();
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const errEl = $("#g-new-error");
    const startBtn = $<HTMLButtonElement>("#g-new-start");
    if (errEl) errEl.textContent = "";
    if (startBtn) startBtn.disabled = true;
    try {
      let managerProvider = "", managerModel = "", managerThinking = "";
      if (modelSel && modelSel.value) {
        const slash = modelSel.value.indexOf("/");
        if (slash > 0) {
          managerProvider = modelSel.value.slice(0, slash);
          managerModel = modelSel.value.slice(slash + 1);
        }
      }
      if (thinkWrap && !thinkWrap.hidden && thinkSel) managerThinking = thinkSel.value;
      const sandbox = !!(sbxCheck && sbxCheck.checked);
      const sandboxImage = sandbox && sbxImg ? sbxImg.value.trim() : "";
      const titleInput = $<HTMLInputElement>("#g-new-title");
      const baseInput = $<HTMLInputElement>("#g-new-base");
      const capInput = $<HTMLInputElement>("#g-new-cap");
      const r = await api("POST", "/api/grimm/sessions", {
        host: host.value, repo: repo.value.trim(), title: titleInput ? titleInput.value.trim() : "",
        base: baseInput ? baseInput.value.trim() : "", maxWorkers: capInput ? (parseInt(capInput.value, 10) || 0) : 0,
        managerProvider, managerModel, managerThinking, sandbox, sandboxImage,
      });
      if (typeof r.url === "string") location.href = r.url;
    } catch (err) {
      if (errEl) errEl.textContent = errMsg(err);
      if (startBtn) startBtn.disabled = false;
    }
  });
}

// ---------- file viewer modal ----------
let fileReqSeq = 0;
let fileBlobURLs: string[] = [];
function revokeFileBlobURLs(): void {
  for (const u of fileBlobURLs) {
    try { URL.revokeObjectURL(u); } catch (_) { /* ignore */ }
  }
  fileBlobURLs = [];
}
function closeFileViewer(): void {
  fileReqSeq++;
  revokeFileBlobURLs();
  $("#g-file-modal")?.remove();
}
function fileResultToBytes(res: GrimmReadFileResult): Uint8Array<ArrayBuffer> {
  if (res.encoding === "base64") {
    const bin = atob(res.content || "");
    const out = new Uint8Array(new ArrayBuffer(bin.length));
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }
  const encoded = new TextEncoder().encode(res.content || "");
  const out = new Uint8Array(new ArrayBuffer(encoded.byteLength));
  out.set(encoded);
  return out;
}
function makeFileBlobURL(bytes: Uint8Array<ArrayBuffer>, type: string): string {
  const u = URL.createObjectURL(new Blob([bytes], { type }));
  fileBlobURLs.push(u);
  return u;
}
async function pollReadFileCommand(cmdID: string, seq: number, modal: HTMLElement): Promise<GrimmReadFileResult | null> {
  const deadline = Date.now() + 15000;
  while (Date.now() < deadline) {
    if (seq !== fileReqSeq || !document.body.contains(modal)) return null;
    const rows = await sql(`SELECT status, result, error FROM commands WHERE id = '${cmdID}'`);
    if (seq !== fileReqSeq || !document.body.contains(modal)) return null;
    const firstRow = rows[0] || [];
    const status = firstRow[0];
    const result = firstRow[1] as GrimmReadFileResult | null | undefined;
    const cmdErr = firstRow[2];
    if (status === "succeeded") return result || {};
    if (status === "failed" || status === "expired") {
      const msg = String(cmdErr || status).trim();
      if (/unknown command kind/i.test(msg)) throw new Error("this host needs an updated intelligence agent to open files");
      throw new Error(msg || "could not read file");
    }
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(`timed out waiting for ${S.session.host || "the host"} to read the file`);
}
async function openFileViewer(filePath: string, hash: string): Promise<void> {
  closeFileViewer();
  const seq = fileReqSeq;
  const name = filePath.split("/").pop() || filePath;
  const modal = el("div", "g-file-modal", `
    <div class="g-file-dialog" role="dialog" aria-modal="true" aria-label="${esc(name)}">
      <div class="g-file-head">
        <div class="g-file-title">
          <div class="g-file-name">${esc(name)}</div>
          <div class="g-file-path" title="${esc(filePath)}">${esc(filePath)}</div>
        </div>
        <div class="g-file-tools">
          <span class="g-file-meta" id="g-file-meta"></span>
          <button type="button" class="btn sm ghost" id="g-file-toggle" hidden>Raw</button>
          <button type="button" class="btn sm ghost" id="g-file-copy" title="Copy full path">Copy path</button>
          <a class="btn sm ghost" id="g-file-raw" target="_blank" rel="noopener noreferrer" hidden>Open raw</a>
          <a class="btn sm ghost" id="g-file-dl" download="${esc(name)}" hidden>Download</a>
          <button type="button" class="g-icon" id="g-file-close" aria-label="Close file viewer" title="Close (Esc)">×</button>
        </div>
      </div>
      <div class="g-file-body" id="g-file-body"><p class="muted">Loading ${esc(name)}…</p></div>
    </div>`);
  modal.id = "g-file-modal";
  modal.addEventListener("click", (e) => { if (e.target === modal) closeFileViewer(); });
  $("#g-file-close", modal)?.addEventListener("click", closeFileViewer);
  $("#g-file-copy", modal)?.addEventListener("click", async () => {
    try { await navigator.clipboard.writeText(filePath); toast("Copied file path."); }
    catch (_) { toast("Could not copy path.", true); }
  });
  document.body.append(modal);
  $("#g-file-close", modal)?.focus();

  const body = $("#g-file-body", modal);
  const meta = $("#g-file-meta", modal);
  const toggle = $("#g-file-toggle", modal);
  const rawLink = $<HTMLAnchorElement>("#g-file-raw", modal);
  const dlLink = $<HTMLAnchorElement>("#g-file-dl", modal);
  if (!body) return;
  try {
    const req = await api("POST", `/api/grimm/sessions/${encodeURIComponent(S.id)}/read-file`, { path: filePath });
    if (seq !== fileReqSeq || !document.body.contains(modal)) return;
    const cmdId = typeof req.commandId === "string" ? req.commandId : "";
    if (!cmdId || !/^[0-9a-f-]{36}$/.test(cmdId)) throw new Error("unexpected response from server");
    const res = await pollReadFileCommand(cmdId, seq, modal);
    if (!res || seq !== fileReqSeq || !document.body.contains(modal)) return;
    const fileName = (typeof req.name === "string" && req.name) || name;
    if (meta) meta.textContent = formatBytes(res.size);
    const mt = String(res.mediaType || "").toLowerCase();
    const isMD = mt.startsWith("text/markdown") || /\.(md|markdown|mdx)$/i.test(fileName);
    const isRasterImg = /^image\/(png|jpeg|gif|webp)\b/.test(mt) && res.encoding === "base64";
    const range = parseLineRange(hash);

    const bytes = fileResultToBytes(res);
    const rawURL = makeFileBlobURL(bytes, safeRawBlobType(res.mediaType));
    const dlURL = makeFileBlobURL(bytes, "application/octet-stream");
    if (rawLink) { rawLink.href = rawURL; rawLink.hidden = false; }
    if (dlLink) { dlLink.href = dlURL; dlLink.download = fileName; dlLink.hidden = false; }

    if (isRasterImg) {
      const img = el("img", "g-file-img");
      img.src = rawURL;
      img.alt = fileName;
      body.innerHTML = "";
      body.append(img);
    } else if (res.encoding === "utf-8") {
      if (isMD && toggle) {
        let showRaw = !!range; // a #L anchor opens Markdown raw so the lines can be highlighted
        const draw = (): void => {
          toggle.textContent = showRaw ? "Rendered" : "Raw";
          body.innerHTML = showRaw ? renderCodeLines(res.content, range) : `<div class="g-md g-file-md">${md(res.content, knownNames())}</div>`;
        };
        toggle.hidden = false;
        toggle.addEventListener("click", () => { showRaw = !showRaw; draw(); });
        draw();
      } else {
        body.innerHTML = renderCodeLines(res.content, range);
      }
      if (range) {
        const target = body.querySelector(`.g-fline[data-line="${range.start}"]`);
        if (target) target.scrollIntoView({ block: "center" });
      }
    } else {
      body.innerHTML = `<div class="g-file-binary"><p>Binary file (${esc(res.mediaType || "application/octet-stream")}, ${esc(formatBytes(res.size))}).</p><p><a class="btn sm primary" href="${esc(dlURL)}" download="${esc(fileName)}">Download ${esc(fileName)}</a> <a class="btn sm ghost" href="${esc(rawURL)}" target="_blank" rel="noopener noreferrer">Open in new tab</a></p></div>`;
    }
  } catch (err) {
    if (seq !== fileReqSeq || !document.body.contains(modal)) return;
    body.innerHTML = `<div class="g-file-err" role="alert"><p><b>Could not open file:</b> ${esc(errMsg(err))}</p><p class="muted small"><code>${esc(filePath)}</code></p></div>`;
  }
}

// ---------- phone push notifications, presence heartbeat, and scroll-to-reply ----------
const pushState: {
  subId: string;
  jumpedHash: string;
  fetchedHash: string;
  timer: ReturnType<typeof setInterval> | null;
  bound: boolean;
} = {
  subId: (() => { try { return localStorage.getItem("intelligence.pushSubId") || ""; } catch { return ""; } })(),
  jumpedHash: "",
  fetchedHash: "",
  timer: null,
  bound: false,
};

function getDeviceID(): string {
  try {
    let id = localStorage.getItem("intelligence.deviceId");
    if (!id) {
      id = (crypto?.randomUUID ? crypto.randomUUID() : ("dev-" + Math.random().toString(36).slice(2) + Date.now().toString(36)));
      localStorage.setItem("intelligence.deviceId", id);
    }
    return id;
  } catch {
    return "";
  }
}

function isIOSPhone(): boolean {
  const ua = (typeof navigator !== "undefined" && navigator.userAgent) || "";
  return /iPhone|iPod/i.test(ua);
}

function isStandalonePWA(): boolean {
  try {
    return (typeof window !== "undefined" && !!window.matchMedia && window.matchMedia("(display-mode: standalone)").matches)
      || (typeof navigator !== "undefined" && (navigator as Navigator & { standalone?: boolean }).standalone === true);
  } catch {
    return false;
  }
}

function isPhoneClient(): boolean {
  const ua = (typeof navigator !== "undefined" && navigator.userAgent) || "";
  if (/iPad/i.test(ua)) return false;
  if (/iPhone|iPod/i.test(ua)) return true;
  if (/Android/i.test(ua) && /Mobile/i.test(ua)) return true;
  if (isStandalonePWA() && typeof window !== "undefined" && window.innerWidth <= 640) return true;
  return false;
}

function b64ToBytes(str: string): Uint8Array<ArrayBuffer> {
  const pad = "=".repeat((4 - (str.length % 4)) % 4);
  const bin = atob((str + pad).replace(/-/g, "+").replace(/_/g, "/"));
  const bytes = new Uint8Array(new ArrayBuffer(bin.length));
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  return bytes;
}

function focusHashNode(node: HTMLElement, h: string): void {
  const grp = typeof node.closest === "function" ? node.closest("details.g-worked") as HTMLDetailsElement | null : null;
  if (grp && !grp.open) grp.open = true;
  pushState.jumpedHash = h;
  S.pinned = false;
  requestAnimationFrame(() => {
    node.scrollIntoView({ block: "center" });
    node.classList.add("g-jump-highlight");
    setTimeout(() => node.classList.remove("g-jump-highlight"), 2500);
  });
}

function scrollToHashTarget(): boolean {
  const h = (typeof location !== "undefined" && location.hash) || "";
  if (!h.startsWith("#item-") || pushState.jumpedHash === h) return false;
  const targetId = decodeURIComponent(h.slice("#item-".length));
  const node = S.nodes.get(targetId);
  if (!node) return false;
  focusHashNode(node, h);
  return true;
}

async function jumpToHashTarget(): Promise<boolean> {
  const h = (typeof location !== "undefined" && location.hash) || "";
  if (!h.startsWith("#item-") || pushState.jumpedHash === h) return false;
  if (scrollToHashTarget()) return true;
  if (S.jumpingToHash || pushState.fetchedHash === h || !S.id) return false;
  const targetId = decodeURIComponent(h.slice("#item-".length));
  pushState.fetchedHash = h;
  S.jumpingToHash = true;
  try {
    const data = await fetchThreadPage({ around: targetId });
    const items = data.items || [];
    const contiguous = !data.more_after || S.items.size === 0 || items.some((it) => S.items.has(it.item_id));
    if (contiguous) {
      S.detached = false;
      const curOldestId = S.order[0];
      const curOldest = curOldestId ? S.items.get(curOldestId) : undefined;
      if (items.length && (!curOldest || compareThreadItem(items[0]!, curOldest) <= 0)) {
        S.older = !!data.more;
        S.beforeCursor = data.before || "";
      }
      if (items.length) upsertItems(items, false, true);
    } else {
      S.detached = true;
      S.unseen = 0;
      S.older = !!data.more;
      S.beforeCursor = data.before || "";
      upsertItems(items, true, true);
    }
    const olderBtn = $("#g-older");
    if (olderBtn) olderBtn.hidden = !S.older;
    S.pinned = false;
    syncNewPill();
    const node = S.nodes.get(targetId);
    if (node) focusHashNode(node, h);
    if (!S.ready) {
      S.ready = true;
      $("#g-thread")?.classList.remove("g-loading");
    }
    return Boolean(node);
  } catch {
    if (!S.ready) {
      S.ready = true;
      pinToBottom();
      $("#g-thread")?.classList.remove("g-loading");
    }
    return false;
  } finally {
    S.jumpingToHash = false;
  }
}

if (typeof window !== "undefined" && window.addEventListener) {
  window.addEventListener("hashchange", () => {
    pushState.jumpedHash = "";
    pushState.fetchedHash = "";
    if (!scrollToHashTarget()) void jumpToHashTarget();
  });
}

function sendPresence(visible: boolean, focused: boolean, keepalive: boolean): void {
  if (!S.id || !pushState.subId) return;
  const body = JSON.stringify({ subscriptionId: pushState.subId, visible: !!visible, focused: !!focused });
  fetch(`/api/grimm/sessions/${S.id}/presence`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body,
    keepalive: !!keepalive,
  }).catch(() => {});
}

function startPresenceHeartbeat(): void {
  if (!S.id || !pushState.subId) return;
  if (pushState.timer) clearInterval(pushState.timer);
  const report = (keepalive: boolean): void => {
    const vis = document.visibilityState === "visible";
    sendPresence(vis, vis && document.hasFocus(), keepalive);
  };
  report(false);
  pushState.timer = setInterval(() => {
    if (document.visibilityState === "visible") report(false);
  }, 15000);
  if (!pushState.bound) {
    pushState.bound = true;
    document.addEventListener("visibilitychange", () => report(document.visibilityState !== "visible"));
    window.addEventListener("focus", () => report(false));
    window.addEventListener("blur", () => report(false));
    window.addEventListener("pagehide", () => sendPresence(false, false, true));
  }
}

async function syncPushSubscription(sub: PushSubscription | null): Promise<string> {
  if (!sub) return "";
  const payload = sub.toJSON();
  if (!payload || !payload.endpoint || !payload.keys) return "";
  const res = await fetch("/api/push-subscriptions", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ endpoint: payload.endpoint, keys: payload.keys }),
  });
  if (!res.ok) return "";
  const data = (await res.json()) as { id?: string };
  if (data && data.id) {
    pushState.subId = data.id;
    try { localStorage.setItem("intelligence.pushSubId", data.id); } catch {}
    startPresenceHeartbeat();
    return data.id;
  }
  return "";
}

function renderPhonePushPrompt(mode: string, vapidKey: string): void {
  const center = $("#g-center");
  if (!center) return;
  let banner = $("#g-push-prompt");
  if (!banner) {
    banner = el("div", "g-push-prompt");
    banner.id = "g-push-prompt";
    center.prepend(banner);
  }
  banner.hidden = false;
  if (mode === "ios-a2hs") {
    banner.innerHTML = `<div class="g-push-prompt-text"><strong>Get notified when Grimm replies</strong><span>On iPhone, tap Share → <b>Add to Home Screen</b> first, then open Intelligence from your Home Screen to enable notifications.</span></div><div class="g-push-prompt-actions"><button type="button" class="btn sm ghost" id="g-push-dismiss">Dismiss</button></div>`;
  } else {
    banner.innerHTML = `<div class="g-push-prompt-text"><strong>Get notified when Grimm replies</strong><span>Notify this phone when Grimm finishes a reply or needs your approval for chats you start here.</span></div><div class="g-push-prompt-actions"><button type="button" class="btn sm primary" id="g-push-enable">Enable notifications</button><button type="button" class="btn sm ghost" id="g-push-dismiss">Dismiss</button></div>`;
  }
  $("#g-push-dismiss", banner)?.addEventListener("click", () => {
    if (banner) banner.hidden = true;
    try { sessionStorage.setItem("intelligence.pushPromptDismissed", "1"); } catch {}
  });
  const enableBtn = $<HTMLButtonElement>("#g-push-enable", banner);
  if (enableBtn) {
    enableBtn.addEventListener("click", async () => {
      enableBtn.disabled = true;
      enableBtn.textContent = "Enabling…";
      try {
        const perm = await Notification.requestPermission();
        if (perm !== "granted") {
          enableBtn.disabled = false;
          enableBtn.textContent = "Enable notifications";
          toast("Notification permission was not granted.", true);
          return;
        }
        const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
        await navigator.serviceWorker.ready;
        const sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64ToBytes(vapidKey) });
        const id = await syncPushSubscription(sub);
        if (!id) throw new Error("Could not save push subscription.");
        if (banner) banner.hidden = true;
        toast("Notifications enabled for this phone.");
      } catch (err) {
        enableBtn.disabled = false;
        enableBtn.textContent = "Enable notifications";
        toast("Could not enable notifications: " + errMsg(err), true);
      }
    });
  }
}

function isAndroidNativeApp(): boolean {
  const ua = (typeof navigator !== "undefined" && navigator.userAgent) || "";
  return /IntelligenceAndroid\//i.test(ua);
}

async function initGrimmPush(): Promise<void> {
  if (!root || !S.id || typeof navigator === "undefined" || typeof window === "undefined") return;
  if (isAndroidNativeApp()) return;
  const vapidKey = root.dataset?.vapid || "";
  const phoneNotifyOn = root.dataset?.phoneNotify !== "false";
  const dismissed = (() => { try { return sessionStorage.getItem("intelligence.pushPromptDismissed") === "1"; } catch { return false; } })();

  if ("serviceWorker" in navigator && "PushManager" in window && vapidKey) {
    try {
      const reg = await navigator.serviceWorker.register("/sw.js", { scope: "/" });
      await navigator.serviceWorker.ready;
      const existing = await reg.pushManager.getSubscription();
      if (existing) {
        await syncPushSubscription(existing);
        return;
      }
      if (isPhoneClient() && phoneNotifyOn && !dismissed && "Notification" in window && Notification.permission !== "denied") {
        renderPhonePushPrompt("enable", vapidKey);
      }
      return;
    } catch {
      // Fall through to iOS hint if applicable.
    }
  }
  if (isPhoneClient() && isIOSPhone() && !isStandalonePWA() && vapidKey && phoneNotifyOn && !dismissed) {
    renderPhonePushPrompt("ios-a2hs", vapidKey);
  }
}

if (root) { bindSession(); void initGrimmPush(); } else bindNew();
// for tests and the console
window.grimmLabels = { describeTool, grimmCalls, md, statusHTML, parseFileURL, resolveRelativePath, cleanUpdateBody, safeRawBlobType, isPhoneClient, isIOSPhone, isStandalonePWA, openFocus, setFocusTab, liveChildrenOf, subtreeOf, workerNode };

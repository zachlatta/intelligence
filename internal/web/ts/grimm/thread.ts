// The chat thread: the manager's words, reasoning and tool calls merged with the thread's own rows
// (the human's messages, updates, command output, notices, workflow cards), rendered by item id so
// streamed deltas touch only their row, and read a page at a time through /api/sql as it scrolls up.

import { $, ICONS, el, errMsg, esc, sql, sqlText } from "./dom";
import { cleanUpdateBody } from "./markdown";
import { describeTool, statusHTML } from "./tools";
import { fleetThreadItems } from "./fleetpanel";
import { S, chipHTML, isPhone, knownNames, managerWorking, md, root, toast } from "./state";
import type { GrimmMessageAttachment, GrimmThreadDelta, GrimmThreadItem } from "./types";

// ---------- thread ----------
export const ATTACH = /\[attachment:([0-9a-f-]{36})\]/g;
export const attachmentCache = new Map<string, Promise<unknown[] | null>>();
export function attachmentsOf(body: string | undefined): string[] {
  return [...String(body || "").matchAll(ATTACH)].map((m) => m[1] ?? "").filter(Boolean);
}
export function humanText(body: string | undefined): string {
  return String(body || "").replace(/\n*Attached (images|files):\n(\[attachment:[0-9a-f-]{36}\]\n?)+\s*$/, "").replace(ATTACH, "").trim();
}
export async function loadAttachment(id: string, holder: HTMLElement): Promise<void> {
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

export function renderItem(it: GrimmThreadItem, isLast: boolean): HTMLElement {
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
export function syncNewPill(): void {
  const p = newPillEl || $("#g-new-pill");
  if (!p) return;
  p.hidden = S.pinned || S.unseen <= 0;
  if (!p.hidden) p.textContent = `↓ ${S.unseen} new`;
}
export function pinToBottom(): void {
  const t = $("#g-thread");
  if (!t) return;
  S.pinned = true;
  S.unseen = 0;
  syncNewPill();
  t.scrollTop = t.scrollHeight;
  lastScrollTop = t.scrollTop;
}
export function finishInitialPin(): void {
  if (S.ready || !S.gotThread || !S.gotState) return;
  S.ready = true;
  if (scrollToHashTarget()) S.pinned = false;
  else pinToBottom();
  $("#g-thread")?.classList.remove("g-loading");
}
export function nearBottom(): boolean { return S.pinned; }
export function scrollBottom(force?: boolean): void { if (force || S.pinned) pinToBottom(); }
export function lastAssistantID(): string {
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
export const MD_THROTTLE_MS = 300;
export function flushMarkdown(id: string): void {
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
export function flushAllMarkdown(): void {
  const ids = new Set(S.mdTimers.keys());
  for (const [id, it] of S.items) {
    if (it.kind === "assistant_message" && S.mdParsedText.get(id) !== (it.body || "")) {
      ids.add(id);
    }
  }
  for (const id of ids) flushMarkdown(id);
}
export function updateAssistantNode(node: HTMLElement, it: GrimmThreadItem, isLast: boolean): void {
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
export function reconcileOptimistic(incoming: GrimmThreadItem[]): void {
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
export function markSupersededReasoning(): void {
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
export function applyDeltas(deltas: GrimmThreadDelta[]): void {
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
export function reconcileWorkflowAttachments(): { mergedAttachIds: Set<string>; byMsg: Map<string, GrimmMessageAttachment[]> } {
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
export function isWorkStepKind(kind: string | undefined): boolean {
  return kind === "reasoning" || kind === "tool_call";
}
export function groupWorkedRuns(): void {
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
export function upsertItems(items: GrimmThreadItem[] | null | undefined, reset?: boolean): void {
  const list = items || [];
  const stick = reset || (nearBottom() && !loadingOlder);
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
      const xa = x?.at || "";
      const ya = y?.at || "";
      return xa < ya ? -1 : xa > ya ? 1 : a < b ? -1 : a > b ? 1 : 0;
    });
  }
  const { mergedAttachIds, byMsg } = reconcileWorkflowAttachments();
  if (!reset && !loadingOlder && S.ready && !S.pinned && addedIds.length) {
    const freshCount = addedIds.filter((id) => !mergedAttachIds.has(id) && chatShows(S.items.get(id))).length;
    if (freshCount > 0) { S.unseen += freshCount; syncNewPill(); }
  }
  const last = lastAssistantID();
  const touched = new Set(list.map((i) => i.item_id));
  if (reset) for (const cid of S.optimistic.keys()) touched.add(cid);
  for (const id of S.order) {
    const it = S.items.get(id);
    if (!it) continue;
    const node = S.nodes.get(id);
    if (mergedAttachIds.has(id) || !chatShows(it)) {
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
  if (S.ready && !scrollToHashTarget() && stick) scrollBottom(true);
  fleetThreadItems(list, !!reset);
}

// ---------- the phone's chat filter ----------
// On a phone the Chat tab shows only the human's and the manager's messages (with the manager's
// folded work steps, command output and inline workflow cards); update rows and notices go to their
// worker's or run's timeline on the Fleet tab instead. A notice about the human's own message
// (level error, such as one that did not reach Grimm) stays. Desktop shows every row as before.
export function chatShows(it: GrimmThreadItem | undefined): boolean {
  if (!it) return false;
  if (!isPhone()) return true;
  if (it.kind === "update") return false;
  if (it.kind === "notice") return !!(it.data && it.data.level === "error");
  return true;
}

// refilterChat renders the rows the filter now shows and drops the ones it hides, after the
// viewport crosses the phone breakpoint.
export function refilterChat(): void {
  const box = $("#g-items");
  if (!box) return;
  const last = lastAssistantID();
  const { mergedAttachIds } = reconcileWorkflowAttachments();
  for (const id of S.order) {
    const it = S.items.get(id);
    if (!it) continue;
    const node = S.nodes.get(id);
    const show = chatShows(it) && !mergedAttachIds.has(id);
    if (!show && node) { node.remove(); S.nodes.delete(id); }
    else if (show && !node) { const fresh = renderItem(it, id === last); box.append(fresh); S.nodes.set(id, fresh); }
  }
  groupWorkedRuns();
  markSupersededReasoning();
  if (S.ready && S.pinned) scrollBottom(true);
}

// rerenderNamedItems redraws the rows whose Markdown links worker names or worktree paths, after
// the roster's names or the session's worktree changed.
export function rerenderNamedItems(): void {
  for (const it of S.items.values()) {
    if (it.kind !== "assistant_message" && it.kind !== "tool_call" && it.kind !== "update" && it.kind !== "notice") continue;
    const node = S.nodes.get(it.item_id);
    if (node) {
      const fresh = renderItem(it, it.item_id === lastAssistantID());
      node.replaceWith(fresh);
      S.nodes.set(it.item_id, fresh);
    }
  }
}

// ---------- older thread items, read through /api/sql a page at a time ----------
let loadingOlder = false;
export async function loadOlder(): Promise<void> {
  if (loadingOlder || !S.older || !S.order.length || !root) return;
  const oldestId = S.order[0];
  const oldest = oldestId ? S.items.get(oldestId) : undefined;
  if (!oldest || !/^[mt][0-9.]+$/.test(oldest.item_id) || !/^[0-9T:.+\- Z]+$/.test(oldest.at || "")) return;
  loadingOlder = true;
  const btn = $<HTMLButtonElement>("#g-older");
  if (btn) { btn.disabled = true; btn.textContent = "Loading…"; }
  try {
    const q = (root.dataset.olderSql || "").replace(":session", sqlText(S.id)).replace(":at", sqlText(oldest.at)).replace(":item", sqlText(oldest.item_id));
    const rows = await sql(q);
    const t = $("#g-thread");
    const box = $("#g-items");
    const hasRect = !!(t && typeof t.getBoundingClientRect === "function");
    const tTop = hasRect && t ? t.getBoundingClientRect().top : 0;
    let anchor: Element | null = null;
    if (hasRect && box) {
      for (const ch of box.children) {
        if (ch.getBoundingClientRect().bottom > tTop) { anchor = ch; break; }
      }
      if (!anchor) anchor = box.firstElementChild;
    }
    const anchorOffset = anchor ? anchor.getBoundingClientRect().top - tTop : 0;
    const fromBottom = t ? t.scrollHeight - t.scrollTop : 0;
    S.older = rows.length >= 200;
    if (btn) btn.hidden = !S.older;
    if (rows.length) upsertItems(rows.map((r) => r[0] as GrimmThreadItem), false);
    if (t) {
      if (anchor && anchor.isConnected) {
        t.scrollTop += (anchor.getBoundingClientRect().top - tTop) - anchorOffset;
      } else if (rows.length) {
        t.scrollTop = t.scrollHeight - fromBottom;
      }
      lastScrollTop = t.scrollTop;
    }
  } catch (e) {
    toast("Could not load older messages: " + errMsg(e), true);
  } finally {
    loadingOlder = false;
    if (btn) { btn.disabled = false; btn.textContent = "Load older messages"; btn.hidden = !S.older; }
  }
}

let reconcileInFlight = false;
let reconcileQueued = false;
export async function reconcileThread(): Promise<void> {
  if (!S.id) return;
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

export function scrollToHashTarget(): boolean {
  const h = (typeof location !== "undefined" && location.hash) || "";
  if (!h.startsWith("#item-") || jumpedHash === h) return false;
  const targetId = decodeURIComponent(h.slice("#item-".length));
  const node = S.nodes.get(targetId);
  if (!node) return false;
  jumpedHash = h;
  requestAnimationFrame(() => {
    node.scrollIntoView({ block: "center" });
    node.classList.add("g-jump-highlight");
    setTimeout(() => node.classList.remove("g-jump-highlight"), 2500);
  });
  return true;
}

let jumpedHash = "";
if (typeof window !== "undefined" && window.addEventListener) {
  window.addEventListener("hashchange", () => {
    jumpedHash = "";
    scrollToHashTarget();
  });
}

// bindThread wires the thread's scrolling: the pin to the newest message, the "new" pill, the
// Load older button, and loading older rows as the top comes into view.
export function bindThread(): void {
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
    newPillEl.addEventListener("click", pinToBottom);
    if (typeof thread.append === "function") thread.append(newPillEl);
    olderBtn?.addEventListener("click", () => { void loadOlder(); });
    thread.addEventListener("scroll", () => {
      if (!S.ready || loadingOlder) { lastScrollTop = thread.scrollTop; return; }
      const cur = thread.scrollTop;
      const dist = thread.scrollHeight - cur - thread.clientHeight;
      if (cur < lastScrollTop && dist > 40) {
        S.pinned = false;
      } else if (!S.pinned && dist <= 40) {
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
}

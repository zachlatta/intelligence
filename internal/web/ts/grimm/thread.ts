// The chat thread: the manager's words, reasoning and tool calls merged with the thread's own rows
// (the human's messages, updates, command output, notices, workflow cards), rendered by item id so
// streamed deltas touch only their row, and read a page at a time through the thread API as it scrolls up.

import { $, ICONS, el, errMsg, esc, sql, sqlText } from "./dom";
import { cleanUpdateBody } from "./markdown";
import { describeTool, statusHTML } from "./tools";
import { fleetThreadItems } from "./fleetpanel";
import { S, chipHTML, isPhone, knownNames, managerWorking, md, toast } from "./state";
import type { GrimmThreadDelta } from "../api/types.gen";
import type { GrimmMessageAttachment, GrimmThreadItem } from "./types";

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
    case "devbox_proposal":
      node = window.grimmRuns && typeof window.grimmRuns.renderDevboxCard === "function"
        ? window.grimmRuns.renderDevboxCard(it)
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
export function compareThreadItem(a: { at?: string; item_id: string }, b: { at?: string; item_id: string }): number {
  const xa = a.at || "";
  const ya = b.at || "";
  return xa < ya ? -1 : xa > ya ? 1 : a.item_id < b.item_id ? -1 : a.item_id > b.item_id ? 1 : 0;
}
export function syncNewPill(): void {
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
  const h = (typeof location !== "undefined" && location.hash) || "";
  if (h.startsWith("#item-") && jumpedHash !== h) {
    if (scrollToHashTarget()) {
      S.ready = true;
      S.pinned = false;
      $("#g-thread")?.classList.remove("g-loading");
      return;
    }
    if (fetchedHash !== h) {
      void jumpToHashTarget();
      return;
    }
  }
  S.ready = true;
  pinToBottom();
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
  // Partition S.order into manager turns separated by human messages or dividers. A turn's
  // workflow cards (workflow_request from `ctl workflow request`, workflow_attach from `ctl attach`)
  // merge into its reply, once per item, so several requests share one Approve all. A request
  // merges only while its proposal waits for the human; after that (approved, running, denied,
  // stale) it shows as its own status card, as it does before the runs data arrives.
  const runs = window.grimmRuns;
  const requestPending = (key: string): boolean =>
    !!(runs && typeof runs.isPendingProposal === "function" && runs.isPendingProposal(key));
  let turnStart = 0;
  const flushTurn = (from: number, to: number): void => {
    const msgs: { idx: number; it: GrimmThreadItem }[] = [];
    const cards: { idx: number; it: GrimmThreadItem }[] = [];
    for (let i = from; i < to; i++) {
      const id = S.order[i];
      if (!id) continue;
      const it = S.items.get(id);
      if (!it) continue;
      if (it.kind === "assistant_message") msgs.push({ idx: i, it });
      else if (it.kind === "workflow_attach" || it.kind === "workflow_request") cards.push({ idx: i, it });
    }
    if (!msgs.length || !cards.length) return;
    // One entry per item in the turn: an attach's note (the manager's words for the human) wins
    // over a request's summary, which the card shows anyway.
    const byKey = new Map<string, { entry: GrimmMessageAttachment; fromAttach: boolean }>();
    for (const c of cards) {
      const d = c.it.data || {};
      const key = d.itemKey || d.proposalId || d.runId || "";
      if (!key) continue;
      if (c.it.kind === "workflow_request" && !requestPending(key)) continue;
      // Attach to the next manager message in this turn, or else the last one before it.
      const nextMsg = msgs.find((m) => m.idx > c.idx) || msgs[msgs.length - 1];
      if (!nextMsg) continue;
      mergedAttachIds.add(c.it.item_id);
      const fromAttach = c.it.kind === "workflow_attach";
      const note = fromAttach ? (c.it.body || "") : "";
      const prev = byKey.get(key);
      if (prev) {
        if (fromAttach && !prev.fromAttach) {
          prev.entry.note = note;
          prev.fromAttach = true;
        }
        if (!prev.entry.proposalId && d.proposalId) prev.entry.proposalId = d.proposalId;
        if (!prev.entry.runId && d.runId) prev.entry.runId = d.runId;
        continue;
      }
      const entry: GrimmMessageAttachment = { itemKey: key, proposalId: d.proposalId || "", runId: d.runId || "", note };
      byKey.set(key, { entry, fromAttach });
      let list = byMsg.get(nextMsg.it.item_id);
      if (!list) {
        list = [];
        byMsg.set(nextMsg.it.item_id, list);
      }
      list.push(entry);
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
export function upsertItems(items: GrimmThreadItem[] | null | undefined, reset?: boolean, preservePlace?: boolean): void {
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
  if (S.ready && !preservePlace && !scrollToHashTarget() && stick) scrollBottom(true);
  fleetThreadItems(list);
}

// applyResetKeepingPlace applies a reset snapshot while the reader is scrolled up: rows older than
// the snapshot that the reader already loaded stay, everything else is replaced, and the place holds.
export function applyResetKeepingPlace(kept: GrimmThreadItem[], incoming: GrimmThreadItem[], prevIds: Set<string>): void {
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
  const freshCount = incoming.filter((it) => !prevIds.has(it.item_id) && !mergedAttachIds.has(it.item_id) && chatShows(it)).length;
  if (freshCount > 0) {
    S.unseen += freshCount;
    syncNewPill();
  }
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
  if (!relayoutRows()) return;
  if (S.ready && S.pinned) scrollBottom(true);
}

// refreshWorkflowCards re-merges the turns' workflow cards after the runs data changed: a request
// approved, denied or gone stale leaves its reply's actions and shows as its own status card.
export function refreshWorkflowCards(): void {
  const stick = nearBottom() && !loadingOlder;
  const byMsg = relayoutRows();
  if (!byMsg) return;
  const runs = window.grimmRuns;
  if (runs && typeof runs.syncMessageActions === "function") {
    for (const id of S.order) {
      const it = S.items.get(id);
      const node = S.nodes.get(id);
      if (it && node && it.kind === "assistant_message") runs.syncMessageActions(node, it.body || "", id);
    }
  }
  if (S.ready && stick) scrollBottom(true);
}

// relayoutRows renders the rows the chat now shows and drops the ones it hides (filtered out, or
// merged into a reply), in thread order; it returns the replies' merged workflow cards.
function relayoutRows(): Map<string, GrimmMessageAttachment[]> | null {
  const box = $("#g-items");
  if (!box) return null;
  const last = lastAssistantID();
  const { mergedAttachIds, byMsg } = reconcileWorkflowAttachments();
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
  return byMsg;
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

export interface ThreadAnchorSnapshot {
  anchor: Element | null;
  anchorId: string;
  anchorWorkedKey: string;
  anchorOffset: number;
  tTop: number;
  fromBottom: number;
}
export function captureThreadAnchor(): ThreadAnchorSnapshot | null {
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
export function restoreThreadAnchor(snap: ThreadAnchorSnapshot | null, fallbackFromBottom: boolean): void {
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
export async function loadOlder(): Promise<void> {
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
export async function jumpToLatest(): Promise<void> {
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

let reconcileInFlight = false;
let reconcileQueued = false;
export async function reconcileThread(): Promise<void> {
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

function focusHashNode(node: HTMLElement, h: string): void {
  const grp = typeof node.closest === "function" ? node.closest("details.g-worked") as HTMLDetailsElement | null : null;
  if (grp && !grp.open) grp.open = true;
  jumpedHash = h;
  S.pinned = false;
  requestAnimationFrame(() => {
    node.scrollIntoView({ block: "center" });
    node.classList.add("g-jump-highlight");
    setTimeout(() => node.classList.remove("g-jump-highlight"), 2500);
  });
}

export function scrollToHashTarget(): boolean {
  const h = (typeof location !== "undefined" && location.hash) || "";
  if (!h.startsWith("#item-") || jumpedHash === h) return false;
  const targetId = decodeURIComponent(h.slice("#item-".length));
  const node = S.nodes.get(targetId);
  if (!node) return false;
  focusHashNode(node, h);
  return true;
}

// jumpToHashTarget loads the page around a deep-linked item that is not on screen. When that page
// does not join the rows already loaded, the thread detaches from the live tail until the reader
// jumps back to the latest.
export async function jumpToHashTarget(): Promise<boolean> {
  const h = (typeof location !== "undefined" && location.hash) || "";
  if (!h.startsWith("#item-") || jumpedHash === h) return false;
  if (scrollToHashTarget()) return true;
  if (S.jumpingToHash || fetchedHash === h || !S.id) return false;
  const targetId = decodeURIComponent(h.slice("#item-".length));
  fetchedHash = h;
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

let jumpedHash = "";
let fetchedHash = "";
if (typeof window !== "undefined" && window.addEventListener) {
  window.addEventListener("hashchange", () => {
    jumpedHash = "";
    fetchedHash = "";
    if (!scrollToHashTarget()) void jumpToHashTarget();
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
}

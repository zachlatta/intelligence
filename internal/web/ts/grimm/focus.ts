// Worker focus: one worker's task, latest reply and bus updates, and its live log streamed from
// /api/grimm/sessions/{id}/workers/{name}/stream.

import { $, $$, PROVIDER, api, el, errMsg, esc, shortTime } from "./dom";
import { describeTool } from "./tools";
import { S, isArchived, isPhone, knownNames, md, root, toast, workerByName } from "./state";
import { busLi } from "./bus";
import { liveDescendants } from "./team";
import { setTab } from "./tabs";
import type { GrimmLogEntry, GrimmWorker } from "./types";

// ---------- worker focus ----------
export function closeFocusMenu(): void {
  const pop = $("#g-focus-more-pop"), btn = $("#g-focus-more-btn");
  if (pop) pop.hidden = true;
  if (btn) btn.setAttribute("aria-expanded", "false");
}
export function openFocus(name: string): void {
  if (!workerByName(name)) return;
  if (S.focus !== name) { S.focusEntries = new Map(); S.focusWorker = null; }
  S.focus = name;
  const focusEl = $("#g-focus"); if (focusEl) focusEl.hidden = false;
  closeFocusMenu();
  // On a phone the worker opens over the Fleet tab, which it came from.
  if (root) root.dataset.focus = name;
  if (isPhone()) setTab("fleet");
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
export function closeFocus(): void {
  S.focus = null;
  if (root) delete root.dataset.focus;
  const focusEl = $("#g-focus"); if (focusEl) focusEl.hidden = true;
  if (S.focusReconnectTimer) { clearTimeout(S.focusReconnectTimer); S.focusReconnectTimer = null; }
  closeFocusMenu();
  if (S.focusES) { S.focusES.close(); S.focusES = null; }
}
export function renderFocusHead(): void {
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
export function setFocusTab(tab: string): void {
  S.focusTab = tab;
  $$<HTMLButtonElement>("#g-focus-tabs button").forEach((b) => b.classList.toggle("active", b.dataset.ftab === tab));
  renderFocusBody(true);
}
export function logEntryNode(e: GrimmLogEntry, focusName: string | null): HTMLElement {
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
export function renderFocusBody(jump?: boolean): void {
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



// bindFocus wires the worker panel: close, its tabs, the direct message box and its ⋯ menu.
export function bindFocus(): void {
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
}

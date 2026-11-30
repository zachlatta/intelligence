// The bus: the Updates panel of what workers and the manager post to each other.

import { $, el, esc, shortTime } from "./dom";
import { S, chipHTML, knownNames, md, workerByName } from "./state";
import { renderFocusBody } from "./focus";
import type { GrimmBusMessage } from "./types";

export function busLi(m: GrimmBusMessage, openSet?: Set<string | number>): HTMLLIElement {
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
export function syncBusSysToggle(): void {
  const ul = $("#g-bus");
  const btn = $("#g-bus-sys-toggle");
  if (!ul || !btn) return;
  const sysCount = S.bus.filter((m) => m.kind === "system").length;
  btn.hidden = sysCount === 0;
  const showing = ul.classList.contains("show-system");
  btn.setAttribute("aria-pressed", showing ? "true" : "false");
  btn.textContent = showing ? `Hide system (${sysCount})` : `Show system (${sysCount})`;
}
export function addBus(items: GrimmBusMessage[]): void {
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



// bindBus wires the Updates panel's system-row toggle.
export function bindBus(): void {
  const busSysToggle = $("#g-bus-sys-toggle");
  if (busSysToggle) {
    busSysToggle.addEventListener("click", () => {
      const ul = $("#g-bus");
      if (!ul) return;
      ul.classList.toggle("show-system");
      syncBusSysToggle();
    });
  }
}

// rerenderBus redraws every bus row, after the session's worktree (which file links resolve
// against) changed.
export function rerenderBus(): void {
  const ul = $("#g-bus");
  if (!ul) return;
  ul.innerHTML = "";
  S.bus.forEach((m) => ul.append(busLi(m)));
}

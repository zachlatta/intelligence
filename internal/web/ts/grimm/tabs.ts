// The phone's tabs (Needs you, Fleet, Chat) and the left column's sheet.

import { $, $$ } from "./dom";
import { S, root } from "./state";
import { pinToBottom } from "./thread";

export function openSheet(which: string): void {
  if (!root) return;
  root.dataset.sheet = which;
  const bd = $("#g-sheet-backdrop");
  if (bd) bd.hidden = false;
  const title = $("#g-sheet-title");
  if (title) title.textContent = which === "directives" ? "Standing directives" : "Plans & Quota";
  const closeBtn = $("#g-sheet-close");
  if (closeBtn) closeBtn.focus();
}
export function closeSheet(): void {
  if (!root || !root.dataset.sheet) return;
  delete root.dataset.sheet;
  const bd = $("#g-sheet-backdrop");
  if (bd) bd.hidden = true;
}

// Each tab's scrolling element. A tab hidden with display: none can lose its scroll position in
// the browser, so setTab keeps each tab's offset and puts it back when the tab shows again; Chat
// pinned to its newest message stays pinned instead.
const TAB_SCROLLERS: Record<string, string> = { chat: "#g-thread", fleet: "#g-fleet", needs: "#g-needs-tray" };
const tabScroll = new Map<string, number>();

export function tabScroller(tab: string): HTMLElement | null {
  const sel = TAB_SCROLLERS[tab];
  return sel ? $(sel) : null;
}

function restoreTabScroll(tab: string): void {
  if (tab === "chat" && S.pinned) { pinToBottom(); return; }
  const el = tabScroller(tab);
  const top = tabScroll.get(tab);
  if (el && top !== undefined && el.scrollTop !== top) el.scrollTop = top;
}

export function setTab(tab: string): void {
  const prev = root ? root.dataset.tab || "" : "";
  if (prev && prev !== tab) {
    const out = tabScroller(prev);
    if (out) tabScroll.set(prev, out.scrollTop);
  }
  if (root) root.dataset.tab = tab;
  $$<HTMLButtonElement>("#g-tabs button").forEach((b) => {
    b.classList.toggle("active", b.dataset.tab === tab);
    b.setAttribute("aria-selected", b.dataset.tab === tab ? "true" : "false");
  });
  // The tray renders expanded while it is the Needs you tab.
  if (tab === "needs" || prev === "needs") window.grimmRuns?.renderTray();
  restoreTabScroll(tab);
  if (typeof requestAnimationFrame === "function") requestAnimationFrame(() => { if (root?.dataset.tab === tab) restoreTabScroll(tab); });
}



// bindTabs wires the phone's tabs and the sheet's close controls.
export function bindTabs(): void {
  const sheetClose = $("#g-sheet-close"), sheetBackdrop = $("#g-sheet-backdrop");
  if (sheetClose) sheetClose.addEventListener("click", closeSheet);
  if (sheetBackdrop) sheetBackdrop.addEventListener("click", closeSheet);
  $("#g-tabs")?.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    const b = target && typeof target.closest === "function" ? target.closest("button") as HTMLButtonElement | null : null;
    if (b && b.dataset.tab) setTab(b.dataset.tab);
  });

}

// Grimm, the home page. The page reads rows of the grimm_* views (the same ones /api/sql reads):
// the stream (/api/grimm/sessions/{id}/stream, server-sent events woken by the server's change
// hub) pushes them as they change, and a worker's live log streams the same way. Every change
// goes through a JSON route under /api/grimm/.
//
// This file wires the page; each surface is its own module under grimm/: state (what the stream
// last sent), thread (the chat), header, enddialog, team (the keyed roster), fleet, fleetview and
// fleetpanel (the phone's Fleet tab), tabs, panels (plans and directives), bus, focus (one worker),
// composer, fileviewer, push, stream and newsession.

import { $, $$, safeRawBlobType, since } from "./grimm/dom";
import { cleanUpdateBody, parseFileURL, resolveRelativePath } from "./grimm/markdown";
import { describeTool, grimmCalls, statusHTML } from "./grimm/tools";
import { PHONE_MQ, S, isArchived, md, root, toast } from "./grimm/state";
import { bindThread, nearBottom, reconcileThread, refilterChat, scrollBottom } from "./grimm/thread";
import { bindHeader, closeCapPopover, closePicker, closeRename, renderSession, setBarExpanded } from "./grimm/header";
import { bindEndDialog, closeEndDialog } from "./grimm/enddialog";
import { liveChildrenOf, subtreeOf, workerNode } from "./grimm/team";
import { bindPanels } from "./grimm/panels";
import { bindBus } from "./grimm/bus";
import { bindFocus, closeFocus, closeFocusMenu, openFocus, setFocusTab } from "./grimm/focus";
import { bindTabs, closeSheet, openSheet, setTab } from "./grimm/tabs";
import { bindFleet, fleetTick } from "./grimm/fleetpanel";
import { bindComposer, isSending, send, syncComposerState } from "./grimm/composer";
import { closeFileViewer, openFileViewer } from "./grimm/fileviewer";
import { initGrimmPush, isIOSPhone, isPhoneClient, isStandalonePWA } from "./grimm/push";
import { connect } from "./grimm/stream";
import { bindHosts, hostsTick } from "./grimm/hosts";
import { bindNew } from "./grimm/newsession";
import { bindSessionList } from "./grimm/sessionlist";
import { bindNow, nowTick } from "./grimm/nowbar";

window.grimmMd = md;

// Update relative timestamps in place every 1s without rebuilding the #g-roster DOM.
function tickTimes(): void {
  renderSession();
  fleetTick();
  nowTick();
  const roster = $("#g-roster");
  if (!roster) return;
  for (const span of $$(".g-since[data-since]", roster)) {
    const t = since((span as HTMLElement).dataset.since);
    if (span.textContent !== t) span.textContent = t;
  }
}

function bindSession(): void {
  const composer = $("#g-composer");
  const input = $<HTMLTextAreaElement>("#g-input");
  const picker = $<HTMLInputElement>("#g-attach-picker");
  if (!composer || !input || !picker) return;

  bindComposer(composer, input, picker);
  bindThread();
  bindHeader();
  bindEndDialog();
  bindPanels();
  bindFocus();
  bindBus();
  bindTabs();
  bindFleet(() => openSheet("quota"));
  bindNow({ openWorker: (name) => openFocus(name), openNeeds: () => window.grimmRuns?.openNeedsYou?.() });
  // Crossing the phone breakpoint changes what the chat shows (update rows move to Fleet).
  const phoneMQ = matchMedia(PHONE_MQ);
  if (phoneMQ && typeof phoneMQ.addEventListener === "function") phoneMQ.addEventListener("change", () => refilterChat());

  document.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    if (!target || typeof target.closest !== "function") return;
    const fileLink = target.closest("a.g-file-link") as HTMLElement | null;
    if (fileLink && fileLink.dataset.filePath) {
      e.preventDefault();
      void openFileViewer(fileLink.dataset.filePath, fileLink.dataset.fileHash || "");
      return;
    }
    const chip = target.closest(".g-wchip, .g-card, .g-fl-open") as HTMLElement | null;
    if (chip && chip.dataset.worker) { e.preventDefault(); openFocus(chip.dataset.worker); }
  });
  document.addEventListener("keydown", (e) => {
    const target = e.target as Element | null;
    const card = target && typeof target.closest === "function" ? target.closest(".g-card") as HTMLElement | null : null;
    if (card && card.dataset.worker && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); openFocus(card.dataset.worker); }
  });
  // mobile visualViewport / virtual-keyboard handling: keep the composer above the keyboard,
  // collapse top chrome while typing, and keep the thread pinned to the latest message
  const mobileMQ = matchMedia(PHONE_MQ);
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
      large: true,
      send: () => send(),
      warn: (msg: string) => toast(msg, true),
      active: () => !isSending() && ($("#g-cap-pop")?.hidden ?? true) && ($("#g-rename-pop")?.hidden ?? true) && !S.focus && !$(".g-lightbox") && root?.dataset.tab === "chat",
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
      const renamePop = $("#g-rename-pop"); if (renamePop && !renamePop.hidden) { closeRename(true); return; }
      const fPop = $("#g-focus-more-pop"); if (fPop && !fPop.hidden) { closeFocusMenu(); return; }
      const target = e.target as Element | null;
      if (S.focus && !(target && typeof target.closest === "function" && target.closest(".g-box"))) { closeFocus(); return; }
    }
    if (e.key === "/" && !isArchived() && (document.activeElement === document.body || !document.activeElement)) { e.preventDefault(); input.focus(); }
  });
  setInterval(tickTimes, 1000);
  bindHosts(S.id);
  setInterval(hostsTick, 10000);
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

if (root) { bindSession(); void initGrimmPush(); } else { bindNew(); bindSessionList(); }
// for tests and the console
window.grimmLabels = { describeTool, grimmCalls, md, statusHTML, parseFileURL, resolveRelativePath, cleanUpdateBody, safeRawBlobType, isPhoneClient, isIOSPhone, isStandalonePWA, openFocus, setFocusTab, liveChildrenOf, subtreeOf, workerNode, setTab };

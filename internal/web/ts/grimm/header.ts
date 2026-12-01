// The header: session title, manager state pill, the session picker, the live-worker cap popover
// and the ⋯ menu.

import { archiveGrimmWorkers, updateGrimmSession } from "../api/grimm";
import { $, errMsg, esc, shortModelName, since } from "./dom";
import { S, isArchived, root, toast } from "./state";
import { flushAllMarkdown, lastAssistantID } from "./thread";
import { openSheet } from "./tabs";

// ---------- header, session picker, end dialog, worker cap popover, and manager ----------
export function renderSession(): void {
  const s = S.session;
  if (!s.id) return;
  const archived = s.status === "archived";
  if (root) root.dataset.status = s.status || "active";
  const repoEl = $("#g-repo"); if (repoEl) repoEl.textContent = s.title || s.repo || "";
  const branchEl = $("#g-branch"); if (branchEl) branchEl.textContent = s.branch || "";
  const pickerLabel = $("#g-picker-label");
  // The host is the #g-mgr-host badge beside the picker, where a long title cannot truncate it.
  if (pickerLabel) pickerLabel.textContent = s.title || s.repo || "";
  setCurrentPickerName(s.title || s.repo || "");
  const moreRename = $("#g-more-rename"); if (moreRename) moreRename.hidden = archived;
  const pickerRename = $("#g-picker-rename"); if (pickerRename) pickerRename.hidden = archived;
  if (archived) closeRename(false);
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

export function openPicker(): void {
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
export function closePicker(refocusBtn?: boolean): void {
  const pop = $("#g-picker-pop"), btn = $("#g-picker-btn");
  if (!pop || pop.hidden) return;
  pop.hidden = true;
  if (btn) {
    btn.setAttribute("aria-expanded", "false");
    if (refocusBtn) btn.focus();
  }
}

// setCurrentPickerName shows a renamed session's title on its row in the session picker, keeping
// the row's Sandbox tag.
function setCurrentPickerName(name: string): void {
  const el = $(".g-picker-list a.is-current .g-picker-name");
  if (!el || !name) return;
  const first = el.firstChild;
  const text = first && first.nodeType === 3 ? first : null;
  const want = name + ((text ? text.nextSibling : first) ? " " : ""); // the space before the Sandbox tag
  if (text) {
    if (text.textContent !== want) text.textContent = want;
  } else {
    el.insertBefore(document.createTextNode(want), first);
  }
}

// ---------- rename ----------
// The rename popover sits under the session picker. Enter (or Save) saves through
// PUT /api/grimm/sessions/{id} {"title"}; Escape (or Cancel) closes it unchanged.
let renameSaving = false;
export const renameMaxBytes = 200;
export function openRename(): void {
  const pop = $("#g-rename-pop"), inp = $<HTMLInputElement>("#g-rename-input"), err = $("#g-rename-error");
  if (!pop || !inp || S.session.status === "archived") return;
  closePicker(false);
  closeCapPopover(false);
  setBarExpanded(false);
  if (err) err.textContent = "";
  inp.value = S.session.title || S.session.repo || "";
  pop.hidden = false;
  if (matchMedia("(max-width: 780px)").matches) {
    const btn = $("#g-picker-btn");
    const r = btn ? btn.getBoundingClientRect() : null;
    const anchor = r && r.height > 0 ? r.bottom : ($(".g-bar")?.getBoundingClientRect().bottom || 40);
    pop.style.top = Math.round(anchor + 6) + "px";
  } else {
    pop.style.top = "";
  }
  inp.focus();
  inp.select();
}
export function closeRename(refocus?: boolean): void {
  const pop = $("#g-rename-pop");
  if (!pop || pop.hidden) return;
  pop.hidden = true;
  const err = $("#g-rename-error"); if (err) err.textContent = "";
  if (refocus) $("#g-picker-btn")?.focus();
}
// renameProblem says what is wrong with a proposed title, or "" when it can be saved.
export function renameProblem(raw: string): string {
  const t = raw.trim();
  if (!t) return "Enter a name.";
  if (new TextEncoder().encode(t).length > renameMaxBytes) return `Keep the name under ${renameMaxBytes} characters.`;
  return "";
}
export async function saveRename(): Promise<void> {
  if (renameSaving) return;
  const pop = $("#g-rename-pop"), inp = $<HTMLInputElement>("#g-rename-input"), err = $("#g-rename-error"), saveBtn = $<HTMLButtonElement>("#g-rename-save");
  if (!pop || pop.hidden || !inp) return;
  const problem = renameProblem(inp.value);
  if (problem) {
    if (err) err.textContent = problem;
    inp.focus();
    return;
  }
  const title = inp.value.trim();
  if (title === (S.session.title || "")) {
    closeRename(true);
    return;
  }
  if (err) err.textContent = "";
  renameSaving = true;
  if (saveBtn) saveBtn.disabled = true;
  inp.readOnly = true;
  try {
    await updateGrimmSession(S.id, { title });
    S.session.title = title;
    renderSession();
    closeRename(true);
    toast(`Renamed to “${title}”.`);
  } catch (e) {
    if (err) err.textContent = `Could not rename: ${errMsg(e)}`;
    inp.focus();
  } finally {
    renameSaving = false;
    if (saveBtn) saveBtn.disabled = false;
    inp.readOnly = false;
  }
}

let capSaving = false;
export function capLimit(): number { return +(root?.dataset.capLimit || 0) || 100; }
export function openCapPopover(): void {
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
export function closeCapPopover(refocusBtn?: boolean): void {
  const pop = $("#g-cap-pop"), btn = $("#g-cap");
  if (!pop || pop.hidden) return;
  pop.hidden = true;
  if (btn) btn.setAttribute("aria-expanded", "false");
  const errEl = $("#g-cap-error"); if (errEl) errEl.textContent = "";
  if (refocusBtn && btn) btn.focus();
}
export async function saveCapPopover(): Promise<void> {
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
    await updateGrimmSession(S.id, { maxWorkers: n });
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



// setBarExpanded opens or closes the header's ⋯ menu.
export function setBarExpanded(open: boolean): void {
  const bar = $(".g-bar"), barToggle = $("#g-bar-toggle"), morePop = $("#g-more-pop");
  if (!bar || !barToggle) return;
  bar.classList.toggle("is-expanded", open);
  barToggle.setAttribute("aria-expanded", open ? "true" : "false");
  if (morePop) morePop.hidden = !open;
}

// bindHeader wires the header: Archive all, the worker cap popover, the session picker and the ⋯ menu.
export function bindHeader(): void {
  $("#g-archive-all")?.addEventListener("click", async () => {
    setBarExpanded(false);
    const live = S.workers.filter((w) => w.status !== "archived");
    if (!live.length) return toast("No workers to archive.");
    if (!confirm(`Archive all ${live.length} worker(s)? Files in the worktree stay.`)) return;
    toast("Archiving… (this takes ~20 s per agent, in parallel)");
    try {
      const r = await archiveGrimmWorkers(S.id);
      const archived = Array.isArray(r.archived) ? r.archived : [];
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

  // rename popover: from the ⋯ menu or the session picker
  $("#g-more-rename")?.addEventListener("click", (e) => { e.stopPropagation(); openRename(); });
  $("#g-picker-rename")?.addEventListener("click", (e) => { e.stopPropagation(); openRename(); });
  $("#g-rename-pop")?.addEventListener("submit", (e) => { e.preventDefault(); void saveRename(); });
  $("#g-rename-cancel")?.addEventListener("click", () => closeRename(true));
  $("#g-rename-input")?.addEventListener("keydown", (e) => {
    if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); closeRename(true); }
  });
  $("#g-rename-input")?.addEventListener("input", () => { const err = $("#g-rename-error"); if (err) err.textContent = ""; });
  document.addEventListener("mousedown", (e) => {
    const pop = $("#g-rename-pop");
    if (pop && !pop.hidden && !pop.contains(e.target as Node | null)) closeRename(false);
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


  // header overflow menu (⋯): New session, Plans & Quota, Directives, worker cap, host resources (mobile), sandbox/model info, Archive all, End session
  const bar = $(".g-bar"), barToggle = $("#g-bar-toggle"), morePop = $("#g-more-pop"), moreWrap = $("#g-more-wrap");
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

}

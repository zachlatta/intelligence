// Ending a session: the confirm dialog, which inspects the worktree for uncommitted changes and
// offers to delete it.

import { archiveGrimmSession, requestGrimmWorktreeDiff } from "../api/grimm";
import type { GrimmWorktreeDiffResponse } from "../api/types.gen";
import { $, $$, el, errMsg, esc, formatUnifiedDiff, sql } from "./dom";
import { S, isArchived } from "./state";
import { closeCapPopover, closePicker, setBarExpanded } from "./header";
import type { GrimmWorktreeDiffFile } from "./types";

let endingSession = false;
let endCheckToken = 0;
let endWtTouched = false;
let endDiffFiles: GrimmWorktreeDiffFile[] = [];

export function renderEndDiffFile(idx: number): void {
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
export function renderEndDiff(files: GrimmWorktreeDiffFile[] | undefined): void {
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
export function setEndWtStatus(state: string, text: string): void {
  const st = $("#g-end-wt-status");
  if (!st) return;
  st.dataset.state = state;
  st.textContent = text;
}
export async function loadWorktreeDiff(token: number): Promise<void> {
  const chk = $<HTMLInputElement>("#g-end-delete-wt");
  const box = $("#g-end-diff");
  const modal = $("#g-end-modal");
  if (box) box.hidden = true;
  modal?.classList.remove("has-diff");
  endDiffFiles = [];
  if (chk) { chk.checked = false; chk.disabled = false; }

  setEndWtStatus("checking", "Checking worktree for uncommitted changes…");
  let req: GrimmWorktreeDiffResponse;
  try {
    req = await requestGrimmWorktreeDiff(S.id);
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
export function openEndDialog(): void {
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
export function closeEndDialog(refocusBtn?: boolean): void {
  if (endingSession) return;
  const dlg = $("#g-end-dialog");
  if (!dlg || dlg.hidden) return;
  endCheckToken++;
  dlg.hidden = true;
  const errEl = $("#g-end-error"); if (errEl) errEl.textContent = "";
  if (refocusBtn) $("#g-end-session")?.focus();
}
export async function confirmEndSession(): Promise<void> {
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
    const r = await archiveGrimmSession(S.id, { deleteWorktree: !!(chk && chk.checked) });
    location.href = r.nextUrl || "/";
  } catch (e) {
    if (err) err.textContent = errMsg(e);
    endingSession = false;
    if (confirmBtn) { confirmBtn.disabled = false; confirmBtn.textContent = "End session"; }
    if (cancelBtn) cancelBtn.disabled = false;
    if (chk && S.session.workspace_id) chk.disabled = false;
  }
}



// bindEndDialog wires End session and its confirm dialog.
export function bindEndDialog(): void {
  // end session confirm dialog
  $("#g-end-session")?.addEventListener("click", () => { setBarExpanded(false); openEndDialog(); });
  $("#g-end-cancel")?.addEventListener("click", () => closeEndDialog(true));
  $("#g-end-confirm")?.addEventListener("click", () => { void confirmEndSession(); });
  $("#g-end-delete-wt")?.addEventListener("change", () => { endWtTouched = true; });
  $("#g-end-dialog")?.addEventListener("click", (e) => {
    if (e.target === $("#g-end-dialog")) closeEndDialog(true);
  });

}

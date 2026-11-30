// The composer: the message box, inline attachment drafts, and the optimistic bubble a message
// shows until the thread confirms it.

import { uploadAttachment } from "../api/client";
import { interruptGrimmManager, postGrimmMessage } from "../api/grimm";
import type { GrimmMessageResponse } from "../api/types.gen";
import { $, $$, el, errMsg, esc } from "./dom";
import { S, toast } from "./state";
import { humanText, jumpToLatest, reconcileOptimistic, scrollBottom, upsertItems } from "./thread";
import { renderSession } from "./header";
import { getDeviceID, isPhoneClient, pushState } from "./push";
import { revokeFileBlobURLs } from "./fileviewer";
import type { GrimmThreadItem } from "./types";

export interface DraftAttachment {
  file: File;
  name: string;
  isImage: boolean;
  preview: string;
  reference: string | null;
}

// ---------- composer & inline attachment drafts ----------
export const MAX_ATTACHMENTS = 8;
export const MAX_FILE_BYTES = 4 * 1024 * 1024;
export const MAX_TOTAL_BYTES = 8 * 1024 * 1024;
export const drafts: DraftAttachment[] = [];
let checking = 0;
let sending = false;
let nextClientId = 0;

export function isSending(): boolean {
  return sending;
}

export function draftStorageKey(): string { return S.id ? `grimm:draft:${S.id}` : ""; }
export function saveTextDraft(val: string): void {
  try {
    const k = draftStorageKey();
    if (!k) return;
    if (val) sessionStorage.setItem(k, val); else sessionStorage.removeItem(k);
  } catch (_) { /* ignore storage quota/privacy errors */ }
}
export function loadTextDraft(): string {
  try {
    const k = draftStorageKey();
    return k ? (sessionStorage.getItem(k) || "") : "";
  } catch (_) { return ""; }
}

export function attachStatus(msg: string, isError?: boolean): void {
  const s = $("#g-attach-status");
  if (!s) return;
  s.textContent = msg || "";
  s.classList.toggle("is-error", !!isError);
}
export function showAttachCount(): void {
  const n = drafts.length;
  if (!n) { attachStatus(""); return; }
  const noun = drafts.every((d) => d.isImage) ? (n === 1 ? "image" : "images") : (n === 1 ? "file" : "files");
  attachStatus(`${n} ${noun} ready · ${MAX_ATTACHMENTS} max per message`);
}
export function fileBadge(name: string): string {
  const dot = name.lastIndexOf(".");
  const ext = dot > 0 ? name.slice(dot + 1).replace(/[^a-zA-Z0-9]/g, "").toUpperCase().slice(0, 4) : "";
  return ext || "FILE";
}
export function fileLabel(file: File, detectedType: string): string {
  const raw = (file.name || "").trim();
  if (raw) return raw;
  const extMap: Record<string, string> = { "image/png": "png", "image/jpeg": "jpg", "image/gif": "gif", "image/webp": "webp" };
  const ext = extMap[detectedType || file.type];
  return ext ? `pasted-image.${ext}` : "pasted-file";
}
export async function detectImageType(file: File): Promise<string> {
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
export function renderDrafts(): void {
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
export async function addFiles(fileList: FileList | File[] | null | undefined): Promise<void> {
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
export function readFileBase64(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onerror = () => reject(new Error("Could not read file."));
    reader.onload = () => resolve(String(reader.result || "").split(",")[1] || "");
    reader.readAsDataURL(file);
  });
}
export async function uploadDrafts(rawText: string, list: DraftAttachment[]): Promise<string> {
  if (!list.length) return rawText;
  const todo = list.filter((d) => !d.reference);
  if (todo.length) {
    attachStatus(todo.length === 1 ? `Uploading ${todo[0]?.isImage ? "image" : "file"}…` : `Uploading ${todo.length} files…`);
    await Promise.all(todo.map(async (d) => {
      const data = await readFileBase64(d.file);
      const res = await uploadAttachment({ name: d.name, data }, { redirectOnUnauthorized: true });
      d.reference = res.reference || "";
    }));
  }
  const heading = list.every((d) => d.isImage) ? "Attached images:" : "Attached files:";
  return (rawText ? rawText + "\n\n" : "") + heading + "\n" + list.map((d) => d.reference).join("\n");
}
export function setSending(active: boolean): void {
  sending = active;
  const sendBtn = $<HTMLButtonElement>("#g-send"); if (sendBtn) sendBtn.disabled = active || checking > 0;
  const attachBtn = $<HTMLButtonElement>("#g-attach-btn"); if (attachBtn) attachBtn.disabled = active;
  const mic = $<HTMLButtonElement>("#dictate");
  if (mic) mic.disabled = active;
  const input = $<HTMLTextAreaElement>("#g-input"); if (input) input.readOnly = active;
  const draftsList = $("#g-attach-drafts");
  if (draftsList) $$<HTMLButtonElement>(".g-draft-remove", draftsList).forEach((b) => { b.disabled = active; });
}

export function syncComposerState(): void {
  const composer = $("#g-composer");
  const input = $<HTMLTextAreaElement>("#g-input");
  if (!composer || !input) return;
  const has = input.value.trim().length > 0 || drafts.length > 0;
  composer.classList.toggle("has-draft", has);
}
export function autosize(): void {
  const t = $<HTMLTextAreaElement>("#g-input");
  if (!t) return;
  t.style.height = "auto";
  t.style.height = Math.min(216, t.scrollHeight) + "px";
  syncComposerState();
}
export function dropOptimistic(cid: string): void {
  if (!cid) return;
  S.optimistic.delete(cid);
  S.items.delete(cid);
  const idx = S.order.indexOf(cid);
  if (idx >= 0) S.order.splice(idx, 1);
  const oldNode = S.nodes.get(cid);
  if (oldNode) { oldNode.remove(); S.nodes.delete(cid); }
  const emptyEl = $("#g-empty"); if (emptyEl) emptyEl.hidden = S.items.size > 0;
}
export function addOptimistic(raw: string): string {
  const cid = `pending-${++nextClientId}`;
  const item: GrimmThreadItem = { item_id: cid, at: new Date().toISOString(), kind: "human", sender: "human", body: raw, data: { clientId: cid }, delivered_at: null };
  S.optimistic.set(cid, item);
  if (S.session.manager_state !== "working" && S.session.manager_state !== "starting") S.optimisticWorking = true;
  upsertItems([item], false);
  renderSession();
  return cid;
}
export function reconcileSentMessage(clientId: string, res: GrimmMessageResponse, text: string): void {
  const messageId = res && res.messageId ? res.messageId : undefined;
  if (!clientId || !S.optimistic.has(clientId) || !messageId) return;
  if (S.items.has("m" + messageId)) reconcileOptimistic([{ kind: "human", item_id: "m" + messageId, body: text }]);
  else {
    const pending = S.optimistic.get(clientId);
    if (pending) pending.messageId = messageId;
  }
}
export async function send(): Promise<void> {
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
    const res = await postGrimmMessage(S.id, {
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



// bindComposer wires the message box: send, the text draft, attachments (picker, paste, drop), Stop and the suggestions.
export function bindComposer(composer: HTMLElement, input: HTMLTextAreaElement, picker: HTMLInputElement): void {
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

  $("#g-stop")?.addEventListener("click", async () => { try { await interruptGrimmManager(S.id); } catch (e) { toast(errMsg(e), true); } });
  $("#g-suggest")?.addEventListener("click", (e) => {
    const target = e.target as Element | null;
    const b = target && typeof target.closest === "function" ? target.closest("button") : null;
    if (b && !sending) { input.value = b.textContent || ""; saveTextDraft(input.value); autosize(); input.focus(); }
  });
}

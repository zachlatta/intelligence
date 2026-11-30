// The file viewer: a file link in the thread opens the file, read on the session's host through
// /api/grimm/sessions/{id}/read-file and the commands table.

import { $, api, el, errMsg, esc, formatBytes, parseLineRange, renderCodeLines, safeRawBlobType, sql } from "./dom";
import { S, knownNames, md, toast } from "./state";
import type { GrimmReadFileResult } from "./types";

// ---------- file viewer modal ----------
let fileReqSeq = 0;
let fileBlobURLs: string[] = [];
export function revokeFileBlobURLs(): void {
  for (const u of fileBlobURLs) {
    try { URL.revokeObjectURL(u); } catch (_) { /* ignore */ }
  }
  fileBlobURLs = [];
}
export function closeFileViewer(): void {
  fileReqSeq++;
  revokeFileBlobURLs();
  $("#g-file-modal")?.remove();
}
export function fileResultToBytes(res: GrimmReadFileResult): Uint8Array<ArrayBuffer> {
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
export function makeFileBlobURL(bytes: Uint8Array<ArrayBuffer>, type: string): string {
  const u = URL.createObjectURL(new Blob([bytes], { type }));
  fileBlobURLs.push(u);
  return u;
}
export async function pollReadFileCommand(cmdID: string, seq: number, modal: HTMLElement): Promise<GrimmReadFileResult | null> {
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
export async function openFileViewer(filePath: string, hash: string): Promise<void> {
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

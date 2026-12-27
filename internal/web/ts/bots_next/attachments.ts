// Files in messages: an [attachment:<id>] reference arrives as a .bot-attachment the server made
// (bots_stream.go botMessageHTML). An image shows in its place, and opens over the chat (pictures.ts); any other
// file is a button that downloads it, reading its bytes only then. And the files picked to send.

import { querySQLRows, uploadAttachment } from "../api/client";
import { attachmentDataQuery } from "../bots/logic";
import type { SendFile, StoredOutboxFile } from "./outbox";
import { failed, loading, show, type Picture } from "./pictures";

export const IMAGE_TYPES = ["image/png", "image/jpeg", "image/gif", "image/webp"];
const MAX_FILES = 8;
const MAX_FILE = 4 * 1024 * 1024;
const MAX_TOTAL = 8 * 1024 * 1024;
export const LIMITS = "up to 8 files, 4 MiB each, 8 MiB total";

/** Unlike picking a batch, editing needs room for the whole message before making any previews. */
export function overLimit(have: Picked[], incoming: StoredOutboxFile[]): string[] {
  let count = have.length;
  let total = have.reduce((n, f) => n + f.size, 0);
  const refused: string[] = [];
  for (const { name, blob } of incoming) {
    if (!blob.size || blob.size > MAX_FILE || count >= MAX_FILES || total + blob.size > MAX_TOTAL) {
      refused.push(name);
      continue;
    }
    count++;
    total += blob.size;
  }
  return refused;
}

type Say = (text: string, warn?: boolean) => void;

// Image previews by attachment id, kept for the visit so a chat shown again does not blink.
const previews = new Map<string, string>();

async function readFiles(ids: string[]): Promise<Map<string, Blob>> {
  const out = new Map<string, Blob>();
  const q = attachmentDataQuery(ids);
  if (!q) return out;
  for (const [id, media, b64] of (await querySQLRows(q, { redirectOnUnauthorized: true })) as [string, string, string][]) {
    const bytes = Uint8Array.from(atob(b64.replace(/\s/g, "")), (c) => c.charCodeAt(0));
    out.set(id, new Blob([bytes], { type: media }));
  }
  return out;
}

/** showImage shows the image id in chip, from url, its bytes. One not known before keeps its place until it is drawn: a chat at its end that grew shorter for a moment would let go of the end. */
function showImage(chip: HTMLElement, id: string, name: string, url: string, say: Say, known: boolean): void {
  const img = document.createElement("img");
  img.src = url;
  show(chip, img, imageOf(chip, id, name, say, url), known, true);
}

/** imageOf is what the place of image id needs when it does not load; url is of the bytes that came, if any did. */
function imageOf(chip: HTMLElement, id: string, name: string, say: Say, url?: string): Picture {
  return {
    name,
    raw: url ?? (() => void download(id, name, say)),
    retry: () => {
      previews.delete(id);
      void loadImages([[id, chip, name]], say);
    },
  };
}

type Waiting = [id: string, chip: HTMLElement, name: string];

async function loadImages(waiting: Waiting[], say: Say): Promise<void> {
  for (const [, chip, name] of waiting) loading(chip, name);
  let blobs = new Map<string, Blob>();
  try {
    blobs = await readFiles(waiting.map(([id]) => id));
  } catch {
    // each says so in its place
  }
  for (const [id, chip, name] of waiting) {
    const blob = blobs.get(id);
    const url = previews.get(id) ?? (blob && URL.createObjectURL(blob));
    if (!url) {
      failed(chip, imageOf(chip, id, name, say));
      continue;
    }
    previews.set(id, url);
    showImage(chip, id, name, url, say, false);
  }
}

/** showFiles makes the attachments within nodes usable. */
export function showFiles(nodes: Iterable<Node>, say: Say): void {
  const waiting: Waiting[] = [];
  for (const node of nodes) {
    if (!(node instanceof HTMLElement)) continue;
    const chips = [...node.querySelectorAll<HTMLElement>("[data-attachment-id]")];
    if (node.matches("[data-attachment-id]")) chips.unshift(node);
    for (const chip of chips) {
      const id = chip.dataset.attachmentId ?? "";
      const name = chip.dataset.name || "file";
      if (IMAGE_TYPES.includes(chip.dataset.mediaType ?? "")) {
        const known = previews.get(id);
        if (known) showImage(chip, id, name, known, say, true);
        else waiting.push([id, chip, name]);
        continue;
      }
      const b = document.createElement("button");
      b.type = "button";
      b.textContent = name;
      b.title = `Download ${name}`;
      b.addEventListener("click", () => void download(id, name, say));
      chip.replaceChildren(b);
    }
  }
  if (waiting.length) void loadImages(waiting, say);
}

async function download(id: string, name: string, say: Say): Promise<void> {
  try {
    const blob = (await readFiles([id])).get(id);
    if (!blob) throw new Error(`${name} is not available.`);
    const a = document.createElement("a");
    a.href = URL.createObjectURL(blob);
    a.download = name;
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 60_000);
  } catch (err) {
    say(err instanceof Error ? err.message : String(err), true);
  }
}

/** Picked is a file waiting in a composer. */
export interface Picked extends SendFile {
  key: string;
  size: number;
  blob: Blob;
  source?: { id: string; index: number };
  preview: string; // owned by the draft, never shared with the sent picture
}

let picks = 0;

export function pick(file: File | StoredOutboxFile): Picked {
  const blob = "blob" in file ? file.blob : file;
  const isImage = "isImage" in file ? file.isImage : IMAGE_TYPES.includes(blob.type);
  const preview = isImage ? URL.createObjectURL(blob) : "";
  const name = file.name.trim() || (isImage ? `pasted-image.${blob.type.slice(6).replace("jpeg", "jpg")}` : "pasted-file");
  return {
    key: `f${++picks}`,
    name,
    size: blob.size,
    isImage,
    preview,
    blob,
    reference: "reference" in file ? file.reference ?? "" : "",
    upload: () => uploadBlob({ name, blob }),
    sent(reference) {
      const id = /[0-9a-f]{8}-[0-9a-f-]{27}/.exec(reference)?.[0];
      if (id && isImage && !previews.has(id)) previews.set(id, URL.createObjectURL(blob));
    },
  };
}

/** uploadBlob uploads a stored file blob (e.g. restored from IndexedDB after reload). */
export async function uploadBlob(f: { name: string; blob: Blob }): Promise<string> {
  const { reference } = await uploadAttachment({ name: f.name, data: await base64(f.name, f.blob) }, { redirectOnUnauthorized: false });
  return reference;
}

function base64(name: string, file: Blob): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onerror = () => reject(new Error(`Could not read ${name}.`));
    reader.onload = () => resolve(String(reader.result).split(",")[1] ?? "");
    reader.readAsDataURL(file);
  });
}

/** addFiles is have with what fits of incoming, and the names of the rest. */
export function addFiles(have: Picked[], incoming: Iterable<File>): { files: Picked[]; refused: string[] } {
  const files = have.slice();
  let total = files.reduce((n, f) => n + f.size, 0);
  const refused: string[] = [];
  for (const f of incoming) {
    if (!f.size || f.size > MAX_FILE || files.length >= MAX_FILES || total + f.size > MAX_TOTAL) {
      refused.push(f.name.trim() || "Unnamed file");
      continue;
    }
    total += f.size;
    files.push(pick(f));
  }
  return { files, refused };
}

export function dropPick(f: Picked): void {
  if (!f.preview) return;
  const view = document.querySelector("dialog[data-lightbox]");
  const release = (): void => URL.revokeObjectURL(f.preview);
  if (view?.querySelector("img")?.src === f.preview) view.addEventListener("close", release, { once: true });
  else release();
}

/** clipboardFiles are the files a paste holds, if any. */
export function clipboardFiles(d: DataTransfer | null): File[] {
  if (!d) return [];
  if (d.files.length) return [...d.files];
  return [...d.items].filter((i) => i.kind === "file").map((i) => i.getAsFile()).filter((f) => f !== null);
}

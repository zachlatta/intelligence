// What the app remembers in the browser between visits: drafts, unsent messages and where each
// thread was scrolled to. All of it is a convenience: a browser that keeps nothing still works.

import { dropPick, pick, type Picked } from "./attachments";
import { readable, type OutboxFileStore, type StoredOutboxFile } from "./outbox";
import type { Entries } from "./tabs";

export interface KeyValue {
  /** keys are those that start with prefix. */
  keys(prefix: string): string[];
  read<T>(key: string): T | null;
  write(key: string, value: unknown): boolean | void;
}

const PREFIX = "bots-next:";

/** browserStore keeps JSON under PREFIX in s (localStorage, sessionStorage). */
export function browserStore(s: () => Storage): KeyValue {
  return {
    keys(prefix) {
      try {
        return Object.keys(s()).filter((k) => k.startsWith(PREFIX + prefix)).map((k) => k.slice(PREFIX.length));
      } catch {
        return [];
      }
    },
    read<T>(key: string): T | null {
      try {
        const raw = s().getItem(PREFIX + key);
        return raw === null ? null : (JSON.parse(raw) as T);
      } catch {
        return null;
      }
    },
    write(key, value) {
      try {
        if (value === null || (Array.isArray(value) && !value.length)) {
          s().removeItem(PREFIX + key);
          return true;
        }
        s().setItem(PREFIX + key, JSON.stringify(value));
        return true;
      } catch {
        return false; // storage full or turned off
      }
    },
  };
}

export interface Draft {
  botId: string;
  text: string;
  files?: { id: string; index: number; name: string; reference: string }[];
  omitted?: string[]; // files missing when an unsent message was edited
}

/** Drafts are kept per thread and tab, even when the thread's pane is no longer mounted. */
export class Drafts {
  private readonly byThread: Map<string, Draft>;
  private readonly picked = new Map<string, Picked[]>();
  private fullWarned = false;
  constructor(private readonly stored: Entries<Draft>, private readonly onFull?: () => void, private readonly store?: OutboxFileStore) {
    this.byThread = new Map(stored.own());
  }
  get(threadId: string): string {
    return this.byThread.get(threadId)?.text ?? "";
  }
  get waitingFiles(): ReadonlyMap<string, Picked[]> {
    return this.picked;
  }
  files(threadId: string): Picked[] {
    return this.picked.get(threadId) ?? [];
  }
  loading(threadId: string): boolean {
    return !this.picked.has(threadId) && !!this.byThread.get(threadId)?.files?.length;
  }
  omitted(threadId: string): string[] {
    return this.byThread.get(threadId)?.omitted ?? [];
  }
  dismissOmitted(threadId: string): void {
    const draft = this.byThread.get(threadId);
    if (draft?.omitted?.length) this.write(threadId, { ...draft, omitted: undefined });
  }
  private opened(threadId: string, id: string, index: number): Picked | undefined {
    return this.files(threadId).find((f) => f.source?.id === id && f.source.index === index);
  }
  /** A failed read is not a removal. Keep the original slots available to retry. */
  unavailable(threadId: string): string[] {
    const saved = this.byThread.get(threadId)?.files ?? [];
    return saved.filter(({ id, index }) => !this.opened(threadId, id, index)).map((f) => f.name);
  }
  /** Reopen the blobs once per batch, retaining usable previews across a retry. */
  async restore(threadId: string): Promise<string[]> {
    const saved = this.byThread.get(threadId)?.files;
    if (!saved || !this.unavailable(threadId).length) return [];
    const batches = new Map<string, StoredOutboxFile[] | null>();
    for (const { id, index } of saved) {
      if (this.opened(threadId, id, index) || batches.has(id)) continue;
      batches.set(id, await this.store?.load(id).catch(() => null) ?? null);
    }
    const available = new Map<number, StoredOutboxFile>();
    for (const [slot, { id, index, name }] of saved.entries()) {
      const f = batches.get(id)?.[index];
      if (f?.blob && f.name === name && await readable(f.blob)) available.set(slot, f);
    }
    if (saved !== this.byThread.get(threadId)?.files) return this.unavailable(threadId);
    const files: Picked[] = [];
    for (const [slot, { id, index, reference }] of saved.entries()) {
      const open = this.opened(threadId, id, index);
      const f = available.get(slot);
      if (open) files.push(open);
      else if (f) files.push({ ...pick({ ...f, reference }), source: { id, index } });
    }
    this.picked.set(threadId, files);
    return this.unavailable(threadId);
  }
  removeUnavailable(threadId: string): void {
    const draft = this.byThread.get(threadId);
    if (!draft?.files || this.loading(threadId)) return;
    const files = draft.files.filter(({ id, index }) => this.opened(threadId, id, index));
    if (this.write(threadId, { ...draft, files }, true)) this.dropUnused(draft.files, files);
  }
  set(botId: string, threadId: string, text: string): void {
    if (this.get(threadId) === text) return;
    this.write(threadId, { ...this.byThread.get(threadId), botId, text });
  }
  /** Commit an edit to local storage before taking ownership of the outbox's blobs. */
  setFiles(botId: string, threadId: string, files: Picked[], edit?: { text: string; missing: string[] }): boolean {
    if (this.unavailable(threadId).length) return false;
    const previous = this.byThread.get(threadId);
    const saved: Draft["files"] = [];
    const fresh: Picked[] = [];
    let id = "";
    if (this.store && (edit || files.some((f) => f.source))) {
      for (const file of files) {
        let source = file.source;
        if (!source) {
          id ||= crypto.randomUUID();
          source = { id, index: fresh.length };
          fresh.push(file);
        }
        saved.push({ ...source, name: file.name, reference: file.reference });
      }
    }
    const omitted = [...this.omitted(threadId), ...(edit?.missing ?? [])];
    const draft = { botId, text: edit?.text ?? this.get(threadId), files: saved.length ? saved : undefined, omitted: omitted.length ? omitted : undefined };
    if (!this.write(threadId, draft, !!edit)) return false;
    this.picked.set(threadId, files);
    if (fresh.length && this.store) {
      fresh.forEach((f, index) => { f.source = { id, index }; });
      void this.store.save(id, fresh.map(({ blob, isImage, name }) => ({ blob, isImage, name }))).catch(() => this.onFull?.());
    }
    this.dropUnused(previous?.files, saved);
    return true;
  }
  private dropUnused(previous: Draft["files"], saved: NonNullable<Draft["files"]>): void {
    for (const id of new Set(previous?.map((f) => f.id))) {
      if (!saved.some((f) => f.id === id)) void this.store?.drop(id).catch(() => {});
    }
  }
  private write(threadId: string, draft: Draft, requireSaved = false): boolean {
    const d = draft.text || draft.files?.length || draft.omitted?.length ? draft : null;
    const ok = this.stored.write(threadId, d);
    if (!ok && d !== null) {
      if (!this.fullWarned) {
        this.fullWarned = true;
        this.onFull?.();
      }
    } else if (ok) {
      this.fullWarned = false;
    }
    if (!ok && requireSaved) return false;
    if (d) this.byThread.set(threadId, d);
    else this.byThread.delete(threadId);
    return true;
  }
  /** adopt takes over a closed tab's draft, unless this tab already has one. */
  adopt(threadId: string, d: Draft): boolean {
    if (this.byThread.has(threadId) || this.files(threadId).length) return false;
    this.picked.delete(threadId);
    return this.write(threadId, d, true);
  }
  /** keepBots drops the drafts of bots the signed-in account does not have. */
  keepBots(ids: Set<string>): void {
    for (const [thread, d] of [...this.byThread]) if (!ids.has(d.botId)) {
      this.files(thread).forEach(dropPick);
      this.picked.delete(thread);
      this.dropUnused(d.files, []);
      this.write(thread, { botId: d.botId, text: "" });
    }
  }
}

/** ScrollPlace is where a thread's reader was: at its end, or with the item key at top px (id: its message, if it is one). */
export type ScrollPlace = { end: true } | { end: false; key: string; top: number; id?: number };

export class ScrollPlaces {
  private readonly byThread: Map<string, ScrollPlace>;
  constructor(private readonly store: KeyValue) {
    this.byThread = new Map(store.read<[string, ScrollPlace][]>("scroll") ?? []);
  }
  get(threadId: string): ScrollPlace {
    return this.byThread.get(threadId) ?? { end: true };
  }
  set(threadId: string, place: ScrollPlace): void {
    if (place.end) this.byThread.delete(threadId);
    else this.byThread.set(threadId, place);
  }
  save(): void {
    this.store.write("scroll", [...this.byThread]);
  }
}

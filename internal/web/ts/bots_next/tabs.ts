// What each tab keeps in the browser's storage, which all of them share. Every entry is stored by
// itself, under the tab it belongs to, so no tab writes over another's drafts or unsent messages.
//
// A tab holds a lock (navigator.locks) for as long as it is open, which the browser lets go of
// however it ends. That is how a tab that opens can tell what an open one is still busy with, and
// leaves alone, from what a closed one left behind, which it takes over (adopt).

import type { KeyValue } from "./memory";

/** Entries are one kind of thing a tab keeps, each under a key of its own. */
export interface Entries<T> {
  own(): [string, T][];
  /** write returns false when the store could not save value (e.g. full even after dropping cache). */
  write(key: string, value: T | null): boolean;
}

export type Locks = Pick<LockManager, "request" | "query">;

const LOCK = "bots-next:tab:";

export class Tab {
  readonly id: string;
  private release: () => void = () => {};

  constructor(private readonly local: KeyValue, private readonly session: KeyValue, private readonly locks: Locks | undefined = globalThis.navigator?.locks) {
    this.id = session.read<string>("tab") ?? crypto.randomUUID();
    this.shown();
    // held until close; a page without locks (not on https) leaves other tabs' entries alone
    void this.locks?.request(LOCK + this.id, () => new Promise<void>((done) => (this.release = done))).catch(() => {});
  }

  /** hidden: the page is going. Only now is its id where the next page in this tab finds it. */
  hidden(): void {
    this.session.write("tab", this.id);
  }

  /** shown takes the id away again: duplicating a tab copies its session storage. */
  shown(): void {
    this.session.write("tab", null);
  }

  close(): void {
    this.release();
  }

  entries<T>(kind: string): Entries<T> {
    const mine = `${kind}:${this.id}:`;
    return {
      own: () => this.local.keys(mine).flatMap((k) => {
        const v = this.local.read<T>(k);
        return v === null ? [] : [[k.slice(mine.length), v] as [string, T]];
      }),
      write: (key, value) => {
        const ok = this.local.write(mine + key, value) !== false;
        if (ok || value === null) return true;
        // Unsent messages and drafts win over the offline cache: drop the cached copy and retry once.
        const cached = this.local.keys("cache:");
        if (!cached.length) return false;
        for (const k of cached) this.local.write(k, null);
        if (typeof caches !== "undefined") {
          void caches.open("intelligence-shell-v1").then((c) => c.delete("/__offline_has_copy")).catch(() => {});
        }
        return this.local.write(mine + key, value) !== false;
      },
    };
  }

  /**
   * adopt offers take each entry of kind that a closed tab left. One it answers true for is no
   * longer stored under that tab: take has kept it as its own, or dropped it.
   */
  async adopt<T>(kind: string, take: (key: string, value: T) => boolean): Promise<void> {
    const locks = this.locks;
    if (!locks) return;
    // one tab at a time, so two that open together do not both take the same
    await locks.request("bots-next:adopt", async () => {
      const { held, pending } = await locks.query();
      const open = new Set([...(held ?? []), ...(pending ?? [])].map((l) => l.name));
      for (const k of this.local.keys(`${kind}:`)) {
        const [, tab = "", ...key] = k.split(":");
        if (tab === this.id || open.has(LOCK + tab)) continue;
        const value = this.local.read<T>(k);
        if (value === null || take(key.join(":"), value)) this.local.write(k, null);
      }
    });
  }
}

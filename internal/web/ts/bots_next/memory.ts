// What the app remembers in the browser between visits: drafts, unsent messages and where each
// thread was scrolled to. All of it is a convenience: a browser that keeps nothing still works.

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
}

/** Drafts are the words left in each thread's box, in this tab. */
export class Drafts {
  private readonly byThread: Map<string, Draft>;
  private fullWarned = false;
  constructor(private readonly stored: Entries<Draft>, private readonly onFull?: () => void) {
    this.byThread = new Map(stored.own());
  }
  get(threadId: string): string {
    return this.byThread.get(threadId)?.text ?? "";
  }
  set(botId: string, threadId: string, text: string): void {
    if (this.get(threadId) === text) return;
    const d = text === "" ? null : { botId, text };
    if (d) this.byThread.set(threadId, d);
    else this.byThread.delete(threadId);
    const ok = this.stored.write(threadId, d);
    if (!ok && d !== null) {
      if (!this.fullWarned) {
        this.fullWarned = true;
        this.onFull?.();
      }
    } else if (ok) {
      this.fullWarned = false;
    }
  }
  /** adopt takes over a closed tab's draft, unless this tab has words of its own there. */
  adopt(threadId: string, d: Draft): boolean {
    if (this.get(threadId)) return false;
    this.set(d.botId, threadId, d.text);
    return true;
  }
  /** keepBots drops the drafts of bots the signed-in account does not have. */
  keepBots(ids: Set<string>): void {
    for (const [thread, d] of [...this.byThread]) if (!ids.has(d.botId)) this.set(d.botId, thread, "");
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

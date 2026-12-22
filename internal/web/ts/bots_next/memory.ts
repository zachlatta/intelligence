// What the app remembers in the browser between visits: drafts, unsent messages and where each
// thread was scrolled to. All of it is a convenience: a browser that keeps nothing still works.

export interface KeyValue {
  read<T>(key: string): T | null;
  write(key: string, value: unknown): void;
}

const PREFIX = "bots-next:";

/** browserStore keeps JSON under PREFIX in s (localStorage, sessionStorage). */
export function browserStore(s: () => Storage): KeyValue {
  return {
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
        if (value === null || (Array.isArray(value) && !value.length)) s().removeItem(PREFIX + key);
        else s().setItem(PREFIX + key, JSON.stringify(value));
      } catch {
        // storage full or turned off
      }
    },
  };
}

/** Drafts are the words left in each thread's box. */
export class Drafts {
  private readonly byThread: Map<string, { botId: string; text: string }>;
  constructor(private readonly store: KeyValue) {
    this.byThread = new Map(store.read<[string, { botId: string; text: string }][]>("drafts") ?? []);
  }
  get(threadId: string): string {
    return this.byThread.get(threadId)?.text ?? "";
  }
  set(botId: string, threadId: string, text: string): void {
    if (this.get(threadId) === text) return;
    if (text === "") this.byThread.delete(threadId);
    else this.byThread.set(threadId, { botId, text });
    this.save();
  }
  /** keepBots drops the drafts of bots the signed-in account does not have. */
  keepBots(ids: Set<string>): void {
    for (const [thread, d] of this.byThread) if (!ids.has(d.botId)) this.byThread.delete(thread);
    this.save();
  }
  private save(): void {
    this.store.write("drafts", [...this.byThread]);
  }
}

/** ScrollPlace is where a thread's reader was: at its end, or with the item key at top px. */
export type ScrollPlace = { end: true } | { end: false; key: string; top: number };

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

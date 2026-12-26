// Saving active bots' main chats and recent threads on the device before they are asked for, so they open at
// once. It is quiet: one chat at a time, only while the page is looked at and no chat is opening, and of a
// chat only what is missing here (haveOf). It reads the chat's stream, which marks nothing as read.

import type { BotRosterRow, BotSSEEventMap } from "../api/types.gen";
import { querySQLRows } from "../api/client";
import { openSSEStream } from "../api/sse";
import { applyEvent, emptyThread, haveOf, type ThreadState } from "./chatstate";
import { DEFAULT_MAX_THREADS, type OfflineCache } from "./offline_cache";

/** It starts this long after there was reason to. */
const AFTER_MS = 1500;
/** The same chat is not asked for again within this long, however much is said in it. */
const AGAIN_MS = 60_000;
/** A chat that has not come by then is left for another time. */
const GIVE_UP_MS = 20_000;

// The roster names only main chats. A topic can receive messages without even
// changing its bot's lastMessageAt, so use each thread's own timestamp.
const RECENT = `SELECT th.bot_id::text, th.id::text, th.last_message_at
  FROM bot_threads th JOIN bots b ON b.id = th.bot_id
  WHERE b.status = 'active' AND NOT th.is_default AND th.archived_at IS NULL AND th.last_message_at IS NOT NULL
  ORDER BY th.last_message_at DESC, th.id LIMIT ${DEFAULT_MAX_THREADS}`;

interface Target {
  bot: string;
  thread: string;
  asOf: string;
}

export interface AheadDeps {
  cache: OfflineCache;
  account: () => string; // "" while it is not known whose page this is
  bots: () => BotRosterRow[];
  open: () => string; // the thread of the chat on screen, which saves itself
  free: () => boolean; // nothing the reader waits for is under way, and the server can be reached
}

/** readChat is a thread's chat as its stream has it now, given its saved copy; null when cut off by signal, or in time. */
function readChat(botId: string, threadId: string, copy: ThreadState | null, signal: AbortSignal): Promise<ThreadState | null> {
  return new Promise((resolve) => {
    let t = emptyThread();
    const done = (got: ThreadState | null): void => {
      clearTimeout(timer);
      stream.close();
      resolve(got);
    };
    const on = <K extends keyof BotSSEEventMap>(name: K) => (data: BotSSEEventMap[K]): void => {
      t = applyEvent(t, threadId, name, data, copy?.messages);
      if (name === "ready") done(t);
    };
    const q = new URLSearchParams({ thread: threadId });
    const have = copy ? haveOf(copy) : "";
    if (have) q.set("have", have);
    const timer = setTimeout(() => done(null), GIVE_UP_MS);
    const stream = openSSEStream<BotSSEEventMap>(`/api/bots/${encodeURIComponent(botId)}/stream?${q.toString()}`, {
      events: ["bot", "history", "kept", "message", "ready"],
      on: { bot: on("bot"), history: on("history"), kept: on("kept"), message: on("message"), ready: on("ready") },
      onError: () => done(null),
    });
    signal.addEventListener("abort", () => done(null), { once: true });
  });
}

export class Ahead {
  private recent: Target[] = [];
  private listed = -Infinity;
  private readonly asked = new Map<string, { at: number; asOf: string }>(); // when each thread was last asked for, and as of what
  private again = false; // there was reason to look again while it was at it
  private timer: ReturnType<typeof setTimeout> | undefined;
  private going: AbortController | null = null;
  private closed = false;

  constructor(private readonly deps: AheadDeps) {}

  /** soon has it look, in a while, for what is missing or out of date. */
  soon(ms = AFTER_MS): void {
    if (this.going) this.again = true;
    if (this.closed || this.going || this.timer !== undefined) return;
    this.timer = setTimeout(() => {
      this.timer = undefined;
      const go = (): void => void this.run();
      if (typeof requestIdleCallback === "function") requestIdleCallback(go, { timeout: 2000 });
      else go();
    }, ms);
  }

  /** hold stops what is under way: the page is hidden, or a chat is opening. */
  hold(): void {
    clearTimeout(this.timer);
    this.timer = undefined;
    this.going?.abort();
  }

  close(): void {
    this.closed = true;
    this.hold();
  }

  private mayRun(): boolean {
    const link = (navigator as { connection?: { saveData?: boolean } }).connection;
    return !this.closed && document.visibilityState === "visible" && !link?.saveData && this.deps.account() !== "" && this.deps.free();
  }

  private async targets(signal: AbortSignal): Promise<Target[]> {
    if (Date.now() - this.listed >= AGAIN_MS) {
      const rows = await querySQLRows(RECENT, { signal }).catch(() => []);
      if (signal.aborted) return [];
      this.listed = Date.now();
      this.recent = rows.map(([bot, thread, asOf]) => ({ bot: String(bot), thread: String(thread), asOf: String(asOf) }));
    }
    const active = this.deps.bots().filter((b) => !b.archived && b.status === "active");
    const mains = active.map((b) => ({ bot: b.id, thread: b.defaultThreadId, asOf: b.lastMessageAt ?? "" }));
    const recent = this.recent.filter((t) => active.some((b) => b.id === t.bot));
    return [...recent, ...mains].filter((t) => t.asOf).sort((a, b) => Date.parse(b.asOf) - Date.parse(a.asOf));
  }

  private async run(): Promise<void> {
    if (this.going || !this.mayRun()) return; // what ends the wait says soon again
    const { cache, open } = this.deps;
    const account = this.deps.account();
    const going = (this.going = new AbortController());
    let later = 0; // ms until one that was asked for a moment ago may be again
    try {
      for (const { bot, thread, asOf } of await this.targets(going.signal)) {
        if (thread === open() || !cache.lacks(account, thread, asOf)) continue;
        const before = this.asked.get(thread);
        if (before?.asOf === asOf) continue; // it did not fit
        const wait = (before?.at ?? -Infinity) + AGAIN_MS - Date.now();
        if (wait > 0) {
          later = Math.min(later || wait, wait);
          continue;
        }
        if (going.signal.aborted || !this.mayRun() || this.deps.account() !== account) return;
        this.asked.set(thread, { at: Date.now(), asOf });
        const got = await readChat(bot, thread, cache.loadThread(account, bot, thread), going.signal);
        if (going.signal.aborted) {
          this.asked.delete(thread);
          return;
        }
        if (!got) {
          this.asked.set(thread, { at: Date.now(), asOf: "" }); // the server is away, or slow: not now
          return;
        }
        if (this.deps.account() === account && this.mayRun()) cache.saveAhead(account, bot, thread, got, asOf);
      }
    } finally {
      this.going = null;
      if (this.again && !going.signal.aborted) this.soon();
      else if (later) this.soon(later);
      this.again = false;
    }
  }
}

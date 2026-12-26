// Account-scoped, size-bounded offline cache of the bot list and last-read chats.
// Stored in localStorage under cache:*; cleared on sign-out and whenever another account signs in.
// Everything saved here is stripped of live/running state so nothing looks live when offline.

import type { BotRosterRow, BotStreamCard, BotStreamMessage, BotStreamPost, BotStreamPostRequest, BotStreamRef, BotStreamState, BotStreamStop, BotStreamTurn } from "../api/types.gen";
import { SHELL_CACHE } from "../lib/offline_clear";
import { completeBoot } from "./boot";
import { emptyThread, pastTurns, type ThreadState } from "./chatstate";
import type { KeyValue } from "./memory";

const META_KEY = "cache:meta";
const THREAD_PREFIX = "cache:thread:";
const DEFAULT_MAX_BYTES = 1_500_000;
export const DEFAULT_MAX_THREADS = 15;
const MAX_CACHED_MESSAGES = 100;
const DEFAULT_DEBOUNCE_MS = 2500;
const encoder = new TextEncoder();
const jsonBytes = (value: unknown): number => encoder.encode(JSON.stringify(value)).length;
/** SAVED_CHATS is where the service worker reads which chats are saved. sw.js, which cannot import, names it too. */
export const SAVED_CHATS = "/__offline_has_copy";

/** SavedChat is a saved chat as an address names it: its bot by any of bots, and thread, or none when it is the main one. */
export interface SavedChat {
  bots: string[];
  thread: string;
  main: boolean;
  messages: number[]; // the ids of what is saved of it
}

let telling: Promise<void> = Promise.resolve(); // one at a time, so the last word is the last written

/**
 * tellSavedChats tells the service worker which chats are saved on this device, so that it opens those from
 * here at once; null: nothing is. It holds ids and short names alone, and goes with what is saved.
 */
export function tellSavedChats(chats: SavedChat[] | null): Promise<void> {
  if (typeof caches === "undefined") return Promise.resolve();
  telling = telling.then(async () => {
    const c = await caches.open(SHELL_CACHE);
    if (chats) await c.put(SAVED_CHATS, new Response(JSON.stringify({ chats }), { headers: { "Content-Type": "application/json" } }));
    else await c.delete(SAVED_CHATS);
  }).catch(() => {});
  return telling;
}

/**
 * fromServer loads this address again, from the server: the service worker is told first that nothing is saved
 * here, so it does not answer with the saved copy again. Should it not hear that, the bot list does, which
 * always comes from the server.
 */
export async function fromServer(): Promise<void> {
  await tellSavedChats(null);
  const told = typeof caches === "undefined" || !(await caches.match(SAVED_CHATS).catch(() => undefined));
  if (told) location.reload();
  else location.replace("/bots");
}

interface ThreadMeta {
  threadId: string;
  botId: string;
  accessedAt: number;
  bytes: number;
  messages?: number[]; // the ids of what is saved; an older version did not say
  asOf?: string; // the time of the newest message known of when this was saved: its bot's by the bot list, or a thread's own when saved ahead
}

interface CacheMeta {
  accountId: string;
  savedAt: string;
  roster: BotRosterRow[];
  threads: ThreadMeta[];
}

export interface OfflineSnapshot {
  accountId: string;
  savedAt: string;
  roster: BotRosterRow[];
  threads: Record<string, ThreadState>;
}

export interface OfflineCacheOptions {
  maxBytes?: number;
  maxThreads?: number;
  debounceMs?: number;
  now?: () => number;
}

/** sanitizeRosterRow strips live/running indicators so cached rows never look live offline. */
export function sanitizeRosterRow(b: BotRosterRow): BotRosterRow {
  return {
    ...b,
    label: b.archived ? "Archived" : b.status === "paused" ? "Paused" : "Idle",
    goalStatus: "",
    runningGoals: [],
    waiting: null,
    waitingGoals: 0,
  };
}

/** withoutBackground: what the bot did elsewhere is as live as what it did here. */
function withoutBackground({ background: _, ...bot }: BotStreamState): BotStreamState {
  return bot;
}

/** sanitizeThread keeps recent messages, and what their turns did, and drops all live turns/streaming state. */
export function sanitizeThread(t: ThreadState): ThreadState {
  // completeThread also passes old copies through here. Never mutate the live messages.
  const messages = t.messages.slice(-MAX_CACHED_MESSAGES).map((message) => message.cards?.length
    ? { ...message, cards: JSON.parse(JSON.stringify(message.cards, (key, value: unknown) => /^embed_?url$/i.test(key) ? undefined : value)) as BotStreamCard[] }
    : message);
  const theirs = new Set(messages.map((m) => m.turnId));
  const since = messages[0]?.createdAt ?? "";
  return {
    ready: true,
    messages,
    turns: pastTurns(t.turns).filter((x) => theirs.has(x.id) || (!x.messageIds?.length && Date.parse(x.createdAt) >= Date.parse(since))).map((x) => ({ ...x, canRetry: false })),
    starts: [],
    stops: t.stops,
    bot: t.bot ? { ...withoutBackground(t.bot), activeTurnId: "", activeTurnStatus: "", queuedTurns: 0, workingThreads: [], goals: [] } : null,
    live: {},
    posted: {},
    firstId: messages[0]?.id ?? 0,
    lastId: messages[messages.length - 1]?.id ?? 0,
    unreadId: 0,
    latestId: messages[messages.length - 1]?.id ?? 0,
    older: "",
    newer: "",
    windowed: false,
    windowHasNew: false,
    pagedBefore: 0,
    open: { id: 0, jump: false, n: 0 },
  };
}

const record = (v: unknown): Record<string, unknown> | null => (v !== null && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : null);
const texts = (v: Record<string, unknown>, ...keys: string[]): boolean => keys.every((k) => typeof v[k] === "string");

const isRef = (v: unknown): v is BotStreamRef => {
  const r = record(v);
  return r !== null && typeof r.id === "number" && texts(r, "threadId");
};

const isStop = (v: unknown): v is BotStreamStop => {
  const r = record(v);
  return r !== null && typeof r.messageId === "number" && texts(r, "turnId", "at");
};

const isRequest = (v: unknown): v is BotStreamPostRequest => {
  const r = record(v);
  return r !== null && texts(r, "kind", "id");
};

/** completePost is what a saved message says of why it is in the main chat; none when it cannot be shown. */
function completePost(raw: unknown): BotStreamPost | undefined {
  const p = record(raw);
  if (!p || !texts(p, "id", "reason", "status", "title")) return undefined;
  return { ...(p as unknown as BotStreamPost), about: Array.isArray(p.about) ? p.about.filter(isRef) : [], asked: isRef(p.asked) ? p.asked : undefined, request: isRequest(p.request) ? p.request : undefined };
}

/** completeMessage is a saved message with a default for what an older version did not save; null when it cannot be shown. */
function completeMessage(raw: unknown): BotStreamMessage | null {
  const m = record(raw);
  if (!m || typeof m.id !== "number" || m.id <= 0 || !texts(m, "threadId", "role", "html", "createdAt")) return null;
  const cards = (Array.isArray(m.cards) ? m.cards : []).filter((c) => {
    const card = record(c);
    return card !== null && texts(card, "id", "server", "resourceUri", "appUrl");
  }) as BotStreamCard[];
  const text = (k: string): string => (typeof m[k] === "string" ? m[k] : "");
  const post = completePost(m.post);
  const copyOf = isRef(m.copyOf) ? m.copyOf : undefined;
  // one that is not all that was sent is not said to be had (haveOf)
  const whole = cards.length === (Array.isArray(m.cards) ? m.cards.length : 0) && Boolean(post) === Boolean(m.post) && Boolean(copyOf) === Boolean(m.copyOf);
  return { ...(m as unknown as BotStreamMessage), originClass: text("originClass"), author: text("author"), sender: text("sender"), body: text("body"), turnId: text("turnId"),
    fromOwner: typeof m.fromOwner === "boolean" ? m.fromOwner : m.role === "user", cards, post, copyOf, rev: whole && typeof m.rev === "string" ? m.rev : undefined };
}

/** isTurn: v can be shown as a turn that is done, for the line that says what it did. */
const isTurn = (v: unknown): v is BotStreamTurn => {
  const r = record(v);
  return r !== null && texts(r, "id", "status", "host", "agentId", "agentUrl", "createdAt") && record(r.work) !== null;
};

/**
 * completeThread is a saved chat made whole. The version that saved it may be older than this script,
 * so nothing in it is trusted to be there. Of its messages it has those after the last one that cannot
 * be shown, so that none is missing between them. It is updating: nothing in it is live until its
 * stream is ready.
 */
function completeThread(raw: unknown, latest?: number): ThreadState | null {
  const t = record(raw);
  if (!t || !Array.isArray(t.messages)) return null;
  let messages: BotStreamMessage[] = [];
  for (const saved of latest ? t.messages.slice(-latest) : t.messages) {
    const m = completeMessage(saved);
    if (!m) messages = [];
    else if (m.id > (messages[messages.length - 1]?.id ?? 0)) messages.push(m);
  }
  const saved = record(t.bot);
  const bot = saved && { ...(saved as unknown as BotStreamState), posts: (Array.isArray(saved.posts) ? saved.posts : []).flatMap((p) => completePost(p) ?? []) };
  return { ...sanitizeThread({ ...emptyThread(), messages, bot, turns: Array.isArray(t.turns) ? t.turns.filter(isTurn) : [], stops: Array.isArray(t.stops) ? t.stops.filter(isStop) : [] }), ready: false, updating: true };
}

// Starting a saved chat online needs neither of the offline banner's formatters.
let timeFmt: Intl.DateTimeFormat | undefined;
let dateTimeFmt: Intl.DateTimeFormat | undefined;

/** formatOfflineUpdated renders "Offline. Last updated 10:12 AM" (with date if another day). */
export function formatOfflineUpdated(iso: string, now = new Date()): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "Offline.";
  const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  const format = sameDay
    ? timeFmt ??= new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit" })
    : dateTimeFmt ??= new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
  return `Offline. Last updated ${format.format(d)}`;
}

export class OfflineCache {
  private readonly maxBytes: number;
  private readonly maxThreads: number;
  private readonly debounceMs: number;
  private readonly now: () => number;
  private pendingRoster: { accountId: string; roster: BotRosterRow[] } | null = null;
  private readonly pendingThreads = new Map<string, { accountId: string; botId: string; thread: ThreadState; asOf: string }>();
  private debounceTimer: ReturnType<typeof setTimeout> | undefined;
  private idleHandle: number | undefined;
  private disabled = false;

  constructor(private readonly store: KeyValue, opts: OfflineCacheOptions = {}) {
    this.maxBytes = opts.maxBytes ?? DEFAULT_MAX_BYTES;
    this.maxThreads = opts.maxThreads ?? DEFAULT_MAX_THREADS;
    this.debounceMs = opts.debounceMs ?? DEFAULT_DEBOUNCE_MS;
    this.now = opts.now ?? (() => Date.now());
  }

  /** disable cancels all pending writes, wipes cached data, and blocks all future writes in this tab. */
  disable(): void {
    this.disabled = true;
    this.clear();
  }

  /** readMeta is what is saved, whichever version saved it; null when there is none, or it is not usable. */
  private readMeta(): CacheMeta | null {
    const m = record(this.store.read<unknown>(META_KEY));
    if (!m || typeof m.accountId !== "string" || !m.accountId || !Array.isArray(m.roster)) return null;
    const threads = (Array.isArray(m.threads) ? m.threads : []).flatMap((raw): ThreadMeta[] => {
      const t = record(raw);
      if (!t || !texts(t, "threadId", "botId")) return [];
      return [{ threadId: String(t.threadId), botId: String(t.botId), accessedAt: Number(t.accessedAt) || 0, bytes: Number(t.bytes) || 0,
        ...(typeof t.asOf === "string" && { asOf: t.asOf }), ...(Array.isArray(t.messages) && { messages: t.messages.filter((id) => typeof id === "number") }) }];
    });
    return { accountId: m.accountId, savedAt: typeof m.savedAt === "string" ? m.savedAt : "", roster: m.roster as BotRosterRow[], threads };
  }

  /** writeMeta keeps meta, and tells the service worker what of it is there to open. */
  private writeMeta(meta: CacheMeta): void {
    meta.savedAt = new Date(this.now()).toISOString();
    if (this.store.write(META_KEY, meta) === false) {
      void tellSavedChats(null);
      return;
    }
    const chats = meta.threads.flatMap((t): SavedChat[] => {
      const bot = meta.roster.find((b) => b.id === t.botId);
      if (!bot || t.messages?.length === 0) return [];
      return [{ bots: bot.archived ? [bot.id] : [bot.slug, bot.id], thread: t.threadId, main: bot.defaultThreadId === t.threadId, messages: t.messages ?? [] }];
    });
    void tellSavedChats(chats);
  }

  /** ensureAccount wipes any cached data belonging to another account immediately. */
  ensureAccount(accountId: string): CacheMeta {
    const existing = this.readMeta();
    if (existing?.accountId === accountId) return existing;
    if (this.store.read(META_KEY)) this.clear();
    return { accountId, savedAt: new Date(this.now()).toISOString(), roster: [], threads: [] };
  }

  /** scheduleRoster coalesces roster writes and runs them when idle (or on flush). */
  scheduleRoster(accountId: string, roster: BotRosterRow[]): void {
    if (this.disabled || !accountId) return;
    this.pendingRoster = { accountId, roster };
    this.scheduleFlush();
  }

  /** scheduleThread coalesces thread writes and runs them when idle (or on flush). Never saves a historical window. */
  scheduleThread(accountId: string, botId: string, threadId: string, thread: ThreadState, asOf = ""): void {
    if (this.disabled || !accountId || !threadId || !thread.ready || thread.windowed) return;
    this.pendingThreads.set(threadId, { accountId, botId, thread, asOf });
    this.scheduleFlush();
  }

  private scheduleFlush(): void {
    if (this.debounceTimer !== undefined || this.idleHandle !== undefined) return;
    this.debounceTimer = setTimeout(() => {
      this.debounceTimer = undefined;
      if (typeof globalThis.requestIdleCallback === "function") {
        this.idleHandle = globalThis.requestIdleCallback(() => {
          this.idleHandle = undefined;
          this.flush();
        }, { timeout: 2000 });
      } else {
        this.flush();
      }
    }, this.debounceMs);
  }

  /** flush writes all pending roster and thread updates immediately (call on pagehide / hidden). */
  flush(): void {
    if (this.disabled) {
      this.pendingRoster = null;
      this.pendingThreads.clear();
      return;
    }
    if (this.debounceTimer !== undefined) {
      clearTimeout(this.debounceTimer);
      this.debounceTimer = undefined;
    }
    if (this.idleHandle !== undefined && typeof globalThis.cancelIdleCallback === "function") {
      globalThis.cancelIdleCallback(this.idleHandle);
      this.idleHandle = undefined;
    }
    const r = this.pendingRoster;
    this.pendingRoster = null;
    if (r) this.saveRoster(r.accountId, r.roster);
    if (this.pendingThreads.size) {
      const entries = [...this.pendingThreads.entries()];
      this.pendingThreads.clear();
      for (const [threadId, item] of entries) {
        this.saveThread(item.accountId, item.botId, threadId, item.thread, item.asOf);
      }
    }
  }

  saveRoster(accountId: string, roster: BotRosterRow[]): void {
    if (this.disabled || !accountId) return;
    const meta = this.ensureAccount(accountId);
    const botIds = new Set(roster.map((b) => b.id));
    const kept: ThreadMeta[] = [];
    for (const t of meta.threads) {
      if (botIds.has(t.botId)) kept.push(t);
      else this.store.write(THREAD_PREFIX + t.threadId, null);
    }
    meta.roster = roster.map(sanitizeRosterRow);
    meta.threads = kept;
    this.writeMeta(meta);
  }

  saveThread(accountId: string, botId: string, threadId: string, thread: ThreadState, asOf = ""): void {
    if (this.disabled || !accountId || !threadId || !thread.ready || thread.windowed) return;
    const meta = this.ensureAccount(accountId);
    const clean = sanitizeThread(thread);
    const bytes = jsonBytes(clean);
    if (bytes > this.maxBytes) return;

    const rest = meta.threads.filter((t) => t.threadId !== threadId);
    rest.push({ threadId, botId, accessedAt: this.now(), bytes, messages: clean.messages.map((m) => m.id), asOf });
    rest.sort((a, b) => a.accessedAt - b.accessedAt); // oldest first for LRU eviction

    let total = rest.reduce((sum, t) => sum + t.bytes, 0);
    while (rest.length > 1 && (total > this.maxBytes || rest.length > this.maxThreads)) {
      const evicted = rest.shift();
      if (!evicted) break;
      total -= evicted.bytes;
      this.store.write(THREAD_PREFIX + evicted.threadId, null);
    }

    const wroteThread = this.store.write(THREAD_PREFIX + threadId, clean) !== false;
    if (!wroteThread) return;
    meta.threads = rest;
    this.writeMeta(meta);
  }

  /**
   * roomAhead is the bytes a chat saved ahead as of asOf may take, with its own copy (was) or the older chat
   * saved ahead (evict) that it replaces; null when it is saved as of then, or there is no room. It never takes
   * the place of a chat the reader opened.
   */
  private roomAhead(threads: ThreadMeta[], threadId: string, asOf: string) {
    const was = threads.find((t) => t.threadId === threadId);
    if (was?.asOf === asOf) return null;
    const share = this.maxBytes / this.maxThreads;
    const left = this.maxBytes - threads.reduce((sum, t) => sum + t.bytes, 0);
    if (was) return { room: Math.min(left + was.bytes, Math.max(share, was.bytes)), was };
    if (threads.length < this.maxThreads && left >= share) return { room: share };
    let evict: ThreadMeta | undefined;
    let oldest = Date.parse(asOf);
    for (const t of threads) {
      if (!t.accessedAt && t.asOf && Date.parse(t.asOf) < oldest) {
        evict = t;
        oldest = Date.parse(t.asOf);
      }
    }
    return evict ? { room: Math.min(share, left + evict.bytes), evict } : null;
  }

  /** lacks says whether a chat is not saved, or not as it is since asOf, and there is room to save it ahead (saveAhead). */
  lacks(accountId: string, threadId: string, asOf: string): boolean {
    const meta = this.readMeta();
    return !this.disabled && !!accountId && !!asOf && (!meta || meta.accountId === accountId) &&
      !!this.roomAhead(meta?.threads ?? [], threadId, asOf);
  }

  /**
   * saveAhead saves a chat the reader has not asked for. It is the first to go
   * when one the reader opens needs it. When it has more than its share, its
   * newest messages are saved. It answers whether any were.
   */
  saveAhead(accountId: string, botId: string, threadId: string, thread: ThreadState, asOf: string): boolean {
    if (!accountId || !thread.ready || thread.windowed || !this.lacks(accountId, threadId, asOf)) return false;
    const meta = this.ensureAccount(accountId);
    const space = this.roomAhead(meta.threads, threadId, asOf);
    if (!space) return false;
    const { room, was, evict } = space;
    const clean = sanitizeThread(thread);
    let left = room - jsonBytes({ ...clean, messages: [] });
    const from = clean.messages.findLastIndex((m) => (left -= jsonBytes(m) + 1) < 0) + 1;
    const some = sanitizeThread({ ...clean, messages: clean.messages.slice(from) });
    const bytes = jsonBytes(some);
    if (!some.messages.length || bytes > room || this.store.write(THREAD_PREFIX + threadId, some) === false) return false;
    if (evict) this.store.write(THREAD_PREFIX + evict.threadId, null);
    const others = meta.threads.filter((t) => t !== was && t !== evict);
    meta.threads = [...others, { threadId, botId, accessedAt: was?.accessedAt ?? 0, bytes, messages: some.messages.map((m) => m.id), asOf }];
    this.writeMeta(meta);
    return true;
  }

  /** load is all that is saved; at, the chat an address names, has it only with that chat, and is null without it. */
  load(at?: { bot: string; thread: string }, latest?: number): OfflineSnapshot | null {
    const meta = this.readMeta();
    if (!meta) return null;
    const threads: Record<string, ThreadState> = {};
    const bot = at && (meta.roster.find((b) => !b.archived && b.slug === at.bot) ?? meta.roster.find((b) => b.id === at.bot));
    const only = at && (at.thread || bot?.defaultThreadId);
    for (const entry of meta.threads) {
      if (at && (entry.threadId !== only || entry.botId !== bot?.id)) continue;
      const t = completeThread(this.store.read(THREAD_PREFIX + entry.threadId), latest);
      if (t && (!at || t.messages.length)) threads[entry.threadId] = t;
    }
    if (at && !Object.keys(threads).length) return null;
    return {
      accountId: meta.accountId,
      savedAt: meta.savedAt,
      roster: completeBoot({ roster: { bots: meta.roster } }).boot.roster.bots.map(sanitizeRosterRow),
      threads,
    };
  }

  /** loadThread is one chat's saved copy, to show while its stream catches up; null without one of this account and bot. */
  loadThread(accountId: string, botId: string, threadId: string): ThreadState | null {
    if (this.disabled || !accountId) return null;
    const meta = this.readMeta();
    if (meta?.accountId !== accountId || !meta.threads.some((t) => t.threadId === threadId && t.botId === botId)) return null;
    const t = completeThread(this.store.read(THREAD_PREFIX + threadId));
    return t?.messages.length ? t : null;
  }

  clear(): void {
    this.pendingRoster = null;
    this.pendingThreads.clear();
    if (this.debounceTimer !== undefined) {
      clearTimeout(this.debounceTimer);
      this.debounceTimer = undefined;
    }
    if (this.idleHandle !== undefined && typeof globalThis.cancelIdleCallback === "function") {
      globalThis.cancelIdleCallback(this.idleHandle);
      this.idleHandle = undefined;
    }
    for (const k of this.store.keys("cache:")) {
      this.store.write(k, null);
    }
    void tellSavedChats(null);
  }
}

/** warmOfflineShell has the service worker keep the static Bots page (sw.js), once the page is idle. */
export function warmOfflineShell(): () => void {
  const workers = navigator.serviceWorker;
  if (!workers) return () => {};
  let canceled = false;
  const run = (): void => {
    void workers.ready.then((r) => {
      if (!canceled) r.active?.postMessage({ type: "shell" });
    }).catch(() => {});
  };
  if (typeof globalThis.requestIdleCallback === "function") {
    const id = globalThis.requestIdleCallback(run, { timeout: 2000 });
    return () => {
      canceled = true;
      globalThis.cancelIdleCallback(id);
    };
  }
  const timer = setTimeout(run, 1000);
  return () => {
    canceled = true;
    clearTimeout(timer);
  };
}

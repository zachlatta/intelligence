// Account-scoped, size-bounded offline cache of the bot list and last-read chats.
// Stored in localStorage under cache:*; cleared on sign-out and whenever another account signs in.
// Everything saved here is stripped of live/running state so nothing looks live when offline.

import type { BotRosterRow, BotStreamCard, BotStreamMessage, BotStreamPost, BotStreamPostRequest, BotStreamRef, BotStreamState } from "../api/types.gen";
import { SHELL_CACHE } from "../lib/offline_clear";
import { completeBoot } from "./boot";
import { emptyThread, type ThreadState } from "./chatstate";
import type { KeyValue } from "./memory";

const META_KEY = "cache:meta";
const THREAD_PREFIX = "cache:thread:";
const DEFAULT_MAX_BYTES = 1_500_000;
const DEFAULT_MAX_THREADS = 15;
const MAX_CACHED_MESSAGES = 100;
const DEFAULT_DEBOUNCE_MS = 2500;
// sw.js, which cannot import, names these two as well (sw.test.ts compares them)
export const SHELL_ASSETS = ["/ui.css", "/bots_next.css", "/bots_next.js", "/localtime.js"];
export const OFFLINE_COPY_MARKER = "/__offline_has_copy";

export function setOfflineCopyMarker(hasCopy: boolean): void {
  if (typeof caches === "undefined") return;
  void caches.open(SHELL_CACHE).then(async (c) => {
    if (hasCopy) await c.put(OFFLINE_COPY_MARKER, new Response("1"));
    else await c.delete(OFFLINE_COPY_MARKER);
  }).catch(() => {});
}

interface ThreadMeta {
  threadId: string;
  botId: string;
  accessedAt: number;
  bytes: number;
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
    waiting: null,
    waitingGoals: 0,
  };
}

/** withoutBackground: what the bot did elsewhere is as live as what it did here. */
function withoutBackground({ background: _, ...bot }: BotStreamState): BotStreamState {
  return bot;
}

/** sanitizeThread keeps recent messages only and drops all live turns/streaming state. */
export function sanitizeThread(t: ThreadState): ThreadState {
  const messages = t.messages.slice(-MAX_CACHED_MESSAGES);
  return {
    ready: true,
    messages,
    turns: [],
    starts: [],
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
  return { ...(m as unknown as BotStreamMessage), originClass: text("originClass"), author: text("author"), sender: text("sender"), body: text("body"), turnId: text("turnId"),
    fromOwner: typeof m.fromOwner === "boolean" ? m.fromOwner : m.role === "user", cards, post: completePost(m.post), copyOf: isRef(m.copyOf) ? m.copyOf : undefined };
}

/**
 * completeThread is a saved chat made whole. The version that saved it may be older than this script,
 * so nothing in it is trusted to be there. Of its messages it has those after the last one that cannot
 * be shown, so that none is missing between them. It is updating: nothing in it is live until its
 * stream is ready.
 */
function completeThread(raw: unknown): ThreadState | null {
  const t = record(raw);
  if (!t || !Array.isArray(t.messages)) return null;
  let messages: BotStreamMessage[] = [];
  for (const saved of t.messages) {
    const m = completeMessage(saved);
    if (!m) messages = [];
    else if (m.id > (messages[messages.length - 1]?.id ?? 0)) messages.push(m);
  }
  const saved = record(t.bot);
  const bot = saved && { ...(saved as unknown as BotStreamState), posts: (Array.isArray(saved.posts) ? saved.posts : []).flatMap((p) => completePost(p) ?? []) };
  return { ...sanitizeThread({ ...emptyThread(), messages, bot }), ready: false, updating: true };
}

const timeFmt = new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit" });
const dateTimeFmt = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });

/** formatOfflineUpdated renders "Offline. Last updated 10:12 AM" (with date if another day). */
export function formatOfflineUpdated(iso: string, now = new Date()): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "Offline.";
  const sameDay = d.getFullYear() === now.getFullYear() && d.getMonth() === now.getMonth() && d.getDate() === now.getDate();
  return `Offline. Last updated ${sameDay ? timeFmt.format(d) : dateTimeFmt.format(d)}`;
}

export class OfflineCache {
  private readonly maxBytes: number;
  private readonly maxThreads: number;
  private readonly debounceMs: number;
  private readonly now: () => number;
  private pendingRoster: { accountId: string; roster: BotRosterRow[] } | null = null;
  private readonly pendingThreads = new Map<string, { accountId: string; botId: string; thread: ThreadState }>();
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
      return [{ threadId: String(t.threadId), botId: String(t.botId), accessedAt: Number(t.accessedAt) || 0, bytes: Number(t.bytes) || 0 }];
    });
    return { accountId: m.accountId, savedAt: typeof m.savedAt === "string" ? m.savedAt : "", roster: m.roster as BotRosterRow[], threads };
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
  scheduleThread(accountId: string, botId: string, threadId: string, thread: ThreadState): void {
    if (this.disabled || !accountId || !threadId || !thread.ready || thread.windowed) return;
    this.pendingThreads.set(threadId, { accountId, botId, thread });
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
        this.saveThread(item.accountId, item.botId, threadId, item.thread);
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
    meta.savedAt = new Date(this.now()).toISOString();
    const ok = this.store.write(META_KEY, meta) !== false;
    setOfflineCopyMarker(ok);
  }

  saveThread(accountId: string, botId: string, threadId: string, thread: ThreadState): void {
    if (this.disabled || !accountId || !threadId || !thread.ready || thread.windowed) return;
    const meta = this.ensureAccount(accountId);
    const clean = sanitizeThread(thread);
    const bytes = JSON.stringify(clean).length;
    if (bytes > this.maxBytes) return;

    const rest = meta.threads.filter((t) => t.threadId !== threadId);
    rest.push({ threadId, botId, accessedAt: this.now(), bytes });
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
    meta.savedAt = new Date(this.now()).toISOString();
    const ok = this.store.write(META_KEY, meta) !== false;
    setOfflineCopyMarker(ok);
  }

  load(): OfflineSnapshot | null {
    const meta = this.readMeta();
    if (!meta) return null;
    const threads: Record<string, ThreadState> = {};
    for (const entry of meta.threads) {
      const t = completeThread(this.store.read(THREAD_PREFIX + entry.threadId));
      if (t) threads[entry.threadId] = t;
    }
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
    setOfflineCopyMarker(false);
  }
}

/** warmOfflineShell caches the 4 static Bots shell assets on idle so online loads pay 0 ms SW overhead. */
export function warmOfflineShell(): () => void {
  if (typeof caches === "undefined") return () => {};
  let canceled = false;
  const run = (): void => {
    if (canceled) return;
    void caches.open(SHELL_CACHE).then((c) => c.addAll(SHELL_ASSETS)).catch(() => {});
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

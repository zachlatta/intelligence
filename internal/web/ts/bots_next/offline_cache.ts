// Account-scoped, size-bounded offline cache of the bot list and last-read chats.
// Stored in localStorage under cache:*; cleared on sign-out and whenever another account signs in.
// Everything saved here is stripped of live/running state so nothing looks live when offline.

import type { BotRosterRow } from "../api/types.gen";
import type { ThreadState } from "./chatstate";
import type { KeyValue } from "./memory";

const META_KEY = "cache:meta";
const THREAD_PREFIX = "cache:thread:";
const DEFAULT_MAX_BYTES = 1_500_000;
const DEFAULT_MAX_THREADS = 15;
const MAX_CACHED_MESSAGES = 100;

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

/** sanitizeThread keeps recent messages only and drops all live turns/streaming state. */
export function sanitizeThread(t: ThreadState): ThreadState {
  const messages = t.messages.slice(-MAX_CACHED_MESSAGES);
  return {
    ready: true,
    messages,
    turns: [],
    starts: [],
    bot: t.bot ? { ...t.bot, activeTurnId: "", activeTurnStatus: "", queuedTurns: 0, workingThreads: [], goals: [] } : null,
    live: {},
    posted: {},
    firstId: messages[0]?.id ?? 0,
    unreadId: 0,
    older: "",
    pagedBefore: 0,
    open: { id: 0, jump: false, n: 0 },
  };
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
  private readonly now: () => number;

  constructor(private readonly store: KeyValue, opts: OfflineCacheOptions = {}) {
    this.maxBytes = opts.maxBytes ?? DEFAULT_MAX_BYTES;
    this.maxThreads = opts.maxThreads ?? DEFAULT_MAX_THREADS;
    this.now = opts.now ?? (() => Date.now());
  }

  private ensureAccount(accountId: string): CacheMeta {
    const existing = this.store.read<CacheMeta>(META_KEY);
    if (existing && existing.accountId === accountId) return existing;
    if (existing && existing.accountId !== accountId) this.clear();
    return { accountId, savedAt: new Date(this.now()).toISOString(), roster: [], threads: [] };
  }

  saveRoster(accountId: string, roster: BotRosterRow[]): void {
    if (!accountId) return;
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
    this.store.write(META_KEY, meta);
  }

  saveThread(accountId: string, botId: string, threadId: string, thread: ThreadState): void {
    if (!accountId || !threadId || !thread.ready) return;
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

    this.store.write(THREAD_PREFIX + threadId, clean);
    meta.threads = rest;
    meta.savedAt = new Date(this.now()).toISOString();
    this.store.write(META_KEY, meta);
  }

  load(): OfflineSnapshot | null {
    const meta = this.store.read<CacheMeta>(META_KEY);
    if (!meta || !meta.accountId || !Array.isArray(meta.roster)) return null;
    const threads: Record<string, ThreadState> = {};
    for (const entry of meta.threads ?? []) {
      const t = this.store.read<ThreadState>(THREAD_PREFIX + entry.threadId);
      if (t) threads[entry.threadId] = sanitizeThread(t);
    }
    return {
      accountId: meta.accountId,
      savedAt: meta.savedAt,
      roster: meta.roster.map(sanitizeRosterRow),
      threads,
    };
  }

  clear(): void {
    for (const k of this.store.keys("cache:")) {
      this.store.write(k, null);
    }
  }
}

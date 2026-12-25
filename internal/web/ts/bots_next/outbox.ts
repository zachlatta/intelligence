// The outbox: a message shows the moment it is sent, and is posted behind it. Each has an id of
// its own (clientMessageId), which the server keeps, so trying again never posts it twice. One that
// fails for lack of a connection, a timeout or a restarting server waits and goes out by itself in
// order once back online (up to 12 hours old); one the server refused or that waited over 12 hours
// stays with its text until it is retried, edited or discarded. No DOM.

import { APIError, fetchJSON, NetworkError } from "../api/client";
import type { BotMessage, BotMessageRequest } from "../api/types.gen";
import type { OutMessage } from "./chatstate";
import type { Entries } from "./tabs";

/** SendFile is a picked file, and its [attachment:<id>] reference once uploaded. */
export interface SendFile {
  name: string;
  isImage: boolean;
  reference: string;
  blob?: Blob;
  upload: () => Promise<string>;
}

/** StoredOutboxFile is a file blob kept in IndexedDB so an offline message can send after reload. */
export interface StoredOutboxFile {
  name: string;
  isImage: boolean;
  blob: Blob;
}

export interface OutboxFileStore {
  save(clientId: string, files: StoredOutboxFile[]): Promise<void>;
  load(clientId: string): Promise<StoredOutboxFile[] | null>;
  drop(clientId: string): Promise<void>;
}

export interface OutboxDeps {
  stored: Entries<OutMessage>;
  changed: (list: readonly OutMessage[]) => void;
  /** started: a manual send was queued by the user (not retry or automatic resend). */
  started?: (m: OutMessage) => void;
  /** failed: a send was refused or failed permanently during delivery (not reload or 12h expiry). */
  failed?: (m: OutMessage) => void;
  /** posted: the server has it; the stream should bring it back soon. */
  posted?: (m: OutMessage) => void;
  /** mine resolves once it is known that the reader is who wrote what waits here; nothing is sent before. It rejects when that cannot be known now. */
  mine?: () => Promise<void>;
  post?: (botId: string, body: BotMessageRequest, signal?: AbortSignal) => Promise<Pick<BotMessage, "id">>;
  newId?: () => string;
  now?: () => Date;
  fileStore?: OutboxFileStore;
  uploadFile?: (file: StoredOutboxFile) => Promise<string>;
  retryWaitsMs?: readonly number[];
  /** storageFull: called when an unsent message could not be saved even after evicting cache. */
  storageFull?: () => void;
}

const POST_TIMEOUT_MS = 30_000;
export const EXPIRE_MS = 12 * 60 * 60 * 1000;
const EXPIRE_ERROR = "Older than 12 hours, so it was not sent by itself.";
export const RETRY_WAITS_MS = [2000, 5000, 10_000, 20_000, 30_000] as const;

function combineSignals(timeout: AbortSignal, cancel?: AbortSignal): AbortSignal {
  if (!cancel) return timeout;
  if (typeof AbortSignal.any === "function") return AbortSignal.any([timeout, cancel]);
  const ac = new AbortController();
  const abort = (s: AbortSignal): void => ac.abort(s.reason);
  if (timeout.aborted) abort(timeout);
  else if (cancel.aborted) abort(cancel);
  else {
    timeout.addEventListener("abort", () => abort(timeout), { once: true });
    cancel.addEventListener("abort", () => abort(cancel), { once: true });
  }
  return ac.signal;
}

async function postMessage(botId: string, body: BotMessageRequest, signal?: AbortSignal): Promise<BotMessage> {
  return fetchJSON<BotMessage, BotMessageRequest>("POST", `/api/bots/${encodeURIComponent(botId)}/messages`, body, {
    redirectOnUnauthorized: false,
    signal: combineSignals(AbortSignal.timeout(POST_TIMEOUT_MS), signal),
  });
}

/** withFiles is a message's words with its files' references under them, as the server reads them. */
export function withFiles(text: string, files: Pick<SendFile, "isImage" | "reference">[]): string {
  if (!files.length) return text;
  const heading = files.every((f) => f.isImage) ? "Attached images:" : "Attached files:";
  return `${text ? `${text}\n\n` : ""}${heading}\n${files.map((f) => f.reference).join("\n")}`;
}

const FILES = /(?:^|\n\n)Attached (?:images|files):(?:\n\[attachment:[^\]\s]+\])+\s*$/;

/** splitFiles is a sent message's words, and what follows them for its files (withFiles), "" for none. */
export function splitFiles(body: string): { words: string; files: string } {
  const at = body.search(FILES);
  return at < 0 ? { words: body, files: "" } : { words: body.slice(0, at), files: body.slice(at).trimStart() };
}

/** sentFrom is the time zone this device is in, so bots give the owner times in it. */
function sentFrom(): Pick<BotMessageRequest, "timeZone"> {
  const { timeZone } = Intl.DateTimeFormat().resolvedOptions();
  return timeZone ? { timeZone } : {};
}

/** isRetryable reports whether err is a transient offline/timeout/server-restarting failure. */
export function isRetryable(err: unknown): boolean {
  if (err instanceof NetworkError) return true;
  if (err instanceof APIError) {
    if (err.status === 408 || err.status === 502 || err.status === 503 || err.status === 504) return true;
    // During a deploy, a proxy may answer 404 or 5xx with a non-JSON error page (not the app itself).
    if (!err.isAppJSON && (err.status === 404 || err.status >= 500)) return true;
    return false;
  }
  if (err instanceof Error && (err.name === "TimeoutError" || err.name === "AbortError")) return true;
  return false;
}

function problem(err: unknown): string {
  if (err instanceof NetworkError) return "No connection.";
  if (err instanceof APIError && err.status === 401) return "You are signed out.";
  if (err instanceof Error) {
    if (err.name === "TimeoutError" || err.name === "AbortError") return "No answer from the server.";
    return err.message;
  }
  return String(err);
}

function isExpired(m: Pick<OutMessage, "createdAt">, nowMs: number): boolean {
  const at = Date.parse(m.createdAt);
  return !Number.isNaN(at) && nowMs - at >= EXPIRE_MS;
}

/** interrupted is m once its page is gone: a waiting/in-flight message will retry unless expired or missing files. */
function interrupted(m: OutMessage, nowMs: number, hasFileStore: boolean): OutMessage {
  if (m.status === "failed") return m;
  const needsFiles = m.body === "" && m.files.length > 0;
  if (needsFiles && !hasFileStore) {
    return { ...m, status: "failed", error: "The page closed before it was sent.", lostFiles: true };
  }
  if (isExpired(m, nowMs)) {
    return { ...m, status: "failed", expired: true, error: EXPIRE_ERROR };
  }
  return { ...m, status: "waiting", error: "" };
}

const bySent = (a: OutMessage, b: OutMessage): number => (a.createdAt < b.createdAt ? -1 : a.createdAt > b.createdAt ? 1 : 0);

export class Outbox {
  private list: OutMessage[];
  private readonly files = new Map<string, SendFile[]>();
  private readonly queues = new Map<string, Promise<void>>();
  private readonly inFlight = new Set<string>();
  private readonly aborters = new Map<string, { ac: AbortController; startedAt: number; abortedForRetry: boolean }>();
  private retryTimer: ReturnType<typeof setTimeout> | undefined;
  private retryAttempt = 0;
  private closed = false;

  constructor(private readonly deps: OutboxDeps) {
    const nowMs = this.nowMs();
    const hasFileStore = Boolean(deps.fileStore);
    this.list = deps.stored.own().map(([, m]) => interrupted(m, nowMs, hasFileStore)).sort(bySent);
    for (const m of this.list) this.deps.stored.write(m.clientId, m.status === "sent" ? null : m);
    if (this.list.some((m) => m.status === "waiting")) {
      queueMicrotask(() => {
        if (!this.closed) this.flush();
      });
    }
  }

  private nowMs(): number {
    return (this.deps.now ?? (() => new Date()))().getTime();
  }

  all(): readonly OutMessage[] {
    return this.list;
  }

  /** hasWaiting reports whether any message is waiting to send or stuck in flight. */
  hasWaiting(): boolean {
    return this.list.some((m) => m.status === "waiting" || m.status === "sending" || m.status === "uploading");
  }

  /** send shows and posts text with files, as the answer to a goal or post, or expressly not; it resolves once the server has it, and rejects if that fails. */
  send(botId: string, threadId: string, text: string, files: SendFile[] = [], to: Pick<OutMessage, "goalId" | "postId" | "notAnswer"> = {}, opts: { silent?: boolean } = {}): Promise<void> {
    const m: OutMessage = {
      clientId: (this.deps.newId ?? (() => crypto.randomUUID()))(),
      botId,
      threadId,
      text,
      body: files.length ? "" : text,
      files: files.map((f) => f.name),
      status: files.length ? "uploading" : "sending",
      error: "",
      createdAt: new Date(this.nowMs()).toISOString(),
      serverId: 0,
      ...to,
    };
    this.files.set(m.clientId, files);
    const persist = files.filter((f): f is SendFile & { blob: Blob } => f.blob instanceof Blob)
      .map((f) => ({ name: f.name, isImage: f.isImage, blob: f.blob }));
    if (persist.length === files.length && persist.length > 0) {
      void this.deps.fileStore?.save(m.clientId, persist).catch(() => {});
    }
    this.set([...this.list, m]);
    if (!opts.silent) this.deps.started?.(m);
    return this.enqueue(m.clientId, false);
  }

  /** retry sends a failed message again, under the same id (including one that waited over 12 hours). */
  retry(clientId: string): void {
    const m = this.get(clientId);
    if (!m || m.status !== "failed" || m.lostFiles) return;
    this.patch(clientId, { status: m.body ? "sending" : "uploading", error: "", expired: false });
    this.enqueue(clientId, true).catch(() => {}); // it says so itself
  }

  /** flush tries every waiting message in order; abortInFlight cancels stuck posts on dead connections so they resend immediately. */
  flush(resetBackoff = false, opts: { abortInFlight?: boolean; minAgeMs?: number } = {}): void {
    if (this.closed) return;
    if (resetBackoff) {
      this.retryAttempt = 0;
      clearTimeout(this.retryTimer);
      this.retryTimer = undefined;
    }
    if (opts.abortInFlight && this.aborters.size) {
      const now = Date.now();
      for (const entry of this.aborters.values()) {
        if (!opts.minAgeMs || now - entry.startedAt >= opts.minAgeMs) {
          entry.abortedForRetry = true;
          entry.ac.abort();
        }
      }
    }
    const nowMs = this.nowMs();
    for (const m of [...this.list]) {
      if (m.status !== "waiting") continue;
      if (isExpired(m, nowMs)) {
        this.patch(m.clientId, { status: "failed", expired: true, error: EXPIRE_ERROR });
      }
    }
    const waiting = this.list.filter((m) => m.status === "waiting" && !this.inFlight.has(m.clientId));
    if (!waiting.length) {
      if (!this.list.some((m) => m.status === "waiting")) {
        clearTimeout(this.retryTimer);
        this.retryTimer = undefined;
        this.retryAttempt = 0;
      }
      return;
    }
    for (const m of waiting) {
      this.enqueue(m.clientId, false).catch(() => {});
    }
  }

  /** discard drops a message that was not sent, and answers its words (to edit them). */
  discard(clientId: string): string {
    const m = this.get(clientId);
    this.remove(clientId);
    return m?.text ?? "";
  }

  /** arrived: the stream brought the message back, so the outbox is done with it. */
  arrived(clientId: string): void {
    if (this.get(clientId)) this.remove(clientId);
  }

  /** adopt takes over a message that a closed tab did not send. */
  adopt(m: OutMessage): void {
    if (this.get(m.clientId)) return;
    const next = interrupted(m, this.nowMs(), Boolean(this.deps.fileStore));
    this.set([...this.list, next].sort(bySent));
    if (next.status === "waiting") this.flush();
  }

  /** keepBots drops what is left of bots the signed-in account does not have. */
  keepBots(ids: Set<string>): void {
    const dropped = this.list.filter((m) => !ids.has(m.botId));
    const kept = this.list.filter((m) => ids.has(m.botId));
    if (kept.length !== this.list.length) {
      for (const m of dropped) {
        this.files.delete(m.clientId);
        void this.deps.fileStore?.drop(m.clientId).catch(() => {});
      }
      this.set(kept);
    }
  }

  close(): void {
    this.closed = true;
    clearTimeout(this.retryTimer);
    this.retryTimer = undefined;
    for (const entry of this.aborters.values()) entry.ac.abort();
    this.aborters.clear();
  }

  private scheduleRetry(): void {
    if (this.closed || this.retryTimer !== undefined) return;
    if (!this.list.some((m) => m.status === "waiting")) return;
    const waits = this.deps.retryWaitsMs ?? RETRY_WAITS_MS;
    const delay = waits[Math.min(this.retryAttempt, waits.length - 1)] ?? 30_000;
    this.retryTimer = setTimeout(() => {
      this.retryTimer = undefined;
      if (this.closed) return;
      if (typeof navigator !== "undefined" && navigator.onLine === false) {
        this.scheduleRetry();
        return;
      }
      this.retryAttempt++;
      this.flush();
    }, delay);
  }

  private get(clientId: string): OutMessage | undefined {
    return this.list.find((m) => m.clientId === clientId);
  }

  private set(list: OutMessage[]): void {
    const was = new Set(this.list);
    const ids = new Set(list.map((m) => m.clientId));
    for (const m of was) if (!ids.has(m.clientId)) this.deps.stored.write(m.clientId, null);
    let warned = false;
    const saved = list.map((m) => {
      if (was.has(m)) return m;
      const ok = this.deps.stored.write(m.clientId, m.status === "sent" ? null : m);
      if (!ok && m.status !== "sent") {
        warned = true;
        return m.notSaved ? m : { ...m, notSaved: true };
      }
      return m.notSaved ? { ...m, notSaved: false } : m;
    });
    this.list = saved;
    this.deps.changed(saved);
    if (warned) this.deps.storageFull?.();
  }

  private patch(clientId: string, change: Partial<OutMessage>): void {
    this.set(this.list.map((m) => (m.clientId === clientId ? { ...m, ...change } : m)));
  }

  private remove(clientId: string): void {
    this.files.delete(clientId);
    void this.deps.fileStore?.drop(clientId).catch(() => {});
    this.set(this.list.filter((m) => m.clientId !== clientId));
  }

  private enqueue(clientId: string, manual: boolean): Promise<void> {
    if (this.inFlight.has(clientId)) return Promise.resolve();
    this.inFlight.add(clientId);
    const thread = this.get(clientId)?.threadId ?? "";
    const run = (this.queues.get(thread) ?? Promise.resolve()).then(() => this.deliver(clientId, manual)).finally(() => {
      this.inFlight.delete(clientId);
    });
    this.queues.set(thread, run.catch(() => {}));
    return run;
  }

  private hasEarlierWaiting(m: OutMessage): boolean {
    for (const other of this.list) {
      if (other.clientId === m.clientId) break;
      if (other.threadId === m.threadId && other.status === "waiting") return true;
    }
    return false;
  }

  private async ensureFiles(m: OutMessage): Promise<SendFile[] | null> {
    const mem = this.files.get(m.clientId);
    if (mem && mem.length === m.files.length) return mem;
    const stored = await this.deps.fileStore?.load(m.clientId).catch(() => null);
    if (!stored || stored.length !== m.files.length) return null;
    const uploader = this.deps.uploadFile;
    if (!uploader) return null;
    const rebuilt: SendFile[] = stored.map((f) => ({
      name: f.name,
      isImage: f.isImage,
      reference: "",
      blob: f.blob,
      upload: () => uploader(f),
    }));
    this.files.set(m.clientId, rebuilt);
    return rebuilt;
  }

  private async deliver(clientId: string, manual: boolean): Promise<void> {
    const m = this.get(clientId);
    if (!m || m.status === "sent") return; // discarded, or already back
    if (!manual && this.hasEarlierWaiting(m)) {
      if (m.status !== "waiting") this.patch(clientId, { status: "waiting", error: "" });
      this.scheduleRetry();
      return;
    }
    if (!manual && isExpired(m, this.nowMs())) {
      this.patch(clientId, { status: "failed", expired: true, error: EXPIRE_ERROR });
      return;
    }
    if (m.status === "waiting") {
      this.patch(clientId, { status: m.body ? "sending" : "uploading", error: "" });
    }
    const abortEntry = { ac: new AbortController(), startedAt: Date.now(), abortedForRetry: false };
    this.aborters.set(clientId, abortEntry);
    try {
      await this.deps.mine?.();
      let body = m.body;
      if (!body && m.files.length > 0) {
        const files = await this.ensureFiles(m);
        if (!files) {
          this.patch(clientId, { status: "failed", lostFiles: true, error: "The page closed before it was sent." });
          const failed = this.get(clientId);
          if (failed) this.deps.failed?.(failed);
          return;
        }
        for (const f of files) f.reference ||= await f.upload();
        body = withFiles(m.text, files);
        this.patch(clientId, { body, status: "sending" });
        void this.deps.fileStore?.drop(clientId).catch(() => {});
      }
      const got = await (this.deps.post ?? postMessage)(m.botId, { text: body, threadId: m.threadId, clientMessageId: clientId, ...(m.goalId && { goalId: m.goalId }), ...(m.postId && { postId: m.postId }), ...(m.notAnswer && { notAnswer: true }), ...sentFrom() }, abortEntry.ac.signal);
      if (!this.get(clientId)) return;
      this.retryAttempt = 0;
      this.patch(clientId, { status: "sent", serverId: got.id });
      void this.deps.fileStore?.drop(clientId).catch(() => {});
      const sent = this.get(clientId);
      if (sent) this.deps.posted?.(sent);
    } catch (err) {
      if (!this.get(clientId)) return;
      if (abortEntry.abortedForRetry) {
        this.patch(clientId, { status: "waiting", error: "" });
        setTimeout(() => {
          if (!this.closed) this.flush(true);
        }, 0);
        return;
      }
      if (isRetryable(err)) {
        if (!manual && isExpired(m, this.nowMs())) {
          this.patch(clientId, { status: "failed", expired: true, error: EXPIRE_ERROR });
        } else {
          this.patch(clientId, { status: "waiting", error: "" });
          this.scheduleRetry();
        }
      } else {
        this.patch(clientId, { status: "failed", error: problem(err) });
        const failed = this.get(clientId);
        if (failed) this.deps.failed?.(failed);
      }
      throw err;
    } finally {
      if (this.aborters.get(clientId) === abortEntry) this.aborters.delete(clientId);
    }
  }
}

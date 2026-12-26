// How long each opening of a chat takes: from the reader's tap (or, for a page loaded at the chat,
// from the navigation's start) until its messages are painted, and until the live chat is. Each is
// reported once, when it ends (POST /api/bot-chat-openings): in fixed words and milliseconds, and
// nothing of which chat it was. It has a random id, the same when it is sent again since no answer
// came, so that the server stores it once. The report never holds up a chat: it goes out once nothing is
// waiting to be shown, and its failing is no one's concern.

import { APIError, reportBotChatOpening } from "../api/client";
import type { BotChatOpeningReport } from "../api/types.gen";
import type { KeyValue } from "./memory";

/** Source is what a chat shows first: what it had in memory, its saved copy, or nothing until the live stream sends it. */
export type Source = "memory" | "saved" | "stream";

interface Opening {
  threadId: string;
  opened: "load" | "switch";
  source: Source;
  start: number; // as performance.now() tells time
  shown?: number; // ms from start
}

/** Reports that wait to be sent, at most. */
const KEPT = 20;

/** tapTime is when the reader did what is being handled: the event's own time, which is before the page got to it. */
export function tapTime(): number {
  const now = performance.now();
  const at = window.event?.timeStamp ?? 0;
  return at > 0 && at < now ? at : now;
}

/**
 * painted calls fn with the time once what is in the page now is on screen. The next frame paints it, right after
 * its callbacks, so the first task from there comes after the paint; another frame's callback would come a frame late.
 */
function painted(fn: (at: number) => void): void {
  requestAnimationFrame(() => setTimeout(() => fn(performance.now())));
}

const visible = (): boolean => document.visibilityState === "visible";
/** alwaysVisible: a page loaded in a background tab was not looked at from its start (where the browser tells). */
const alwaysVisible = (): boolean => visible() && !performance.getEntriesByType?.("visibility-state").some((e) => e.name === "hidden");

export class Openings {
  /** tapped is when the reader asked for the next chat to open, when that had to be made first (a new thread or bot). */
  tapped = 0;
  private threadId = ""; // the chat on screen
  private now: Opening | null = null; // its opening, until that ends
  private loaded = true; // the page still shows what it was loaded at
  private readonly unsent: BotChatOpeningReport[];
  private readonly key: string;

  /** Its reports go for account, and so do those that a page of it left on this device as it closed. */
  constructor(private readonly store: KeyValue, account: string) {
    this.key = `cache:openings:${account}`; // which a sign-out clears
    this.unsent = this.left();
    if (this.unsent.length) store.write(this.key, null);
  }

  private left(): BotChatOpeningReport[] {
    const kept = this.store.read<unknown>(this.key);
    return Array.isArray(kept) ? kept : [];
  }

  /** navigated: from now on a chat is switched to, not loaded. */
  navigated(): void {
    this.loaded = false;
  }

  /** show notes which chat is on screen now ("" for none), and what it shows first; another one than before opens. */
  show(threadId: string, source: Source = "stream"): void {
    const tapped = this.tapped || tapTime();
    this.tapped = 0;
    if (threadId === this.threadId) return;
    this.end("left");
    this.threadId = threadId;
    if (!threadId || !(this.loaded ? alwaysVisible() : visible())) return;
    this.now = { threadId, source, ...(this.loaded ? { opened: "load", start: 0 } : { opened: "switch", start: tapped }) };
  }

  /** drawn: the chat's messages, or that it has none, are in the page now, as the live chat has them (live) or not yet. */
  drawn(threadId: string, live: boolean): void {
    const o = this.now;
    if (o?.threadId !== threadId) return;
    painted((at) => {
      if (this.now !== o) return;
      // The static page may already have painted the saved messages before React started.
      const first = o.opened === "load" && o.source === "saved" ? performance.getEntriesByName?.("bots-saved-painted")[0] : undefined;
      o.shown ??= (first?.startTime ?? at) - o.start;
      if (live) this.end("ready", at);
      else this.send();
    });
  }

  /** end ends the opening, if one is on its way. */
  end(outcome: "ready" | "left" | "hidden" | "failed", at = performance.now()): void {
    const o = this.now;
    if (!o) return;
    this.now = null;
    const ms = (v: number): number => Math.max(0, Math.round(v * 100) / 100);
    this.unsent.push({
      reportId: crypto.randomUUID(), opened: o.opened, source: o.source, outcome,
      ...(o.shown !== undefined && { shownMs: ms(o.shown) }),
      ...(outcome === "ready" ? { readyMs: ms(at - o.start) } : { endedMs: ms(at - o.start) }),
    });
    this.unsent.splice(0, this.unsent.length - KEPT);
    if (outcome === "hidden") this.send(); // there may be no later
    else setTimeout(() => this.send());
  }

  /** send reports what has ended, unless a chat's messages are still to be shown; what does not arrive waits for the next time. */
  send(): void {
    if (!this.unsent.length || !navigator.onLine || (this.now && this.now.shown === undefined)) return;
    for (const report of this.unsent.splice(0)) {
      reportBotChatOpening(report).catch((err: unknown) => {
        if (!(err instanceof APIError) || err.status >= 500) this.unsent.push(report);
      });
    }
  }

  /**
   * closing leaves what is unsent on this device for the next page: with a service worker (sw.js), a request
   * made while its page closes often never leaves the browser, whether by fetch with keepalive or sendBeacon.
   */
  closing(): void {
    this.end("left");
    const all = [...this.left(), ...this.unsent.splice(0)];
    if (all.length) this.store.write(this.key, all.slice(-KEPT));
  }

  /** stop drops the opening on its way. */
  stop(): void {
    this.now = null;
  }
}

// A stream that stays connected. The browser's own EventSource gives up for good when the server
// answers with an error (a deploy, a proxy), and does not notice a connection that died while a
// phone slept, so this opens a new one itself: after any error, with growing waits, and at once
// when told to (reopen). url is asked each time, so a new connection resumes after the last thing
// that arrived.

import { openSSEStream, type SSEEventHandlers, type SSEStream } from "../api/sse";

export interface LiveOptions<TMap extends object> {
  url: () => string;
  events: readonly (keyof TMap & string)[];
  on: SSEEventHandlers<TMap>;
  /** connected: true once a connection has sent something, false when it is lost. */
  connected?: (up: boolean) => void;
  /** failing is told after each few attempts in a row that never connected (signed out?). */
  failing?: () => void;
  /** maxWaitMs optionally caps the reconnect wait (e.g. 5s while offline messages wait and page is visible). */
  maxWaitMs?: () => number;
}

const WAITS_MS = [300, 1000, 2000, 4000, 8000, 15_000];
const FAILING_AFTER = 3;

export interface Live {
  reopen(): void;
  close(): void;
}

export function openLive<TMap extends object>(opts: LiveOptions<TMap>): Live {
  let stream: SSEStream<TMap> | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let failures = 0;
  let closed = false;

  const drop = (): void => {
    clearTimeout(timer);
    stream?.close();
    stream = null;
  };
  const open = (): void => {
    drop();
    const mine: { s: SSEStream<TMap> | null } = { s: null };
    const current = (): boolean => !closed && stream !== null && stream === mine.s;
    const on: SSEEventHandlers<TMap> = {};
    for (const name of opts.events) {
      on[name] = (data, id) => {
        if (!current()) return; // an old connection's last words
        if (failures !== 0) failures = 0;
        opts.connected?.(true);
        opts.on[name]?.(data, id);
      };
    }
    mine.s = openSSEStream<TMap>(opts.url(), {
      events: opts.events,
      on,
      onError: () => {
        if (!current()) return;
        opts.connected?.(false);
        drop();
        failures++;
        if (failures % FAILING_AFTER === 0) opts.failing?.();
        const base = WAITS_MS[Math.min(failures, WAITS_MS.length) - 1] ?? 15_000;
        const wait = opts.maxWaitMs ? Math.min(base, opts.maxWaitMs()) : base;
        timer = setTimeout(open, wait);
      },
    });
    stream = mine.s;
  };
  open();
  return {
    reopen: () => {
      if (!closed) open();
    },
    close: () => {
      closed = true;
      drop();
    },
  };
}

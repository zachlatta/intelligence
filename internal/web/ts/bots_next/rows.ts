// Drawing a chat's rows: the newest ones first, which are what the reader sees, and the ones above them after
// that, a few at a time. Laying out a hundred long messages at once kept a phone from showing any of them for
// half a second. The scroller keeps the view where it is while rows come above it (scroll.ts).

import { useEffect, useRef, useState } from "react";
import type { ChatItem } from "./chatstate";

/** A few rows are at least this many, and go on to fill a screen: until they have so much HTML, or are so many. */
const LEAST = 8;
const MOST = 30;
const HTML = 12_000;

/** idOf is the message a row shows, or the last of those it folds; 0 for a row that shows none. */
const idOf = (i: ChatItem): number => (i.kind === "message" ? i.message.id : i.kind === "fold" ? i.to : 0);

/** fewBefore is where the few rows right before index end begin. */
export function fewBefore(items: readonly ChatItem[], end: number): number {
  let at = end;
  for (let html = 0; at > 0 && (end - at < LEAST || (end - at < MOST && html < HTML)); ) {
    at--;
    const i = items[at];
    html += i?.kind === "message" ? i.message.html.length : 0;
  }
  return at;
}

/** useRows is the rows to draw now: from index from on, back to those that show the messages reach, if they are here. More follow by themselves. */
export function useRows(items: ChatItem[], ...reach: number[]): { rows: ChatItem[]; from: number } {
  const since = useRef(-1); // the first message drawn; 0: all are, -1: none yet
  const [, again] = useState(0);
  let from = 0;
  if (since.current !== 0) {
    from = since.current < 0 ? fewBefore(items, items.length) : Math.max(0, items.findIndex((i) => idOf(i) >= since.current));
    for (const id of reach) {
      const at = id > 0 ? items.findIndex((i) => idOf(i) >= id) : -1;
      if (at >= 0) from = Math.min(from, Math.max(0, at - 1)); // with the one above it
    }
  }
  useEffect(() => {
    if (!items.length) return;
    const first = (at: number): number => (at > 0 ? (items.slice(at).map(idOf).find((id) => id > 0) ?? 0) : 0);
    since.current = first(from);
    if (!since.current) {
      if (from) again((n) => n + 1);
      return;
    }
    let idle = 0;
    // after these have been painted
    const frame = requestAnimationFrame(() => {
      const go = (): void => {
        since.current = first(fewBefore(items, from));
        again((n) => n + 1);
      };
      idle = typeof requestIdleCallback === "function" ? requestIdleCallback(go, { timeout: 200 }) : (setTimeout(go) as unknown as number);
    });
    return () => {
      cancelAnimationFrame(frame);
      if (typeof cancelIdleCallback === "function") cancelIdleCallback(idle);
      else clearTimeout(idle);
    };
  }, [items, from]);
  return { rows: from ? items.slice(from) : items, from };
}

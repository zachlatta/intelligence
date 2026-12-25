// Scrolling a chat is the reader's: while they are at its end it follows what arrives, and once
// they scroll up nothing moves what they are reading, whatever is added, removed or resized above
// or below it. Once they have done nothing for INACTIVE_MS, the next new message goes to the end.
// The browser's own scroll anchoring does part of this in some browsers and none of
// it in Safari, so it is off (overflow-anchor: none) and this does all of it, everywhere.

import type { ScrollPlace } from "./memory";

/** After this long without a scroll, touch, key or pointer move, a new message goes to the end. */
export const INACTIVE_MS = 2 * 60_000;
/** Scrolled down to within this many px, the end counts as reached. */
const END_PX = 96;
/** Where openAt puts a message: this far below the top, under the "New" line. */
const OPEN_TOP = 56;
/** What loads in a chat just opened (images, cards) does not move that message for this long. */
const AIM_MS = 5000;
const ACTIVITY = ["wheel", "touchstart", "touchmove", "pointerdown", "pointermove", "keydown", "input"];

export interface ScrollerOptions {
  /** atEnd changed. */
  end?: (atEnd: boolean) => void;
  /** moved: the reader scrolled (byReader), or was put somewhere. */
  moved?: (byReader?: boolean) => void;
}

/** Scroller keeps one chat's place. Its items are box's [data-key] descendants, in order. */
export class Scroller {
  atEnd = true;
  private place: { key: string; top: number } | null = null;
  // within a tall item, the block being read and its top: what is above it there may grow as well
  private inner: { el: Element; top: number } | null = null;
  private aim: { key: string; until: number } | null = null; // openAt's message, until the reader moves
  private kept = false; // place is a row held by keep
  private lastTop = 0;
  private lastHeight = 0;
  private lastActive = Date.now();
  private readonly observer: ResizeObserver | null;

  constructor(private readonly box: HTMLElement, content: HTMLElement, private readonly opts: ScrollerOptions = {}) {
    box.addEventListener("scroll", this.onScroll, { passive: true });
    for (const type of ACTIVITY) document.addEventListener(type, this.active, { capture: true, passive: true });
    this.observer = typeof ResizeObserver === "function" ? new ResizeObserver(() => this.settle()) : null;
    this.observer?.observe(box);
    this.observer?.observe(content);
  }

  /** settle puts the view back after the content or the box changed size: at the end, or as it was. */
  settle(): void {
    this.catchUp();
    if (this.aimed()) return;
    if (this.atEnd) {
      this.moveTo(this.box.scrollHeight - this.box.clientHeight);
      return;
    }
    if (!this.place) return;
    const inner = this.inner?.el.isConnected ? this.inner : null;
    const el = inner?.el ?? this.item(this.place.key);
    if (!el) {
      this.remember(); // what they read is gone: hold on to what is there now
      return;
    }
    const want = (inner ?? this.place).top;
    const off = this.topOf(el) - want;
    if (Math.abs(off) >= 1) this.moveTo(this.box.scrollTop + off);
    this.remember();
    // a scroll is in whole pixels and rows are not: what is left over is made up for later, or many rows that come one by one above would add up to a move
    const left = this.topOf(el) - want;
    if (Math.abs(left) < 1) {
      if (this.place) this.place.top -= left;
      if (this.inner) this.inner.top -= left;
    }
    if (!this.kept) return;
    this.kept = false;
    if (this.box.scrollHeight - this.box.clientHeight - this.box.scrollTop <= 2) this.setEnd(true);
  }

  /** keep holds row key where it is (at the top, when scrolled past) while what follows it is about to open or close; settle then does. */
  keep(key: string): void {
    this.catchUp();
    const el = this.item(key);
    if (!el) return;
    this.aim = null;
    this.setEnd(false);
    this.place = { key, top: Math.max(0, this.topOf(el)) };
    this.inner = null;
    this.kept = true;
  }

  /** hold keeps el, in a row, where it is while what follows it opens or closes, now. */
  hold(el: Element): void {
    this.catchUp();
    const row = el.closest<HTMLElement>("[data-key]");
    if (!row) return;
    this.aim = null;
    this.setEnd(false);
    this.place = { key: row.dataset.key ?? "", top: this.topOf(row) };
    this.inner = { el, top: this.topOf(el) };
    this.kept = true;
    requestAnimationFrame(() => this.settle()); // a chat that still fits its box changes no size, so nothing else would
  }

  /** arrived is settle for a new message: a reader who has gone away finds it at the end, or where unread, its first new one, starts. */
  arrived(unread = 0): void {
    if (Date.now() - this.lastActive < INACTIVE_MS) this.settle();
    else if (unread) this.openAt(unread);
    else this.toEnd();
  }

  /** openAt shows the chat from message id on, or, when less than a screen follows it, to the end. */
  openAt(id: number): void {
    const el = this.message(id);
    if (!el) {
      this.toEnd();
      return;
    }
    this.aim = { key: el.dataset.key ?? "", until: Date.now() + AIM_MS };
    this.settle();
    this.opts.moved?.();
  }

  private aimed(): boolean {
    if (this.aim && Date.now() > this.aim.until) this.aim = null;
    const el = this.aim && this.item(this.aim.key);
    if (!el) return false;
    this.moveTo(this.box.scrollTop + this.topOf(el) - OPEN_TOP);
    this.setEnd(this.box.scrollHeight - this.box.clientHeight - this.box.scrollTop <= 2);
    this.remember();
    return true;
  }

  /** resizing runs fn, which resizes what is around the box: how that moves the chat is not the reader's doing. */
  resizing(fn: () => void): void {
    this.catchUp();
    fn();
    this.moveTo(this.atEnd ? this.box.scrollHeight - this.box.clientHeight : this.lastTop);
  }

  toEnd(): void {
    this.aim = null;
    this.setEnd(true);
    this.settle();
    this.opts.moved?.();
  }

  /** restore goes to a place saved before (current); it is the end if its item is no longer there. */
  restore(p: ScrollPlace): void {
    const el = p.end ? null : (this.item(p.key) ?? (p.id ? this.message(p.id, true) : null));
    if (p.end || !el) {
      this.toEnd();
      return;
    }
    this.aim = null;
    this.setEnd(false);
    this.place = { key: el.dataset.key ?? "", top: p.top };
    this.inner = null;
    this.settle();
  }

  current(): ScrollPlace {
    if (this.atEnd || !this.place) return { end: true };
    const id = Number(this.item(this.place.key)?.dataset.messageId);
    return { end: false, ...this.place, ...(id && { id }) };
  }

  close(): void {
    this.box.removeEventListener("scroll", this.onScroll);
    for (const type of ACTIVITY) document.removeEventListener(type, this.active, { capture: true });
    this.observer?.disconnect();
  }

  private readonly active = (e?: Event): void => {
    this.lastActive = Date.now();
    if (e?.type !== "pointermove") this.aim = null;
  };

  private readonly onScroll = (): void => {
    const top = this.box.scrollTop;
    // moved, and not by a change of the page
    const byReader = top !== this.lastTop && this.box.scrollHeight === this.lastHeight;
    if (byReader) this.active();
    const left = this.box.scrollHeight - this.box.clientHeight - top;
    // any move up lets go of the end, however small: it means they are reading
    if (top < this.lastTop - 1 && left > 2) this.setEnd(false);
    else if (left <= 2 || (left < END_PX && top > this.lastTop)) this.setEnd(true);
    const moved = top !== this.lastTop;
    this.lastTop = top;
    this.lastHeight = this.box.scrollHeight;
    if (moved) this.remember(); // else it tells of settle's own scroll, which has noted the place
    this.opts.moved?.(byReader);
  };

  /** catchUp takes in a scroll the browser has made and not yet told of, so settle does not undo it. */
  private catchUp(): void {
    const by = this.box.scrollTop - this.lastTop;
    if (Math.abs(by) < 1) return;
    const end = this.box.scrollHeight - this.box.clientHeight;
    if (this.lastTop > end + 1 && this.box.scrollTop >= end - 1) {
      this.lastTop = this.box.scrollTop; // the content grew shorter than where they were: the browser moved it
      return;
    }
    if (this.box.scrollHeight === this.lastHeight) this.active();
    const left = this.box.scrollHeight - this.box.clientHeight - this.box.scrollTop;
    if (this.atEnd && by < 0 && left > 2 && this.lastTop <= this.box.scrollHeight - this.box.clientHeight) {
      this.lastTop = this.box.scrollTop;
      this.setEnd(false);
    } else if (!this.atEnd && this.place) {
      this.place.top -= by;
      if (this.inner) this.inner.top -= by;
      this.lastTop = this.box.scrollTop;
      if (by > 0 && left < END_PX) this.setEnd(true);
    }
  }

  private moveTo(top: number): void {
    const to = Math.max(0, top);
    if (Math.abs(this.box.scrollTop - to) >= 1) this.box.scrollTop = to;
    this.lastTop = this.box.scrollTop;
    this.lastHeight = this.box.scrollHeight;
  }

  private setEnd(v: boolean): void {
    if (this.atEnd === v) return;
    this.atEnd = v;
    if (!v) this.remember();
    this.opts.end?.(v);
  }

  /** remember notes the first item that reaches into view, and where its top is. */
  private remember(): void {
    if (this.atEnd) return;
    const view = this.box.getBoundingClientRect().top;
    const reaches = (el: Element): boolean => {
      const r = el.getBoundingClientRect();
      return r.top + r.height - view > 1;
    };
    // they are in order: halve the ones it may be until one is left
    const items = this.box.querySelectorAll<HTMLElement>("[data-key]");
    let from = 0;
    for (let to = items.length; from < to; ) {
      const mid = (from + to) >> 1;
      if (reaches(items[mid] as HTMLElement)) to = mid;
      else from = mid + 1;
    }
    const item = items[from];
    if (!item) return;
    this.place = { key: item.dataset.key ?? "", top: this.topOf(item) };
    this.inner = null;
    // cut by the top edge: look inside for the block there
    for (let el: Element | undefined = item; el && this.topOf(el) < 0; ) {
      el = [...el.children].find(reaches);
      if (el) this.inner = { el, top: this.topOf(el) };
    }
  }

  private item(key: string): HTMLElement | null {
    for (const el of this.box.querySelectorAll<HTMLElement>("[data-key]")) if (el.dataset.key === key) return el;
    return null;
  }

  /** message is the item of message id, or, unless exact, the first after it. */
  private message(id: number, exact = false): HTMLElement | null {
    for (const el of this.box.querySelectorAll<HTMLElement>("[data-key][data-message-id]")) {
      const at = Number(el.dataset.messageId);
      const from = Number(el.dataset.fromId ?? at); // a closed fold's first
      if ((from <= id && id <= at) || (at > id && !exact)) return el;
    }
    return null;
  }

  private topOf(el: Element): number {
    return el.getBoundingClientRect().top - this.box.getBoundingClientRect().top;
  }
}

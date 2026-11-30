import { describe, expect, test } from "bun:test";
import { grimmPageHTML, loadGrimm, sessionStream } from "./testutil/grimm.ts";

// grimm.js's thread scrolling: the initial pin, staying pinned as content grows, the "new" pill
// while scrolled up, and loading older items without moving what the reader is looking at.
// happy-dom does no layout, so the thread's and the anchor item's geometry are set by hand.

interface Observer { cb: (entries?: { isIntersecting: boolean }[]) => void }

describe("grimm.js thread scrolling", () => {
  test("pins, paginates older items in place and counts new ones in a pill", async () => {
    const flush = (): Promise<void> => new Promise((r) => realSetTimeout(r, 0));
    const realSetTimeout = globalThis.setTimeout;
    const resizeObservers: Observer[] = [];
    const intersectionObservers: Observer[] = [];
    let sqlCalls = 0, reconcileCalls = 0;
    let olderRows: object[] = [], reconcileRows: object[] = [];
    const { dom } = loadGrimm(
      grimmPageHTML({
        dataset: { session: "sess-1", capLimit: "100", olderSql: "SELECT item FROM older WHERE s=:session AND at<:at AND id<:item" },
        omit: ["g-thread", "g-older", "g-items", "g-typing", "g-new-pill"],
        extra: `<div id="g-thread"><button id="g-older"></button><div id="g-items"></div><div id="g-typing"></div></div>`,
      }),
      {
        url: "https://intelligence.test/grimm/sess-1",
        fetch: async (url: string, opts?: { body?: string }) => {
          if (url === "/api/sql") {
            const q = opts?.body ? (JSON.parse(opts.body) as { query: string }).query : "";
            if (q.includes("FROM grimm_thread")) {
              reconcileCalls++;
              return { ok: true, json: async () => ({ rows: reconcileRows.map((r) => [r]) }) };
            }
            sqlCalls++;
            return { ok: true, json: async () => ({ rows: olderRows.map((r) => [r]) }) };
          }
          return { ok: true, text: async () => "{}", json: async () => ({}) };
        },
        globals: {
          setTimeout: (fn: () => void) => { fn(); return 0; },
          clearTimeout: () => {},
          ResizeObserver: function (this: Observer, cb: Observer["cb"]) {
            Object.assign(this, { cb, observe() {}, disconnect() {} });
            resizeObservers.push(this);
          },
          IntersectionObserver: function (this: Observer, cb: Observer["cb"]) {
            Object.assign(this, { cb, observe() {}, disconnect() {} });
            intersectionObservers.push(this);
          },
        },
      },
    );
    try {
      const doc = dom.document;
      const thread = doc.getElementById("g-thread") as unknown as HTMLElement;
      const itemsBox = doc.getElementById("g-items") as unknown as HTMLElement;
      // Layout the page cannot compute: the thread's scroll box and its top edge.
      let scrollHeight = 2000, clientHeight = 500, threadTop = 0;
      Object.defineProperty(thread, "scrollHeight", { get: () => scrollHeight });
      Object.defineProperty(thread, "clientHeight", { get: () => clientHeight });
      Object.defineProperty(thread, "scrollTop", { value: 0, writable: true });
      thread.getBoundingClientRect = () => ({ top: threadTop, bottom: threadTop + clientHeight, height: clientHeight }) as DOMRect;
      const es = sessionStream();
      const io = () => {
        const o = intersectionObservers[0];
        if (!o) throw new Error("no IntersectionObserver for the older sentinel");
        return o;
      };
      const state = (manager: string) => es.emit("state", {
        session: { id: "sess-1", host: "h1", repo: "/r", title: "r", branch: "b", max_workers: 10, manager_state: manager },
        workers: [{ name: "athena", provider: "claude", model: "opus", status: "idle", role: "builder" }],
        directives: [],
        quota: [],
      }, "1");

      // 1. The thread stays hidden (g-loading) until thread and state have both arrived.
      expect(thread.classList.contains("g-loading")).toBe(true);
      es.emit("thread", {
        reset: true,
        more: true,
        items: [
          { item_id: "m10", at: "2026-11-29T10:00:10Z", kind: "human", body: "msg 10" },
          { item_id: "t11", at: "2026-11-29T10:00:11Z", kind: "assistant_message", body: "reply 11" },
        ],
      }, "1");
      expect(thread.classList.contains("g-loading")).toBe(true);

      // 2. The older sentinel firing before the first pin loads nothing.
      io().cb([{ isIntersecting: true }]);
      expect(sqlCalls).toBe(0);

      // 3. The first state pins to the bottom and shows the thread.
      scrollHeight = 4000;
      clientHeight = 800;
      state("idle");
      expect(thread.classList.contains("g-loading")).toBe(false);
      expect(thread.scrollTop).toBe(4000);

      // 4. Nor does it while still pinned.
      io().cb([{ isIntersecting: true }]);
      expect(sqlCalls).toBe(0);

      // 5. Content growing re-pins while pinned.
      const ro = resizeObservers[0];
      if (!ro) throw new Error("no ResizeObserver");
      scrollHeight = 4350;
      ro.cb();
      expect(thread.scrollTop).toBe(4350);

      // 6. Scrolling up unpins: growth no longer pulls the reader back down.
      thread.scrollTop = 1000;
      thread.dispatchEvent(new dom.window.Event("scroll") as unknown as Event);
      scrollHeight = 4600;
      ro.cb();
      expect(thread.scrollTop).toBe(1000);

      // 7. New items while scrolled up show "↓ 2 new" and do not scroll.
      es.emit("thread", {
        reset: false,
        items: [
          { item_id: "m12", at: "2026-11-29T10:00:12Z", kind: "human", body: "msg 12" },
          { item_id: "t13", at: "2026-11-29T10:00:13Z", kind: "assistant_message", body: "reply 13" },
        ],
      }, "1");
      const pill = thread.querySelector(".g-new-pill") as HTMLElement | null;
      if (!pill) throw new Error("no .g-new-pill in the thread");
      expect(pill.hidden).toBe(false);
      expect(pill.textContent).toBe("↓ 2 new");
      expect(thread.scrollTop).toBe(1000);

      // 8. Reaching the sentinel loads older items and keeps the anchor item where it was: it moves
      // down 300px once the older items are in, so the thread scrolls down 300px with it.
      const anchor = itemsBox.children[0] as HTMLElement;
      threadTop = 100;
      anchor.getBoundingClientRect = () => {
        const top = itemsBox.querySelector('[data-id="m8"]') ? 450 : 150;
        return { top, bottom: top + 60, height: 60 } as DOMRect;
      };
      olderRows = [
        { item_id: "m8", at: "2026-11-29T10:00:08Z", kind: "human", body: "msg 8" },
        { item_id: "m9", at: "2026-11-29T10:00:09Z", kind: "human", body: "msg 9" },
      ];
      thread.scrollTop = 100;
      io().cb([{ isIntersecting: true }]);
      await flush();
      expect(sqlCalls).toBe(1);
      expect(thread.scrollTop).toBe(400);
      expect(pill.textContent).toBe("↓ 2 new"); // older items are not new

      // 9. Reconciling the thread on working -> idle while scrolled up counts no existing item as new.
      reconcileRows = [
        { item_id: "m10", at: "2026-11-29T10:00:10Z", kind: "human", body: "msg 10" },
        { item_id: "t11", at: "2026-11-29T10:00:11Z", kind: "assistant_message", body: "reply 11 updated" },
        { item_id: "t13", at: "2026-11-29T10:00:13Z", kind: "assistant_message", body: "reply 13 final" },
      ];
      state("working");
      state("idle");
      await flush();
      expect(reconcileCalls).toBe(1);
      expect(pill.textContent).toBe("↓ 2 new");

      // 10. Clicking the pill jumps to the bottom and hides it.
      scrollHeight = 5000;
      pill.click();
      expect(pill.hidden).toBe(true);
      expect(thread.scrollTop).toBe(5000);
    } finally {
      await dom.cleanup();
    }
  });
});

import { describe, expect, test } from "bun:test";
import { FakeEventSource, grimmPageHTML, loadGrimm, sessionStream } from "./testutil/grimm.ts";

// grimm.js's session stream: live thread items, optimistic sends and reconnecting.

describe("grimm.js session stream", () => {
  test("reconnects with the last event ID after a deploy's 502 closes the stream", async () => {
    const timers: { fn: () => void; ms: number }[] = [];
    const { dom } = loadGrimm(
      grimmPageHTML({ dataset: { session: "sess-1", capLimit: "100", olderSql: "" }, omit: ["g-new"], extra: `<header class="g-bar"></header>` }),
      {
        url: "https://intelligence.test/grimm/sess-1",
        globals: {
          setTimeout: (fn: () => void, ms: number) => { timers.push({ fn, ms }); return timers.length; },
          clearTimeout: () => {},
        },
      },
    );
    try {
      const bar = dom.document.querySelector(".g-bar") as unknown as HTMLElement;
      expect(FakeEventSource.sources.length).toBe(1);
      const es1 = sessionStream();
      es1.onopen?.();
      es1.emit("thread", { items: [], reset: true, more: false }, "m5:t1.2:b1:e3");

      // A 502/503 during a deploy closes the EventSource for good (readyState 2).
      es1.readyState = 2;
      es1.onerror?.();
      expect(bar.classList.contains("is-disconnected")).toBe(true);
      const reconnect = timers.shift();
      if (!reconnect) throw new Error("no reconnect timer after the stream closed");
      reconnect.fn();
      expect(FakeEventSource.sources.length).toBe(2);
      const es2 = FakeEventSource.sources[1]!;
      expect(es2.url).toContain("lastEventId=m5%3At1.2%3Ab1%3Ae3");
      es2.onopen?.();
      expect(bar.classList.contains("is-disconnected")).toBe(false);
    } finally {
      await dom.cleanup();
    }
  });

  test("live reasoning, optimistic sends, going idle, deltas and reconnecting on return", async () => {
    const { dom } = loadGrimm(grimmPageHTML({ dataset: { session: "sess-1", capLimit: "100", olderSql: "" } }), {
      fetch: () => new Promise(() => {}), // the message POST stays pending
      globals: { setTimeout: (fn: () => void) => { fn(); return 0; }, clearTimeout: () => {} },
    });
    try {
      const doc = dom.document;
      const $ = <T extends HTMLElement = HTMLElement>(id: string) => doc.getElementById(id) as unknown as T;
      const es = sessionStream();
      const itemsBox = $("g-items");
      const items = () => Array.from(itemsBox.children) as HTMLElement[];
      const state = (manager: string, lastId: string) => es.emit("state", {
        session: { id: "sess-1", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: manager, manager_provider: "claude", manager_model: "claude-opus-5-5" },
        workers: [], directives: [], quota: [],
      }, lastId);
      const send = (text: string) => {
        $<HTMLTextAreaElement>("g-input").value = text;
        $("g-composer").dispatchEvent(new dom.window.Event("submit", { cancelable: true }) as unknown as Event);
      };
      const pending = () => items().some((n) => String(n.dataset.id || "").startsWith("pending-"));

      // 1. Live reasoning renders as .g-think, marked .done once the assistant_message arrives.
      es.emit("thread", { reset: true, more: false, items: [{ item_id: "t1.1", at: "2026-11-28T07:00:00Z", kind: "reasoning", body: "Checking tests" }] }, "m0:t1.1:b0:e0");
      expect(items().length).toBe(1);
      expect(items()[0]?.classList.contains("g-think")).toBe(true);
      es.emit("thread", { reset: false, items: [{ item_id: "t1.2", at: "2026-11-28T07:00:01Z", kind: "assistant_message", body: "All set!" }] }, "m0:t1.2:b0:e0");
      expect(items()[0]?.classList.contains("done")).toBe(true);

      // 2. An optimistic send clears the composer and shows a pending bubble before the POST returns.
      state("idle", "m0:t1.2:b0:e0");
      send("Ship it");
      expect($<HTMLTextAreaElement>("g-input").value).toBe("");
      expect($("g-pill").dataset.state).toBe("working");
      expect(pending()).toBe(true);
      // The real item arriving over the stream replaces it.
      es.emit("thread", { reset: false, items: [{ item_id: "m5", at: "2026-11-28T07:00:02Z", kind: "human", body: "Ship it", delivered_at: "2026-11-28T07:00:02Z" }] }, "m5:t1.2:b0:e0");
      expect(pending()).toBe(false);

      // 3. A follow-up sent while working, then going idle, clears the pill, typing and Stop.
      state("working", "m5:t1.2:b0:e0");
      send("Follow-up while working");
      es.emit("thread", { reset: false, items: [{ item_id: "m6", at: "2026-11-28T07:00:03Z", kind: "human", body: "Follow-up while working", delivered_at: "2026-11-28T07:00:03Z" }] }, "m6:t1.2:b0:e0");
      state("idle", "m6:t1.2:b0:e0");
      expect($("g-pill").dataset.state).toBe("idle");
      expect($("g-typing").hidden).toBe(true);
      expect($("g-stop").hidden).toBe(true);

      // 4. An incremental delta appends to the existing assistant_message in place.
      es.emit("thread", { reset: false, items: [], deltas: [{ item_id: "t1.2", kind: "assistant_message", append: " More text." }] }, "m6:t1.2:b0:e0");
      expect(itemsBox.textContent).toContain("All set! More text.");

      // 5. Coming back to the tab after hiding it does not throw.
      let visibility = "hidden";
      Object.defineProperty(doc, "visibilityState", { configurable: true, get: () => visibility });
      doc.dispatchEvent(new dom.window.Event("visibilitychange"));
      visibility = "visible";
      doc.dispatchEvent(new dom.window.Event("visibilitychange"));
      expect(FakeEventSource.sources.length).toBeGreaterThanOrEqual(1);
    } finally {
      await dom.cleanup();
    }
  });

  test("reconciles a truncated reply on turn end, delta drift, a quick resume and a bfcache restore", async () => {
    const realSetTimeout = globalThis.setTimeout;
    const flush = (): Promise<void> => new Promise((r) => realSetTimeout(r, 0));
    const fullReply = "The widget build (deadbeef) finished all checks cleanly. Every verification step passed.";
    const dbRows = [
      [{ item_id: "t1.11", at: "2026-01-01T00:00:01Z", kind: "tool_call", item: { type: "tool_call", name: "Bash", status: "failed", detail: { type: "shell", command: "false" } } }],
      [{ item_id: "t1.12", at: "2026-01-01T00:00:02Z", kind: "reasoning", body: "Inspecting test output before replying." }],
      [{ item_id: "t1.14", at: "2026-01-01T00:00:03Z", kind: "assistant_message", body: fullReply }],
    ];
    let sqlCalls = 0;
    const { dom } = loadGrimm(grimmPageHTML({ dataset: { session: "sess-1", capLimit: "100", olderSql: "" } }), {
      url: "https://intelligence.test/grimm/sess-1",
      fetch: async (url: string) => {
        if (url === "/api/sql") {
          sqlCalls++;
          return { ok: true, status: 200, json: async () => ({ rows: dbRows }) };
        }
        return { ok: true, status: 200, text: async () => "{}", json: async () => ({}) };
      },
      globals: { setTimeout: (fn: () => void) => { fn(); return 0; }, clearTimeout: () => {} },
    });
    try {
      const doc = dom.document;
      // Events go to the newest stream: a reconnect replaces it.
      const emit = (ev: string, payload: unknown) => FakeEventSource.sources.at(-1)?.emit(ev, payload, "m0:t1.14:b0:e0");
      const renderedBody = (itemId: string): string => {
        const node = doc.querySelector(`#g-items [data-id="${itemId}"]`);
        if (!node) return "";
        const md = node.querySelector(".g-md");
        return md ? md.innerHTML : node.innerHTML;
      };
      const state = (manager: string) => emit("state", {
        session: { id: "sess-1", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: manager },
        workers: [], directives: [], quota: [],
      });
      const truncated = () => emit("thread", {
        reset: true, more: false,
        items: [{ item_id: "t1.14", at: "2026-01-01T00:00:03Z", kind: "assistant_message", body: "The widget bui" }],
      });

      // A working turn with tools and a truncated t1.14.
      state("working");
      emit("thread", {
        reset: true, more: false,
        items: [
          { item_id: "t1.11", at: "2026-01-01T00:00:01Z", kind: "tool_call", item: { type: "tool_call", name: "Bash", status: "failed", detail: { type: "shell", command: "false" } } },
          { item_id: "t1.12", at: "2026-01-01T00:00:02Z", kind: "reasoning", body: "Inspecting test output before replying." },
          { item_id: "t1.14", at: "2026-01-01T00:00:03Z", kind: "assistant_message", body: "The widget bui" },
        ],
      });
      expect(renderedBody("t1.14")).toContain("The widget bui");

      // 1. The turn ends (working -> idle) without the remaining deltas: reconcile through /api/sql.
      state("idle");
      await flush();
      expect(renderedBody("t1.14")).toContain("finished all checks cleanly");

      // 2. A delta whose offset is past the body the client has triggers reconciliation.
      truncated();
      const before2 = sqlCalls;
      emit("thread", { reset: false, items: [], deltas: [{ item_id: "t1.14", kind: "assistant_message", offset: 40, append: "passed cleanly" }] });
      await flush();
      expect(sqlCalls).toBeGreaterThan(before2);
      expect(renderedBody("t1.14")).toContain("finished all checks cleanly");

      // 3. A quick background and resume on a phone (the stream still open) reconciles.
      truncated();
      const before3 = sqlCalls;
      let visibility = "hidden";
      Object.defineProperty(doc, "visibilityState", { configurable: true, get: () => visibility });
      doc.dispatchEvent(new dom.window.Event("visibilitychange"));
      visibility = "visible";
      doc.dispatchEvent(new dom.window.Event("visibilitychange"));
      await flush();
      expect(sqlCalls).toBeGreaterThan(before3);
      expect(renderedBody("t1.14")).toContain("finished all checks cleanly");

      // 4. A bfcache restore (pageshow, persisted) reconciles.
      truncated();
      const before4 = sqlCalls;
      const pageshow = new dom.window.Event("pageshow");
      Object.defineProperty(pageshow, "persisted", { value: true });
      dom.window.dispatchEvent(pageshow);
      await flush();
      expect(sqlCalls).toBeGreaterThan(before4);
      expect(renderedBody("t1.14")).toContain("finished all checks cleanly");
    } finally {
      await dom.cleanup();
    }
  });

  test("reconciles both replies of a 67-row turn on turn end, resume and reload", async () => {
    const realSetTimeout = globalThis.setTimeout;
    const flush = (): Promise<void> => new Promise((r) => realSetTimeout(r, 0));
    const earlyFull = "Early full message before sixty-five interleaved rows.";
    const finalFull = "The widget build (deadbeef) finished all checks cleanly after sixty-five interleaved rows.";
    // A 67-row turn: the human message, an early reply, 64 interleaved tool, reasoning and notice
    // rows, and the final reply.
    const buildTurn = (truncated: boolean) => {
      const items: Record<string, unknown>[] = [
        { item_id: "m1", at: "2026-01-01T00:00:00.000Z", kind: "human", body: "Audit everything", delivered_at: "2026-01-01T00:00:00.000Z" },
        { item_id: "t1.10", at: "2026-01-01T00:00:01.000Z", kind: "assistant_message", body: truncated ? "Early p" : earlyFull },
      ];
      for (let i = 0; i < 64; i++) {
        const at = "2026-01-01T00:00:02." + String(i + 1).padStart(3, "0") + "Z";
        const seq = 12 + i * 2;
        if (i % 6 === 0) items.push({ item_id: "t1." + seq, at, kind: "reasoning", body: "Thinking step " + i });
        else if (i % 11 === 0) items.push({ item_id: "m" + (10 + i), at, kind: "notice", body: "Mid-turn notice " + i });
        else items.push({ item_id: "t1." + seq, at, kind: "tool_call", item: { type: "tool_call", name: "Bash", status: i === 7 ? "failed" : "completed", detail: { type: "shell", command: "echo " + i } } });
      }
      items.push({ item_id: "t1.140", at: "2026-01-01T00:01:00.000Z", kind: "assistant_message", body: truncated ? "The widget bui" : finalFull });
      return items;
    };
    const fullTurn = buildTurn(false);
    const { dom } = loadGrimm(grimmPageHTML({ dataset: { session: "sess-long", capLimit: "100", olderSql: "" } }), {
      url: "https://intelligence.test/grimm/sess-long",
      fetch: async (url: string, opts: { body: string }) => {
        if (url === "/api/sql") {
          const q = (JSON.parse(opts.body) as { query?: string }).query || "";
          // As Postgres would: a LIMIT 50 query that does not select assistant_message rows
          // returns only the last 50 rows, which leave out t1.10.
          const last50 = fullTurn.slice(-50);
          let rows = last50;
          if (q.includes("assistant_message")) {
            const shown = new Set(last50.map((x) => x.item_id));
            rows = fullTurn.filter((x) => x.kind === "assistant_message" && !shown.has(x.item_id)).concat(last50);
          }
          return { ok: true, status: 200, json: async () => ({ rows: rows.map((x) => [x]) }) };
        }
        return { ok: true, status: 200, text: async () => "{}", json: async () => ({}) };
      },
      globals: { setTimeout: (fn: () => void) => { fn(); return 0; }, clearTimeout: () => {} },
    });
    try {
      const doc = dom.document;
      const emit = (ev: string, payload: unknown) => FakeEventSource.sources.at(-1)?.emit(ev, payload, "m1:t1.140:b0:e0");
      const renderedBody = (itemId: string): string => {
        const node = doc.querySelector(`#g-items [data-id="${itemId}"]`);
        if (!node) return "";
        const md = node.querySelector(".g-md");
        return md ? md.innerHTML : node.innerHTML;
      };
      const state = (manager: string) => emit("state", {
        session: { id: "sess-long", host: "host-1", repo: "/w/app", title: "app", branch: "grimm/1", max_workers: 20, manager_state: manager },
        workers: [], directives: [], quota: [],
      });
      const bothFull = () => {
        expect(renderedBody("t1.10")).toContain(earlyFull); // more than 50 rows back
        expect(renderedBody("t1.140")).toContain(finalFull);
      };

      // 1. The turn ends with both the early and the final reply truncated.
      state("working");
      emit("thread", { reset: true, more: false, items: buildTurn(true) });
      state("idle");
      await flush();
      bothFull();

      // 2. Resuming on a phone, by visibilitychange and by a bfcache pageshow.
      emit("thread", { reset: true, more: false, items: buildTurn(true) });
      let visibility = "hidden";
      Object.defineProperty(doc, "visibilityState", { configurable: true, get: () => visibility });
      doc.dispatchEvent(new dom.window.Event("visibilitychange"));
      visibility = "visible";
      doc.dispatchEvent(new dom.window.Event("visibilitychange"));
      await flush();
      bothFull();

      emit("thread", { reset: true, more: false, items: buildTurn(true) });
      const pageshow = new dom.window.Event("pageshow");
      Object.defineProperty(pageshow, "persisted", { value: true });
      dom.window.dispatchEvent(pageshow);
      await flush();
      bothFull();

      // 3. A reload (reset with the full snapshot) renders both in full.
      emit("thread", { reset: true, more: false, items: fullTurn });
      bothFull();
    } finally {
      await dom.cleanup();
    }
  });
});

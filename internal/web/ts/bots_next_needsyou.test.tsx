import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, NeedsYouRow } from "./api/types.gen.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { NeedsYou } from "./bots_next/needsyou.tsx";
import { EngineContext } from "./bots_next/ui.tsx";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

class FakeResizeObserver {
  static instances: FakeResizeObserver[] = [];
  observed = new Set<Element>();
  cb: ResizeObserverCallback;
  constructor(cb: ResizeObserverCallback) {
    this.cb = cb;
    FakeResizeObserver.instances.push(this);
  }
  observe(el: Element): void {
    this.observed.add(el);
  }
  unobserve(el: Element): void {
    this.observed.delete(el);
  }
  disconnect(): void {
    this.observed.clear();
  }
  static fireAll(): void {
    for (const obs of [...FakeResizeObserver.instances]) {
      if (obs.observed.size === 0) continue;
      const entries = [...obs.observed].map((target) => ({ target }) as ResizeObserverEntry);
      flushSync(() => {
        obs.cb(entries, obs as unknown as ResizeObserver);
      });
    }
  }
}

const ASKED_AT = new Date(Date.now() - 10 * 60_000).toISOString(); // one time for all: the rows sort by it
const need = (id: string, over: Partial<NeedsYouRow> = {}): NeedsYouRow => ({
  kind: "proposal",
  id,
  botId: "",
  threadId: "",
  asker: "Scout",
  askerKind: "bot",
  askerVerified: true,
  askerRunId: "",
  askerHost: "",
  askerClaimed: "",
  reason: "",
  operation: "run",
  groupKey: "",
  groupCount: 1,
  botUpdate: null,
  text: `ask ${id}`,
  action: "decide",
  revision: 1,
  askedAt: ASKED_AT,
  older: false,
  waiting: 0,
  adviceBotName: "",
  adviceVerdict: "",
  adviceReason: "",
  adviceAboutSelf: false,
  fromPrimaryBot: false, link: "",
  postId: "",
  postBotName: "",
  postText: "", postRequestId: "",
  ...over,
});

describe("Needs you review cards", () => {
  let dom: DomEnv;
  let engine: Engine;
  let root: Root;
  let container: HTMLElement;
  let isClipped: (text: string) => boolean;
  let ownHeights: [string, PropertyDescriptor | undefined][];
  const realES = globalThis.EventSource;
  const realRO = globalThis.ResizeObserver;
  const memory = (): KeyValue => ({ read: () => null, write: () => {}, keys: () => [] });

  const bootEngine = (items: NeedsYouRow[]): Engine => {
    const bot = { id: "b1", slug: "fern", name: "Fern", archived: false, defaultThreadId: "th-1" } as BotRosterRow;
    return new Engine({
      boot: { version: "v", roster: { bots: [bot] }, needs: { items, total: items.length, recent: items.length }, presets: [], dictation: "", pingMs: 60_000 },
      local: memory(),
      session: memory(),
    });
  };

  beforeEach(() => {
    dom = installDom({ html: "<main></main>", url: "https://intelligence.test/bots" });
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    FakeEventSource.sources.length = 0;
    FakeResizeObserver.instances.length = 0;
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver;
    isClipped = (text) => text.length > 50;

    // Simulate real browser layout metrics: a detached element reports 0x0, while a live
    // [data-ask] span reports scrollHeight > clientHeight when clipped to two lines.
    const proto = dom.window.HTMLElement.prototype as unknown as Record<string, unknown>;
    ownHeights = ["scrollHeight", "clientHeight"].map((name) => [name, Object.getOwnPropertyDescriptor(proto, name)]);
    Object.defineProperty(proto, "scrollHeight", {
      configurable: true,
      get(this: HTMLElement) {
        if (!this.isConnected) return 0;
        if (this.hasAttribute("data-ask") && isClipped(this.textContent ?? "")) return 64;
        return 40;
      },
    });
    Object.defineProperty(proto, "clientHeight", {
      configurable: true,
      get(this: HTMLElement) {
        if (!this.isConnected) return 0;
        return 40;
      },
    });

    engine = bootEngine([]);
    engine.start();

    container = document.createElement("div");
    document.body.appendChild(container);
    root = createRoot(container);
  });

  afterEach(async () => {
    flushSync(() => root.unmount());
    engine.stop();
    globalThis.EventSource = realES;
    globalThis.ResizeObserver = realRO;
    // every page of a run has the same HTMLElement: left there, these would lay out the test files after this one
    const proto = dom.window.HTMLElement.prototype;
    for (const [name, own] of ownHeights) {
      if (own) Object.defineProperty(proto, name, own);
      else Reflect.deleteProperty(proto, name);
    }
    await dom.cleanup();
  });

  const renderNeeds = (items?: NeedsYouRow[]): void => {
    flushSync(() => {
      if (items) FakeEventSource.sources[0]?.emit("needs", { items, total: items.length, recent: items.length });
      root.render(
        <EngineContext.Provider value={engine}>
          <NeedsYou />
        </EngineContext.Provider>,
      );
    });
  };

  test("titles and Open point to the request before the first stream event", () => {
    const rows: [NeedsYouRow, string, boolean][] = [
      [need("plan", { kind: "proposal", action: "decide", link: "" }), "/workflow-proposals/plan", true],
      [need("edit", { kind: "proposal", action: "preview", link: "" }), "/workflow-proposals/edit", true],
      [need("grant", { kind: "permission", action: "decide", link: "" }), "/agent-tokens#token-grant", true],
      [need("signoff", { kind: "run", action: "review", link: "" }), "/workflow-runs/signoff", true],
      [need("daily", { kind: "schedule", action: "review", link: "" }), "/schedules/daily", true],
      [need("garden", { kind: "topic", action: "review", link: "/bots/channels/general/garden", botId: "b1" }), "/bots/channels/general/garden", true],
      [need("goal", { kind: "goal", action: "answer", link: "", botId: "b1", threadId: "th-1" }), "/bots/fern", false],
      [need("post", { kind: "decision", action: "answer_post", link: "", botId: "b1", threadId: "th-1" }), "/bots/fern", false],
      [need("turn", { kind: "failed", action: "retry", link: "", botId: "b1", threadId: "th-1" }), "/bots/fern", false],
      // Explicit links outside the local Bots pages keep their full address.
      [need("weekly", { kind: "schedule", action: "review", link: "/schedules/weekly?view=next#time" }), "/schedules/weekly?view=next#time", true],
      [need("other", { kind: "topic", action: "review", link: "https://example.test/bots/fern" }), "https://example.test/bots/fern", true],
    ];
    engine.stop();
    engine = bootEngine(rows.map(([row]) => row));
    engine.store.set({ needsAll: true });
    renderNeeds();
    for (const [row, href, hasOpen] of rows) {
      const li = container.querySelector(`[data-need-id="${row.id}"]`);
      expect(li?.querySelector('a[aria-label^="Open: "]')?.getAttribute("href")).toBe(hasOpen ? href : undefined);
      expect(li?.querySelector("[data-ask]")?.closest("a")?.getAttribute("href")).toBe(href);
    }
  });

  test("only intersecting current cards are reported once", async () => {
    const saved = globalThis.fetch;
    const observer = globalThis.IntersectionObserver;
    const calls: string[] = [];
    const visible = new Set<Element>();
    let report = (): void => {};
    globalThis.IntersectionObserver = class {
      constructor(cb: IntersectionObserverCallback) {
        report = () => cb([...visible].map((target) => ({ target, isIntersecting: true, intersectionRatio: 1 }) as IntersectionObserverEntry), this as unknown as IntersectionObserver);
      }
      observe(el: Element): void { visible.add(el); }
      disconnect(): void { visible.clear(); }
    } as unknown as typeof IntersectionObserver;
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (url === "/api/bots/needs-shown") calls.push(String(init?.body));
      return new Response(null, { status: 204 });
    }) as typeof fetch;
    try {
      container.setAttribute("data-roster", "");
      container.hidden = true;
      renderNeeds([need("a"), need("b"), need("c"), need("folded"), need("old", { older: true })]);
      report();
      expect(calls.length).toBe(0);
      container.hidden = false;
      await new Promise((resolve) => setTimeout(resolve, 15));
      expect(calls.length).toBe(1);
      report();
      await Promise.resolve();
      expect(calls.length).toBe(1);
      expect(JSON.parse(calls[0]!).cards.map((c: { id: string }) => c.id)).toEqual(["a", "b", "c"]);
      renderNeeds([need("a", { revision: 2 }), need("b")]);
      report();
      expect(JSON.parse(calls[1]!).cards).toEqual([{ kind: "proposal", id: "a", revision: 2 }]);
    } finally {
      globalThis.fetch = saved;
      globalThis.IntersectionObserver = observer;
    }
  });

  test("a request in the shared panel is reported as shown, and says why a bot passed it on; a schedule is not reported", async () => {
    const saved = globalThis.fetch;
    const observer = globalThis.IntersectionObserver;
    const reported: unknown[] = [];
    globalThis.IntersectionObserver = class {
      constructor(private readonly cb: IntersectionObserverCallback) {}
      observe(target: Element): void {
        if (target.hasAttribute("data-need")) this.cb([{ target, isIntersecting: true, intersectionRatio: 1 } as unknown as IntersectionObserverEntry], this as unknown as IntersectionObserver);
      }
      unobserve(): void {}
      disconnect(): void {}
    } as unknown as typeof IntersectionObserver;
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (url === "/api/bots/needs-shown") reported.push(...(JSON.parse(String(init?.body)) as { cards: unknown[] }).cards);
      return new Response(null, { status: 204 });
    }) as typeof fetch;
    const panel = (id: string): NeedsYouRow["card"] => ({ id, server: "intelligence", resourceUri: "ui://intelligence/review", appUrl: "/review", structuredContent: { id } });
    try {
      renderNeeds([
        need("run", { kind: "run", action: "review", exposureRevision: 7, card: panel("run") }),
        need("plan", { revision: 3, passReason: "Needs a budget", card: panel("plan") }),
        need("daily", { kind: "schedule", action: "review", card: panel("daily") }),
      ]);
      await Promise.resolve();
      expect(reported).toEqual([{ kind: "run", id: "run", revision: 7 }, { kind: "proposal", id: "plan", revision: 3 }]);
      expect([...container.querySelectorAll("[data-pass-reason]")].map((el) => el.textContent)).toEqual(["Passed to you: Needs a budget"]);
    } finally {
      globalThis.fetch = saved;
      globalThis.IntersectionObserver = observer;
    }
  });

  test("the standalone empty view reads the weekly result through SQL", async () => {
    const saved = globalThis.fetch;
    const calls: string[] = [];
    globalThis.fetch = (async (_url: string, init?: RequestInit) => {
      calls.push(String(init?.body));
      return Response.json({ rows: [[1, "Already planted"]] });
    }) as typeof fetch;
    try {
      engine.store.set({ route: { ...engine.store.get().route, needs: true } });
      renderNeeds([]);
      await new Promise((resolve) => setTimeout(resolve, 30));
      expect(calls.some((s) => s.includes("needs_you_weekly"))).toBe(true);
      expect(container.textContent).toContain("Closed without your action this week");
      expect(container.textContent).toContain("Already planted");
      expect(container.textContent).toContain("Target 0");
    } finally { globalThis.fetch = saved; }
  });

  test("all review kinds share one opaque app per request, including groups, through updates", () => {
    const items = ["permission", "proposal", "run", "schedule"].map((kind) => need(kind, {
      kind, action: "review", groupCount: kind === "proposal" ? 2 : 1,
      card: { id: kind, server: "intelligence", resourceUri: "ui://intelligence/review", toolName: "show_" + kind,
        appUrl: "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview", structuredContent: { id: kind } },
    }));
    engine.store.set({ needsAll: true });
    const spaces = () => items.map(({ id }) => container.querySelector<HTMLElement>(`[data-need-id="${id}"]`)?.style.minHeight);
    renderNeeds(items.map((row) => ({ ...row, card: undefined })));
    const before = spaces();
    expect(before).toEqual(["374px", "438px", "374px", "354px"]);
    renderNeeds(items);
    expect(spaces()).toEqual(before);
    const frames = [...container.querySelectorAll("iframe.mcp-app-frame")];
    expect(frames.length).toBe(items.length);
    for (const frame of frames) expect(frame.getAttribute("sandbox")).toBe("allow-scripts allow-forms");
    expect(container.querySelector("[data-approve], [data-not-now], [data-whole]") === null).toBe(true);
    renderNeeds(items.map((row) => ({ ...row, text: "More details" })));
    expect(container.querySelector("iframe") === frames[0]!).toBe(true);
  });

  describe("a row keeps its one review app", () => {
    const APP = "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview";
    const withCard = (id: string, over: Partial<NeedsYouRow> = {}): NeedsYouRow => need(id, {
      card: { id, server: "intelligence", resourceUri: "ui://intelligence/review", toolName: "show_proposal", appUrl: APP, structuredContent: { id } }, ...over,
    });
    const frameOf = (id: string): HTMLIFrameElement => container.querySelector<HTMLIFrameElement>(`[data-need-id="${id}"] iframe.mcp-app-frame`)!;
    // hears stands in for the app in a frame: what the page tells it, and what it says.
    const hears = (frame: HTMLIFrameElement) => {
      const heard: Array<{ method: string }> = [];
      const inside = { postMessage: (msg: { method: string }) => heard.push(msg) };
      Object.defineProperty(frame, "contentWindow", { configurable: true, value: inside });
      const say = (method: string, params: Record<string, unknown> = {}): void => flushSync(() => {
        window.dispatchEvent(new MessageEvent("message", { origin: "null", source: inside as unknown as Window, data: { jsonrpc: "2.0", method, params } }));
      });
      say("ui/notifications/initialized");
      return { heard: () => heard.map((m) => m.method.replace(/.*\//, "")), say };
    };

    test("Scenario 1: through a new group lead", () => {
      renderNeeds([withCard("other"), withCard("a", { groupKey: "beds", groupCount: 2 })]);
      const frame = frameOf("a");
      const app = hears(frame);
      renderNeeds([withCard("c", { groupKey: "beds", groupCount: 3, askedAt: new Date().toISOString() }), withCard("other")]);
      expect(frameOf("c") === frame).toBe(true);
      expect(app.heard()).toEqual(["tool-result", "tool-result"]);
      // a frame that moves in the page loads again: the rows that were there keep their order
      expect([...container.querySelectorAll("[data-need-id]")].map((li) => li.getAttribute("data-need-id"))).toEqual(["other", "c"]);
    });

    test("Scenario 3: through a new revision, which the app hears of", () => {
      renderNeeds([withCard("a")]);
      const frame = frameOf("a");
      const app = hears(frame);
      renderNeeds([withCard("a", { text: "Same request" })]);
      expect(app.heard()).toEqual(["tool-result"]);
      renderNeeds([withCard("a", { revision: 2 })]);
      expect(frameOf("a") === frame).toBe(true);
      expect(app.heard()).toEqual(["tool-result", "tool-result"]);
    });

    test("when its request is gone, only while it holds the reader's changes", () => {
      renderNeeds([withCard("a"), withCard("b")]);
      const frame = frameOf("a");
      const app = hears(frame);
      app.say("intelligence/panel-activity", { busy: false, dirty: true });
      renderNeeds([]);
      expect(frameOf("a") === frame).toBe(true);
      expect(container.querySelector('[data-need-id="b"]') === null).toBe(true);
      expect(app.heard()).toEqual(["tool-result", "request-gone"]);
      renderNeeds([need("a")]); // it is back, but its card could not be made
      expect(frameOf("a") === frame).toBe(true);
      app.say("intelligence/panel-activity", { busy: false, dirty: false });
      renderNeeds([]);
      expect(container.querySelector("[data-need-id]") === null).toBe(true);
    });
  });

  test("a run's choices are buttons beside the reply field, and a tap sends the choice's key with its ask, once", async () => {
    const saved = globalThis.fetch;
    const sent: unknown[] = [];
    const written = `Sage "green" <b>both</b> coats & 'trim' &amp; more`;
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (String(url).startsWith("/api/sql")) {
        return Response.json({ columns: [], rows: [["Paint the shed", "Which color?", 42, JSON.stringify([{ key: "A", text: written }, { key: "B", text: "Slate" }])]], rowCount: 1 });
      }
      if (String(url).endsWith("/reply")) sent.push(JSON.parse(String(init?.body)));
      return new Response(null, { status: 204 });
    }) as typeof fetch;
    try {
      renderNeeds([need("r1", { kind: "run", action: "answer", revision: 0 })]);
      await new Promise((resolve) => setTimeout(resolve, 520)); // the rows settle
      flushSync(() => container.querySelector<HTMLElement>("[data-answer-run]")!.click());
      await new Promise((resolve) => setTimeout(resolve, 560)); // the question loads, and its buttons settle
      const buttons = [...container.querySelectorAll<HTMLButtonElement>("[data-choice]")];
      expect(buttons.map((b) => b.textContent)).toEqual([written, "Slate"]);
      expect(container.querySelector("[data-choices] b")).toBeNull();
      expect(container.querySelector("[data-answer-input]")).not.toBeNull();
      flushSync(() => buttons[0]!.click());
      flushSync(() => buttons[0]!.click());
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(sent).toEqual([{ choice: "A", askEventId: 42 }]);
    } finally {
      globalThis.fetch = saved;
    }
  });

  test("a run's question read without choices has the reply field, and no error", async () => {
    const saved = globalThis.fetch;
    const sent: unknown[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (String(url).startsWith("/api/sql")) return Response.json({ columns: [], rows: [["Paint the shed", "Which color?", 42]], rowCount: 1 });
      if (String(url).endsWith("/reply")) sent.push(JSON.parse(String(init?.body)));
      return new Response(null, { status: 204 });
    }) as typeof fetch;
    try {
      engine.setRunAnswerDraft("r1", "Sage", 42); // typed before, so the row opens with it
      renderNeeds([need("r1", { kind: "run", action: "answer", revision: 0 })]);
      await new Promise((resolve) => setTimeout(resolve, 1100)); // it opens, loads and settles
      expect(container.querySelector("[data-whole-text]")?.textContent).toBe("Which color?");
      expect(container.querySelector("[data-choices], [role=alert]")).toBeNull();
      expect(container.querySelector<HTMLTextAreaElement>("[data-answer-input]")?.value).toBe("Sage");
      flushSync(() => container.querySelector<HTMLElement>("[data-send-answer]")!.click());
      await new Promise((resolve) => setTimeout(resolve, 20));
      expect(sent).toEqual([{ text: "Sage", askEventId: 42 }]);
    } finally {
      globalThis.fetch = saved;
    }
  });

  describe("a run's question", () => {
    const question = (ask: number, words: string, a: string): unknown[] => ["Paint the shed", words, ask, JSON.stringify([{ key: "A", text: a }, { key: "B", text: "Wait" }])];
    const pause = (ms: number): Promise<void> => new Promise((resolve) => setTimeout(resolve, ms));
    const at = (sel: string): HTMLElement | null => container.querySelector<HTMLElement>(sel);
    const run = (ask: number): NeedsYouRow => need("r1", { kind: "run", action: "answer", revision: 0, exposureRevision: ask });
    const saved = globalThis.fetch;
    let row: unknown[];
    let hold: Promise<void> | null;
    let answered: Promise<void> | null;
    let status: number;
    let sent: unknown[];
    beforeEach(() => {
      row = question(42, "Which color?", "Keep both");
      hold = null;
      answered = null;
      status = 204;
      sent = [];
      globalThis.fetch = (async (url: string, init?: RequestInit) => {
        if (String(url).startsWith("/api/sql")) {
          await hold;
          return Response.json({ columns: [], rows: [row], rowCount: 1 });
        }
        if (String(url).endsWith("/reply")) {
          sent.push(JSON.parse(String(init?.body)));
          await answered;
          if (status === 409) return Response.json({ error: "This question was answered. Here is the new one." }, { status });
        }
        return new Response(null, { status: 204 });
      }) as typeof fetch;
    });
    afterEach(() => { globalThis.fetch = saved; });
    const open = async (): Promise<void> => {
      renderNeeds([run(42)]);
      await pause(520);
      flushSync(() => at("[data-answer-run]")!.click());
      await pause(560);
    };

    test("a stale answer takes the old buttons away at once, and none of them comes back for the new question", async () => {
      await open();
      const old = at("[data-choice=A]")!;
      let release: () => void = () => {};
      hold = new Promise((resolve) => { release = resolve; });
      row = question(50, "Remove which?", "Remove both");
      status = 409;
      flushSync(() => old.click());
      await pause(20);
      expect(at("[data-choice], [data-answer-input], [data-send-answer]")).toBeNull(); // the new question is not here yet
      release();
      status = 204;
      await pause(560);
      const fresh = at("[data-choice=A]")!;
      expect(fresh.textContent).toBe("Remove both");
      expect(fresh).not.toBe(old);
      old.click(); // a key held on it since, let go now
      expect(sent).toEqual([{ choice: "A", askEventId: 42 }]);
      expect(at("[data-stale-ask]")?.textContent).toBe("This question was answered. Here is the new one.");
      flushSync(() => fresh.click());
      await pause(20);
      expect(sent[1]).toEqual({ choice: "A", askEventId: 50 });
    });

    test("a new question of the run replaces an open one, and keeps the words with the notice, also once closed and opened", async () => {
      await open();
      const old = at("[data-choice=A]")!;
      flushSync(() => engine.setRunAnswerDraft("r1", "Sage", 42));
      row = question(50, "Remove which?", "Remove both");
      renderNeeds([run(50)]);
      await pause(20);
      expect(at("[data-choice=A]")).not.toBe(old);
      expect(at("[data-whole-text]")?.textContent).toBe("Remove which?");
      for (let i = 0; i < 2; i++) {
        expect((at("[data-answer-input]") as HTMLTextAreaElement).value).toBe("Sage");
        expect(at("[data-stale-ask]")).not.toBeNull();
        flushSync(() => at("[data-expand]")!.click());
        flushSync(() => at("[data-expand]")!.click());
        await pause(20);
      }
      expect(engine.store.get().runAnswerDrafts.r1).toEqual({ text: "Sage", askEventId: 42 });
    });

    test("a press that comes too early, or on a choice beside typed words, says that nothing was sent", async () => {
      renderNeeds([run(42)]);
      await pause(520);
      flushSync(() => at("[data-answer-run]")!.click());
      await pause(20);
      const note = at("[data-answer-note]")!;
      expect(note.getAttribute("role")).toBe("status");
      flushSync(() => at("[data-choice=A]")!.click());
      expect(note.textContent).toBe("Nothing sent. Tap again.");
      flushSync(() => at("[data-expand]")!.click());
      flushSync(() => engine.setRunAnswerDraft("r1", "Sage", 42));
      flushSync(() => at("[data-expand]")!.click());
      await pause(560);
      flushSync(() => at("[data-choice=A]")!.click());
      expect(at("[data-answer-note]")?.textContent).toBe("Nothing sent. Clear what you typed, or use Send answer.");
      expect(sent).toEqual([]);
      expect((at("[data-answer-input]") as HTMLTextAreaElement).value).toBe("Sage");
    });

    test("a press on a button that has just moved, or moved while it was held, sends nothing and says so", async () => {
      await open();
      const button = at("[data-choice=A]")!;
      const mouse = (type: string): void => { flushSync(() => { button.dispatchEvent(new MouseEvent(type, { bubbles: true, cancelable: true, detail: 1 })); }); };
      const move = (top: number): void => { button.getBoundingClientRect = () => ({ left: 0, top, width: 100, height: 44 }) as DOMRect; };
      move(50); // a row above it grew
      mouse("pointerdown");
      mouse("click");
      expect(sent).toEqual([]);
      expect(at("[data-answer-note]")?.textContent).toBe("Nothing sent. Tap again.");
      await pause(520);
      mouse("pointerdown");
      move(90);
      await pause(40);
      move(50);
      await pause(560); // it is back, and the pause is over
      mouse("click");
      expect(sent).toEqual([]);
      mouse("pointerdown");
      mouse("click");
      await pause(20);
      expect(sent).toEqual([{ choice: "A", askEventId: 42 }]);
    });

    test("a late answer does not close the row of the run's next question", async () => {
      await open();
      let release: () => void = () => {};
      answered = new Promise((resolve) => { release = resolve; });
      flushSync(() => at("[data-choice=A]")!.click());
      renderNeeds([]); // the server knew first
      row = question(50, "Remove which?", "Remove both");
      renderNeeds([run(50)]);
      await pause(520);
      if (!at("[data-whole]")) flushSync(() => at("[data-answer-run]")!.click());
      release();
      await pause(40);
      expect(at("[data-whole-text]")?.textContent).toBe("Remove which?");
      expect(at("[data-choice=A]")).not.toBeNull();
    });

    test("an answered one folds to a line until the server drops it, and the next one of its run is open to answer", async () => {
      await open();
      flushSync(() => at("[data-choice=B]")!.click());
      await pause(20);
      expect(at("[data-answered]")?.textContent).toContain("Answered: ask r1");
      expect(at("[data-choice], [data-answer-run]")).toBeNull();
      renderNeeds([run(50)]);
      expect(at("[data-answered]")).toBeNull();
      expect(at("[data-answer-run]")).not.toBeNull();
      renderNeeds([]);
      expect(at("[data-need-id=r1]")).toBeNull();
    });
  });

  test("a run request names the bot its filer only claims to be, not the words that claim it", () => {
    renderNeeds([
      need("r1", { botId: "bot-1", asker: "Fern", askerKind: "claimed", askerVerified: false, askerClaimed: "bot/fern turn aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" }),
      need("r2", { asker: "An agent", askerKind: "claimed", askerVerified: false, askerClaimed: "Run: Upgrade garden bots" }),
    ]);
    expect(container.querySelector('[data-need-id="r1"] [data-asker]')?.textContent).toBe("Fern (claimed)");
    expect(container.querySelector('[data-need-id="r2"] [data-asker]')?.textContent).toBe("Run: Upgrade garden bots (claimed)");
  });
});

test("the page after a Needs you test has happy-dom's own heights again", async () => {
  const dom = installDom({ html: "<main></main>" });
  const el = document.createElement("span");
  el.setAttribute("data-ask", "");
  document.body.append(el);
  expect([el.scrollHeight, el.clientHeight]).toEqual([0, 0]);
  await dom.cleanup();
});

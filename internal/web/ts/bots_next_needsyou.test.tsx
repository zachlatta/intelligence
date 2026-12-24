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

const need = (id: string, over: Partial<NeedsYouRow> = {}): NeedsYouRow => ({
  kind: "proposal",
  id,
  botId: "",
  threadId: "",
  asker: "Scout",
  text: `ask ${id}`,
  action: "decide",
  revision: 1,
  askedAt: new Date(Date.now() - 10 * 60_000).toISOString(),
  older: false,
  waiting: 0,
  adviceBotName: "",
  adviceVerdict: "",
  adviceReason: "",
  adviceAboutSelf: false,
  fromPrimaryBot: false, link: "",
  postId: "",
  postBotName: "",
  postText: "",
  ...over,
});

describe("NeedsYou useCut across <a> <-> <button> swaps", () => {
  let dom: DomEnv;
  let engine: Engine;
  let root: Root;
  let container: HTMLElement;
  let isClipped: (text: string) => boolean;
  let ownHeights: [string, PropertyDescriptor | undefined][];
  const realES = globalThis.EventSource;
  const realRO = globalThis.ResizeObserver;
  const memory = (): KeyValue => ({ read: () => null, write: () => {}, keys: () => [] });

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

    const bot = { id: "b1", slug: "fern", name: "Fern", archived: false, defaultThreadId: "th-1" } as BotRosterRow;
    engine = new Engine({
      boot: { version: "v", roster: { bots: [bot] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local: memory(),
      session: memory(),
    });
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

  const renderNeeds = (items: NeedsYouRow[]): void => {
    flushSync(() => {
      FakeEventSource.sources[0]?.emit("needs", { items, total: items.length, recent: items.length });
      root.render(
        <EngineContext.Provider value={engine}>
          <NeedsYou />
        </EngineContext.Provider>,
      );
    });
  };

  test("clipped row stays on Read after <a> -> <button> swap, ResizeObserver delivery, and list updates", () => {
    const longText = "Run the full release checklist across every repository and verify all deployment gates pass before tagging.";
    const shortText = "Restart staging worker";

    renderNeeds([
      need("clipped-1", {
        text: longText,
        adviceBotName: "Chief of Staff",
        adviceVerdict: "approve",
        adviceReason: "Routine release check; all tests green.",
      }),
      need("short-1", {
        text: shortText,
        adviceBotName: "Chief of Staff",
        adviceVerdict: "approve",
        adviceReason: "Worker is idle and safe to restart.",
      }),
    ]);

    // After initial mount + <a> -> <button> replacement, fire ResizeObserver (as browsers do on observe/layout).
    FakeResizeObserver.fireAll();

    const clippedRow = container.querySelector('[data-need-id="clipped-1"]') as HTMLElement;
    const shortRow = container.querySelector('[data-need-id="short-1"]') as HTMLElement;
    expect(clippedRow).not.toBeNull();
    expect(shortRow).not.toBeNull();

    // Clipped row must show Read (never Approve), even with primary-bot Approve advice.
    expect(clippedRow.querySelector("button[data-expand]")).not.toBeNull();
    expect(clippedRow.querySelector("button[data-look]")).not.toBeNull();
    expect(clippedRow.querySelector("button[data-approve]")).toBeNull();
    expect(clippedRow.querySelector("[data-advice]")?.textContent).toContain("Chief of Staff: Approve.");

    // Fitting row must show Approve and Not now.
    expect(shortRow.querySelector("button[data-look]")).toBeNull();
    expect(shortRow.querySelector("button[data-approve]")).not.toBeNull();
    expect(shortRow.querySelector("button[data-not-now]")).not.toBeNull();

    // List update (new row arrives): clipped row still stays on Read.
    flushSync(() => {
      FakeEventSource.sources[0]?.emit("needs", {
        items: [
          need("clipped-1", {
            text: longText,
            adviceBotName: "Chief of Staff",
            adviceVerdict: "approve",
            adviceReason: "Routine release check; all tests green.",
          }),
          need("short-1", {
            text: shortText,
            adviceBotName: "Chief of Staff",
            adviceVerdict: "approve",
            adviceReason: "Worker is idle and safe to restart.",
          }),
          need("clipped-plain", { text: `${longText} Extra context.` }),
        ],
        total: 3,
        recent: 3,
      });
    });
    FakeResizeObserver.fireAll();

    expect(container.querySelector('[data-need-id="clipped-1"] button[data-look]')).not.toBeNull();
    expect(container.querySelector('[data-need-id="clipped-1"] button[data-approve]')).toBeNull();
    expect(container.querySelector('[data-need-id="clipped-plain"] button[data-look]')).not.toBeNull();
    expect(container.querySelector('[data-need-id="clipped-plain"] button[data-approve]')).toBeNull();
  });

  test("rotating landscape -> portrait re-attaches observer and returns clipped row to Read", () => {
    const longText = "Run the full release checklist across every repository and verify all deployment gates pass before tagging.";

    renderNeeds([need("rot-1", { text: longText })]);
    FakeResizeObserver.fireAll();
    expect(container.querySelector('[data-need-id="rot-1"] button[data-look]')).not.toBeNull();
    expect(container.querySelector('[data-need-id="rot-1"] button[data-approve]')).toBeNull();

    // Landscape: the text now fits on two lines -> switches <button> back to <a> with Approve.
    isClipped = () => false;
    FakeResizeObserver.fireAll();
    expect(container.querySelector('[data-need-id="rot-1"] button[data-look]')).toBeNull();
    expect(container.querySelector('[data-need-id="rot-1"] button[data-approve]')).not.toBeNull();

    // Back to portrait: text is clipped again -> switches <a> back to <button> with Read and stays there.
    isClipped = (text) => text.length > 50;
    FakeResizeObserver.fireAll();
    FakeResizeObserver.fireAll();
    expect(container.querySelector('[data-need-id="rot-1"] button[data-look]')).not.toBeNull();
    expect(container.querySelector('[data-need-id="rot-1"] button[data-approve]')).toBeNull();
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

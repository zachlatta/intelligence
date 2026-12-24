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

  test("bot_update group card shows plain-word effects, lets bots be left out, and reports per-bot outcomes with Undo", async () => {
    const p1 = "00000000-0000-4000-8000-000000000001";
    const p2 = "00000000-0000-4000-8000-000000000002";
    const p3 = "00000000-0000-4000-8000-000000000003";
    const row = need(p1, {
      asker: "Unknown asker",
      askerKind: "unknown",
      askerVerified: false,
      askerHost: "host-1",
      reason: "Owner asked to enable shared rules",
      operation: "bot_update",
      action: "preview",
      groupKey: "unknown:host:host-1:|abc",
      groupCount: 3,
      botUpdate: {
        ownerOnly: true,
        changes: [{
          key: "legacyPrompt",
          label: "Legacy prompt",
          effect: "Uses the new instructions about skills, and your standing rules.",
          old: "true",
          new: "false",
          ownerOnly: true,
        }],
        members: [
          { proposalId: p1, revision: 1, botId: "b1", botSlug: "fern", botName: "Fern", avatar: "🌿", tone: 0, summary: "Move Fern", reason: "Owner asked to enable shared rules", createdAt: new Date().toISOString(), adviceBotName: "Chief", adviceVerdict: "approve", adviceReason: "Ready.", adviceAboutSelf: false, fromPrimaryBot: false },
          { proposalId: p2, revision: 1, botId: "b2", botSlug: "maple", botName: "Maple", avatar: "🍁", tone: 1, summary: "Move Maple", reason: "", createdAt: new Date().toISOString(), adviceBotName: "Chief", adviceVerdict: "look_first", adviceReason: "Check Maple's skill first.", adviceAboutSelf: false, fromPrimaryBot: false },
          { proposalId: p3, revision: 1, botId: "b3", botSlug: "clover", botName: "Clover", avatar: "🍀", tone: 2, summary: "Move Clover", reason: "", createdAt: new Date().toISOString(), adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false },
        ],
      },
    });
    renderNeeds([row]);

    // Closed card: shows unknown asker note, why, plain-word sentence + values, all 3 bot pills, differing advices, and Read button (not Approve).
    expect(container.textContent).toContain("The asker did not say who it is");
    expect(container.textContent).toContain("host-1");
    expect(container.textContent).toContain("Owner asked to enable shared rules");
    expect(container.textContent).toContain("Uses the new instructions about skills, and your standing rules.");
    expect(container.textContent).toContain("Legacy prompt:");
    expect(container.textContent).toContain("Check Maple's skill first.");
    expect(container.querySelector("button[data-approve]")).toBeNull();

    // Open card via Read (after MOVED_MS).
    const origNow = performance.now;
    let fakeNow = 2000;
    performance.now = () => fakeNow;
    const origFetch = globalThis.fetch;
    let postedBody = "";
    globalThis.fetch = (async (_url: string | URL | Request, init?: RequestInit) => {
      postedBody = String(init?.body ?? "");
      return new Response(JSON.stringify({
        results: [
          { id: p1, status: "approved" },
          { id: p2, status: "conflict", message: "proposal is stale; bot changed" },
        ],
      }), { status: 200, headers: { "Content-Type": "application/json" } });
    }) as typeof fetch;

    try {
      flushSync(() => {
        container.querySelector<HTMLButtonElement>("button[data-look]")?.click();
      });
      expect(container.querySelector("[data-filer-words]")?.textContent).toContain("Filer’s words");
      expect(container.querySelector("button[data-approve]")?.textContent).toBe("Approve (3)");

      // Untick Clover (p3) to leave it out.
      const cloverCb = container.querySelector<HTMLInputElement>(`[data-group-member="${p3}"] input[type="checkbox"]`);
      expect(cloverCb).not.toBeNull();
      flushSync(() => {
        cloverCb!.click();
      });
      expect(container.querySelector("button[data-approve]")?.textContent).toBe("Approve (2)");

      // Advance past MOVED_MS and click Approve (2).
      fakeNow += 600;
      flushSync(() => {
        container.querySelector<HTMLButtonElement>("button[data-approve]")?.click();
      });
      await new Promise((r) => setTimeout(r, 10));

      const sent = JSON.parse(postedBody) as { ids: string[]; revisions: Record<string, number> };
      expect(sent.ids).toEqual([p1, p2]);
      expect(sent.revisions).toEqual({ [p1]: 1, [p2]: 1 });

      // Outcome card shows Fern Applied + Undo, Maple Failed (stale), Clover Left open.
      expect(container.querySelector(`[data-outcome-member="${p1}"]`)?.getAttribute("data-outcome-status")).toBe("approved");
      expect(container.querySelector(`button[data-undo-member="${p1}"]`)).not.toBeNull();
      expect(container.querySelector(`[data-outcome-member="${p2}"]`)?.getAttribute("data-outcome-status")).toBe("failed");
      expect(container.querySelector(`[data-outcome-member="${p2}"]`)?.textContent).toContain("stale");
      expect(container.querySelector(`[data-outcome-member="${p3}"]`)?.getAttribute("data-outcome-status")).toBe("left_out");
    } finally {
      performance.now = origNow;
      globalThis.fetch = origFetch;
    }
  });
});

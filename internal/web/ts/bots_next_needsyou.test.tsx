import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, NeedsYouBotChange, NeedsYouBotMember, NeedsYouRow } from "./api/types.gen.ts";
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

  test("a group that may wake the owner is marked Owner only and says what that means", () => {
    const change = { key: "allowEmergencyNotices", label: "Emergency notices", effect: "Lets the bot send emergency notices, which sound an alarm on your phone day and night, even in quiet hours.", old: "false", new: "true", ownerOnly: true };
    const members = [botMember("p1", "Fern"), botMember("p2", "Maple")];
    renderNeeds([botRequest([change], members, { botUpdate: { ownerOnly: true, changes: [change], members } })]);
    const card = container.querySelector('[data-need-id="p1"]')!;
    expect(card.textContent).toContain("Change 2 botsOwner only");
    expect(card.querySelector("[data-effect-sentence]")?.textContent).toBe(change.effect);
    expect(card.querySelector("[data-effect-values]")?.textContent).toBe("Emergency notices: false → true");
    expect(card.querySelector("button[data-approve]")).toBeNull();
  });

  const botMember = (proposalId: string, botName: string, over: Partial<NeedsYouBotMember> = {}): NeedsYouBotMember => ({
    proposalId, revision: 1, botId: "", botSlug: botName.toLowerCase(), botName, avatar: botName[0]!, tone: 0, summary: "Same words", reason: "", createdAt: new Date().toISOString(),
    adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false, ...over,
  });
  const botChange = (key: string, before: string, after: string): NeedsYouBotChange => ({ key, label: key, effect: "Changes it.", old: before, new: after, ownerOnly: false });
  const botRequest = (changes: NeedsYouBotChange[], members: NeedsYouBotMember[], over: Partial<NeedsYouRow> = {}): NeedsYouRow =>
    need(members[0]!.proposalId, { operation: "bot_update", action: "preview", groupKey: "k", groupCount: members.length, botUpdate: { ownerOnly: false, changes, members }, ...over });
  const open = (): void => {
    const real = performance.now;
    performance.now = () => real.call(performance) + 2000; // past MOVED_MS
    flushSync(() => container.querySelector<HTMLButtonElement>("button[data-look]")!.click());
    performance.now = real;
  };

  test("an opened bot_update card shows the lines a file and a long text change, whole, before Approve", () => {
    const file = Array.from({ length: 60 }, (_, i) => `Line ${i}: water the beds in the morning.`);
    const role = "Waters the beds and notes the weather. ".repeat(30);
    renderNeeds([botRequest([
      botChange("file:SKILL.md", file.join("\n"), file.with(41, "Line 41: water the beds at night.").join("\n")),
      botChange("role", "Waters the beds.", `${role}THE END`),
      botChange("maxTurns", "1 (default)", "3"),
    ], [botMember("p1", "Fern")])]);
    expect(container.querySelector('[data-effect-key="file:SKILL.md"]')?.textContent).toContain("1 line added, 1 line removed");
    expect(container.querySelector("[data-effect-diff]")).toBeNull();
    expect(container.querySelector("button[data-approve]")).toBeNull();
    open();
    const lines = [...container.querySelectorAll('[data-effect-key="file:SKILL.md"] [data-effect-diff] > div')].map((l) => l.textContent);
    expect(lines).toEqual(["  …", `  ${file[39]}`, `  ${file[40]}`, `- ${file[41]}`, "+ Line 41: water the beds at night.", `  ${file[42]}`, `  ${file[43]}`, "  …"]);
    expect(container.querySelector('[data-effect-key="role"]')?.textContent).toContain(`${role}THE END`);
    expect(container.querySelector('[data-effect-key="maxTurns"]')?.textContent).toContain("1 (default) → 3");
    expect(container.querySelector("[data-whole]")?.textContent).not.toContain("Show all");
    expect(container.querySelector("button[data-approve]")).not.toBeNull();
  });

  test("a change too large to show offers its page, not Approve", () => {
    const lines = (word: string): string => Array.from({ length: 700 }, (_, i) => word + i).join("\n");
    renderNeeds([botRequest([botChange("file:SKILL.md", lines("a"), lines("b"))], [botMember("p1", "Fern"), botMember("p2", "Maple")])]);
    open();
    expect(container.querySelector("button[data-approve]")).toBeNull();
    expect(container.querySelector("[data-too-large]")?.textContent).toContain("too large to show here");
    expect(container.querySelector("button[data-not-now]")).not.toBeNull();
    expect(container.querySelector("a[data-page]")?.getAttribute("href")).toBe("/workflow-proposals/p1");
  });

  test("reasons and filer's words that differ are said for each bot; a shared reason once", () => {
    const change = [botChange("maxTurns", "1 (default)", "3")];
    renderNeeds([botRequest(change, [
      botMember("p1", "Fern", { reason: "Request B", summary: "Let Fern chat" }), botMember("p2", "Maple", { reason: "Request A", summary: "Let Maple chat" }), botMember("p3", "Sage", { summary: "Let Maple chat" }),
    ], { reason: "" })]);
    const items = (sel: string): Array<string | null> => [...container.querySelectorAll(`${sel} li`)].map((li) => li.textContent);
    expect(items("[data-need-reasons]")).toEqual(["Fern: Request B", "Maple: Request A", "Sage: no reason given"]);
    open();
    expect(items("[data-need-reasons]")).toEqual(["Fern: Request B", "Maple: Request A", "Sage: no reason given"]);
    expect(items("[data-filer-words]")).toEqual(["Fern, Maple, each by its own name: Let Fern chat", "Sage: Let Maple chat"]);

    renderNeeds([botRequest(change, [botMember("p4", "Fern", { reason: "Request C" }), botMember("p5", "Maple", { reason: "Request C" })], { reason: "Request C", groupKey: "k2" })]);
    expect(container.querySelector("[data-need-reasons]")).toBeNull();
    expect(container.querySelector("[data-need-reason]")?.textContent).toBe("Why: Request C");
  });

  test("a run the filer only names is linked and marked claimed; the run itself is not", () => {
    const run = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee";
    const change = [botChange("maxTurns", "1 (default)", "3")];
    renderNeeds([
      botRequest(change, [botMember("p1", "Fern")], { askerKind: "claimed", askerVerified: false, askerClaimed: "Run: Upgrade garden bots", asker: "Run: Upgrade garden bots", askerRunId: run, askerHost: "host-1" }),
      botRequest(change, [botMember("p2", "Maple")], { askerKind: "run", asker: "Upgrade garden bots", askerRunId: run, groupKey: "k2" }),
    ]);
    const row = (id: string): Element => container.querySelector(`[data-need-id="${id}"]`)!;
    expect(row("p1").querySelector("[data-asker] a")?.getAttribute("href")).toBe(`/workflow-runs/${run}`);
    expect(row("p1").querySelector("[data-asker-claimed]")?.textContent).toBe("claimed");
    expect(row("p1").querySelector("[data-asker-note]")?.textContent).toContain("Run named by the filer, not verified · host-1");
    expect(row("p2").querySelector("[data-asker-claimed]")).toBeNull();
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

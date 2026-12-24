import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, BotStreamCard, BotStreamMessage, BotStreamState, BotStreamTurn } from "./api/types.gen.ts";
import { ChatPane } from "./bots_next/chat.tsx";
import { emptyThread } from "./bots_next/chatstate.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { OfflineCache } from "./bots_next/offline_cache.ts";
import { placesOf } from "./bots_next/outliner_card.tsx";
import { EngineContext } from "./bots_next/ui.tsx";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

// The Outliner's proposal cards in a chat: one for each proposal, at its newest place, whose frame stays.

const TH = "th-chief";
const OUTLINER = "https://outliner.example.com:8443";
const A = `${OUTLINER}/proposals/0f0f0f0f-1111-4222-8333-444444444444/card`;
const B = `${OUTLINER}/proposals/0f0f0f0f-1111-4222-8333-555555555555/card`;
const LIST = `${OUTLINER}/proposals/card`;
const card = (id: string, appUrl: string): BotStreamCard => ({ id, server: "outliner", resourceUri: "ui://outliner/proposal", toolName: "propose_mutation", appUrl });
const msg = (id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage =>
  ({ id, threadId: TH, role: "bot", originClass: "bot", html: `<p>Words ${id}</p>`, turnId: "", createdAt: "2024-01-02T10:00:00Z", ...over }) as BotStreamMessage;
const state = (over: Partial<BotStreamState> = {}): BotStreamState => ({ status: "active", goals: [], workingThreads: [], ...over }) as unknown as BotStreamState;
const turn = (id: string, status: string): BotStreamTurn => ({ id, status, agentId: `agent-${id}`, agentUrl: "", error: "", startedAt: "2024-01-02T10:00:00Z" }) as BotStreamTurn;

function memory(): KeyValue {
  const data = new Map<string, string>();
  return {
    read: <T,>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void (v === null ? data.delete(k) : data.set(k, JSON.stringify(v))),
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

test("each proposal has one place, its newest, but where the reader used it", () => {
  const other = { id: "z", server: "pdw", resourceUri: "ui://pdw/x", appUrl: "/api/bots/mcp/resource?x" };
  const messages = [{ cards: [card("a1", A), card("l1", LIST), other] }, {}, { cards: [card("b1", B)] }, { cards: [card("a2", A), card("l2", LIST)] }];
  expect([...placesOf(messages, new Map()).at]).toEqual([[A, "a2"], [LIST, "l2"], [B, "b1"]]);
  const used = placesOf(messages, new Map([[A, "a1"], [B, "gone"]]));
  expect([...used.at]).toEqual([[A, "a1"], [LIST, "l2"], [B, "b1"]]);
  expect(used.newest.get(A)).toBe("a2");
});

describe("in a page", () => {
  const realES = globalThis.EventSource;
  const realFetch = globalThis.fetch;
  let dom: DomEnv;
  let engine: Engine;
  let local: KeyValue;
  let root: Root | null;

  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots/chief" });
    FakeEventSource.sources.length = 0;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    document.hasFocus = () => true;
    local = memory();
    root = null;
    globalThis.fetch = (async () => new Response(JSON.stringify({ columns: [], rows: [], id: 99 }), { headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
  });
  afterEach(async () => {
    if (root) flushSync(() => root?.unmount());
    engine.stop();
    globalThis.EventSource = realES;
    globalThis.fetch = realFetch;
    await dom.cleanup();
  });

  const begin = (outliner = OUTLINER): HTMLElement => {
    const bots = [{ id: "chief", slug: "chief", name: "chief", model: "example-model", archived: false, defaultThreadId: TH } as BotRosterRow];
    engine = new Engine({ boot: { version: "v", account: "1", roster: { bots }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000, outliner }, local, session: memory() });
    engine.start();
    const at = document.createElement("div");
    document.body.append(at);
    root = createRoot(at);
    flushSync(() => root?.render(<EngineContext value={engine}><ChatPane botId="chief" threadId={TH} shown /></EngineContext>));
    return at;
  };
  const last = (): FakeEventSource => FakeEventSource.sources.filter((x) => x.url.startsWith("/api/bots/chief/stream?")).at(-1) as FakeEventSource;
  const say = (event: string, data: unknown): void => flushSync(() => last().emit(event, data));
  const come = (messages: BotStreamMessage[]): void => {
    say("history", { firstId: 1, lastId: messages.at(-1)?.id ?? 0, unreadId: 0 });
    for (const m of messages) say("message", m);
    say("ready", state());
  };
  const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 5));
  const cards = (el: HTMLElement): string[] => [...el.querySelectorAll<HTMLElement>("[data-outliner-card]")].map((c) => c.dataset.outlinerCard ?? "");
  const frame = (el: HTMLElement, id: string): HTMLIFrameElement => el.querySelector(`[data-outliner-card="${id}"] iframe`) as HTMLIFrameElement;
  const openLink = (el: HTMLElement, id: string): string => el.querySelector(`[data-outliner-card="${id}"] [data-outliner-open]`)?.getAttribute("href") ?? "";
  /** watch gives the frame a window that lives as long as the frame is neither moved nor loaded again. */
  const watch = (f: HTMLIFrameElement): (() => boolean) => {
    let kept = true;
    new MutationObserver((all) => {
      for (const m of all) for (const n of m.removedNodes) if (n === f || n.contains(f)) kept = false;
    }).observe(document.body, { childList: true, subtree: true });
    Object.defineProperty(f, "src", { set: () => { kept = false; }, get: () => "" });
    return () => kept && f.isConnected;
  };

  /** shows is the card saying its height, from origin. */
  const shows = (f: HTMLIFrameElement, origin = OUTLINER): void => {
    if (!f.contentWindow) Object.defineProperty(f, "contentWindow", { value: {} });
    flushSync(() => void window.dispatchEvent(Object.assign(new Event("message"), { source: f.contentWindow, origin, data: { jsonrpc: "2.0", method: "ui/notifications/size-changed", params: { height: 320 } } })));
  };

  test("one card for a proposal shown again, at its newest place, each with its link to the Outliner", async () => {
    const el = begin();
    come([msg(1, { cards: [card("a1", A), card("l1", LIST)] }), msg(2, { cards: [card("b1", B)] })]);
    expect(cards(el)).toEqual(["a1", "l1", "b1"]);
    expect(frame(el, "a1").src).toBe(A);
    expect([openLink(el, "a1"), openLink(el, "l1")]).toEqual([A.slice(0, -5), LIST]);
    const b = watch(frame(el, "b1"));
    say("message", msg(3, { cards: [card("a2", A)] }));
    say("cards", { messageId: 3, cards: [card("a2", A), card("l2", LIST)] });
    await settle();
    expect([cards(el), b()]).toEqual([["b1", "a2", "l2"], true]);
    expect(el.querySelector("[data-outliner-above]")).toBeNull();
  });

  test("none without the setting, of another address, or of this site's own; the message stays as it was", () => {
    const el = begin("");
    come([msg(1, { cards: [card("a1", A)] })]);
    expect([cards(el), el.querySelectorAll("iframe").length, el.textContent?.includes("Words 1")]).toEqual([[], 0, true]);
    flushSync(() => root?.unmount());
    root = null;
    engine.stop();
    const again = begin("https://example.com");
    come([msg(1, { cards: [card("a1", A), card("own", "https://example.com/proposals/card")] })]);
    expect([cards(again), again.querySelectorAll("iframe").length]).toEqual([[], 0]);
  });

  test("the frame stays through messages, a turn, a break and a saved copy; and where it was used when shown again", async () => {
    new OfflineCache(local).saveThread("1", "chief", TH, { ...emptyThread(), ready: true, messages: [msg(1), msg(2, { turnId: "t0", cards: [card("a1", A)] })], firstId: 1, lastId: 2 });
    const el = begin();
    const f = frame(el, "a1");
    expect([engine.store.get().threads[TH]?.updating, f.closest("[inert]")]).toEqual([true, null]);
    const kept = watch(f);
    shows(f);
    come([msg(1), msg(2, { turnId: "t0", cards: [card("a1", A)] })]);
    // the reader taps in the card, which their browser counts as theirs
    Object.defineProperty(navigator, "userActivation", { value: { isActive: true }, configurable: true });
    f.tabIndex = 0;
    f.focus();
    window.dispatchEvent(new Event("blur"));
    await settle();
    // a turn starts, works, and replies; more comes; the connection breaks and is back
    say("turns", { turns: [turn("t1", "running")] });
    say("activity", { turnId: "t1", agentId: "a", text: "x", html: "<p>x</p>", doing: "Running tests", steps: [] });
    say("message", msg(3, { turnId: "t1" }));
    say("turns", { turns: [turn("t1", "succeeded")] });
    say("cards", { messageId: 2, cards: [card("a1", A)] });
    for (let id = 4; id < 9; id++) say("message", msg(id));
    engine.send("chief", TH, "Mine", []);
    const before = last();
    before.onerror?.();
    window.dispatchEvent(new Event("online"));
    await settle();
    expect(last()).not.toBe(before);
    come([msg(1), msg(2, { turnId: "t0", cards: [card("a1", A)] }), msg(9)]);
    // the bot shows the same proposal again: what is typed above stays, and here is the way there
    say("message", msg(10, { cards: [card("a2", A)] }));
    await settle();
    expect([kept(), frame(el, "a1") === f, cards(el)]).toEqual([true, true, ["a1"]]);
    const above = el.querySelector("[data-outliner-above]");
    expect(above?.textContent).toContain("open further up");
    let went = 0;
    (el.querySelector('[data-outliner-card="a1"]') as HTMLElement).scrollIntoView = () => void went++;
    above?.querySelector("button")?.click();
    expect(went).toBe(1);
  });

  test("a card that does not load says so, keeps its link, and can be tried again", async () => {
    const el = begin();
    come([msg(1, { cards: [card("a1", A)] })]);
    const box = el.querySelector("[data-outliner-card]") as HTMLElement;
    expect([box.dataset.state, box.querySelector("[role=status]")?.textContent, openLink(el, "a1")]).toEqual(["loading", "Loading the proposal from the Outliner…", A.slice(0, -5)]);
    const f = frame(el, "a1");
    shows(f, "https://elsewhere.example.net");
    expect(box.dataset.state).toBe("loading");
    shows(f);
    expect([box.dataset.state, box.querySelector("[role=status]"), f.style.height, openLink(el, "a1"), frame(el, "a1") === f]).toEqual(["shown", null, "320px", A.slice(0, -5), true]);
  });
});

// A decision about a request that waits by itself: one row of Needs you, with the bot's words, and the
// post in the chat with the request's own buttons.

import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, BotStreamCard, BotStreamMessage, BotStreamPost, NeedsYouBotMember, NeedsYouRow } from "./api/types.gen.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { Row } from "./bots_next/message.tsx";
import { StillOpen } from "./bots_next/still_open.tsx";
import { NeedsYou } from "./bots_next/needsyou.tsx";
import { EngineContext, type Chat } from "./bots_next/ui.tsx";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

const ID = "11111111-1111-4111-8111-111111111111";

const need = (over: Partial<NeedsYouRow> = {}): NeedsYouRow => ({
  kind: "proposal", id: ID, botId: "b1", threadId: "", asker: "Fern", text: "Start Example Task: Print the garden signs. Prompt: “Print them”", action: "decide",
  revision: 2, askedAt: new Date(Date.now() - 10 * 60_000).toISOString(), older: false, waiting: 0,
  adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false,
  postId: "p1", postBotName: "Fern", postText: "May I print the signs? The old ones faded.", postRequestId: ID, link: "",
  askerKind: "bot", askerVerified: true, askerRunId: "", askerHost: "", askerClaimed: "", reason: "", operation: "run", groupKey: "", groupCount: 1, botUpdate: null, ...over,
});

const post = (over: Partial<BotStreamPost> = {}): BotStreamPost => ({
  id: "p1", messageId: 7, reason: "decision", status: "posted", title: "May I print the signs?", about: [], request: { kind: "proposal", id: ID }, ...over,
});

describe("a decision about a request", () => {
  let dom: DomEnv;
  let engine: Engine;
  let root: Root;
  let container: HTMLElement;
  const realES = globalThis.EventSource;
  const realFetch = globalThis.fetch;
  const bot = { id: "b1", slug: "fern", name: "Fern", archived: false, defaultThreadId: "th-1" } as BotRosterRow;
  const chat: Chat = { bot, threadId: "th-1" };
  const message = { id: 7, threadId: "th-1", role: "bot", originClass: "bot", author: "owner-post", fromOwner: false, sender: "", body: "x", html: "<p>The old ones faded.</p>",
    turnId: "", createdAt: "2026-01-02T03:04:05Z" } as BotStreamMessage;
  const memory = (): KeyValue => ({ read: () => null, write: () => {}, keys: () => [] });
  const retry = async (): Promise<boolean> => true;
  let asked: { method: string; url: string; body: string }[];

  beforeEach(() => {
    dom = installDom({ html: "<main></main>", url: "https://intelligence.test/bots" });
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    FakeEventSource.sources.length = 0;
    asked = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      asked.push({ method: init?.method ?? "GET", url: String(url), body: String(init?.body ?? "") });
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;
    engine = new Engine({
      boot: { version: "v", account: "a", roster: { bots: [bot] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local: memory(), session: memory(),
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
    globalThis.fetch = realFetch;
    await dom.cleanup();
  });

  const show = (items: NeedsYouRow[], p?: BotStreamPost): void => flushSync(() => {
    engine.store.set({ needs: { items, total: items.length, recent: items.length } });
    root.render(
      <EngineContext.Provider value={engine}>
        <NeedsYou />
        {p && <Row chat={chat} item={{ kind: "message", key: "m7", message, steps: [], agentUrl: "", post: p }} retry={retry} />}
      </EngineContext.Provider>,
    );
  });
  const texts = (scope: string): string[] => [...container.querySelectorAll(`${scope} button, ${scope} a[data-review]`)].map((b) => b.textContent ?? "");
  const settle = async (): Promise<void> => { await new Promise((done) => setTimeout(done, 0)); flushSync(() => {}); };

  test("Still open links to the original message and dismisses through the owner route", async () => {
    let open = true;
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      const body = String(init?.body ?? "");
      asked.push({ method: init?.method ?? "GET", url: String(url), body });
      if (url.endsWith("/requests/dismiss")) {
        open = false;
        return new Response(null, { status: 204 });
      }
      const rows = open ? [[42, "b1", "fern", "th-1", "Compare trails", "Guide", 125, "run", ID, null, null, null]] : [];
      return new Response(JSON.stringify({ rows }), { status: 200 });
    }) as unknown as typeof fetch;
    flushSync(() => root.render(<EngineContext.Provider value={engine}><StillOpen /></EngineContext.Provider>));
    await settle();
    await settle();
    expect(asked.some((a) => a.body.includes("bot_pending_requests"))).toBe(true);
    expect(container.textContent).toContain("Still open");
    expect(container.textContent).toContain("Guide");
    expect(container.textContent).toContain("2h");
    expect(container.querySelector("a")?.href).toContain("42");
    expect(container.querySelector<HTMLAnchorElement>("a[href*='workflow-runs']")?.href).toContain(ID);
    container.querySelector<HTMLButtonElement>("[data-dismiss-request]")!.click();
    await settle();
    await settle();
    const dismissal = asked.find((a) => a.url === "/api/bots/b1/requests/dismiss");
    expect(dismissal?.method).toBe("POST");
    expect(JSON.parse(dismissal!.body)).toEqual({ id: 42 });
    expect(container.textContent).not.toContain("Compare trails");
  });

  test("a busy request offers another tap and refreshes without a global error", async () => {
    let busy = true;
    let calls = 0;
    globalThis.fetch = (async (url: string) => {
      if (url.endsWith("/requests/dismiss")) {
        calls++;
        if (calls === 1) return new Response("busy", { status: 409 });
        busy = false;
        return new Response(null, { status: 204 });
      }
      return new Response(JSON.stringify({ rows: busy ? [[42, "b1", "fern", "th-1", "Trail", "Guide", 10, "answer"]] : [] }));
    }) as unknown as typeof fetch;
    flushSync(() => root.render(<EngineContext.Provider value={engine}><StillOpen /></EngineContext.Provider>));
    await settle();
    await settle();
    const tap = async (): Promise<void> => {
      container.querySelector<HTMLButtonElement>("[data-dismiss-request]")!.click();
      await settle();
      await settle();
    };
    await tap();
    expect(container.querySelector("[role=status]")?.textContent).toContain("try again");
    await tap();
    expect(calls).toBe(2);
    expect(container.textContent).not.toContain("Trail");
  });

  test("Set for later shows the local time below a full page without adding to its count", async () => {
    const at = "2030-03-18T16:15:00Z";
    globalThis.fetch = (async (_url: string, init?: RequestInit) => {
      const rows = Array.from({ length: 5 }, (_, i): unknown[] =>
        [i + 1, "b1", "fern", "th-1", "Find a trail", "Guide", 10, "answer"]);
      if (String(init?.body).includes("set_for_later_at")) {
        rows.push([42, "b1", "fern", "th-1", "Confirm pickup", "Guide", 8, "routine", null, null, null, null, ID, "guide", null, false, at]);
      }
      return new Response(JSON.stringify({ rows }), { status: 200 });
    }) as unknown as typeof fetch;
    flushSync(() => root.render(<EngineContext.Provider value={engine}><StillOpen /></EngineContext.Provider>));
    await settle();
    await settle();
    expect(container.querySelectorAll("#still-open > ol > li").length).toBe(5);
    expect(container.textContent).not.toContain("More requests");
    const later = container.querySelector("[data-set-for-later]");
    expect(later?.textContent).toContain("Set for later");
    expect(later?.textContent).toContain("Confirm pickup");
    expect(later?.querySelector("time")?.dateTime).toBe(at);
    expect(later?.querySelector("a")?.href).toContain("42");
  });

  test("an owner stop stays visible and can still be dismissed", async () => {
    globalThis.fetch = (async (_url: string, init?: RequestInit) => {
      const rows = String(init?.body).includes("owner_stopped_at") ?
        [[42, "b1", "fern", "th-1", "Check the route", "Guide", 10, "answer", null, null, null, null, null, "guide", null, true]] : [];
      return new Response(JSON.stringify({ rows }), { status: 200 });
    }) as unknown as typeof fetch;
    flushSync(() => root.render(<EngineContext.Provider value={engine}><StillOpen /></EngineContext.Provider>));
    await settle();
    await settle();
    expect(container.textContent).toContain("You stopped this");
    expect(container.textContent).toContain("Never mind");
  });

  test("a quiet cancellation explains why the request is still open", async () => {
    globalThis.fetch = (async (_url: string, init?: RequestInit) => {
      const rows = String(init?.body).includes("bot_request_run_stops") ?
        [[42, "b1", "fern", "th-1", "Check the route", "Guide", 10, "answer", null, null, null, null, null, "guide", "The backup route is ready."]] : [];
      return new Response(JSON.stringify({ rows }), { status: 200 });
    }) as unknown as typeof fetch;
    flushSync(() => root.render(<EngineContext.Provider value={engine}><StillOpen /></EngineContext.Provider>));
    await settle();
    await settle();
    expect(container.textContent).toContain("The backup route is ready.");
    expect(container.textContent).toContain("Never mind");
    expect(container.textContent).not.toContain("Dropped");
  });

  test("a drop stays visible with the reason until acknowledged", async () => {
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      const body = String(init?.body ?? "");
      asked.push({ method: init?.method ?? "GET", url: String(url), body });
      if (url.endsWith("/requests/dismiss")) return new Response(null, { status: 204 });
      const rows = asked.some((a) => a.url.endsWith("/requests/dismiss")) ? [] :
        [[43, "b1", "fern", "th-1", "Check the ferry", "Guide", 10, "dropped", null, null, null, null, null, "guide", "Service ended"]];
      return new Response(JSON.stringify({ rows }), { status: 200 });
    }) as unknown as typeof fetch;
    flushSync(() => root.render(<EngineContext.Provider value={engine}><StillOpen /></EngineContext.Provider>));
    await settle();
    await settle();
    expect(container.textContent).toContain("Dropped");
    expect(container.textContent).toContain("Service ended");
    const button = container.querySelector<HTMLButtonElement>("[data-dismiss-request]")!;
    expect(button.textContent).toBe("Got it");
    button.click();
    await settle();
    await settle();
    const dismissal = asked.find((a) => a.url.endsWith("/requests/dismiss"));
    expect(JSON.parse(dismissal!.body)).toEqual({ id: 43, seen: true });
    expect(container.textContent).not.toContain("Service ended");
  });

  test("the fallback row has the request's link and the bot's words", () => {
    show([need({ waiting: 1 })]);
    expect(container.querySelectorAll("[data-need]").length).toBe(1);
    expect(texts("[data-need]")).toEqual(["Open"]);
    expect(container.querySelector("[data-post-words]")?.textContent).toBe("May I print the signs? The old ones faded.");
    expect(container.querySelector("[data-more-waiting]")?.textContent).toBe("1 more waits");
    // another bot's words are said to be its own
    show([need({ asker: "An agent" })]);
    expect(container.querySelector("[data-post-words]")?.textContent).toBe("Fern: May I print the signs? The old ones faded.");
  });

  test("a row that must be read first still is, and a server from before this has no words", () => {
    show([need({ action: "preview" })]);
    expect(texts("[data-need] > div:last-child")).toEqual(["Open"]);
    const { postId: _, postBotName: __, postText: ___, ...old } = need();
    show([old as NeedsYouRow]);
    expect(container.querySelector("[data-post-words]") === null).toBe(true);
    expect(texts("[data-need]")).toEqual(["Open"]);
  });

  test("a live post and its row both mount the app, and Reply stays on the post", () => {
    show([need({ card: { id: ID, server: "intelligence", resourceUri: "ui://intelligence/review", toolName: "show_proposal",
      appUrl: "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview", structuredContent: { id: ID } } })], post());
    expect(texts("[data-post-request]")).toEqual(["Reply"]);
    expect(container.querySelectorAll("iframe.mcp-app-frame")).toHaveLength(2);
    expect(asked.filter((a) => a.url.includes("workflow-proposals"))).toEqual([]);
    expect([...container.querySelectorAll("article button:not(.copy-message)")].map((b) => b.textContent)).not.toContain("Dismiss");
  });

  test("a chat's card that is gone says so in its place, and a post keeps the app that holds changes", () => {
    const card = (id: string): BotStreamCard => ({ id, server: "intelligence", resourceUri: "ui://intelligence/review", toolName: "show_proposal",
      appUrl: "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview", structuredContent: { id: ID } });
    const chatHas = (cards: BotStreamCard[]): void => flushSync(() => root.render(
      <EngineContext.Provider value={engine}>
        <Row chat={chat} item={{ kind: "message", key: "m7", message: { ...message, cards }, steps: [], agentUrl: "" }} retry={retry} />
      </EngineContext.Provider>));
    // hears stands in for the app in a frame: what the page tells it, and what it says.
    const hears = (frame: HTMLIFrameElement) => {
      const heard: string[] = [];
      const inside = { postMessage: (msg: { method: string }) => heard.push(msg.method) };
      Object.defineProperty(frame, "contentWindow", { configurable: true, value: inside });
      const say = (method: string, params = {}): void => flushSync(() => {
        window.dispatchEvent(new MessageEvent("message", { origin: "null", source: inside as unknown as Window, data: { jsonrpc: "2.0", method, params } }));
      });
      say("ui/notifications/initialized");
      return { heard, say };
    };
    const frames = (): HTMLIFrameElement[] => [...container.querySelectorAll<HTMLIFrameElement>("article iframe.mcp-app-frame")];
    chatHas([card("one"), card("two")]);
    const [one, two] = frames();
    // Compared here, not by the matcher, which would print whole documents on a failure.
    const sameFrames = (): boolean => frames().length === 2 && frames()[0] === one && frames()[1] === two;
    const app = hears(one!);
    chatHas([card("two")]);
    expect(sameFrames()).toBe(true);
    expect(app.heard.at(-1)).toBe("intelligence/request-gone");
    chatHas([card("one"), card("two")]);
    expect(sameFrames()).toBe(true);
    expect(app.heard.at(-1)).toBe("ui/notifications/tool-result");

    show([need({ card: card(ID) })], post());
    const posted = container.querySelector<HTMLIFrameElement>("[data-post-request] iframe")!;
    const inPost = hears(posted);
    inPost.say("intelligence/panel-activity", { busy: false, dirty: true });
    show([need({ card: card(ID), revision: 3 })], post());
    show([], post());
    expect(container.querySelector("[data-post-request] iframe") === posted).toBe(true);
    expect(inPost.heard.at(-1)).toBe("intelligence/request-gone");
    inPost.say("intelligence/panel-activity", { busy: false, dirty: false });
    expect(container.querySelectorAll("[data-post-request] iframe").length).toBe(0);
  });

  test("posts without live cards open the request page", () => {
    show([need({ action: "preview" })], post());
    expect(texts("[data-post-request]")).toEqual(["Open", "Reply"]);
    show([need({ kind: "run", action: "review", text: "The new gate: shall it go live?" })], post({ request: { kind: "run", id: ID } }));
    expect(texts("[data-post-request]")).toEqual(["Open", "Reply"]);
    expect(container.querySelector("[data-post-request] [data-review]")?.getAttribute("href")).toBe(`/workflow-runs/${ID}`);
    // its row is not on this page (a long list, or none kept while offline)
    show([], post());
    expect(container.querySelector("article [data-review]")?.getAttribute("href")).toBe(`/workflow-proposals/${ID}`);
    expect(container.querySelector("article [data-answer]")?.textContent).toBe("Reply");
  });

  test("a post about a change to one bot of a group opens that bot's request, and starts or settles nothing here", () => {
    const other = "22222222-2222-4222-8222-222222222222";
    const member = (proposalId: string, botName: string): NeedsYouBotMember => ({ proposalId, revision: 3, botId: "", botSlug: botName.toLowerCase(), botName, avatar: botName[0]!, tone: 0,
      summary: "Same words", reason: "", createdAt: "2026-01-02T03:04:05Z", adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: true });
    const change = { key: "legacyPrompt", label: "Legacy prompt", effect: "Uses the new instructions.", old: "true", new: "false", ownerOnly: true };
    // the row goes by another bot's request than the post's
    const group = (over: Partial<NeedsYouRow> = {}): NeedsYouRow => need({ id: other, operation: "bot_update", action: "preview", groupKey: "k", groupCount: 2, text: "Change 2 bots",
      botUpdate: { ownerOnly: true, changes: [change], members: [member(ID, "Maple"), member(other, "Clover")] }, ...over });
    show([group({ waiting: 1 })], post());
    expect(texts("[data-post-request]")).toEqual(["Open", "Reply"]);
    expect(container.querySelector("[data-post-request] [data-ask]")?.textContent).toBe("Change Maple: Uses the new instructions.");
    expect(container.querySelector("[data-post-request] [data-review]")?.getAttribute("href")).toBe(`/workflow-proposals/${ID}`);
    // the group's card has the words, and says which bot they are about
    expect(container.querySelectorAll("[data-need]").length).toBe(1);
    expect(container.querySelector("[data-need] [data-post-words]")?.textContent).toBe("About Maple. May I print the signs? The old ones faded.");
    expect(container.querySelector("[data-need] [data-more-waiting]")?.textContent).toBe("1 more waits");
    expect(container.querySelector("[data-need] [data-advice-self]") === null).toBe(true); // its words say more
    // answered in words, its request still waits; the row now has the words of a post about the other bot
    show([group({ postId: "p2", postRequestId: other })], post({ status: "answered", answerId: 9 }));
    expect(texts("[data-post-request]")).toEqual(["Open"]);
    // one bot alone needs no "About"
    show([group({ id: ID, groupCount: 1, botUpdate: { ownerOnly: true, changes: [change], members: [member(ID, "Maple")] } })], post());
    expect(container.querySelector("[data-need] [data-post-words]")?.textContent).toBe("May I print the signs? The old ones faded.");
    expect(texts("[data-post-request]")).toEqual(["Open", "Reply"]);
    show([group({ postText: "", postId: "", postBotName: "", postRequestId: "" })]);
    expect(container.querySelector("[data-need] [data-advice-self]") === null).toBe(false);
  });

  test("a closed post says what became of its request, and an answered one whose request waits keeps the link", () => {
    for (const [outcome, label] of [["approved", "Approved"], ["not_now", "Not now"], ["answered", "Answered"], ["withdrawn", "Withdrawn"], ["expired", "Expired"], ["stale", "Out of date"], ["canceled", "Canceled"]]) {
      show([], post({ status: "withdrawn", request: { kind: "proposal", id: ID, outcome: outcome! } }));
      expect(container.querySelector("article [data-closed]")?.textContent).toBe(label!);
      expect(container.querySelectorAll("article button:not(.copy-message), article [data-review]").length).toBe(0);
    }
    show([], post({ status: "withdrawn", request: null }));
    expect(container.querySelector("article [data-closed]")?.textContent).toBe("No longer needed");
    show([need()], post({ status: "answered", answerId: 9 }));
    expect(texts("[data-post-request]")).toEqual(["Open"]);
    // a newer post about it has them then
    show([need({ postId: "p2" })], post({ status: "answered", answerId: 9 }));
    expect(container.querySelector("[data-post-request]") === null).toBe(true);
  });

  test("a decision about no request is as it was", () => {
    show([need({ kind: "decision", id: "p1", action: "answer_post", postId: "", postBotName: "", postText: "", postRequestId: "" })], post({ request: undefined }));
    expect([...container.querySelectorAll("article button:not(.copy-message)")].map((b) => b.textContent)).toEqual(["Answer", "Dismiss"]);
    expect(texts("[data-need]")).toEqual(["Answer", "Dismiss"]);
  });
});

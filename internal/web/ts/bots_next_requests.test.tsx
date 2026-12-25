// A decision about a request that waits by itself: one row of Needs you, with the bot's words, and the
// post in the chat with the request's own buttons.

import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, BotStreamMessage, BotStreamPost, NeedsYouBotMember, NeedsYouRow } from "./api/types.gen.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { Row } from "./bots_next/message.tsx";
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
  const send = async (): Promise<void> => {};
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
        {p && <Row chat={chat} item={{ kind: "message", key: "m7", message, steps: [], agentUrl: "", post: p }} send={send} retry={retry} />}
      </EngineContext.Provider>,
    );
  });
  const texts = (scope: string): string[] => [...container.querySelectorAll(`${scope} button, ${scope} a[data-review]`)].map((b) => b.textContent ?? "");
  const settle = async (): Promise<void> => { await new Promise((done) => setTimeout(done, 0)); flushSync(() => {}); };

  test("the row has the request's buttons and the bot's words", () => {
    show([need({ waiting: 1 })]);
    expect(container.querySelectorAll("[data-need]").length).toBe(1);
    expect(texts("[data-need]")).toEqual(["Approve", "Not now"]);
    expect(container.querySelector("[data-post-words]")?.textContent).toBe("May I print the signs? The old ones faded.");
    expect(container.querySelector("[data-more-waiting]")?.textContent).toBe("1 more waits");
    // another bot's words are said to be its own
    show([need({ asker: "An agent" })]);
    expect(container.querySelector("[data-post-words]")?.textContent).toBe("Fern: May I print the signs? The old ones faded.");
  });

  test("a row that must be read first still is, and a server from before this has no words", () => {
    show([need({ action: "preview" })]);
    expect(texts("[data-need] > div:last-child")).toEqual(["Read"]);
    const { postId: _, postBotName: __, postText: ___, ...old } = need();
    show([old as NeedsYouRow]);
    expect(container.querySelector("[data-post-words]")).toBeNull();
    expect(texts("[data-need]")).toEqual(["Approve", "Not now"]);
  });

  test("the post has the request's buttons, what they settle, and a reply in words instead of Answer", async () => {
    show([need()], post());
    expect(texts("[data-post-request]")).toEqual(["Approve", "Not now", "Reply"]);
    expect(container.querySelector("[data-post-request] [data-ask]")?.textContent).toContain("Print the garden signs");
    expect([...container.querySelectorAll("article button:not(.copy-message)")].map((b) => b.textContent)).not.toContain("Dismiss");
    container.querySelector<HTMLButtonElement>("[data-post-request] [data-approve]")!.click();
    await settle();
    const { url, method, body } = asked.find((a) => a.url.includes("workflow-proposals"))!;
    expect([method, url, JSON.parse(body)]).toEqual(["POST", `/api/workflow-proposals/${ID}/approve`, { revision: 2 }]);
    expect(container.querySelector("[data-post-request]")).toBeNull();
  });

  test("the post keeps Read before Approve, and opens what is settled on its own page", () => {
    show([need({ action: "preview" })], post());
    expect(texts("[data-post-request]")).toEqual(["Read", "Reply"]);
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
    expect(container.querySelector("[data-need] [data-advice-self]")).toBeNull(); // its words say more
    // answered in words, its request still waits; the row now has the words of a post about the other bot
    show([group({ postId: "p2", postRequestId: other })], post({ status: "answered", answerId: 9 }));
    expect(texts("[data-post-request]")).toEqual(["Open"]);
    // one bot alone needs no "About"
    show([group({ id: ID, groupCount: 1, botUpdate: { ownerOnly: true, changes: [change], members: [member(ID, "Maple")] } })], post());
    expect(container.querySelector("[data-need] [data-post-words]")?.textContent).toBe("May I print the signs? The old ones faded.");
    expect(texts("[data-post-request]")).toEqual(["Open", "Reply"]);
    show([group({ postText: "", postId: "", postBotName: "", postRequestId: "" })]);
    expect(container.querySelector("[data-need] [data-advice-self]")).not.toBeNull();
  });

  test("a closed post says what became of its request, and an answered one whose request waits keeps the buttons", () => {
    for (const [outcome, label] of [["approved", "Approved"], ["not_now", "Not now"], ["answered", "Answered"], ["withdrawn", "Withdrawn"], ["expired", "Expired"], ["stale", "Out of date"], ["canceled", "Canceled"]]) {
      show([], post({ status: "withdrawn", request: { kind: "proposal", id: ID, outcome: outcome! } }));
      expect(container.querySelector("article [data-closed]")?.textContent).toBe(label!);
      expect(container.querySelectorAll("article button:not(.copy-message), article [data-review]").length).toBe(0);
    }
    show([], post({ status: "withdrawn", request: null }));
    expect(container.querySelector("article [data-closed]")?.textContent).toBe("No longer needed");
    show([need()], post({ status: "answered", answerId: 9 }));
    expect(texts("[data-post-request]")).toEqual(["Approve", "Not now"]);
    // a newer post about it has them then
    show([need({ postId: "p2" })], post({ status: "answered", answerId: 9 }));
    expect(container.querySelector("[data-post-request]")).toBeNull();
  });

  test("a decision about no request is as it was", () => {
    show([need({ kind: "decision", id: "p1", action: "answer_post", postId: "", postBotName: "", postText: "", postRequestId: "" })], post({ request: undefined }));
    expect([...container.querySelectorAll("article button:not(.copy-message)")].map((b) => b.textContent)).toEqual(["Answer", "Dismiss"]);
    expect(texts("[data-need]")).toEqual(["Answer", "Dismiss"]);
  });
});

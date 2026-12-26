import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, CommsMessage, CommsOverview, CommsThread, CommsTopic, NeedsYouRow } from "./api/types.gen.ts";
import { App } from "./bots_next/app.tsx";
import { markMentions } from "./bots_next/channels.tsx";
import { mentionAt, mentionPieces, topicsOf, wakesSaid } from "./bots_next/channels_data.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { parseRoute, routeURL } from "./bots_next/router.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

const topic = (id: string, over: Partial<CommsTopic> = {}): CommsTopic => ({
  id, channel: "general", title: `Topic ${id}`, status: "open", ownerBot: "", decision: "", botTurnsUsed: 0, maxBotTurns: 12, createdAt: "2026-01-01T00:00:00Z",
  lastMessageAt: "2026-01-01T00:00:00Z", waitingSince: null, messages: 1, lastMessageId: 1, lastSender: "owner", preview: "Hello", bots: [], unread: 0, queued: [], working: [], asking: [], ...over,
});
const message = (id: number, over: Partial<CommsMessage> = {}): CommsMessage => ({
  id, sender: "bot", bot: "alpha-bot", turnId: "", body: "Hi", html: "<p>Hi</p>", mentions: [], silent: [], refs: [], reactions: [], cards: [], createdAt: "2026-01-01T00:00:00Z", ...over,
});

describe("Channels' addresses", () => {
  test("name a channel and a topic of it, and are no bot's", () => {
    for (const path of ["/bots/channels", "/bots/channels/general", "/bots/channels/general/t-1", "/bots?needs=1"]) {
      expect(routeURL(parseRoute(new URL(path, "https://example.com")))).toBe(path);
    }
    const r = parseRoute(new URL("/bots/channels/general/t-1", "https://example.com"));
    expect([r.bot, r.channels, r.channel, r.topic]).toEqual(["", true, "general", "t-1"]);
    expect(parseRoute(new URL("/bots/chief", "https://example.com")).channels).toBe(false);
  });
});

describe("mentions", () => {
  test("are marked where the server took them for one", () => {
    expect(mentionPieces("ask @alpha-bot, tell @_beta-bot; mail a@alpha-bot", ["alpha-bot", "beta-bot"]).map((p) => [p.text, p.kind])).toEqual([
      ["ask ", ""], ["@alpha-bot", "wakes"], [", tell ", ""], ["@_beta-bot", "tells"], ["; mail a@alpha-bot", ""]]);
    expect(mentionPieces("@nobody", ["alpha-bot"])).toEqual([{ text: "@nobody", kind: "" }]);
  });
  test("are offered while one is typed", () => {
    expect(mentionAt("hi @al", 6)).toEqual({ start: 3, silent: false, typed: "al" });
    expect(mentionAt("hi @_B", 6)).toEqual({ start: 3, silent: true, typed: "b" });
    expect(mentionAt("hi @al there", 12)).toBeNull();
    expect(mentionAt("ann@example", 11)).toBeNull();
  });
});

test("topics that wait on the reader come first, and are open too", () => {
  const all = [topic("old"), topic("new", { lastMessageAt: "2026-01-02T00:00:00Z" }), topic("asks", { status: "waiting_owner" }), topic("done", { status: "resolved" }), topic("other", { channel: "home" })];
  expect(topicsOf(all, "general", "open").map((t) => t.id)).toEqual(["asks", "new", "old"]);
  expect(topicsOf(all, "", "resolved").map((t) => t.id)).toEqual(["done"]);
  expect(topicsOf(all, "", "waiting_owner").map((t) => t.id)).toEqual(["asks"]);
});

test("the reader is told which bots a post did not wake", () => {
  expect(wakesSaid({ wakes: [{ bot: "a", status: "queued" }, { bot: "b", status: "refused", reason: "its topic wakes are off" }], unknown: ["c"] })).toBe("@b was not woken: its topic wakes are off. There is no bot @c.");
  expect(wakesSaid({ wakes: [{ bot: "a", status: "joined" }], unknown: [] })).toBe("");
});

describe("the Channels view", () => {
  let dom: DomEnv;
  let engine: Engine;
  let root: Root;
  let calls: { method: string; path: string; body: unknown }[];
  let answer: (path: string) => unknown;
  const real = { es: globalThis.EventSource, fetch: globalThis.fetch };
  const bots = ["alpha-bot", "beta-bot"].map((slug) => ({ id: `id-${slug}`, slug, name: slug.toUpperCase(), avatar: "A", tone: 1, archived: false, defaultThreadId: `th-${slug}`, label: "", unread: 0, waiting: null, status: "active" }) as unknown as BotRosterRow);
  const overview = (over: Partial<CommsOverview> = {}): CommsOverview => ({
    paused: true, enabled: ["alpha-bot"], channels: [{ id: "c", slug: "general", name: "General", description: "", openTopics: 1, waitingTopics: 0, lastMessageAt: null }], topics: [topic("t-1", { bots: ["alpha-bot"], botTurnsUsed: 4 })], ...over,
  });
  const $ = (q: string): HTMLElement => {
    const el = document.querySelector<HTMLElement>(q);
    if (!el) throw new Error(`no ${q}`);
    return el;
  };
  const stream = (): FakeEventSource => {
    const s = FakeEventSource.sources.filter((x) => x.url.startsWith("/api/comms/stream")).at(-1);
    if (!s) throw new Error("no stream");
    return s;
  };
  const click = async (q: string): Promise<void> => {
    flushSync(() => $(q).click());
    await new Promise((r) => setTimeout(r, 0));
    flushSync(() => {});
  };
  const until = async (what: string, ready: () => boolean): Promise<void> => {
    const end = Date.now() + 3000;
    while (!ready()) {
      if (Date.now() > end) throw new Error(`waited 3 s for ${what}`);
      await new Promise((r) => setTimeout(r, 1));
    }
  };
  const open = (path: string, needs: NeedsYouRow[] = []): void => {
    dom = installDom({ html: "<main id=root></main>", url: `https://intelligence.test${path}` });
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    FakeEventSource.sources.length = 0;
    calls = [];
    answer = () => ({});
    globalThis.fetch = (async (path: string, init?: RequestInit) => {
      calls.push({ method: init?.method ?? "GET", path, body: init?.body ? JSON.parse(String(init.body)) : null });
      return new Response(JSON.stringify(answer(path)), { status: 200, headers: { "Content-Type": "application/json", "X-Intelligence-App": "1" } });
    }) as unknown as typeof fetch;
    const memory = (): KeyValue => ({ read: () => null, write: () => {}, keys: () => [] });
    engine = new Engine({ boot: { version: "v", account: "", roster: { bots }, needs: { items: needs, total: needs.length, recent: needs.length }, presets: [], dictation: "", pingMs: 60_000 }, local: memory(), session: memory() });
    engine.start();
    root = createRoot($("#root"));
    flushSync(() => root.render(<App engine={engine} />));
  };
  const show = (o: CommsOverview, t?: CommsThread): void => flushSync(() => {
    stream().emit("overview", o);
    if (t) stream().emit("topic", t);
  });
  beforeEach(() => { calls = []; });
  afterEach(async () => {
    flushSync(() => root.unmount());
    engine.stop();
    globalThis.EventSource = real.es;
    globalThis.fetch = real.fetch;
    await dom.cleanup();
  });

  test("lists channels and topics, and its switches change the server's settings", async () => {
    open("/bots/channels/general");
    show(overview());
    expect($("[data-topic='t-1']").textContent).toContain("4/12");
    expect($("[data-topic='t-1'] [data-faces]").dataset.faces).toBe("alpha-bot");
    expect($("[data-switch=pause]").getAttribute("aria-checked")).toBe("true");
    await click("[data-switch=pause]");
    await click("[data-switch=beta-bot]");
    expect(calls.filter((c) => c.method === "PUT")).toEqual([
      { method: "PUT", path: "/api/comms/settings", body: { paused: false } },
      { method: "PUT", path: "/api/bots/id-beta-bot", body: { commsWakesEnabled: true } }]);
    show(overview({ paused: false }));
    expect($("[data-switch=pause]").getAttribute("aria-checked")).toBe("false");
    await click("[data-filter=resolved]");
    expect(document.querySelector("[data-topic]")).toBeNull();
  });

  test("shows a topic live, with what each message rests on, and takes reactions, a reply and Resolve", async () => {
    open("/bots/channels/general/t-1");
    const t = topic("t-1", { unread: 1 });
    const said = message(7, { html: "<p>Ask @beta-bot, tell @_gamma-bot</p>", mentions: ["beta-bot"], silent: ["gamma-bot"], reactions: [{ emoji: "✅", by: ["owner", "beta-bot"] }], refs: [
      { kind: "owner_message", id: "1", bot: "", path: "", verified: true, title: "To Alpha", body: "You may restart it.", link: "/bots/alpha-bot?message=1" },
      { kind: "owner_message", id: "2", bot: "", path: "", verified: false, title: "", body: "", link: "" }] });
    show(overview({ topics: [t] }), { topic: t, messages: [said, message(8, { sender: "system", bot: "", body: "Paused here." })], earlier: 0, questions: [] });
    expect($(".mention").textContent).toBe("@beta-bot");
    expect($(".mention-silent").textContent).toBe("@_gamma-bot");
    expect($("[data-ref=verified]").textContent).toContain("You may restart it.");
    expect($("[data-ref=verified] a").getAttribute("href")).toBe("/bots/alpha-bot?message=1");
    expect($("[data-ref=unverified]").textContent).toContain("Not verified");
    expect($("[data-reaction='✅']").textContent).toBe("✅ 2");
    expect(calls.map((c) => [c.path, c.body])).toEqual([["/api/comms/topics/t-1/read", { lastReadMessageId: 8 }]]);

    await click("[data-reaction='✅']");
    await click("[data-add-reaction]");
    await click("[data-react='👀']");
    await click("[data-resolve]");
    expect(calls.slice(1).map((c) => [c.path, c.body])).toEqual([
      ["/api/comms/messages/7/reactions", { emoji: "✅", remove: true }], ["/api/comms/messages/7/reactions", { emoji: "👀", remove: false }], ["/api/comms/topics/t-1/resolve", {}]]);
    show(overview(), { topic: { ...t, status: "resolved", decision: "Done." }, messages: [said], earlier: 0, questions: [] });
    expect($("[data-resolve]").textContent).toContain("Reopen");
    expect($("[data-decision]").textContent).toContain("Done.");

    const box = $("[data-topic-box] textarea") as HTMLTextAreaElement;
    flushSync(() => box.focus()); // as the reader does; React, loaded before there is a page, needs it to hear keys
    box.value = "ask @al";
    box.setSelectionRange(7, 7);
    flushSync(() => box.dispatchEvent(new dom.window.Event("input") as unknown as Event));
    expect($("[data-mention]").dataset.mention).toBe("alpha-bot");
    flushSync(() => box.dispatchEvent(new dom.window.KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }) as unknown as Event));
    expect(box.value).toBe("ask @alpha-bot ");
    answer = () => ({ topic: t, messageId: 9, wakes: [{ bot: "alpha-bot", status: "refused", reason: "its topic wakes are off" }], notice: "", unknown: [] });
    await click("[data-topic-box] button[type=submit]");
    await until("the reply to be sent: an empty box and the server's notice", () => box.value === "" && engine.store.get().toast !== null);
    expect(calls.at(-1)).toEqual({ method: "POST", path: "/api/comms/topics/t-1/messages", body: { text: "ask @alpha-bot" } });
    expect(box.value).toBe("");
    expect(engine.store.get().toast?.text).toContain("@alpha-bot was not woken");
  });

  test("says who wrote what the owner approved, and of nothing else", async () => {
    open("/bots/channels/general/t-1");
    const t = topic("t-1");
    show(overview({ topics: [t] }), { topic: t, earlier: 0, questions: [], messages: [
      message(7, { sender: "owner", bot: "", body: "Mine" }),
      message(8, { sender: "owner", bot: "", body: "Theirs", proposed: { id: "p-1", by: "Example Agent", claimed: true, approvedBy: "ann" },
        refs: [{ kind: "owner_message", id: "m7", bot: "", path: "", verified: true, title: "In Plan", body: "Go", link: "/x", approved: true }] })] });
    const said = document.querySelectorAll("[data-proposed]");
    expect(said.length).toBe(1);
    expect($("[data-message='8'] [data-proposed]").textContent).toBe("Written by Example Agent (as it calls itself), approved by ann · Proposal");
    expect($("[data-proposed] a").getAttribute("href")).toBe("/workflow-proposals/p-1");
    expect($("[data-ref=verified]").textContent).toContain("You approved");
  });

  test("an Outliner proposal has one card in a topic, at its newest place, but where the reader used it", async () => {
    const outliner = "https://outliner.example.com:8443";
    const url = `${outliner}/proposals/0f0f0f0f-1111-4222-8333-444444444444/card`;
    const says = (id: number, card: string): CommsMessage => message(id, { cards: [{ id: card, server: "outliner", resourceUri: "ui://outliner/proposal", toolName: "propose_mutation", appUrl: url }] });
    const cards = (): (string | undefined)[] => [...document.querySelectorAll<HTMLElement>("[data-outliner-card]")].map((c) => c.dataset.outlinerCard);
    const t = topic("t-1");
    open("/bots/channels/general/t-1");
    engine.boot = { ...engine.boot, outliner };
    show(overview(), { topic: t, messages: [says(1, "a1"), says(2, "a2")], earlier: 0, questions: [] });
    expect(cards()).toEqual(["a2"]);
    const frame = $("[data-outliner-card=a2] iframe") as HTMLIFrameElement;
    expect([frame.src, frame.getAttribute("sandbox")]).toEqual([url, "allow-scripts allow-forms allow-same-origin"]);
    frame.tabIndex = 0;
    frame.focus();
    window.dispatchEvent(new Event("blur"));
    await new Promise((r) => setTimeout(r, 5));
    show(overview(), { topic: t, messages: [says(1, "a1"), says(2, "a2"), says(3, "a3")], earlier: 0, questions: [] });
    expect([cards(), $("[data-outliner-card=a2] iframe") === frame]).toEqual([["a2"], true]);
    let went = 0;
    $("[data-outliner-card=a2]").scrollIntoView = () => void went++;
    await click("[data-outliner-above] button");
    expect(went).toBe(1);
  });

  test("a topic that waits shows each question whole, with who asked, whatever was said since", () => {
    open("/bots/channels/general/t-1");
    const t = topic("t-1", { status: "waiting_owner", asking: [1, 2] });
    const one = message(1, { html: "<p>@owner cedar or pine?</p>" });
    const two = message(2, { bot: "beta-bot", html: "<p>@owner red or blue?</p>" });
    const since = [3, 4, 5].map((id) => message(id, { html: "<p>Noted.</p>" }));
    show(overview({ topics: [t] }), { topic: t, messages: since, earlier: 2, questions: [one, two] });
    const asked = [...document.querySelectorAll<HTMLElement>("[data-question]")].map((q) => q.textContent ?? "");
    expect(asked.length).toBe(2);
    expect(asked[0]).toContain("cedar or pine?");
    expect(asked[1]).toContain("red or blue?");
    expect($("[data-questions]").textContent).toContain("2 questions wait on you");
    expect($("[data-questions]").textContent).not.toContain("Noted.");
    show(overview(), { topic: { ...t, status: "open", asking: [] }, messages: since, earlier: 2, questions: [] });
    expect(document.querySelector("[data-questions]")).toBeNull();
  });

  test("a topic that waits is counted beside Channels and opens from Needs you", async () => {
    const row = { kind: "topic", id: "t-1", botId: "id-alpha-bot", threadId: "", asker: "Alpha", text: "“Restart”: may I?", action: "review", revision: 0, askedAt: new Date().toISOString(), older: false,
      adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false, waiting: 0, link: "/bots/channels/general/t-1",
      askerKind: "bot", askerVerified: true, askerRunId: "", askerHost: "", askerClaimed: "", reason: "", operation: "", groupKey: "", groupCount: 1, botUpdate: null, postId: "", postBotName: "", postText: "", postRequestId: "" } satisfies NeedsYouRow;
    open("/bots", [row]);
    expect($("[data-view-count=channels]").textContent).toBe("1");
    const go = $("[data-need=topic] a") as HTMLAnchorElement;
    expect(go.getAttribute("href")).toBe("/bots/channels/general/t-1");
    expect($("[data-need=topic] [data-ask]").className).not.toContain("line-clamp-2"); // the question is read here, not two lines of it
    await new Promise((r) => setTimeout(r, 0));
    flushSync(() => go.click());
    expect(engine.router.route.topic).toBe("t-1");
    expect(stream().url).toBe("/api/comms/stream?topic=t-1");
  });
});

test("a mention in code or a link is left as it is", async () => {
  const dom = installDom({ html: "<p>@alpha-bot <code>@alpha-bot</code> <a href='/x'>@alpha-bot</a></p>", url: "https://intelligence.test/" });
  const p = document.querySelector("p");
  if (!p) throw new Error("no p");
  markMentions(p, ["alpha-bot"]);
  expect(document.querySelectorAll(".mention").length).toBe(1);
  await dom.cleanup();
});

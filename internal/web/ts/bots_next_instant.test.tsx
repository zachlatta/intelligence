import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, BotStreamActivity, BotStreamCard, BotStreamMessage, BotStreamPost, BotStreamRef, BotStreamState, BotStreamTurn, NeedsYouRow } from "./api/types.gen.ts";
import { ChatPane } from "./bots_next/chat.tsx";
import { applyEvent, emptyThread, haveOf, liveStatus, threadStatus, type ThreadState } from "./bots_next/chatstate.ts";
import { answerTo, Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { OfflineCache, type OfflineSnapshot } from "./bots_next/offline_cache.ts";
import { EngineContext } from "./bots_next/ui.tsx";
import { clearOfflineData } from "./lib/offline_clear.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

// A chat opened from its saved copy while its stream catches up, and what its header says of a turn at work.

const TH = "th-chief";
const msg = (id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage =>
  ({ id, threadId: TH, role: "bot", originClass: "bot", html: `<p>Words ${id}</p>`, turnId: "", createdAt: "2024-01-02T10:00:00Z", ...over }) as BotStreamMessage;
const turn = (id: string, status: string): BotStreamTurn =>
  ({ id, status, agentId: `agent-${id}`, agentUrl: "", error: "", startedAt: "2024-01-02T10:00:00Z" }) as BotStreamTurn;
const doing = (turnId: string, now: string, steps: string[] = []): BotStreamActivity =>
  ({ turnId, agentId: "a", text: "", html: "", doing: now, steps: steps.map((text, seq) => ({ seq, text, said: false, status: "completed" })) });
const state = (over: Partial<BotStreamState> = {}): BotStreamState => ({ status: "active", goals: [], workingThreads: [], ...over }) as unknown as BotStreamState;
const thread = (ids: number[], over: Partial<ThreadState> = {}): ThreadState =>
  ({ ...emptyThread(), ready: true, messages: ids.map((id) => msg(id)), firstId: ids[0] ?? 0, lastId: ids.at(-1) ?? 0, ...over });

function memory(): KeyValue {
  const data = new Map<string, string>();
  return {
    read: <T,>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void (v === null ? data.delete(k) : data.set(k, JSON.stringify(v))),
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

describe("what the header says", () => {
  test("this thread's own turn first, in its latest plain words", () => {
    const t = thread([1], { turns: [turn("routine", "running"), turn("chat", "running")], bot: state({ activeTurnId: "chat", workingThreads: [TH, "th-2"] }),
      live: { chat: doing("chat", "Running tests", ["Reading a skill"]) } });
    const live = liveStatus(t);
    expect([live?.turn.id, live?.text, live?.steps.map((x) => x.text)]).toEqual(["chat", "Running tests", ["Reading a skill"]]);
    expect(liveStatus({ ...t, live: {} })?.text).toBe("Thinking…");
    expect(liveStatus({ ...t, turns: [turn("chat", "starting")], live: {} })?.text).toBe("Getting started");
    // it has replied, and is only finishing
    expect(liveStatus({ ...t, live: {}, posted: { chat: { text: "Done", steps: [] } } })?.text).toBe("Finishing up");
  });
  test("then what waits here; nothing of work in another thread, nor when idle", () => {
    const elsewhere = state({ workingThreads: ["th-2"] });
    expect([liveStatus(thread([1], { bot: elsewhere })), threadStatus(thread([1], { bot: elsewhere }))]).toEqual([null, ""]);
    expect(threadStatus(thread([1], { bot: elsewhere, turns: [turn("q", "queued")] }))).toBe("Queued");
  });
});

describe("in a page", () => {
  const realES = globalThis.EventSource;
  const realFetch = globalThis.fetch;
  let dom: DomEnv;
  let engine: Engine;
  let local: KeyValue;
  let session: KeyValue;
  let posts: { url: string; body: unknown }[];
  let root: Root | null;
  let hold: Promise<void> | null; // what a posted message waits for

  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots/chief" });
    FakeEventSource.sources.length = 0;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    document.hasFocus = () => true;
    local = memory();
    session = memory();
    posts = [];
    root = null;
    hold = null;
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      posts.push({ url: String(url), body: init?.body ? JSON.parse(String(init.body)) : null });
      if (String(url).endsWith("/messages")) await hold;
      return new Response(JSON.stringify({ columns: [], rows: [], id: 9 }), { headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;
  });
  afterEach(async () => {
    if (root) flushSync(() => root?.unmount());
    engine.stop();
    globalThis.EventSource = realES;
    globalThis.fetch = realFetch;
    await dom.cleanup();
  });

  const save = (t: ThreadState, account = "1", bot = "chief"): void => {
    const cache = new OfflineCache(local);
    cache.saveThread(account, bot, TH, t);
  };
  const begin = (path = "/bots/chief", offlineSnapshot?: OfflineSnapshot, online = false): void => {
    window.history.replaceState(null, "", path);
    const bots = ["chief", "scout"].map((slug) => ({ id: slug, slug, name: slug, model: "example-model", archived: false, defaultThreadId: `th-${slug}` }) as BotRosterRow);
    engine = new Engine({ boot: { version: "v", account: "1", roster: { bots }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local, session, offlineSnapshot, online });
    engine.start();
  };
  const draw = (): HTMLElement => {
    const at = document.createElement("div");
    document.body.append(at);
    root = createRoot(at);
    flushSync(() => root?.render(<EngineContext value={engine}><ChatPane botId="chief" threadId={TH} shown /></EngineContext>));
    return at;
  };
  const last = (): FakeEventSource => FakeEventSource.sources.filter((x) => x.url.startsWith("/api/bots/chief/stream?")).at(-1) as FakeEventSource;
  const shown = (): ThreadState => engine.store.get().threads[TH] as ThreadState;
  const ids = (): number[] => shown().messages.map((m) => m.id);
  const reads = (): unknown[] => posts.filter((p) => p.url.endsWith("/read")).map((p) => p.body);
  const come = (es: FakeEventSource, messages: BotStreamMessage[], unreadId = 0, firstId = 1): void => {
    es.emit("history", { firstId, lastId: messages.at(-1)?.id ?? 0, unreadId });
    for (const m of messages) es.emit("message", m);
    es.emit("ready", state());
  };
  const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 5));

  test("a chat shows its saved copy at once, and all that is new together once the stream is ready", () => {
    save(thread([3, 4, 5]));
    begin();
    expect([ids(), shown().updating, shown().ready]).toEqual([[3, 4, 5], true, false]);
    expect(last().url).toBe(`/api/bots/chief/stream?thread=${TH}`); // whole, not only what came after the copy
    last().emit("history", { firstId: 1, lastId: 7, unreadId: 6 });
    for (const id of [4, 5, 6]) last().emit("message", msg(id));
    expect(ids()).toEqual([3, 4, 5]);
    // a connection lost on the way starts over
    engine.reconnect();
    expect(last().url).toBe(`/api/bots/chief/stream?thread=${TH}`);
    come(last(), [4, 5, 6, 7].map((id) => msg(id)), 6);
    expect([ids(), shown().updating, shown().ready]).toEqual([[4, 5, 6, 7], undefined, true]); // nothing of the copy is left
    expect([shown().open.id, shown().open.jump]).toEqual([6, true]);
    // from here on it resumes
    engine.reconnect();
    expect(last().url).toContain("after_event_id=7");
  });

  test("the stream is told what is in the copy, and the chat is what the server keeps of it with what it sends", () => {
    const rev = (id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage => msg(id, { rev: `r${id}`, ...over });
    const carded = rev(5, { cards: [{ id: "c", server: "intelligence", resourceUri: "ui://x", appUrl: "/x" } as BotStreamCard] });
    save(thread([], { messages: [rev(2), rev(3), rev(4), carded, rev(6, { post: { id: "p", reason: "asked", status: "posted", title: "t" } as BotStreamPost }), msg(7)] }));
    begin();
    // not one with a card or a post, nor one that an older version saved
    const asked = `/api/bots/chief/stream?thread=${TH}&have=${encodeURIComponent("2.r2,3.r3,4.r4")}`;
    expect(last().url).toBe(asked);
    const copy = shown().messages;
    // 2 is no longer among the newest, or removed; 3 was changed; 8 is new
    const now = [rev(3, { html: "<p>Corrected</p>", rev: "r3b" }), rev(5), rev(6), rev(7), rev(8)];
    last().emit("history", { firstId: 1, lastId: 8, unreadId: 8 });
    last().emit("kept", { ids: [4] });
    last().emit("message", now[0]);
    expect(ids()).toEqual([2, 3, 4, 5, 6, 7]);
    // cut off, it starts over and is told the same
    engine.reconnect();
    expect(last().url).toBe(asked);
    last().emit("history", { firstId: 1, lastId: 8, unreadId: 8 });
    last().emit("kept", { ids: [4] });
    for (const m of now) last().emit("message", { ...m, ...(m.id === 3 && { html: "<p>Corrected again</p>", rev: "r3c" }) });
    last().emit("ready", state());
    expect([ids(), shown().messages[0]?.html, shown().messages[2]?.cards]).toEqual([[3, 4, 5, 6, 7, 8], "<p>Corrected again</p>", undefined]);
    expect(shown().messages[1]).toBe(copy[2] as BotStreamMessage); // the very one, so its row is not drawn again
    expect([shown().ready, shown().lastId, shown().open.id]).toEqual([true, 8, 8]);
    engine.reconnect();
    expect(last().url).toBe(`/api/bots/chief/stream?thread=${TH}&after_event_id=8&cards=all`);
  });

  test("a message changed here since it was sent is not said to be had", () => {
    const sent = { ...msg(3), rev: "r3", turnId: "a" };
    const t = applyEvent({ ...thread([]), messages: [sent, { ...msg(4), rev: "r4" }] }, TH, "turns", { turns: [{ ...turn("b", "running"), messageIds: [3] }] });
    expect([t.messages[0]?.turnId, haveOf(t)]).toEqual(["b", "4.r4"]);
    // nor one that this version cannot show all of
    save(thread([], { messages: [{ ...msg(5), rev: "r5", post: { id: "p" } as BotStreamPost }, { ...msg(6), rev: "r6" }] }));
    begin();
    expect(haveOf(shown())).toBe("6.r6");
    expect(haveOf(applyEvent(t, TH, "cards", { messageId: 4, cards: [] }))).toBe("");
  });

  test("nothing in a saved copy counts as read, whatever the reader does, until the stream is ready", () => {
    save(thread([3, 4, 5]));
    begin();
    window.dispatchEvent(new Event("focus"));
    document.dispatchEvent(new Event("visibilitychange"));
    engine.reachedTail("chief", TH);
    last().emit("history", { firstId: 1, lastId: 7, unreadId: 6 });
    last().emit("message", msg(6));
    window.dispatchEvent(new Event("focus"));
    expect(reads()).toEqual([]);
    come(last(), [msg(6), msg(7)], 6);
    expect(reads()).toEqual([{ lastReadMessageId: 7 }]);
  });

  test("the end of a saved copy, opened by a link into it, is not the end of what is unread", () => {
    save(thread([3, 4, 5]));
    begin("/bots/chief?message=4");
    expect([shown().open.id, shown().open.linked]).toEqual([4, true]);
    const { n } = shown().open;
    engine.reachedTail("chief", TH);
    come(last(), [3, 4, 5, 6].map((id) => msg(id)), 6);
    expect([shown().open.id, shown().open.n]).toEqual([4, n]); // it is there already
    expect(reads()).toEqual([]);
    engine.reachedTail("chief", TH);
    expect(reads()).toEqual([{ lastReadMessageId: 6 }]);
  });

  test("a link to a message the copy lacks goes there once it is here", () => {
    save(thread([3, 4]));
    begin("/bots/chief?message=6");
    expect(shown().open.id).toBe(0);
    come(last(), [3, 4, 5, 6].map((id) => msg(id)), 6);
    expect([shown().open.id, shown().open.jump, shown().open.linked]).toEqual([6, true, true]);
  });

  // as the static page starts the app (bots_next.tsx) when sw.js answered for the chat
  const fromDevice = (path: string): void => {
    new OfflineCache(local).saveRoster("1", [{ id: "chief", slug: "chief", name: "chief", defaultThreadId: TH } as BotRosterRow]);
    save(thread([3, 4, 5]));
    const snap = new OfflineCache(local).load({ bot: "chief", thread: "" });
    if (!snap) throw new Error("not saved");
    begin(path, snap, true);
  };

  test("the static page, opened at a message newer than the copy, shows the copy until the stream brings that, and reads nothing before", () => {
    fromDevice("/bots/chief?message=7");
    const el = draw();
    const rows = (): (string | undefined)[] => [...el.querySelectorAll<HTMLElement>("article[data-message-id]")].map((a) => a.dataset.messageId);
    engine.reachedTail("chief", TH);
    window.dispatchEvent(new Event("focus"));
    flushSync(() => last().emit("history", { firstId: 1, lastId: 8, unreadId: 6 }));
    for (const id of [3, 4, 5, 6, 7]) flushSync(() => last().emit("message", msg(id)));
    expect([rows(), el.querySelector("[data-updating]")?.textContent, reads()]).toEqual([["3", "4", "5"], "Updating…", []]);
    expect(engine.store.get().jump).toEqual({ threadId: TH, id: 7, failed: false });
    flushSync(() => {
      last().emit("message", msg(8));
      last().emit("ready", state());
    });
    expect([rows(), el.querySelector("[data-updating]"), engine.store.get().jump]).toEqual([["3", "4", "5", "6", "7", "8"], null, null]);
    expect([shown().open.id, shown().open.jump, shown().open.linked]).toEqual([7, true, true]);
  });

  test("a linked message that never comes is said not to have loaded, and the chat is there all the same", async () => {
    for (const [path, there] of [["/bots/chief?message=900", [3, 4, 5, 6]], ["/bots/chief?message=6", [3, 4, 5, 7]]] as const) { // a wrong id, and one deleted since
      fromDevice(path);
      const el = draw();
      flushSync(() => come(last(), there.map((id) => msg(id))));
      flushSync(() => {});
      expect([path, ids(), shown().updating, el.querySelector<HTMLElement>("[data-jump]")?.dataset.jump]).toEqual([path, [...there], undefined, "failed"]);
      flushSync(() => root?.unmount());
      root = null;
      engine.stop();
    }
  });

  test("a reader who scrolled up in the copy is not moved: the line shows where new messages begin", () => {
    save(thread([3, 4, 5]));
    begin();
    engine.placed(TH, { end: false, key: "m-4", top: 0, id: 4 }, true);
    come(last(), [3, 4, 5, 6].map((id) => msg(id)), 6);
    expect(ids()).toEqual([3, 4, 5, 6]);
    expect([shown().open.id, shown().open.jump]).toEqual([6, false]);
  });

  test("nor is one who sent something or went to its end: they stay at the end", () => {
    save(thread([80, 81]));
    session.write("scroll", [[TH, { end: false, key: "m-30", top: 0, id: 30 }]]);
    begin();
    const el = draw();
    const box = el.querySelector("textarea") as HTMLTextAreaElement;
    box.value = "On my way";
    flushSync(() => el.querySelector("form")?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    expect(engine.store.get().outbox).toHaveLength(1);
    flushSync(() => come(last(), [81, 82].map((id) => msg(id)), 82));
    expect([ids(), shown().open.id, shown().open.jump, shown().open.back]).toEqual([[81, 82], 82, false, undefined]);
    expect(engine.places.get(TH)).toEqual({ end: true });
  });

  test("nor when much came since: what lies between is loaded first, and rows keep their keys", async () => {
    save(thread([3, 4, 5]));
    begin();
    engine.placed(TH, { end: false, key: "m-4", top: 0, id: 4 }, true);
    come(last(), [80, 81].map((id) => msg(id)), 81);
    expect([ids(), shown().updating]).toEqual([[3, 4, 5], true]);
    expect(reads()).toEqual([]);
    expect(last().url).toContain("before_event_id=80&after_event_id=3");
    come(last(), [4, 5, 40].map((id) => msg(id)), 81);
    await settle();
    expect(ids()).toEqual([4, 5, 40, 80, 81]);
    expect([shown().open.id, shown().open.jump, shown().pagedBefore]).toEqual([81, false, 0]);
    expect(reads()).toHaveLength(1);
  });

  test("a place left further back than the copy goes is kept, and gone to once it is loaded", async () => {
    save(thread([80, 81]));
    const place = { end: false as const, key: "m-30", top: 0, id: 30 };
    session.write("scroll", [[TH, place]]);
    begin();
    engine.placed(TH, { end: true }, false); // the copy opened at its end
    expect(engine.places.get(TH)).toEqual(place);
    come(last(), [80, 81].map((id) => msg(id)));
    expect(last().url).toContain("before_event_id=80&after_event_id=29");
    come(last(), [30, 31].map((id) => msg(id)));
    await settle();
    expect([ids(), shown().open.back, shown().open.id, engine.places.get(TH)]).toEqual([[30, 31, 80, 81], true, 0, place]);
  });

  test("a message sent meanwhile shows throughout, and once", async () => {
    save(thread([3, 4]));
    begin();
    const el = draw();
    await engine.send("chief", TH, "Sent early", []);
    const { clientId } = engine.store.get().outbox[0] ?? { clientId: "" };
    last().emit("message", msg(4));
    last().emit("message", msg(9, { role: "user", fromOwner: true, clientMessageId: clientId, html: "<p>Sent early</p>" }));
    await settle();
    const rows = (): number => [...el.querySelectorAll("article")].filter((a) => a.textContent?.includes("Sent early")).length;
    expect([rows(), engine.store.get().outbox.length]).toEqual([1, 1]);
    flushSync(() => last().emit("ready", state()));
    expect([rows(), engine.store.get().outbox.length, ids()]).toEqual([1, 0, [4, 9]]);
  });

  test("one sent from an old window counts as arrived with the newest messages that replace it", async () => {
    begin("/bots/chief?message=4");
    come(last(), [80, 81].map((id) => msg(id)));
    expect(last().url).toContain("around_event_id=4");
    last().emit("history", { firstId: 1, lastId: 81, unreadId: 0 });
    for (const id of [3, 4, 5]) last().emit("message", msg(id));
    last().emit("ready", state());
    await settle();
    expect([ids(), shown().windowed]).toEqual([[3, 4, 5], true]);
    await engine.send("chief", TH, "Sent from there", []);
    const { clientId } = engine.store.get().outbox[0] ?? { clientId: "" };
    come(last(), [msg(81), msg(82, { role: "user", fromOwner: true, clientMessageId: clientId })]);
    expect([ids(), engine.store.get().outbox.length]).toEqual([[81, 82], 0]);
  });

  test("a goal picked to answer stays picked: the copy does not say what waits", () => {
    save(thread([3, 4]));
    begin();
    engine.answering(TH, { id: "g1", threadId: TH, title: "Plan" });
    expect(answerTo(engine.store.get(), TH)?.id).toBe("g1");
  });

  test("a copy of another account or bot, or after a sign-out, is not shown", async () => {
    save(thread([3]), "2");
    begin();
    expect(ids()).toEqual([]);
    engine.stop();
    save(thread([3]), "1", "scout");
    begin();
    expect(ids()).toEqual([]);
    engine.stop();
    save(thread([3]));
    begin("/bots");
    await clearOfflineData();
    engine.router.go({ bot: "chief" });
    expect(ids()).toEqual([]);
  });

  test("the header says Updating… over the copy, with the box ready, and never Loading…", () => {
    save(thread([3, 4]));
    begin();
    const el = draw();
    const status = (): string => el.querySelector("[data-status]")?.textContent ?? "";
    expect(status()).toBe("Updating…");
    expect(el.textContent).toContain("Words 4");
    expect(el.textContent).not.toContain("Loading…");
    expect(el.querySelector("textarea")?.disabled).toBe(false);
    flushSync(() => come(last(), [msg(3), msg(4)], 0, 3));
    expect(status()).toBe("example-model");
  });

  // What versions before this one saved, and what no version should have: a chat opens from the first and never fails over either.
  const oldThread = {
    ready: true,
    messages: [
      { id: 2, threadId: TH, role: "bot", createdAt: "2024-01-02T09:59:00Z" }, // no rendered words: it and what is before it are left out
      { id: 3, threadId: TH, role: "user", html: "<p>Old question</p>", createdAt: "2024-01-02T10:00:00Z" },
      { id: 4, threadId: TH, role: "bot", html: "<p>Old answer</p>", createdAt: "2024-01-02T10:01:00Z", cards: [null, { id: "c1" }] },
    ],
  };

  test("a chat opens from a copy saved in an older format, and goes on from it", () => {
    local.write("cache:meta", { accountId: "1", roster: [{ id: "chief", slug: "chief" }], threads: [{ threadId: TH, botId: "chief" }] });
    local.write(`cache:thread:${TH}`, oldThread);
    begin();
    const el = draw();
    expect(el.querySelector("[data-status]")?.textContent).toBe("Updating…");
    expect([...el.querySelectorAll("article")].map((a) => a.querySelector(".prose")?.textContent)).toEqual(["Old question", "Old answer"]);
    expect(el.querySelectorAll("article")[0]?.getAttribute("data-from")).toBe(null); // the owner's own
    flushSync(() => come(last(), [3, 4, 5].map((id) => msg(id)), 5));
    expect([ids(), shown().updating]).toEqual([[3, 4, 5], undefined]);
    expect(el.textContent).toContain("Words 5");
    engine.stop(); // saves it in today's format
    expect(new OfflineCache(local).loadThread("1", "chief", TH)?.messages).toHaveLength(3);
  });

  test("an unusable copy is as none: the chat loads, and nothing fails", () => {
    const meta = { accountId: "1", savedAt: "", roster: [], threads: [{ threadId: TH, botId: "chief" }] };
    for (const [m, t] of [
      [meta, null], [meta, "words"], [meta, []], [meta, { messages: null }], [meta, { messages: [null, 7, { id: "3" }] }], [meta, { ...oldThread, messages: oldThread.messages.slice(0, 1) }],
      [{ ...meta, threads: undefined }, oldThread], [{ ...meta, threads: [null, 3, {}] }, oldThread], [{ ...meta, roster: undefined }, oldThread], ["words", oldThread], [[], oldThread],
    ]) {
      local = memory();
      local.write("cache:meta", m);
      local.write(`cache:thread:${TH}`, t);
      begin();
      expect(ids()).toEqual([]);
      come(last(), [msg(5)]);
      expect(ids()).toEqual([5]);
      engine.stop();
      expect(new OfflineCache(local).load()?.threads[TH]?.messages).toHaveLength(1);
    }
  });

  test("offline, bots and chats saved in an older format open too", () => {
    local.write("cache:meta", { accountId: "1", roster: [null, { id: "chief", slug: "chief", name: "Chief", defaultThreadId: TH }], threads: [{ threadId: TH, botId: "chief" }] });
    local.write(`cache:thread:${TH}`, oldThread);
    const snap = new OfflineCache(local).load();
    expect(snap?.roster.map((b) => [b.name, b.label, b.unread])).toEqual([["Chief", "Idle", 0]]);
    const t = snap?.threads[TH];
    expect([t?.ready, t?.windowed, t?.open.id, t?.messages.map((m) => [m.id, m.sender, m.cards])]).toEqual([false, false, 0, [[3, "", []], [4, "", []]]]);
  });

  const card = (id: string, over: Record<string, unknown> = {}): BotStreamCard =>
    ({ id, server: "intelligence", resourceUri: "ui://intelligence/review", toolName: "show_agent_token", appUrl: "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview", structuredContent: { id, ...over } });
  const frame = (el: HTMLElement, id: string): HTMLIFrameElement => el.querySelector(`[data-card-id="${id}"] iframe`) as HTMLIFrameElement;
  const usable = (f: HTMLIFrameElement): boolean => f.isConnected && f.closest("[inert]") === null;

  test("in a saved copy no card and no Stop can be used; what the stream brings replaces the cards, and then they can", async () => {
    save(thread([3], {
      messages: [msg(3, { cards: [card("open", { embedURL: "old" }), card("answered", { embedURL: "old" })] })],
      turns: [turn("t1", "running")], live: { t1: doing("t1", "Running tests") }, bot: state({ activeTurnId: "t1", workingThreads: [TH] }),
    }));
    begin();
    const el = draw();
    const old = [frame(el, "open"), frame(el, "answered")];
    expect(old.map(usable)).toEqual([false, false]);
    expect(el.querySelector("[data-live-status], [data-live-stop], [aria-label=Stop]")).toBe(null);
    await engine.stopTurn("chief", TH);
    expect(posts.filter((p) => p.url.endsWith("/cancel"))).toEqual([]);
    // the box is not part of that
    expect(el.querySelector("textarea")?.closest("[inert]")).toBe(null);
    // still held while the stream is only on its way
    flushSync(() => last().emit("message", msg(3, { cards: [card("open", { embedURL: "new" })] })));
    expect(old.map(usable)).toEqual([false, false]);
    flushSync(() => {
      last().emit("turns", { turns: [turn("t1", "running")] });
      last().emit("activity", doing("t1", "Running tests"));
      last().emit("ready", state({ activeTurnId: "t1" }));
    });
    // the frames that had the copy's data are gone, not only enabled
    expect(old.map((f) => f.isConnected)).toEqual([false, false]);
    expect(usable(frame(el, "open"))).toBe(true);
    expect(el.querySelector("[data-live-status]")).not.toBe(null);
    await engine.stopTurn("chief", TH);
    expect(posts.filter((p) => p.url.endsWith("/turns/t1/cancel"))).toHaveLength(1);
  });

  test("a card is drawn anew from what the stream says of it, so an answered one does not come back", () => {
    const sent: unknown[] = [];
    save(thread([3], { messages: [msg(3, { cards: [card("c", { status: "pending", embedURL: "old" })] })] }));
    begin();
    const el = draw();
    const old = frame(el, "c");
    flushSync(() => come(last(), [msg(3, { cards: [card("c", { status: "denied" })] })]));
    const now = frame(el, "c");
    expect([now === old, usable(now)]).toEqual([false, true]);
    const w = { postMessage: (m: unknown) => void sent.push(m) }; // what is in the frame
    Object.defineProperty(now, "contentWindow", { value: w });
    window.dispatchEvent(Object.assign(new Event("message"), { source: w, origin: location.origin, data: { jsonrpc: "2.0", method: "ui/notifications/initialized" } }));
    expect(sent.map((m) => (m as { params: { structuredContent: unknown } }).params.structuredContent)).toEqual([{ id: "c", status: "denied" }]);
  });

  test("the live chat's card has a frame of its own, which it then keeps when it is sent again: what is typed in it stays", () => {
    const cards = (status: string): BotStreamCard[] => [card("c", { status })];
    save(thread([3], { messages: [msg(3, { cards: cards("saved") })] }));
    begin();
    const el = draw();
    const copy = frame(el, "c");
    flushSync(() => come(last(), [msg(3, { cards: cards("asks") })]));
    const live = frame(el, "c");
    expect(live).not.toBe(copy);
    const sent: unknown[] = [];
    const w = { postMessage: (m: unknown) => void sent.push(m) };
    Object.defineProperty(live, "contentWindow", { value: w });
    window.dispatchEvent(Object.assign(new Event("message"), { source: w, origin: location.origin, data: { jsonrpc: "2.0", method: "ui/notifications/initialized" } }));
    engine.reconnect();
    flushSync(() => last().emit("cards", { messageId: 3, cards: cards("asks") }));
    expect([frame(el, "c") === live, sent.length]).toEqual([true, 1]); // nothing new: it is left alone
    flushSync(() => last().emit("cards", { messageId: 3, cards: cards("answered") }));
    expect([frame(el, "c") === live, sent.length]).toEqual([true, 2]);
  });

  test("a copy opened offline, or gone back to with Latest, is held the same way until its stream is ready", async () => {
    const cards = [card("c", { embedURL: "old" })];
    save(thread([80, 81], { messages: [msg(80), msg(81, { cards })] }));
    const snap = new OfflineCache(local).load();
    if (!snap) throw new Error("no copy");
    begin("/bots/chief", snap);
    let el = draw();
    expect(usable(frame(el, "c"))).toBe(false);
    flushSync(() => last().emit("bot", state())); // connected, and no more than that
    expect([engine.store.get().offlineUpdated, usable(frame(el, "c")), el.querySelector("[data-status]")?.textContent]).toEqual(["", false, "Updating…"]);
    flushSync(() => come(last(), [msg(80), msg(81, { cards })]));
    expect(usable(frame(el, "c"))).toBe(true);
    flushSync(() => root?.unmount());
    engine.stop();

    begin("/bots/chief?message=4");
    come(last(), [msg(80), msg(81, { cards })]);
    come(last(), [3, 4].map((id) => msg(id)));
    last().emit("ready", state());
    await settle();
    engine.store.set({ threads: { ...engine.store.get().threads, [TH]: { ...shown(), messages: [msg(4)], windowed: true, lastId: 81 } } });
    el = draw();
    flushSync(() => engine.jumpToLatest("chief", TH));
    expect([ids(), shown().updating, usable(frame(el, "c"))]).toEqual([[80, 81], true, false]);
    expect(last().url).toBe(`/api/bots/chief/stream?thread=${TH}`);
    flushSync(() => come(last(), [msg(80), msg(81, { cards })]));
    expect([shown().updating, usable(frame(el, "c")), shown().open.toEnd]).toEqual([undefined, true, true]);
  });

  // going to a message, or to the end, while answers are slow or fail
  const around = (id: number): FakeEventSource[] => FakeEventSource.sources.filter((x) => x.url.includes(`around_event_id=${id}`));
  const page = (es: FakeEventSource | undefined, of: number[]): void => {
    es?.emit("history", { firstId: 1, lastId: 90, unreadId: 0 });
    for (const id of of) es?.emit("message", msg(id));
    es?.emit("ready", { at: 1 });
  };
  const tail = [80, 81, 90].map((id) => msg(id));
  const wait = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));

  test("Latest, tapped while a link's chat is still coming, is not undone by the link", async () => {
    begin();
    come(last(), tail);
    engine.router.go({ bot: "scout" });
    engine.router.go({ bot: "chief", message: 80 }); // it is in the chat kept, whose stream is slow
    engine.jumpToLatest("chief", TH);
    come(last(), []);
    await settle();
    expect([shown().open.linked ?? false, ids()]).toEqual([false, [80, 81, 90]]);
  });

  test("nor is Latest from an old window, which shows the saved copy first", async () => {
    save(thread([80, 81]));
    begin();
    come(last(), tail);
    engine.store.set({ threads: { ...engine.store.get().threads, [TH]: { ...shown(), messages: [msg(4), msg(5)], windowed: true } } });
    engine.router.go({ bot: "scout" });
    engine.router.go({ bot: "chief", message: 4 });
    engine.jumpToLatest("chief", TH);
    expect(shown().updating).toBe(true);
    come(last(), tail);
    await settle();
    expect([around(4).length, ids(), shown().open.toEnd]).toEqual([0, [80, 81, 90], true]);
  });

  test("Latest, tapped while a message further back is loading, wins over it", async () => {
    begin();
    come(last(), tail);
    engine.router.go({ bot: "chief", message: 4 });
    engine.jumpToLatest("chief", TH);
    page(around(4)[0], [3, 4, 5]);
    await settle();
    expect(ids()).toEqual([80, 81, 90]);
  });

  test("of two messages tapped, the last one shows, whichever is answered first", async () => {
    begin();
    come(last(), tail);
    engine.router.go({ bot: "chief", message: 4 });
    engine.router.go({ bot: "chief", message: 40 });
    page(around(40)[0], [39, 40, 41]);
    await settle();
    page(around(4)[0], [3, 4, 5]);
    await settle();
    expect([ids(), shown().open.id]).toEqual([[39, 40, 41], 40]);
  });

  // the older of two taps ends either way, while the newer one waits for the chat's own stream
  const ended: [string, (es: FakeEventSource | undefined) => Promise<void>][] = [
    ["answered", async (es) => { page(es, [3, 4, 5]); await settle(); }],
    ["failed", async (es) => {
      const now = Date.now;
      Date.now = () => now() + 20_000;
      try { es?.onerror?.(); await settle(); } finally { Date.now = now; }
    }],
  ];
  /** drop loses the chat's stream, which connects again by itself. */
  const drop = async (): Promise<void> => {
    FakeEventSource.sources.findLast((x) => x.url.includes(`stream?thread=${TH}`) && !x.url.includes("around"))?.onerror?.();
    await wait(400);
  };

  for (const [how, end] of ended) {
    test(`a message newer than all here, tapped while an older one is loading, is gone to when that one has ${how}`, async () => {
      begin();
      come(last(), tail);
      engine.router.go({ bot: "chief", message: 4 });
      engine.router.go({ bot: "chief", message: 95 });
      const live = last();
      await end(around(4)[0]);
      expect([ids(), engine.store.get().jump]).toEqual([[80, 81, 90], { threadId: TH, id: 95, failed: false }]);
      come(live, [msg(95)]);
      await settle();
      expect([ids(), shown().open.id, engine.store.get().jump]).toEqual([[80, 81, 90, 95], 95, null]);
    });

    test(`one tapped while the chat connects again is gone to, when the one before has ${how}`, async () => {
      begin();
      come(last(), tail);
      engine.router.go({ bot: "chief", message: 4 });
      await drop();
      const live = last();
      engine.router.go({ bot: "chief", message: 40 });
      await end(around(4)[0]);
      expect([ids(), engine.store.get().jump]).toEqual([[80, 81, 90], { threadId: TH, id: 40, failed: false }]);
      come(live, []);
      page(around(40)[0], [39, 40, 41]);
      await settle();
      expect([ids(), shown().open.id, engine.store.get().jump]).toEqual([[39, 40, 41], 40, null]);
    });

    test(`a chat still held back for its first message shows, at a newer one tapped, when the first has ${how}`, async () => {
      begin("/bots/chief?message=4");
      come(last(), tail);
      expect(ids()).toEqual([]);
      engine.router.go({ bot: "chief", message: 95 });
      const live = last();
      await end(around(4)[0]);
      expect(ids()).toEqual([]); // the newer one is still on its way
      come(live, [...tail, msg(95)]);
      await settle();
      expect([ids(), shown().open.id, engine.store.get().jump]).toEqual([[80, 81, 90, 95], 95, null]);
    });

    test(`a notification of the open chat, tapped while a message is loading, shows what is new when that one has ${how}`, async () => {
      const worker = document.createElement("div"); // stands in for the service worker
      Object.defineProperty(navigator, "serviceWorker", { configurable: true, value: worker });
      begin("/bots/chief?message=4"); // held back until it is here
      come(last(), tail, 90);
      worker.dispatchEvent(Object.assign(new Event("message"), { data: { type: "open", path: "/bots/chief" }, ports: [] }));
      await end(around(4)[0]);
      expect([ids(), shown().open.id, shown().open.linked ?? false, engine.store.get().jump]).toEqual([[80, 81, 90], 90, false, null]);
    });
  }

  test("a message tapped just after Latest is gone to, once the end is here", async () => {
    begin("/bots/chief?message=4");
    come(last(), tail);
    page(around(4)[0], [3, 4, 5]);
    await settle();
    engine.jumpToLatest("chief", TH); // nothing is saved: the old window stays until the end is here
    engine.router.go({ bot: "chief", message: 40 });
    come(last(), tail);
    page(around(40)[0], [39, 40, 41]);
    await settle();
    expect([ids(), shown().open.id]).toEqual([[39, 40, 41], 40]);
  });

  test("a message that is slow to come says so; one that does not come says that, and can be tried again", async () => {
    begin();
    come(last(), tail);
    const el = draw();
    const says = (): string | undefined => el.querySelector<HTMLElement>("[data-jump]")?.dataset.jump;
    flushSync(() => engine.router.go({ bot: "chief", message: 4 }));
    expect(says()).toBe(undefined); // a quick one says nothing
    await wait(400);
    flushSync(() => {});
    expect(says()).toBe("loading");
    around(4)[0]?.onerror?.();
    await wait(600); // it asks once more by itself: a phone that changes networks drops what it was asking
    expect([around(4).length, says()]).toEqual([2, "loading"]);
    around(4)[1]?.onerror?.();
    await settle();
    flushSync(() => {});
    expect([says(), ids()]).toEqual(["failed", [80, 81, 90]]);
    flushSync(() => el.querySelector<HTMLButtonElement>("[data-jump] button")?.click());
    expect(around(4)).toHaveLength(3);
    page(around(4)[2], [3, 4, 5]);
    await settle();
    flushSync(() => {});
    expect([says(), ids(), shown().open.id]).toEqual([undefined, [3, 4, 5], 4]);
  });

  test("one that has not come in all its time is not waited for a second time before it says so", async () => {
    begin();
    come(last(), tail);
    engine.router.go({ bot: "chief", message: 4 });
    const now = Date.now;
    Date.now = () => now() + 20_000;
    try {
      around(4)[0]?.onerror?.();
      await settle();
      expect([around(4).length, engine.store.get().jump?.failed]).toEqual([1, true]);
    } finally {
      Date.now = now;
    }
  });

  test("a chat opened at a message that does not come shows its newest, and says that it did not", async () => {
    begin("/bots/chief?message=4");
    const el = draw();
    flushSync(() => come(last(), tail));
    expect(ids()).toEqual([]);
    around(4)[0]?.onerror?.();
    await wait(600);
    around(4)[1]?.onerror?.();
    await settle();
    flushSync(() => {});
    expect([ids(), shown().open.linked ?? false, el.querySelector<HTMLElement>("[data-jump]")?.dataset.jump]).toEqual([[80, 81, 90], false, "failed"]);
    flushSync(() => engine.router.go({ bot: "scout" }));
    expect(engine.store.get().jump).toBe(null); // it goes with the chat
  });

  test("a new message that comes while a link's older one is loading does not end the way there", async () => {
    begin("/bots/chief?message=4");
    come(last(), tail, 90);
    // the chat's own stream goes on, and what is unread is in it
    const live = FakeEventSource.sources.findLast((x) => x.url.includes(`stream?thread=${TH}`) && !x.url.includes("around"));
    live?.emit("message", msg(91));
    expect(engine.store.get().jump).toEqual({ threadId: TH, id: 4, failed: false });
    page(around(4)[0], [3, 4, 5]);
    await settle();
    expect([ids(), shown().open.id, engine.store.get().jump]).toEqual([[3, 4, 5], 4, null]);
  });

  // An old part of the chat, opened by a link to message 4, with a live card in it that someone types in.
  // leave is how they go to the newest messages; the chat then has the card still.
  for (const copy of [true, false]) {
    for (const [how, leave] of [
      ["Latest", (el) => el.querySelector<HTMLButtonElement>("[data-to-end]")?.click()],
      ["a message sent", () => void engine.send("chief", TH, "Sent from there", [])],
      ["a message the card sends", (_, say) => say({ jsonrpc: "2.0", id: 1, method: "ui/message", params: { text: "Sent from the card" } })],
    ] as [string, (el: HTMLElement, say: (data: unknown) => void) => void][]) {
      test(`a card someone types in keeps its frame on leaving an old part of the chat by ${how}, ${copy ? "with" : "without"} a saved copy`, async () => {
        const asks = (over: Record<string, unknown> = {}): BotStreamMessage => msg(5, { turnId: "t-old", cards: [card("c", { status: "asks", ...over })] });
        // the copy is from before the card came
        if (copy) save(thread([], { messages: [msg(4), msg(5, { turnId: "t-old" }), msg(6), msg(7)] }));
        begin("/bots/chief?message=4");
        come(last(), [7, 8].map((id) => msg(id)));
        last().emit("history", { firstId: 1, lastId: 8, unreadId: 0 });
        for (const m of [msg(3), msg(4), asks(), msg(6)]) last().emit("message", m);
        last().emit("ready", state());
        await settle();
        expect([ids(), shown().windowed]).toEqual([[3, 4, 5, 6], true]);
        const el = draw();
        const live = frame(el, "c");
        expect(usable(live)).toBe(true);
        const told: { method?: string }[] = [];
        const w = { postMessage: (m: { method?: string }) => void told.push(m) };
        Object.defineProperty(live, "contentWindow", { value: w });
        const say = (data: unknown): void => void window.dispatchEvent(Object.assign(new Event("message"), { source: w, origin: location.origin, data }));
        say({ jsonrpc: "2.0", method: "ui/notifications/initialized" });
        const results = (): number => told.filter((m) => m.method === "ui/notifications/tool-result").length;

        flushSync(() => leave(el, say));
        expect(shown().updating).toBe(copy ? true : undefined);
        expect([frame(el, "c") === live, live.isConnected, usable(live), results()]).toEqual([true, true, !copy, 1]); // held while the copy shows, as every card in one
        flushSync(() => come(last(), [msg(4), asks(), msg(6), msg(7), msg(8)]));
        expect([ids(), shown().windowed, shown().updating]).toEqual([[4, 5, 6, 7, 8], false, undefined]);
        expect([frame(el, "c") === live, usable(live), results()]).toEqual([true, true, 1]);
        // and it still hears what changes
        flushSync(() => last().emit("cards", { messageId: 5, cards: [card("c", { status: "answered" })] }));
        expect([frame(el, "c") === live, results()]).toEqual([true, 2]);
      });
    }
  }

  const post = (id: string, over: Partial<BotStreamPost> = {}): BotStreamPost => ({ id, messageId: 0, reason: "decision", status: "posted", title: id, about: [{ id: 1, threadId: "th-back", text: "Where" }], ...over });

  test("what waits for a decision in a saved copy cannot be answered or dismissed there; the live chat says what still can", async () => {
    save(thread([3, 4], { messages: [msg(3, { post: post("place") }), msg(4, { post: post("van", { reason: "urgent" }) })] }));
    begin();
    const el = draw();
    const buttons = (): [string, boolean][] => [...el.querySelectorAll<HTMLButtonElement>("[data-post] button:not(.copy-message)")].map((b) => [b.textContent ?? "", b.disabled]);
    expect(buttons()).toEqual([["Answer", true], ["Dismiss", true], ["Reply", true]]);
    for (const b of el.querySelectorAll<HTMLButtonElement>("[data-post] button:not(.copy-message)")) flushSync(() => b.click());
    await settle();
    expect([posts.filter((p) => p.url.includes("/posts/")), engine.store.get().answering]).toEqual([[], {}]);
    flushSync(() => {
      for (const m of [msg(3, { post: post("place", { status: "answered" }) }), msg(4, { post: post("van", { reason: "urgent" }) })]) last().emit("message", m);
      last().emit("ready", state({ ownerMain: true, posts: [post("place", { status: "answered" }), post("van", { reason: "urgent" })] }));
    });
    expect(buttons()).toEqual([["Reply", false]]);
    flushSync(() => el.querySelector<HTMLButtonElement>("[data-post=urgent] button")?.click());
    expect(answerTo(engine.store.get(), TH)?.id).toBe("van");
  });

  test("a request that a saved post is about cannot be read, approved, refused or replied to there; in the live chat it can", async () => {
    const id = (n: number): string => `11111111-1111-4111-8111-11111111111${n}`;
    const row = (n: number, action: string): NeedsYouRow => ({ kind: "proposal", id: id(n), botId: "chief", threadId: "", asker: "Chief", text: `Print sign ${n}`, action, revision: 1,
      askedAt: "2026-01-02T03:04:05Z", older: false, waiting: 0, link: "", adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false,
      postId: `p${n}`, postBotName: "Chief", postText: "The old ones faded.", postRequestId: id(n),
      askerKind: "bot", askerVerified: true, askerRunId: "", askerHost: "", askerClaimed: "", reason: "", operation: "run", groupKey: "", groupCount: 1, botUpdate: null });
    const about = (n: number): BotStreamPost => post(`p${n}`, { request: { kind: "proposal", id: id(n) } });
    const messages = [msg(3, { post: about(1) }), msg(4, { post: about(2) }), msg(5, { post: about(3) })];
    save(thread([3, 4, 5], { messages }));
    begin();
    engine.store.set({ needs: { items: [row(1, "decide"), row(2, "preview")], total: 2, recent: 2 } });
    const el = draw();
    const buttons = (): [string, boolean][] => [...el.querySelectorAll<HTMLButtonElement>("[data-post] button:not(.copy-message)")].map((b) => [b.textContent ?? "", b.disabled]);
    const shownButtons = (disabled: boolean): [string, boolean][] => ["Approve", "Not now", "Reply", "Read", "Reply", "Reply"].map((label) => [label, disabled]);
    expect(buttons()).toEqual(shownButtons(true));
    for (const b of el.querySelectorAll<HTMLButtonElement>("[data-post] button:not(.copy-message)")) flushSync(() => b.click());
    await settle();
    expect([posts.filter((p) => p.url.includes("workflow-proposals")), engine.store.get().answering, el.querySelector("[data-whole]")]).toEqual([[], {}, null]);
    flushSync(() => {
      for (const m of messages) last().emit("message", m);
      last().emit("ready", state({ ownerMain: true, posts: [about(1), about(2), about(3)] }));
    });
    expect(buttons()).toEqual(shownButtons(false));
  });

  test("a post saved in another format is left out, or shown with what it has", () => {
    const odd = [null, "words", {}, { id: "p" }, { ...post("p"), about: null }, { ...post("p"), about: [null, { id: 1 }], asked: "words", request: { kind: "proposal" } }];
    save(thread([1], { messages: odd.map((p, i) => msg(i + 1, { post: p as BotStreamPost, copyOf: p as unknown as BotStreamRef })), bot: state({ ownerMain: true, posts: odd as BotStreamPost[] }) }));
    begin();
    const el = draw();
    expect(el.querySelectorAll("article")).toHaveLength(odd.length);
    expect(el.querySelectorAll("[data-post]")).toHaveLength(2);
  });

  test("work in the background has its one line under the header, beside this chat's own step, and none over a saved copy", () => {
    const background = { threadId: "th-back", working: 1, queued: 0, doing: "Morning sweep" };
    save(thread([3], { bot: state({ ownerMain: true, background }) }));
    begin();
    const el = draw();
    const lines = (): string[] => [...el.querySelectorAll("[data-background-line]")].map((x) => x.textContent ?? "");
    const status = (): string => el.querySelector("[data-status]")?.textContent ?? "";
    expect([lines(), status()]).toEqual([[], "Updating…"]);
    flushSync(() => {
      last().emit("message", msg(3));
      last().emit("ready", state({ ownerMain: true, background, workingThreads: ["th-back"] }));
    });
    expect([lines(), status()]).toEqual([["Working in the backgroundMorning sweep"], "example-model"]);
    flushSync(() => {
      last().emit("turns", { turns: [turn("t1", "running")] });
      last().emit("activity", doing("t1", "Running tests"));
    });
    expect([lines().length, status()]).toEqual([1, "Running tests"]);
  });

  test("a turn at work: its step in the header opens what it did, with Stop, and goes with the turn", async () => {
    begin();
    const el = draw();
    flushSync(() => {
      last().emit("turns", { turns: [turn("t1", "running")] });
      last().emit("activity", doing("t1", "Searching messages", ["Reading a skill", "Searching messages"]));
      come(last(), [msg(1)]);
    });
    const button = (): HTMLButtonElement | null => el.querySelector("[data-live-status]");
    const log = (): Element | null => el.querySelector("[data-live-log]");
    expect(el.querySelector("[data-status]")?.textContent).toBe("Searching messages");
    expect(button()?.getAttribute("aria-label")).toBe("Live activity: Searching messages");
    expect(log()).toBe(null);
    flushSync(() => button()?.click());
    expect(button()?.getAttribute("aria-expanded")).toBe("true");
    expect([...(log()?.querySelectorAll("li") ?? [])].map((li) => li.textContent)).toEqual(["Reading a skill", "Searching messages"]);
    flushSync(() => last().emit("activity", doing("t1", "Running tests", ["Reading a skill", "Searching messages", "Running tests"])));
    expect(log()?.querySelectorAll("li")).toHaveLength(3);
    flushSync(() => document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" })));
    expect(log()).toBe(null);
    flushSync(() => button()?.click());
    flushSync(() => log()?.querySelector<HTMLButtonElement>("[data-live-stop]")?.click());
    await settle();
    expect(posts.some((p) => p.url === "/api/bots/chief/turns/t1/cancel")).toBe(true);
    flushSync(() => last().emit("turns", { turns: [turn("t1", "canceled")] }));
    expect([button(), log()]).toEqual([null, null]);
    expect(el.querySelector("[data-status]")?.textContent).toBe("example-model");
  });
});

import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { BotRosterRow, BotStreamMessage, BotStreamState } from "./api/types.gen.ts";
import { Ahead } from "./bots_next/ahead.ts";
import { emptyThread, type ThreadState } from "./bots_next/chatstate.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { OfflineCache } from "./bots_next/offline_cache.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

const msg = (id: number, threadId: string, size = 10): BotStreamMessage =>
  ({ id, threadId, role: "bot", originClass: "bot", html: "x".repeat(size), body: "", turnId: "", createdAt: "2024-01-02T10:00:00Z", rev: `r${id}` }) as BotStreamMessage;
const chat = (messages: BotStreamMessage[]): ThreadState => ({ ...emptyThread(), ready: true, messages });
const bot = (id: string, over: Partial<BotRosterRow> = {}): BotRosterRow =>
  ({ id, slug: id, name: id, status: "active", archived: false, defaultThreadId: `t-${id}`, lastMessageAt: "2024-01-02T10:00:00Z", ...over }) as BotRosterRow;
const T = "2024-01-02T10:00:00Z";

function memory(): KeyValue & { data: Map<string, string> } {
  const data = new Map<string, string>();
  return {
    data,
    read: <T,>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void (v === null ? data.delete(k) : data.set(k, JSON.stringify(v))),
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

describe("a chat saved ahead", () => {
  const cacheOf = (opts = {}): OfflineCache => new OfflineCache(memory(), { maxBytes: 9000, maxThreads: 3, now: () => 5, ...opts });

  test("takes its share of the room, with its newest messages, and no other chat's place", () => {
    const cache = cacheOf();
    const many = chat(Array.from({ length: 30 }, (_, i) => msg(i + 1, "t-a", 200)));
    expect(cache.saveAhead("1", "a", "t-a", many, T)).toBe(true);
    const ids = cache.loadThread("1", "a", "t-a")?.messages.map((m) => m.id) ?? [];
    expect([ids.length > 2 && ids.length < 15, ids.at(-1), ids[0]]).toEqual([true, 30, 31 - ids.length]);
    expect(cache.lacks("1", "t-a", T)).toBe(false);
    expect(cache.lacks("1", "t-a", "2024-01-03T10:00:00Z")).toBe(true);
    for (const id of ["b", "c"]) expect(cache.saveAhead("1", id, `t-${id}`, chat([msg(1, `t-${id}`)]), T)).toBe(true);
    // full: a fourth is not even asked for
    expect([cache.lacks("1", "t-d", T), cache.saveAhead("1", "d", "t-d", chat([msg(1, "t-d")]), T)]).toEqual([false, false]);
    // but one the reader opens takes the place of one of these, never of one they opened
    cache.saveThread("1", "d", "t-d", chat([msg(1, "t-d")]), T);
    cache.saveThread("1", "e", "t-e", chat([msg(1, "t-e")]), T);
    const has = ["a", "b", "c", "d", "e"].filter((id) => cache.loadThread("1", id, `t-${id}`));
    expect([has.length, has.slice(-2)]).toEqual([3, ["d", "e"]]);
  });

  test("is none of another account's, nor one with a message that is too large", () => {
    const cache = cacheOf();
    cache.saveThread("1", "a", "t-a", chat([msg(1, "t-a")]), T);
    expect(cache.saveAhead("2", "b", "t-b", chat([msg(1, "t-b")]), T)).toBe(false);
    expect(cache.saveAhead("1", "b", "t-b", chat([msg(1, "t-b", 5000)]), T)).toBe(false);
    expect(cache.loadThread("1", "a", "t-a")?.messages.length).toBe(1);
  });

  test("a newer thread can replace an older prefetch, never a chat the reader opened", () => {
    const cache = cacheOf({ maxThreads: 2 });
    cache.saveThread("1", "a", "main", chat([msg(1, "main")]), T);
    cache.saveAhead("1", "b", "old", chat([msg(2, "old")]), T);
    const newer = "2024-01-04T10:00:00Z";
    expect(cache.lacks("1", "topic", newer)).toBe(true);
    expect(cache.saveAhead("1", "b", "topic", chat([msg(3, "topic")]), newer)).toBe(true);
    expect(Object.keys(cache.load()!.threads).sort()).toEqual(["main", "topic"]);
    expect(cache.lacks("1", "old", T)).toBe(false);
    cache.saveThread("1", "b", "topic", chat([msg(3, "topic")]), newer);
    expect(cache.lacks("1", "more", "2024-01-05T10:00:00Z")).toBe(false);
  });

  test("keeps at most fifteen chats and one and a half megabytes, including multi-byte text", () => {
    const store = memory();
    const cache = new OfflineCache(store);
    for (let i = 0; i < 18; i++) {
      const id = "t" + i;
      const messages = Array.from({ length: 20 }, (_, n) => ({ ...msg(n + 1, id), body: "雪".repeat(4000) }));
      cache.saveAhead("1", "a", id, chat(messages), new Date(Date.parse(T) + i * 1000).toISOString());
    }
    const keys = store.keys("cache:thread:");
    expect(keys.length).toBe(15);
    const bytes = keys.reduce((sum, k) => sum + new TextEncoder().encode(store.data.get(k)).length, 0);
    expect(bytes <= 1_500_000).toBe(true);
  });
});

describe("saving ahead", () => {
  const realES = globalThis.EventSource;
  let dom: DomEnv;
  let cache: OfflineCache;
  let bots: BotRosterRow[];
  let open: string;
  let free: boolean;
  let account: string;
  let ahead: Ahead;
  let recent: string[][];
  let requests: string[];
  const asked = (): string[] => FakeEventSource.sources.map((s) => s.url);
  const last = (): FakeEventSource => FakeEventSource.sources.at(-1) as FakeEventSource;
  const wait = (ms = 5): Promise<void> => new Promise((r) => setTimeout(r, ms));
  const answer = async (thread: string, ids: number[]): Promise<void> => {
    for (const id of ids) last().emit("message", msg(id, thread));
    last().emit("ready", { status: "active" } as unknown as BotStreamState);
    await wait();
  };
  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots" });
    recent = [];
    requests = [];
    globalThis.fetch = (async (input: string) => {
      requests.push(String(input));
      return Response.json({ rows: recent });
    }) as typeof fetch;
    FakeEventSource.sources.length = 0;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    cache = new OfflineCache(memory());
    bots = [bot("a"), bot("b"), bot("old", { archived: true }), bot("p", { status: "paused" }), bot("new", { lastMessageAt: null }), bot("c")];
    [open, free, account] = ["t-b", true, "1"];
    ahead = new Ahead({ cache, account: () => account, bots: () => bots, open: () => open, free: () => free });
  });
  afterEach(async () => {
    ahead.close();
    globalThis.EventSource = realES;
    await dom.cleanup();
  });

  test("saves recent topics and goal threads before quieter main chats, without marking anything read", async () => {
    recent = [["b", "topic", "2024-01-04T10:00:00Z"], ["a", "goal", "2024-01-03T10:00:00Z"]];
    ahead.soon(0);
    await wait();
    expect(asked()).toEqual(["/api/bots/b/stream?thread=topic"]);
    await answer("topic", [7]);
    expect(last().url).toBe("/api/bots/a/stream?thread=goal");
    await answer("goal", [6]);
    expect(last().url).toBe("/api/bots/a/stream?thread=t-a");
    expect(cache.loadThread("1", "b", "topic")?.lastId).toBe(7);
    expect(cache.loadThread("1", "a", "goal")?.lastId).toBe(6);
    expect(requests).toEqual(["/api/sql"]);
  });

  test("asks for each active bot's main chat that is missing, one at a time, and once", async () => {
    ahead.soon(0);
    await wait();
    expect(asked()).toEqual(["/api/bots/a/stream?thread=t-a"]);
    await answer("t-a", [1, 2]);
    expect(asked().slice(1)).toEqual(["/api/bots/c/stream?thread=t-c"]);
    await answer("t-c", [3]);
    expect([cache.loadThread("1", "a", "t-a")?.messages.length, cache.loadThread("1", "c", "t-c")?.messages.length, cache.loadThread("1", "b", "t-b")]).toEqual([2, 1, null]);
    expect(FakeEventSource.sources.every((s) => s.closed)).toBe(true);
    ahead.soon(0);
    await wait();
    expect(asked().length).toBe(2);
  });

  test("asks only for what is new of one that is out of date, and not again within a minute", async () => {
    cache.saveAhead("1", "a", "t-a", chat([msg(1, "t-a")]), "2024-01-01T00:00:00Z");
    bots = [bot("a")];
    ahead.soon(0);
    await wait();
    expect(asked()).toEqual(["/api/bots/a/stream?thread=t-a&have=1.r1"]);
    last().emit("kept", { ids: [1] });
    await answer("t-a", [2]);
    expect(cache.loadThread("1", "a", "t-a")?.messages.map((m) => m.id)).toEqual([1, 2]);
    bots = [bot("a", { lastMessageAt: "2024-01-05T00:00:00Z" })];
    ahead.soon(0);
    await wait(20);
    expect(asked().length).toBe(1);
  });

  test("never on a hidden page, before it is known whose it is, or while the reader waits for a chat", async () => {
    const quiet = async (): Promise<void> => {
      ahead.soon(0);
      await wait();
      expect(asked()).toEqual([]);
      expect(requests).toEqual([]);
    };
    account = "";
    await quiet();
    [account, free] = ["1", false];
    await quiet();
    free = true;
    Object.defineProperty(navigator, "connection", { configurable: true, value: { saveData: true } });
    await quiet();
    Object.defineProperty(navigator, "connection", { value: { saveData: false } });
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
    await quiet();
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "visible" });
    ahead.soon(0);
    await wait();
    // it stops at once, keeps nothing of what had come, and starts over later
    last().emit("message", msg(1, "t-a"));
    ahead.hold();
    expect(last().closed).toBe(true);
    await wait();
    expect([asked().length, cache.loadThread("1", "a", "t-a")]).toEqual([1, null]);
    ahead.soon(0);
    await wait();
    expect(asked()).toEqual(["/api/bots/a/stream?thread=t-a", "/api/bots/a/stream?thread=t-a"]);
  });
});

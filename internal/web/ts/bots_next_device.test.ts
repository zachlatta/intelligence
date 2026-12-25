import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { BotRosterRow, BotStreamMessage, BotStreamState } from "./api/types.gen.ts";
import { completeBoot } from "./bots_next/boot.ts";
import { emptyThread } from "./bots_next/chatstate.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { OfflineCache } from "./bots_next/offline_cache.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

// An app opened from the device while the server has yet to say whose page it is (sw.js, bots_next.tsx).

const bot = (id: string): BotRosterRow => ({ id, slug: id, name: id, status: "active", defaultThreadId: `t-${id}` }) as BotRosterRow;
const msg = (id: number): BotStreamMessage => ({ id, threadId: "t-a", role: "bot", originClass: "bot", html: `<p>${id}</p>`, turnId: "", createdAt: "2024-01-02T10:00:00Z" }) as BotStreamMessage;

function memory(entries: [string, unknown][] = []): KeyValue & { data: Map<string, string> } {
  const data = new Map(entries.map(([k, v]) => [k, JSON.stringify(v)]));
  return {
    data,
    read: <T,>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void (v === null ? data.delete(k) : data.set(k, JSON.stringify(v))),
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

describe("an app opened from the device", () => {
  const real = { es: globalThis.EventSource, fetch: globalThis.fetch };
  let dom: DomEnv;
  let engine: Engine;
  let local: KeyValue & { data: Map<string, string> };
  let page: (r: Response | Error) => void; // the server's answer for its page
  let posts: string[];
  const wait = (ms = 5): Promise<void> => new Promise((r) => setTimeout(r, ms));
  const html = (account: string, bots: BotRosterRow[], needs = { items: [], total: 0, recent: 3 }): Response => {
    const { boot } = completeBoot({ version: "v2", account, roster: { bots }, needs, presets: [{ key: "k", label: "l", template: "t", emoji: "e", role: "r" }], dictation: "", pingMs: 60_000 });
    const r = new Response(`<script type="application/json" id="bots-next-data">${JSON.stringify(boot)}</script>`, { headers: { "X-Intelligence-App": "1" } });
    Object.defineProperty(r, "url", { value: "https://example.com/bots" });
    return r;
  };

  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots/a", html: '<body><div id="bots-next"></div></body>' });
    FakeEventSource.sources.length = 0;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    posts = [];
    globalThis.fetch = ((url: string, init?: RequestInit) => {
      if (url === "/bots") return new Promise((resolve, reject) => { page = (r) => (r instanceof Error ? reject(r) : resolve(r)); });
      if (init?.method === "POST" && url.endsWith("/messages")) posts.push(url);
      return Promise.resolve(new Response(JSON.stringify({ columns: [], rows: [], id: 9 }), { headers: { "Content-Type": "application/json" } }));
    }) as unknown as typeof fetch;
    const out = { clientId: "c1", botId: "a", threadId: "t-a", text: "Waiting", body: "Waiting", files: [], status: "waiting", error: "", createdAt: new Date().toISOString(), serverId: 0 };
    local = memory([["out:tab:c1", out], ["draft:tab:t-later", { botId: "later", text: "for a bot made since" }]]);
    const cache = new OfflineCache(local);
    cache.saveRoster("1", [bot("a"), bot("b")]);
    cache.saveThread("1", "a", "t-a", { ...emptyThread(), ready: true, messages: [msg(1), msg(2)] });
    const snap = cache.load({ bot: "a", thread: "" });
    if (!snap) throw new Error("not saved");
    const { boot } = completeBoot({ account: snap.accountId, roster: { bots: snap.roster } });
    engine = new Engine({ boot, offlineSnapshot: snap, online: true, local, session: memory([["tab", "tab"]]) });
    engine.start();
  });
  afterEach(async () => {
    engine.stop();
    [globalThis.EventSource, globalThis.fetch] = [real.es, real.fetch];
    await dom.cleanup();
  });
  const state = () => engine.store.get();
  const chat = (): FakeEventSource => FakeEventSource.sources.find((s) => s.url.startsWith("/api/bots/a/stream")) as FakeEventSource;

  test("shows the chat, says nothing of being offline, and is whole once the server has answered", async () => {
    expect([state().threads["t-a"]?.messages.length, state().threads["t-a"]?.updating, state().offline, state().offlineUpdated]).toEqual([2, true, false, ""]);
    chat().emit("message", msg(3));
    chat().emit("ready", { status: "active" } as unknown as BotStreamState);
    await wait();
    // nothing is sent, saved or dropped before it is known whose it all is
    expect([posts, engine.outbox.all()[0]?.status, engine.drafts.get("t-later")]).toEqual([[], "sending", "for a bot made since"]);
    page(html("1", [bot("a"), bot("later")]));
    await wait(20);
    expect([posts, engine.boot.version, engine.boot.presets.length, state().needs.recent, state().roster.map((b) => b.id)]).toEqual([["/api/bots/a/messages"], "v2", 1, 3, ["a", "later"]]);
    expect(engine.drafts.get("t-later")).toBe("for a bot made since");
    engine.stop();
    expect(new OfflineCache(local).loadThread("1", "a", "t-a")?.messages.map((m) => m.id)).toEqual([3]); // as the stream sent it, not the copy
  });

  test("for another account goes from the page and the device, and nothing is sent or lost", async () => {
    const root = document.getElementById("bots-next");
    FakeEventSource.sources[0]?.emit("roster", { bots: [bot("x")] });
    page(html("2", [bot("x")]));
    await wait(20);
    expect([root?.style.visibility, posts]).toEqual(["hidden", []]);
    expect(engine.outbox.all().map((m) => [m.text, m.status])).toEqual([["Waiting", "waiting"]]);
    engine.stop();
    expect(local.keys("cache:")).toEqual([]);
    expect(local.keys("draft:").length).toBe(1);
  });

  test("a stream that is cut off while the server takes its time does not make it say that it is offline", async () => {
    const real = globalThis.setTimeout;
    const after: number[] = [];
    globalThis.setTimeout = ((fn: () => void, ms = 0) => { after.push(ms); return real(fn, ms >= 4000 && ms < 15_000 ? 1 : ms); }) as unknown as typeof setTimeout;
    try {
      chat().onerror?.();
      FakeEventSource.sources[0]?.onerror?.();
      await new Promise((r) => real(r, 20));
    } finally {
      globalThis.setTimeout = real;
    }
    expect(after).toContain(4000);
    expect([state().offline, state().offlineUpdated]).toEqual([false, ""]);
  });

  test("says that it is offline when the server cannot be reached, and is as it should be once it can", async () => {
    page(new TypeError("Failed to fetch"));
    await wait();
    expect([state().offline, state().offlineUpdated !== "", engine.outbox.all()[0]?.status, posts]).toEqual([true, true, "waiting", []]);
    chat().emit("bot", { status: "active" } as unknown as BotStreamState);
    expect([state().offline, state().offlineUpdated]).toEqual([false, ""]);
    page(html("1", [bot("a")]));
    await wait(20);
    expect(posts).toEqual(["/api/bots/a/messages"]);
  });
});

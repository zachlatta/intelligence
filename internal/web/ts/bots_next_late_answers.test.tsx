import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, BotStreamState } from "./api/types.gen.ts";
import { App } from "./bots_next/app.tsx";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { resetQueriesForTest } from "./bots_next/workspace_data.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

// What the page shows while an answer is late, as on a slow connection or a busy server.

const alpha = { id: "alpha", slug: "alpha", name: "Alpha", avatar: "A", tone: 1, archived: false, primary: false, defaultThreadId: "th-main", label: "Idle", unread: 0, waiting: null, status: "active" } as unknown as BotRosterRow;
const memory: KeyValue = { read: () => null, write: () => {}, keys: () => [] };

describe("while an answer is late", () => {
  const real = { es: globalThis.EventSource, fetch: globalThis.fetch };
  let dom: DomEnv;
  let engine: Engine;
  let root: Root;
  let held: { query: string; answer: (rows: unknown[][]) => Promise<void> }[]; // the SQL not answered yet
  let holds: RegExp | null;
  let rows: (query: string) => unknown[][];

  const settle = async (): Promise<void> => {
    for (let i = 0; i < 5; i++) await new Promise((r) => setTimeout(r, 0));
    flushSync(() => {});
  };
  const open = (path: string): void => {
    window.history.replaceState(null, "", path);
    engine = new Engine({ boot: { version: "v", account: "1", roster: { bots: [alpha] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local: memory, session: memory });
    engine.start();
    root = createRoot(document.body.appendChild(document.createElement("div")));
    flushSync(() => root.render(<App engine={engine} />));
  };

  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots" });
    FakeEventSource.sources.length = 0;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    held = [];
    holds = null;
    const json = (out: unknown): Response => new Response(JSON.stringify(out), { status: 200, headers: { "Content-Type": "application/json", "X-Intelligence-App": "1" } });
    globalThis.fetch = ((url: string, init?: RequestInit) => {
      if (String(url).endsWith("/threads")) return Promise.resolve(json({ id: "th-new" }));
      if (!String(url).startsWith("/api/sql")) return Promise.resolve(json({}));
      const query = (JSON.parse(String(init?.body)) as { query: string }).query;
      if (!holds?.test(query)) return Promise.resolve(json({ columns: [], rows: rows(query) }));
      return new Promise<Response>((done) => held.push({ query, answer: async (r) => { done(json({ columns: [], rows: r })); await settle(); } }));
    }) as unknown as typeof fetch;
  });
  afterEach(async () => {
    flushSync(() => root.unmount());
    engine.stop();
    resetQueriesForTest();
    globalThis.EventSource = real.es;
    globalThis.fetch = real.fetch;
    await dom.cleanup();
  });

  test("a new chat is not said to be gone before the list of chats was asked for with it", async () => {
    const main = ["th-main", "", true, "", "", false, false];
    rows = (q) => (q.includes("FROM bot_threads th") ? [main] : []);
    open("/bots/alpha");
    await settle();
    const ready = (): void => flushSync(() => FakeEventSource.sources.filter((s) => s.url.includes("/api/bots/alpha/stream?")).at(-1)?.emit("ready", { status: "active", goals: [], workingThreads: [] } as unknown as BotStreamState));
    ready();
    holds = /FROM bot_threads th/;
    await engine.newThread(alpha);
    await settle();
    ready();
    const chat = (): string => document.querySelector("section[data-shown]")?.textContent ?? "";
    expect(chat()).toContain("No messages in this thread yet");
    expect(held).toHaveLength(1);
    await held[0]?.answer([main]);
    expect(chat()).toContain("This thread is not here any more.");
  });
});

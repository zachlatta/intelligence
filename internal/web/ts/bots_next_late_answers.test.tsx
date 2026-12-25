import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, BotStreamState } from "./api/types.gen.ts";
import { App } from "./bots_next/app.tsx";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { refresh, resetQueriesForTest } from "./bots_next/workspace_data.ts";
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
  let held: { query: string; answer: (rows: unknown[][]) => Promise<void>; fail: () => Promise<void> }[]; // the SQL not answered yet
  let holds: RegExp | null;
  let saved: (() => void) | null; // ends the save under way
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
    saved = null;
    const json = (out: unknown): Response => new Response(JSON.stringify(out), { status: 200, headers: { "Content-Type": "application/json", "X-Intelligence-App": "1" } });
    globalThis.fetch = ((url: string, init?: RequestInit) => {
      if (String(url).endsWith("/threads")) return Promise.resolve(json({ id: "th-new" }));
      if (init?.method === "PUT") return new Promise<Response>((done) => { saved = () => done(json({})); });
      if (!String(url).startsWith("/api/sql")) return Promise.resolve(json({}));
      const query = (JSON.parse(String(init?.body)) as { query: string }).query;
      if (!holds?.test(query)) return Promise.resolve(json({ columns: [], rows: rows(query) }));
      return new Promise<Response>((done, fail) => held.push({ query, answer: async (r) => { done(json({ columns: [], rows: r })); await settle(); }, fail: async () => { fail(new Error("the connection was lost")); await settle(); } }));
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

  const settings = (role: string): unknown[] => ["Alpha", "", role, false, "", "", "claude", "example", "", "", "", "", "paseo", "", "important", "", "", "", "", "", false, false, false, false, false, false, "", false, "24", "", "", ""];
  const role = (): HTMLTextAreaElement => document.querySelector("form[aria-label='Bot settings'] textarea[name=role]") as HTMLTextAreaElement;
  const write = (words: string): void => {
    role().value = words;
    flushSync(() => role().dispatchEvent(new Event("input", { bubbles: true })));
  };
  const tab = async (name: string): Promise<void> => {
    flushSync(() => [...document.querySelectorAll<HTMLElement>("[role=tab]")].find((t) => t.textContent === name)?.click());
    await settle();
  };
  const openSettings = async (): Promise<void> => {
    rows = (q) => (q.includes("reflect_every_hours") ? [settings("Before")] : []);
    open("/bots/alpha#settings");
    await settle();
    expect(role().value).toBe("Before");
    holds = /reflect_every_hours/;
  };

  test("settings opened again have the newest answer, also when it comes after an older one was shown, unless the reader has begun to change them", async () => {
    await openSettings();
    await tab("Memory");
    await tab("Settings");
    expect(role().value).toBe("Before");
    await held.shift()?.answer([settings("Since changed")]);
    expect(role().value).toBe("Since changed");

    await tab("Memory");
    await tab("Settings");
    write("Being written");
    await held.shift()?.answer([settings("Changed again")]);
    expect(role().value).toBe("Being written");
  });

  test("a field the reader has gone to keeps the focus, and their place in it, when the newer answer comes", async () => {
    await openSettings();
    await tab("Memory");
    await tab("Settings");
    role().focus();
    role().setSelectionRange(2, 4);
    await held.shift()?.answer([settings("Since changed")]);
    expect(role().value).toBe("Since changed");
    expect(document.activeElement === role()).toBe(true);
    expect([role().selectionStart, role().selectionEnd]).toEqual([2, 4]);
  });

  test("an older question that fails does not take the place of a newer answer", async () => {
    await openSettings();
    holds = /FROM bot_routines/;
    await tab("Routines");
    const asked = held.shift();
    void refresh();
    await settle();
    await held.shift()?.answer([]);
    const says = (): string => document.querySelector("[role=tabpanel]")?.textContent ?? "";
    const whole = says();
    expect(whole).toContain("New routine");
    await asked?.fail();
    expect(says()).toBe(whole);
  });

  test("settings saved, left and opened again before the save has ended are as saved, in whatever order the answers come", async () => {
    await openSettings();
    write("After");
    flushSync(() => document.querySelector("form[aria-label='Bot settings']")?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    await tab("Memory");
    await tab("Settings");
    const asked = held.shift(); // as it opened, so before the save
    saved?.();
    await settle();
    expect(held).toHaveLength(1); // asked again, as it is saved
    await held.shift()?.answer([settings("After")]);
    expect(role().value).toBe("After");
    await asked?.answer([settings("Before")]);
    expect(role().value).toBe("After");
  });
});

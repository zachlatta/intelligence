import { afterEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { Bot, BotRosterRow, BotUnarchived } from "./api/types.gen.ts";
import { App } from "./bots_next/app.tsx";
import { archivedNote, freeSlug } from "./bots_next/archive.tsx";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { resetQueriesForTest } from "./bots_next/workspace_data.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

const row = (slug: string, over: Partial<BotRosterRow> = {}): BotRosterRow => ({
  id: `id-${slug}`, slug, name: slug.toUpperCase(), avatar: "A", tone: 1, archived: false, primary: false, defaultThreadId: `th-${slug}`, label: "Idle", unread: 0, waiting: null, status: "active", ...over,
}) as unknown as BotRosterRow;
const gone = (b: BotRosterRow): BotRosterRow => ({ ...b, archived: true, status: "archived", label: "Archived" });

test("a free short name is the first no live bot has, within its length", () => {
  expect(freeSlug("scout", [row("scout"), row("scout-2"), gone(row("scout-3"))])).toBe("scout-3");
  expect(freeSlug("a".repeat(48), [])).toBe(`${"a".repeat(46)}-2`);
});

test("what will not come back is said only when there was any", () => {
  expect(archivedNote(undefined)).toBe("");
  expect(archivedNote([true, 0, 0, 3])).toBe("");
  expect(archivedNote([true, 2, 0, 0])).toBe("Its goals must be given again.");
  expect(archivedNote([true, 0, "1", 0])).toBe("Its access must be given again.");
  expect(archivedNote([true, 1, 1, 0])).toBe("Its goals and its access must be given again.");
  expect(archivedNote([false, 0, 0, 2])).toBe("It was archived before its state was kept, so it comes back active and not the primary bot, with its routines paused.");
});

describe("archiving a bot and bringing it back", () => {
  let dom: DomEnv;
  let engine: Engine;
  let root: Root;
  let calls: { method: string; path: string; body: unknown }[] = [];
  let answer: (path: string, body: { slug?: string }) => [number, unknown];
  const real = { es: globalThis.EventSource, fetch: globalThis.fetch };
  const alpha = row("alpha-bot"), beta = row("beta-bot");

  const back = (b: BotRosterRow, over: Partial<Bot> = {}, notes: string[] = []): BotUnarchived => ({ bot: { ...b, status: "active", ...over } as unknown as Bot, already: false, notes });
  const settle = async (): Promise<void> => {
    for (let i = 0; i < 4; i++) await new Promise((r) => setTimeout(r, 0));
    flushSync(() => {});
  };
  const button = (name: string, within = "body"): HTMLButtonElement => {
    const el = [...document.querySelectorAll<HTMLButtonElement>(`${within} button`)].find((b) => b.textContent === name);
    if (!el) throw new Error(`no button ${name}`);
    return el;
  };
  const open = (path: string, bots: BotRosterRow[]): void => {
    dom = installDom({ html: "<main id=root></main>", url: `https://intelligence.test${path}` });
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    FakeEventSource.sources.length = 0;
    calls = [];
    globalThis.fetch = (async (path: string, init?: RequestInit) => {
      const body = init?.body ? JSON.parse(String(init.body)) : {};
      calls.push({ method: init?.method ?? "GET", path, body });
      const [status, out] = path.startsWith("/api/sql") ? [200, { columns: [], rows: [[true, 1, 1, 0]] }] : answer(path, body);
      return new Response(JSON.stringify(out), { status, headers: { "Content-Type": "application/json", "X-Intelligence-App": "1" } });
    }) as unknown as typeof fetch;
    const memory = (): KeyValue => ({ read: () => null, write: () => {}, keys: () => [] });
    engine = new Engine({ boot: { version: "v", account: "", roster: { bots }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local: memory(), session: memory() });
    engine.start();
    root = createRoot(document.querySelector("#root")!);
    flushSync(() => root.render(<App engine={engine} />));
  };
  const roster = (bots: BotRosterRow[]): void => flushSync(() => FakeEventSource.sources.find((s) => s.url === "/api/bots/stream")!.emit("roster", { bots }));
  afterEach(async () => {
    flushSync(() => root.unmount());
    engine.stop();
    resetQueriesForTest();
    globalThis.EventSource = real.es;
    globalThis.fetch = real.fetch;
    await dom.cleanup();
  });

  test("Undo brings it back, once, however often it is tapped", async () => {
    open("/bots/alpha-bot", [alpha, beta]);
    answer = (path) => [200, path.endsWith("/unarchive") ? back(alpha) : {}];
    await engine.archive(alpha);
    await settle();
    expect(location.pathname).toBe("/bots");
    expect(engine.store.get().roster[0]!.archived).toBe(true);
    const undo = button("Undo", "[data-toast]");
    flushSync(() => { undo.click(); undo.click(); });
    await settle();
    expect(calls.filter((c) => c.path.endsWith("/unarchive"))).toEqual([{ method: "POST", path: "/api/bots/id-alpha-bot/unarchive", body: {} }]);
    const { archived, slug, status } = engine.store.get().roster[0]!;
    expect({ archived, slug, status }).toEqual({ archived: false, slug: "alpha-bot", status: "active" });
    expect(document.querySelector("[data-toast]")!.textContent).toBe("ALPHA-BOT is back.");
  });

  test("the keyboard goes on at Undo, which stays while it is used", async () => {
    open("/bots", [alpha]);
    answer = () => [200, {}];
    await engine.archive(alpha);
    flushSync(() => {});
    await new Promise((r) => setTimeout(r, 80));
    const undo = button("Undo", "[data-toast]");
    expect(document.activeElement === undo).toBe(true);
    expect(undo.getAttribute("aria-describedby")).toBe(document.querySelector("[data-toast] span span")!.id);
    expect(document.querySelector("[data-toast]")!.getAttribute("role")).toBe("status");
  });

  test("the banner says what must be given again, and Unarchive opens the chat for messages", async () => {
    open("/bots/id-alpha-bot", [gone(alpha), beta]);
    await settle();
    expect(document.querySelector("[data-archived-note]")!.textContent).toBe("Its goals and its access must be given again.");
    expect(document.querySelector("textarea")).toBeNull();
    answer = () => [200, back(alpha, {}, ["Its goals and its access must be given again."])];
    flushSync(() => button("Unarchive").click());
    await settle();
    expect(location.pathname).toBe("/bots/alpha-bot");
    expect(document.querySelector("textarea")).not.toBeNull();
    expect(document.querySelector("[data-toast]")!.textContent).toBe("ALPHA-BOT is back. Its goals and its access must be given again.");
  });

  test("a taken short name offers another one, from Undo too", async () => {
    open("/bots/alpha-bot", [alpha]);
    const why = "“New Alpha” has the short name alpha-bot now, so nothing was changed.";
    answer = (path, body) => !path.endsWith("/unarchive") ? [200, {}] : body.slug ? [200, back(alpha, { slug: body.slug })] : [409, { error: why }];
    await engine.archive(alpha);
    roster([gone(alpha), { ...alpha, id: "id-new", name: "New Alpha", defaultThreadId: "th-new" }]);
    flushSync(() => button("Undo", "[data-toast]").click());
    await settle();
    expect(location.pathname).toBe("/bots/id-alpha-bot");
    const form = document.querySelector<HTMLFormElement>("[data-unarchive] form")!;
    expect(form.querySelector("[role=alert]")!.textContent).toBe(why);
    expect(form.querySelector<HTMLInputElement>("input[name=slug]")!.value).toBe("alpha-bot-2");
    flushSync(() => button("Unarchive", "[data-unarchive]").click());
    await settle();
    expect(calls.filter((c) => c.path.endsWith("/unarchive")).at(-1)!.body).toEqual({ slug: "alpha-bot-2" });
    expect(location.pathname).toBe("/bots/alpha-bot-2");
    expect(engine.store.get().slugTaken).toEqual({});
  });

  test("a bot archived or brought back on another device stays on the screen", async () => {
    open("/bots/alpha-bot#settings", [alpha, beta]);
    answer = () => [200, {}];
    roster([beta, gone(alpha)]);
    await settle();
    expect(location.pathname + location.hash).toBe("/bots/id-alpha-bot#settings");
    expect(document.body.textContent).not.toContain("There is no such bot");
    expect(document.body.textContent).toContain("This bot is archived");
    roster([{ ...alpha, slug: "alpha-two" }, beta]);
    await settle();
    expect(location.pathname).toBe("/bots/alpha-two");
    expect(document.body.textContent).not.toContain("This bot is archived");
  });
});

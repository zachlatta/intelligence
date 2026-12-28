import { afterEach, beforeEach, expect, test } from "bun:test";
import { createElement } from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import type { BotRosterRow } from "./api/types.gen.ts";
import { Engine } from "./bots_next/engine.ts";
import { Settings } from "./bots_next/forms.tsx";
import { NewBot } from "./bots_next/studio.tsx";
import { EngineContext } from "./bots_next/ui.tsx";
import { MODELS_QUERY, refresh, resetQueriesForTest } from "./bots_next/workspace_data.ts";
import { installDom } from "./testutil/dom.ts";

beforeEach(() => resetQueriesForTest());
afterEach(() => resetQueriesForTest());

test("Save settings and Create wait for the models: a form without its model fields would clear them", async () => {
  const dom = installDom({ html: "<main></main>", url: "https://intelligence.test/bots" });
  const realFetch = globalThis.fetch;
  const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 0));
  let models = (): void => {};
  const slow = new Promise<void>((r) => (models = r));
  const text = Array.from({ length: 20 }, () => "");
  globalThis.fetch = (async (_url: string, init: RequestInit) => {
    const { query } = JSON.parse(String(init.body)) as { query: string };
    if (query === MODELS_QUERY) await slow;
    const rows = query.includes("bot_model_groups") && !query.includes("WHERE") ? [["g1", "Main group"]] : [[...text, false, false, false, false, true]];
    return new Response(JSON.stringify({ columns: [], rows }), { status: 200, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;
  const bot = { id: "b1", slug: "fern", name: "Fern", status: "active", archived: false, defaultThreadId: "th-1" } as BotRosterRow;
  const none = { read: () => null, write: () => {}, keys: () => [] };
  const engine = new Engine({ boot: { version: "v", account: "1", roster: { bots: [bot] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local: none, session: none });
  const host = document.createElement("div");
  document.body.append(host);
  const root = createRoot(host);
  HTMLDialogElement.prototype.showModal ??= () => {};
  flushSync(() => root.render(createElement(EngineContext.Provider, { value: engine }, createElement(Settings, { bot }), createElement(NewBot, { onClose: () => {} }))));
  const send = (): boolean[] => [...host.querySelectorAll<HTMLButtonElement>("button[type=submit]")].map((b) => b.disabled);
  await settle();
  await settle();
  expect([send(), host.querySelectorAll("[name=model]").length]).toEqual([[true, true], 0]);
  models();
  await refresh();
  await settle();
  expect([send(), host.querySelectorAll("[name=model]").length]).toEqual([[false, true], 2]); // a new bot has no name yet
  // Settings shows what the bot has, or saving anything else would change it.
  expect(["ownerMain", "commsWakes", "allowEmergencyNotices"].map((n) => host.querySelector<HTMLInputElement>(`[name=${n}]`)?.checked)).toEqual([false, false, true]);
  flushSync(() => root.unmount());
  globalThis.fetch = realFetch;
  await dom.cleanup();
});

test("New bot starts with Only you and the bot in the main chat on, turns off with a repository on Paseo, and keeps an explicit choice", async () => {
  const dom = installDom({ html: "<main></main>", url: "https://intelligence.test/bots" });
  const realFetch = globalThis.fetch;
  const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 0));
  const posted: unknown[] = [];
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    if (url === "/api/bots") {
      posted.push(JSON.parse(String(init.body)));
      return new Response(JSON.stringify({ id: "b2", slug: "scout", name: "Scout", defaultThreadId: "th-2", ownerMain: false }), {
        status: 201, headers: { "Content-Type": "application/json" },
      });
    }
    const { query } = JSON.parse(String(init.body)) as { query: string };
    const rows = query.includes("bot_model_groups") ? [["g1", "Main group"]] : [];
    return new Response(JSON.stringify({ columns: [], rows }), { status: 200, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;
  const none = { read: () => null, write: () => {}, keys: () => [] };
  const engine = new Engine({ boot: { version: "v", account: "1", roster: { bots: [] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local: none, session: none });
  const host = document.createElement("div");
  document.body.append(host);
  const root = createRoot(host);
  HTMLDialogElement.prototype.showModal ??= () => {};
  flushSync(() => root.render(createElement(EngineContext.Provider, { value: engine }, createElement(NewBot, { onClose: () => {} }))));
  await settle();
  await settle();

  const box = host.querySelector<HTMLInputElement>("[name=ownerMain]");
  expect(box).not.toBeNull();
  expect(box?.checked).toBe(true);
  expect(box?.disabled).toBe(false);
  expect(box?.closest("label")?.textContent).toContain("Only you and the bot in the main chat (it does its other work in the background, and posts here when it needs you)");

  // Attaching a repository on Paseo turns it off, disables it, and says why.
  const repo = host.querySelector<HTMLInputElement>("[name=repo]")!;
  const setVal = (el: HTMLInputElement | HTMLSelectElement, val: string): void => {
    const proto = el instanceof HTMLSelectElement ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
    Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(el, val);
    flushSync(() => el.dispatchEvent(new Event("input", { bubbles: true })));
    flushSync(() => el.dispatchEvent(new Event("change", { bubbles: true })));
  };
  setVal(repo, "/srv/example");
  expect(box?.checked).toBe(false);
  expect(box?.disabled).toBe(true);
  expect(host.textContent).toContain("share one checkout");

  // Switching to V2 Container re-enables it and keeps it on.
  const runtime = host.querySelector<HTMLSelectElement>("[name=runtime]")!;
  setVal(runtime, "container");
  expect(box?.disabled).toBe(false);
  expect(box?.checked).toBe(true);

  // Back to Paseo with repo cleared: user unchecks it explicitly, and submitting sends ownerMain: false.
  setVal(runtime, "paseo");
  setVal(repo, "");
  expect(box?.disabled).toBe(false);
  expect(box?.checked).toBe(true);
  flushSync(() => box!.click());
  expect(box?.checked).toBe(false);
  // So does Channels, which is on until it is unticked.
  const comms = host.querySelector<HTMLInputElement>("[name=commsWakes]");
  expect(comms?.checked).toBe(true);
  flushSync(() => comms!.click());
  setVal(host.querySelector<HTMLInputElement>("[name=name]")!, "Scout");
  flushSync(() => host.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
  await settle();
  expect((posted[0] as Record<string, unknown>)?.ownerMain).toBe(false);
  expect((posted[0] as Record<string, unknown>)?.commsWakesEnabled).toBe(false);

  flushSync(() => root.unmount());
  globalThis.fetch = realFetch;
  await dom.cleanup();
});

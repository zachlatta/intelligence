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
    const rows = query.includes("bot_model_groups") && !query.includes("WHERE") ? [["g1", "Main group"]] : [[...text, false, false, false, false, false, true]];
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
  expect(["ownerMain", "legacyPrompt", "commsWakes", "allowEmergencyNotices"].map((n) => host.querySelector<HTMLInputElement>(`[name=${n}]`)?.checked)).toEqual([false, false, false, true]);
  flushSync(() => root.unmount());
  globalThis.fetch = realFetch;
  await dom.cleanup();
});

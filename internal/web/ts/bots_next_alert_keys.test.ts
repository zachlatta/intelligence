import { afterEach, beforeEach, expect, test } from "bun:test";
import { createElement } from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import type { BotRosterRow } from "./api/types.gen.ts";
import { AlertKeys } from "./bots_next/alert_keys.tsx";
import { Engine } from "./bots_next/engine.ts";
import { EngineContext } from "./bots_next/ui.tsx";
import { resetQueriesForTest } from "./bots_next/workspace_data.ts";
import { installDom } from "./testutil/dom.ts";

beforeEach(() => resetQueriesForTest());
afterEach(() => resetQueriesForTest());

test("Device alert keys: create shows key once, dismiss hides it, and revoke updates list", async () => {
  const dom = installDom({ html: "<main></main>", url: "https://intelligence.test/bots/ops-watch#settings" });
  const realFetch = globalThis.fetch;
  const realConfirm = globalThis.confirm;
  globalThis.confirm = () => true;

  const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 0));
  let rows: unknown[][] = [];

  globalThis.fetch = (async (url: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    if (url === "/api/sql") {
      return new Response(JSON.stringify({ columns: [], rows }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }
    if (method === "POST" && url === "/api/bots/b1/alert-keys") {
      const body = JSON.parse(String(init?.body)) as { deviceName: string; ttlDays: number };
      expect(body).toEqual({ deviceName: "garage-ups", ttlDays: 30 });
      rows = [[
        "k1",
        "garage-ups",
        "ibak_1234567",
        "2026-12-24T03:00:00Z",
        "2027-01-23T03:00:00Z",
        null,
        null,
        true,
      ]];
      return new Response(JSON.stringify({
        id: "k1",
        botId: "b1",
        deviceName: "garage-ups",
        prefix: "ibak_1234567",
        key: "ibak_1234567_secret_shown_once",
        createdAt: "2026-12-24T03:00:00Z",
        expiresAt: "2027-01-23T03:00:00Z",
      }), { status: 201, headers: { "Content-Type": "application/json" } });
    }
    if (method === "POST" && url === "/api/bots/b1/alert-keys/k1/revoke") {
      rows = [[
        "k1",
        "garage-ups",
        "ibak_1234567",
        "2026-12-24T03:00:00Z",
        "2027-01-23T03:00:00Z",
        null,
        "2026-12-24T03:05:00Z",
        false,
      ]];
      return new Response(JSON.stringify({ id: "k1", revoked: true }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }
    throw new Error(`unexpected fetch ${method} ${url}`);
  }) as unknown as typeof fetch;

  const bot = { id: "b1", slug: "ops-watch", name: "Ops Watch", status: "active", archived: false, defaultThreadId: "th-1" } as BotRosterRow;
  const none = { read: () => null, write: () => {}, keys: () => [] };
  const engine = new Engine({
    boot: { version: "v", account: "1", roster: { bots: [bot] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
    local: none,
    session: none,
  });

  const host = document.createElement("div");
  document.body.append(host);
  const root = createRoot(host);
  flushSync(() => root.render(createElement(EngineContext.Provider, { value: engine }, createElement(AlertKeys, { bot }))));
  await settle();
  await settle();
  expect(host.querySelector("[data-alert-keys-empty]")?.textContent).toContain("No device alert keys yet.");
  expect(host.querySelector("[data-alert-keys]")?.textContent).toContain("Archiving this bot permanently revokes its alert keys");

  // Fill form and create key.
  const devInput = host.querySelector<HTMLInputElement>("#alert-key-device")!;
  const daysInput = host.querySelector<HTMLInputElement>("#alert-key-days")!;
  devInput.value = "garage-ups";
  flushSync(() => devInput.dispatchEvent(new dom.window.Event("input", { bubbles: true }) as unknown as Event));
  daysInput.value = "30";
  flushSync(() => daysInput.dispatchEvent(new dom.window.Event("input", { bubbles: true }) as unknown as Event));
  flushSync(() => {
    host.querySelector("form")!.dispatchEvent(new dom.window.Event("submit", { bubbles: true, cancelable: true }) as unknown as Event);
  });
  await new Promise((r) => setTimeout(r, 10));
  flushSync(() => {});

  expect(host.querySelector("[role=alert]")?.textContent ?? "").toBe("");
  const secretBox = host.querySelector("[data-alert-key-secret]");
  expect(secretBox?.textContent).toContain("Shown once");
  expect(host.querySelector<HTMLInputElement>("input[aria-label='New device alert key']")?.value).toBe("ibak_1234567_secret_shown_once");
  expect(host.querySelector("[data-alert-keys-list]")?.textContent).toContain("garage-ups");
  expect(host.querySelector("[data-alert-keys-list]")?.textContent).toContain("Active");

  // Dismiss hides the one-time secret.
  flushSync(() => {
    host.querySelector<HTMLButtonElement>("[data-alert-key-dismiss]")!.click();
  });
  expect(host.querySelector("[data-alert-key-secret]")).toBeNull();

  // Revoke updates the row to Revoked and removes the Revoke button.
  flushSync(() => {
    host.querySelector<HTMLButtonElement>("[data-alert-key-revoke='k1']")!.click();
  });
  await settle();
  await settle();
  expect(host.querySelector("[data-alert-keys-list]")?.textContent).toContain("Revoked");
  expect(host.querySelector("[data-alert-key-revoke='k1']")).toBeNull();

  flushSync(() => root.unmount());
  globalThis.fetch = realFetch;
  globalThis.confirm = realConfirm;
  await dom.cleanup();
});

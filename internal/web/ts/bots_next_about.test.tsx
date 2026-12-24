import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow } from "./api/types.gen.ts";
import { AboutYou, resetAboutForTest } from "./bots_next/about.tsx";
import { ABOUT_QUERY, aboutRow, changes, MAX_BYTES, plainLine, updateRow, updatesQuery } from "./bots_next/about_data.ts";
import { Engine } from "./bots_next/engine.ts";
import { EngineContext } from "./bots_next/ui.tsx";
import { resetQueriesForTest } from "./bots_next/workspace_data.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";

describe("changes", () => {
  const read = (before: string, after: string): string[] => changes(before, after).map((c) => (c.kind === "added" ? "+" : "-") + c.line);
  test("only the lines that changed, in the order they read", () => {
    expect(read("", "- a\n- b")).toEqual(["+- a", "+- b"]);
    expect(read("- a\n- b\n- c", "- a\n- B\n- c\n- d")).toEqual(["-- b", "+- B", "+- d"]);
    expect(read("a\nb\nc\nd", "a\nc\nd")).toEqual(["-b"]);
    expect(read("a\nx\nb\ny\nc", "a\nb\nc\nz")).toEqual(["-x", "-y", "+z"]);
    expect(read("a", "")).toEqual(["-a"]);
  });
  test("a line reads without its Markdown marks, and is never empty for it", () => {
    expect(["- a - b", "  2. c", "## d", "-", "-5 degrees", "#tag"].map(plainLine)).toEqual(["a - b", "c", "d", "-", "-5 degrees", "#tag"]);
  });
  test("blank lines and line endings say nothing", () => {
    expect(read("a\n\nb\n", "a\r\nb")).toEqual([]);
  });
  test("two long texts with nothing in common are one replaced by the other", () => {
    const many = (of: string): string => Array.from({ length: 1500 }, (_, i) => `${of}${i}`).join("\n");
    const all = changes(many("a"), many("b"));
    expect([all.length, all[0]?.kind, all[2999]?.kind]).toEqual([3000, "removed", "added"]);
  });
});

test("rows of SQL are read as they are shown", () => {
  expect(aboutRow(["Chief", '["Old", "Ops"]', '[[3, "Likes tea", "Ops"]]'])).toEqual({ steward: "Chief", untold: ["Old", "Ops"], waiting: [{ id: 3, text: "Likes tea", bot: "Ops" }] });
  const long = updateRow([2, "2026-12-24T00:00:00Z", "x", "Why", false, "Chief", "😀".repeat(241), "ops", "Ops", "", 12]);
  expect([long.said.endsWith("😀…"), [...long.said].length, long.mine, long.by, long.saidTo.message]).toEqual([true, 241, false, "Chief", 12]);
  expect(updatesQuery(20)).toContain("LIMIT 21");
});

describe("About you", () => {
  let dom: DomEnv;
  let root: Root;
  let host: HTMLElement;
  const realFetch = globalThis.fetch;
  let profile: { content: string; revision: number };
  let updates: unknown[][];
  let info: unknown[];
  let sent: { method: string; url: string; body: Record<string, unknown> }[];
  let refuse = 0;
  const settle = async (): Promise<void> => {
    for (let i = 0; i < 6; i++) await new Promise((r) => setTimeout(r, 0));
  };
  const json = (v: unknown, status = 200): Response => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
  const click = async (name: string): Promise<void> => {
    const b = [...host.querySelectorAll<HTMLButtonElement>("button")].find((x) => (x.getAttribute("aria-label") ?? x.textContent) === name);
    if (!b) throw new Error(`no button ${name} in ${host.textContent}`);
    flushSync(() => b.click());
    await settle();
  };
  const type = (value: string): void => {
    const area = host.querySelector("textarea");
    if (!area) throw new Error("no editor");
    // React loaded before there was a page follows a box by its focus and its keys; loaded after, by its input
    area.dispatchEvent(new Event("focusin", { bubbles: true }));
    flushSync(() => {
      Object.getOwnPropertyDescriptor(Object.getPrototypeOf(area), "value")?.set?.call(area, value);
      area.dispatchEvent(new Event("input", { bubbles: true }));
      area.dispatchEvent(new Event("keyup", { bubbles: true }));
    });
  };
  const text = (selector: string): string => host.querySelector(selector)?.textContent ?? "";
  const open = async (): Promise<void> => {
    const none = { read: () => null, write: () => {}, keys: () => [] };
    const bot = { id: "b1", slug: "chief", name: "Chief", status: "active", primary: true, archived: false, defaultThreadId: "th-1" } as BotRosterRow;
    const engine = new Engine({ boot: { version: "v", account: "1", roster: { bots: [bot] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local: none, session: none });
    host = document.createElement("div");
    document.body.append(host);
    root = createRoot(host);
    flushSync(() => root.render(<EngineContext.Provider value={engine}><AboutYou /></EngineContext.Provider>));
    await settle();
  };

  beforeEach(() => {
    dom = installDom({ html: "<main></main>", url: "https://intelligence.test/bots?about=1" });
    resetQueriesForTest();
    resetAboutForTest();
    refuse = 0;
    sent = [];
    profile = { content: "- Metric units.\n- Likes tea.", revision: 2 };
    info = ["Chief", "[]", "[]"];
    updates = [
      [2, "2026-12-24T10:00:00Z", "- Metric units.\n- Likes tea.", "Told Ops", false, "Chief", "Tea for me, always.", "ops", "Ops", "", 12],
      [1, "2026-12-23T10:00:00Z", "- Metric units.", "", true, "ann", "", "", "", "", 0],
    ];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (String(url) === "/api/sql") {
        const { query } = JSON.parse(String(init?.body)) as { query: string };
        return json({ columns: [], rows: query === ABOUT_QUERY ? [info] : updates });
      }
      if (String(url).startsWith("/bots")) return new Response(`<template id="bots-next-about"><p>${profile.content}</p></template>`);
      if ((init?.method ?? "GET") === "GET") return json({ content: profile.content, sha256: "s2", revision: profile.revision, updatedBy: "", updatedAt: "" });
      sent.push({ method: init?.method ?? "", url: String(url), body: JSON.parse(String(init?.body)) as Record<string, unknown> });
      if (refuse) return json({ message: "refused" }, refuse);
      return json({ content: "", sha256: "s3", revision: 3, updatedBy: "", updatedAt: "" });
    }) as unknown as typeof fetch;
  });
  afterEach(async () => {
    flushSync(() => root.unmount());
    globalThis.fetch = realFetch;
    await dom.cleanup();
  });

  test("says who keeps it, and what each update changed and rests on", async () => {
    await open();
    expect(text("[data-about-subtitle]")).toBe("Shared across your bots — managed automatically by Chief, or edit here");
    expect(text("[data-about-text]")).toContain("Metric units.");
    expect(text('[data-update="2"]')).toContain("Told Ops");
    expect(text('[data-update="2"]')).toContain("You told Ops: “Tea for me, always.”");
    expect([...host.querySelectorAll('[data-update="2"] ins')].map((x) => x.textContent)).toEqual(["+Added: Likes tea."]);
    expect(host.querySelector('[data-update="2"] a')?.getAttribute("href")).toBe("/bots/ops?message=12");
    expect(text('[data-update="1"]')).toContain("You");
    expect(host.textContent).not.toMatch(/sha-?256|standing|revision|bytes/i);
  });

  test("with no primary bot, only that it is shared; and which bots are not told", async () => {
    info = ["", '["Old", "Ops"]', '[[3, "Likes tea", "Ops"]]'];
    await open();
    expect(text("[data-about-subtitle]")).toBe("Shared across your bots");
    expect(text("[data-about-untold]")).toContain("Not told any of this: Old and Ops.");
    expect(text("[data-about-waiting]")).toContain("Likes tea (from Ops)");
  });

  test("Revert is one click, and says when it takes more", async () => {
    await open();
    await click("Revert: Told Ops");
    expect(sent).toEqual([{ method: "POST", url: "/api/bots/profile/revert", body: { revision: 2, andLater: false } }]);
    refuse = 409;
    await click("Revert: your edit");
    expect(text('[data-update="1"] [role=alert]')).toContain("changed or undone since");
    refuse = 0;
    await click("Go back to before it");
    expect(sent.at(-1)?.body).toEqual({ revision: 1, andLater: true });
    expect(host.querySelector('[data-update="1"] [role=alert]')).toBeNull();
  });

  test("an edit is saved over what it was made from, and is never lost", async () => {
    await open();
    await click("Edit");
    expect(host.querySelector("textarea")?.value).toBe(profile.content);
    type("- Mine.");
    refuse = 409;
    await click("Save");
    expect(sent.at(-1)?.body).toEqual({ content: "- Mine.", expectSha256: "s2" });
    expect(text("[role=alert]")).toContain("What you wrote is still here.");
    // left, and opened again
    flushSync(() => root.unmount());
    await open();
    expect(host.querySelector("textarea")?.value).toBe("- Mine.");
    // still not saved, so Cancel asks first
    const realConfirm = globalThis.confirm;
    let asked = 0;
    globalThis.confirm = () => {
      asked++;
      return false;
    };
    await click("Cancel");
    globalThis.confirm = realConfirm;
    expect([asked, host.querySelector("textarea")?.value]).toEqual([1, "- Mine."]);
    type("é".repeat(MAX_BYTES / 2 + 1));
    expect(host.querySelector<HTMLButtonElement>("button[type=submit]")?.disabled).toBe(true);
    type("- Mine again.");
    refuse = 0;
    await click("Save");
    expect(host.querySelector("textarea")).toBeNull();
  });

  test("nothing written yet: how it comes to be, and a first text", async () => {
    profile = { content: "", revision: 0 };
    updates = [];
    globalThis.fetch = ((was) => (async (url: string, init?: RequestInit) =>
      String(url).startsWith("/bots") ? new Response(`<template id="bots-next-about"></template>`) : was(url, init)) as unknown as typeof fetch)(globalThis.fetch);
    await open();
    expect(text("[data-about-text]")).toContain("Tell Chief about yourself");
    expect(host.querySelector("[data-about-history]")).toBeNull();
    await click("Write it");
    type("- Hello.");
    await click("Save");
    expect(sent.at(-1)?.body).toEqual({ content: "- Hello.", expectSha256: "new" });
  });
});

import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { BotRosterRow, BotStreamMessage } from "./api/types.gen.ts";
import { emptyThread } from "./bots_next/chatstate.ts";
import { browserStore } from "./bots_next/memory.ts";
import { OfflineCache } from "./bots_next/offline_cache.ts";
import { installDom, loadTSModule, type DomEnv } from "./testutil/dom.ts";

describe("the first messages in the static Bots page", () => {
  let dom: DomEnv;
  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots/fern?thread=side", html: '<body><div id="bots-next" data-offline-shell="saved"></div></body>' });
    const cache = new OfflineCache(browserStore(() => localStorage));
    cache.saveRoster("1", [{ id: "b", slug: "fern", name: "Fern", defaultThreadId: "main" } as BotRosterRow]);
    for (const threadId of ["main", "side"]) {
      const message = { id: 1, threadId, role: "bot", html: `<p>A reply in ${threadId}</p>`, createdAt: "2024-01-01" } as BotStreamMessage;
      cache.saveThread("1", "b", threadId, { ...emptyThread(), ready: true, messages: [message] });
    }
  });
  afterEach(async () => {
    await dom.cleanup();
  });

  test("shows just the requested thread without loading the app or its controls", () => {
    loadTSModule("bots_saved.ts");
    expect(document.querySelector("article")?.textContent).toBe("A reply in side");
    expect(document.body.textContent).toContain("Updating");
    expect(document.querySelector("button, input, iframe")).toBe(null);
  });

  test("a link to a message newer than the copy shows the copy's end, marked as not up to date", () => {
    for (const [path, words] of [["/bots/fern?message=2", "A reply in main"], ["/bots/fern?thread=side&message=2", "A reply in side"]] as const) {
      document.getElementById("bots-next")?.replaceChildren();
      window.history.replaceState(null, "", path);
      loadTSModule("bots_saved.ts");
      expect([path, document.querySelector("article")?.textContent]).toEqual([path, words]);
      expect(document.querySelector("[data-updating]")?.textContent).toBe("Updating…");
    }
  });

  test("a link to an older message that is not saved is left to the app", () => {
    const cache = new OfflineCache(browserStore(() => localStorage));
    const message = (id: number) => ({ id, threadId: "main", role: "bot", html: `<p>Reply ${id}</p>`, createdAt: "2024-01-01" }) as BotStreamMessage;
    cache.saveThread("1", "b", "main", { ...emptyThread(), ready: true, messages: [message(5), message(7)] });
    for (const id of [4, 6, 7]) {
      window.history.replaceState(null, "", `/bots/fern?message=${id}`);
      loadTSModule("bots_saved.ts");
      expect([id, document.querySelector("article")]).toEqual([id, null]);
    }
  });

  test("leaves deep links, unsaved threads and a cleared cache alone", () => {
    for (const path of ["/bots/fern?message=1", "/bots/fern?thread=missing", "/bots/other"]) {
      window.history.replaceState(null, "", path);
      loadTSModule("bots_saved.ts");
      expect(document.querySelector("article")).toBe(null);
    }
    localStorage.clear();
    window.history.replaceState(null, "", "/bots/fern");
    loadTSModule("bots_saved.ts");
    expect(document.querySelector("article")).toBe(null);
  });
});

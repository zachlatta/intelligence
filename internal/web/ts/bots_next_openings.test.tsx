import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotChatOpeningReport, BotRosterRow, BotStreamMessage, BotStreamState } from "./api/types.gen.ts";
import { App } from "./bots_next/app.tsx";
import { emptyThread } from "./bots_next/chatstate.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { OfflineCache } from "./bots_next/offline_cache.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

// How long each opening of a chat took, as the page reports it (openings.ts).

const msg = (slug: string, id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage =>
  ({ id, threadId: `th-${slug}`, role: "bot", originClass: "bot", html: `<p>Words ${id} of ${slug}</p>`, turnId: "", createdAt: "2024-01-02T10:00:00Z", ...over }) as BotStreamMessage;
const state = { status: "active", goals: [], workingThreads: [] } as unknown as BotStreamState;

function memory(): KeyValue {
  const data = new Map<string, string>();
  return {
    read: <T,>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void (v === null ? data.delete(k) : data.set(k, JSON.stringify(v))),
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

describe("a chat's opening", () => {
  const realES = globalThis.EventSource;
  const realFetch = globalThis.fetch;
  let dom: DomEnv;
  let engine: Engine;
  let root: Root;
  let local: KeyValue;
  let sent: { body: BotChatOpeningReport; keepalive?: boolean }[];
  let raw: string[];
  let answer: () => Response; // what the server says to a report
  let online: boolean;
  let visible: DocumentVisibilityState;

  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots" });
    FakeEventSource.sources.length = 0;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    local = memory();
    sent = [];
    raw = [];
    online = true;
    visible = "visible";
    answer = () => new Response(null, { status: 204 });
    Object.defineProperty(navigator, "onLine", { configurable: true, get: () => online });
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => visible });
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (String(url) === "/api/bot-chat-openings") {
        raw.push(String(init?.body));
        sent.push({ body: JSON.parse(String(init?.body)), keepalive: init?.keepalive });
        return answer();
      }
      return new Response("away", { status: 503 });
    }) as unknown as typeof fetch;
  });
  afterEach(async () => {
    flushSync(() => root.unmount());
    engine.stop();
    globalThis.EventSource = realES;
    globalThis.fetch = realFetch;
    await dom.cleanup();
  });

  const begin = (path: string, account = "1"): void => {
    window.history.replaceState(null, "", path);
    const bots = ["chief", "scout", "helper"].map((slug) => ({ id: slug, slug, name: slug, model: "example-model", archived: false, defaultThreadId: `th-${slug}`, preview: "", label: "Idle", unread: 0, status: "active" }) as unknown as BotRosterRow);
    engine = new Engine({ boot: { version: "v", account, roster: { bots }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local, session: memory() });
    engine.start();
    const at = document.createElement("div");
    document.body.append(at);
    root = createRoot(at);
    flushSync(() => root.render(<App engine={engine} />));
  };
  const go = (slug: string, over = {}): void => flushSync(() => engine.router.go({ bot: slug, ...over }));
  const stream = (slug: string): FakeEventSource => FakeEventSource.sources.filter((x) => x.url.startsWith(`/api/bots/${slug}/stream?`)).at(-1) as FakeEventSource;
  const come = (slug: string, ids: number[]): void => flushSync(() => {
    stream(slug).emit("history", { firstId: ids[0] ?? 0, lastId: ids.at(-1) ?? 0, unreadId: 0 });
    for (const id of ids) stream(slug).emit("message", msg(slug, id));
    stream(slug).emit("ready", state);
  });
  const wait = (ms: number): Promise<void> => new Promise((r) => setTimeout(r, ms));
  // The page reports after its next frame and two timers (openings.ts). Waiting for two frames
  // and queued zero-delay timers guarantees running after the page's callbacks without a 60 ms sleep.
  const painted = async (): Promise<void> => {
    await new Promise((r) => requestAnimationFrame(r));
    await new Promise((r) => requestAnimationFrame(r));
    for (let i = 0; i < 3; i++) await wait(0);
  };
  const words = (): string[] => sent.map(({ body: b }) => [b.opened, b.source, b.outcome, b.shownMs != null && "shown", b.readyMs != null && "ready", b.endedMs != null && "ended"].filter(Boolean).join(" "));
  const ms = (one: { body: BotChatOpeningReport } | undefined, time: "shownMs" | "readyMs" | "endedMs"): number => one?.body[time] ?? NaN;
  const save = (slug: string, ids: number[]): void =>
    new OfflineCache(local).saveThread("1", slug, `th-${slug}`, { ...emptyThread(), ready: true, messages: ids.map((id) => msg(slug, id)) });

  test("only the initial saved chat uses the first paint from the static page", async () => {
    save("chief", [1]);
    save("helper", [2]);
    performance.mark("bots-saved-painted");
    const first = performance.getEntriesByName("bots-saved-painted")[0]!.startTime;
    try {
      begin("/bots/chief");
      come("chief", [1]);
      await painted();
      expect(ms(sent[0], "shownMs")).toBe(Math.round(first * 100) / 100);
      go("helper");
      come("helper", [2]);
      await painted();
      expect(words()).toEqual(["load saved ready shown ready", "switch saved ready shown ready"]);
      expect(ms(sent[1], "shownMs") === ms(sent[0], "shownMs")).toBe(false);
    } finally {
      performance.clearMarks("bots-saved-painted");
    }
  });

  test("a page loaded at a chat, and switches shown from the stream, memory and the saved copy, are each reported once", async () => {
    save("helper", [7, 8]);
    begin("/bots/chief");
    await painted();
    expect(sent).toEqual([]); // nothing is on screen yet
    come("chief", [1, 2]);
    await painted();
    expect(words()).toEqual(["load stream ready shown ready"]);

    const before = performance.now();
    go("scout");
    await wait(80);
    come("scout", [3]);
    await painted();
    expect(words().slice(1)).toEqual(["switch stream ready shown ready"]);
    expect(ms(sent[1], "shownMs")).toBeGreaterThanOrEqual(75);
    expect(performance.now() - before).toBeGreaterThanOrEqual(ms(sent[1], "shownMs"));

    const waited: number[] = []; // until the stream came, by when the chat had been shown
    let tapped = performance.now();
    go("chief");
    await wait(80);
    waited.push(performance.now() - tapped);
    expect(sent).toHaveLength(2); // shown, but not live yet
    flushSync(() => stream("chief").emit("ready", state));
    await painted();
    tapped = performance.now();
    go("helper");
    await wait(80);
    waited.push(performance.now() - tapped);
    come("helper", [7, 8, 9]);
    await painted();
    expect(words().slice(2)).toEqual(["switch memory ready shown ready", "switch saved ready shown ready"]);
    for (const [i, one] of sent.slice(2).entries()) {
      expect(waited[i]).toBeGreaterThan(ms(one, "shownMs"));
      expect(ms(one, "readyMs")).toBeGreaterThanOrEqual(75);
    }
    await wait(50);
    expect(sent).toHaveLength(4);
  });

  test("a full load counts from the navigation's start, a switch from the tap", async () => {
    begin("/bots/chief");
    come("chief", [1]);
    await painted();
    const now = performance.now();
    expect(ms(sent[0], "shownMs")).toBeGreaterThan(now - 200);
    expect(now).toBeGreaterThanOrEqual(ms(sent[0], "shownMs"));
    // the tap was 300 ms before the page got to it
    const tapped = performance.now() - 300;
    Object.defineProperty(window, "event", { configurable: true, value: { timeStamp: tapped } });
    go("scout");
    Object.defineProperty(window, "event", { configurable: true, value: undefined });
    come("scout", [2]);
    await painted();
    expect(ms(sent[1], "shownMs")).toBeGreaterThanOrEqual(300);
    expect(performance.now() - tapped).toBeGreaterThanOrEqual(ms(sent[1], "shownMs"));
  });

  test("an empty chat is shown once it says so", async () => {
    begin("/bots/chief");
    await painted();
    come("chief", []);
    expect(document.body.textContent).toContain("No messages in this thread yet");
    await painted();
    expect(words()).toEqual(["load stream ready shown ready"]);
  });

  test("one left before its messages show, or before it is live, is reported with the time waited", async () => {
    save("helper", [7]);
    begin("/bots");
    go("chief");
    await wait(80);
    go("helper"); // whose copy shows at once
    await wait(80);
    flushSync(() => engine.router.go({}));
    await painted();
    expect(words()).toEqual(["switch stream left ended", "switch saved left shown ended"]);
    for (const one of sent) expect(ms(one, "endedMs")).toBeGreaterThanOrEqual(75);
  });

  test("a living page over the chat ends its opening, and closing it opens the chat again", async () => {
    begin("/bots/chief/pages/example-plan");
    come("chief", [1]);
    await painted();
    expect(sent).toEqual([]); // the chat is not on screen
    go("chief");
    await painted();
    expect(words()).toEqual(["switch memory ready shown ready"]);
  });

  test("one whose stream cannot be reached is reported as failed, once", async () => {
    begin("/bots");
    go("chief");
    for (const pause of [320, 1020, 0]) {
      expect(sent).toEqual([]);
      stream("chief").onerror?.();
      await wait(pause);
    }
    await painted();
    expect(words()).toEqual(["switch stream failed ended"]);
    expect(ms(sent[0], "endedMs")).toBeGreaterThan(1300);
    go("scout");
    await painted();
    expect(sent).toHaveLength(1);
  });

  test("hiding the page ends it, with what was waited until then; one begun hidden is left out", async () => {
    begin("/bots");
    go("chief");
    await wait(80);
    visible = "hidden";
    document.dispatchEvent(new Event("visibilitychange"));
    expect(words()).toEqual(["switch stream hidden ended"]); // at once: the page may be gone next
    expect(sent[0]?.keepalive).toBe(true);
    expect(ms(sent[0], "endedMs")).toBeGreaterThanOrEqual(75);
    go("scout");
    visible = "visible";
    document.dispatchEvent(new Event("visibilitychange"));
    come("scout", [1]);
    await painted();
    expect(sent).toHaveLength(1);
  });

  test("what a closing page has to report goes with the next one, for its account alone", async () => {
    begin("/bots");
    go("chief");
    await wait(80);
    window.dispatchEvent(new Event("pagehide"));
    await painted();
    expect(sent).toEqual([]); // a request made now may be lost
    const next = async (account: string): Promise<void> => {
      flushSync(() => root.unmount());
      engine.stop();
      begin("/bots", account);
      await painted();
    };
    await next("1");
    expect(words()).toEqual(["switch stream left ended"]);
    expect(ms(sent[0], "endedMs")).toBeGreaterThanOrEqual(75);
    await next("1");
    expect(sent).toHaveLength(1);
    go("chief");
    window.dispatchEvent(new Event("pagehide"));
    await next("2");
    expect(sent).toHaveLength(1);
  });

  test("a full load that was hidden on its way is left out", async () => {
    const real = performance.getEntriesByType;
    performance.getEntriesByType = ((type: string) => (type === "visibility-state" ? [{ name: "hidden" }, { name: "visible" }] : [])) as typeof real;
    try {
      begin("/bots/chief");
      come("chief", [1]);
      await painted();
      expect(sent).toEqual([]);
      go("scout");
      come("scout", [2]);
      await painted();
      expect(words()).toEqual(["switch stream ready shown ready"]);
    } finally {
      performance.getEntriesByType = real;
    }
  });

  test("nothing is sent offline, before messages show, or twice; what could not be sent goes later", async () => {
    begin("/bots");
    go("chief");
    go("scout");
    await wait(80);
    expect(sent).toEqual([]); // chief's waits until scout's messages are on screen
    online = false;
    come("scout", [1]);
    await painted();
    expect(sent).toEqual([]);
    online = true;
    answer = () => new Response("restarting", { status: 503 });
    go("chief");
    come("chief", [2]);
    await painted();
    expect(sent).toHaveLength(3);
    answer = () => new Response(null, { status: 400 });
    sent.length = 0;
    // the connection was lost, and is back
    stream("chief").onerror?.();
    await wait(320);
    come("chief", [2]);
    await painted();
    expect(words()).toEqual(["switch stream left ended", "switch stream ready shown ready", "switch stream ready shown ready"]);
    // refused: not again
    go("scout");
    come("scout", []);
    await painted();
    expect(sent).toHaveLength(4);
  });

  test("a report whose answer is lost is sent again as the same one, also by the next page; each opening has its own", async () => {
    begin("/bots/chief");
    answer = () => { throw new TypeError("Failed to fetch"); }; // the server has it all the same
    come("chief", [1]);
    await painted();
    answer = () => new Response(null, { status: 204 });
    go("scout");
    come("scout", [2]);
    await painted();
    const ids = sent.map((s) => s.body.reportId);
    expect(words()).toEqual(["load stream ready shown ready", "load stream ready shown ready", "switch stream ready shown ready"]);
    expect(ids[0]).toMatch(/^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/);
    expect([ids[1] === ids[0], ids[2] === ids[0]]).toEqual([true, false]);
    // one that the next page sends keeps its id as well
    go("helper");
    window.dispatchEvent(new Event("pagehide"));
    const kept = local.read<BotChatOpeningReport[]>("cache:openings:1")?.[0]?.reportId;
    flushSync(() => root.unmount());
    engine.stop();
    begin("/bots");
    await painted();
    expect([typeof kept, sent.at(-1)?.body.reportId]).toEqual(["string", kept]);
  });

  test("a report has the fixed words and times, and nothing of the chat", async () => {
    begin("/bots/chief?message=1");
    come("chief", [1, 2]);
    await painted();
    go("scout", { thread: "" });
    go("helper");
    await painted();
    go("chief");
    await painted();
    expect(raw).toHaveLength(3);
    for (const body of raw) {
      expect(body).toMatch(/^\{"reportId":"[0-9a-f-]{36}","opened":"(load|switch)","source":"(memory|saved|stream)","outcome":"(ready|left|hidden|failed)"(,"(shown|ready|ended)Ms":\d+(\.\d{1,2})?)+\}$/);
    }
  });
});

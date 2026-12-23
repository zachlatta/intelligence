import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, loadWebScript, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";
import type { BotRosterRow, BotStreamCard, BotStreamMessage } from "./api/types.gen.ts";
import { mountMCPAppCard } from "./bots/mcp_host.ts";
import { Engine } from "./bots_next/engine.ts";
import { Haptics, type HapticCue } from "./bots_next/haptics.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import type { Need } from "./bots_next/needs.ts";

function memory(): KeyValue & { data: Map<string, string> } {
  const data = new Map<string, string>();
  return {
    data,
    read: <T>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => {
      if (v === null) data.delete(k);
      else data.set(k, JSON.stringify(v));
      return true;
    },
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

const bot = (slug: string, id = `bot-${slug}`): BotRosterRow => ({
  id, slug, name: slug[0]!.toUpperCase() + slug.slice(1), avatar: slug[0]!.toUpperCase(), tone: 0, role: "helper",
  status: "active", archived: false, primary: false, label: "Idle", unread: 0, preview: "", lastMessageRole: "",
  lastMessageAt: null, fromOwner: false, sender: "", waiting: null, waitingGoals: 0, goalTitle: "", goalStatus: "",
  openGoals: 0, model: "claude/claude-opus-5-6", modelIsGroup: false, host: "host-1", defaultThreadId: `th-${slug}`,
});

const proposalNeed = (id = "00000000-0000-0000-0000-000000000010"): Need => ({
  key: `proposal:${id}`, kind: "proposal", id, asker: "Scout", text: "Run a test workflow",
  askedAt: "2026-12-23T10:00:00Z", action: "decide", botId: "bot-scout", threadId: "th-scout", revision: 1, older: false, lostFiles: false,
});

const runNeed = (id = "00000000-0000-0000-0000-000000000020"): Need => ({
  key: `run:${id}`, kind: "run", id, asker: "Scout", text: "Which color?",
  askedAt: "2026-12-23T10:00:00Z", action: "answer", botId: "bot-scout", threadId: "th-scout", revision: 0, older: false, lostFiles: false,
});

const failedNeed = (id = "00000000-0000-0000-0000-000000000030"): Need => ({
  key: `failed:${id}`, kind: "failed", id, asker: "Scout", text: "Turn failed",
  askedAt: "2026-12-23T10:00:00Z", action: "retry", botId: "bot-scout", threadId: "th-scout", revision: 0, older: false, lostFiles: false,
});

const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 0));

describe("bots_next haptics", () => {
  let dom: DomEnv;
  let played: string[];
  let engine: Engine | null;
  let origFetch: typeof globalThis.fetch;

  beforeEach(() => {
    dom = installDom({ url: "https://intelligence.example.com/bots" });
    played = [];
    engine = null;
    origFetch = globalThis.fetch;
    (globalThis as unknown as { EventSource: unknown }).EventSource = FakeEventSource;
    FakeEventSource.sources = [];
    (globalThis as unknown as { IntelligenceHaptics?: { postMessage: (c: string) => void } }).IntelligenceHaptics = {
      postMessage: (cue: string) => { played.push(cue); },
    };
  });

  afterEach(async () => {
    engine?.stop();
    globalThis.fetch = origFetch;
    delete (globalThis as unknown as { IntelligenceHaptics?: unknown }).IntelligenceHaptics;
    await dom.cleanup();
  });

  test("Haptics is a silent no-op without the native bridge and deduplicates across reloads", () => {
    delete (globalThis as unknown as { IntelligenceHaptics?: unknown }).IntelligenceHaptics;
    const session = memory();
    const noBridge = new Haptics({ session });
    expect(noBridge.play("tick")).toBe(false);
    expect(noBridge.once("k1", "confirm")).toBe(false);
    expect(played).toEqual([]);

    // Throwing bridge never throws to callers.
    const throwing = new Haptics({
      session: memory(),
      bridge: () => ({ postMessage: () => { throw new Error("bridge closed"); } }),
    });
    expect(throwing.play("tick")).toBe(false);

    // With bridge: once() plays at most once per key+cue and persists across reload.
    const calls: HapticCue[] = [];
    const bridge = () => ({ postMessage: (c: string) => { calls.push(c as HapticCue); } });
    const shared = memory();
    const h1 = new Haptics({ session: shared, bridge });
    expect(h1.once("send:m1", "tick")).toBe(true);
    expect(h1.once("send:m1", "tick")).toBe(false);
    expect(h1.once("send:m1", "reject")).toBe(true);
    expect(h1.once("send:m1", "reject")).toBe(false);

    const h2 = new Haptics({ session: shared, bridge });
    expect(h2.once("send:m1", "tick")).toBe(false);
    expect(h2.once("send:m1", "reject")).toBe(false);
    expect(h2.once("send:m1", "confirm")).toBe(true);
    expect(calls).toEqual(["tick", "reject", "confirm"]);
  });

  test("manual send ticks once, failed send rejects once across retries, and offline resend is silent", async () => {
    const local = memory();
    const session = memory();
    engine = new Engine({
      boot: { version: "v", account: "1", roster: { bots: [bot("scout")] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local,
      session,
    });

    // 1. Successful manual send: exactly one tick, no confirm.
    globalThis.fetch = (async () => new Response(JSON.stringify({ id: 101 }), { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    await engine.send("bot-scout", "th-scout", "Hello", []);
    expect(played).toEqual(["tick"]);

    // 2. Manual send refused by server: tick once on send, reject once on failure.
    played.length = 0;
    globalThis.fetch = (async () => new Response(JSON.stringify({ error: "Refused" }), { status: 400, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    await engine.send("bot-scout", "th-scout", "Bad", []).catch(() => {});
    expect(played).toEqual(["tick", "reject"]);

    // Retrying the same failed message does not tick again and does not reject again.
    const failedMsg = engine.outbox.all().find((m) => m.status === "failed")!;
    expect(failedMsg).toBeDefined();
    played.length = 0;
    engine.outbox.retry(failedMsg.clientId);
    await settle();
    expect(played).toEqual([]);

    // 3. Offline send: ticks once on manual send, no reject while waiting, silent when auto-resend succeeds.
    played.length = 0;
    globalThis.fetch = (async () => { throw new TypeError("Failed to fetch"); }) as unknown as typeof fetch;
    await engine.send("bot-scout", "th-scout", "Offline msg", []).catch(() => {});
    expect(played).toEqual(["tick"]);
    const waitingMsg = engine.outbox.all().find((m) => m.status === "waiting")!;
    expect(waitingMsg).toBeDefined();

    played.length = 0;
    globalThis.fetch = (async () => new Response(JSON.stringify({ id: 102 }), { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    engine.outbox.flush(true);
    await settle();
    expect(played).toEqual([]);

    // 4. Reload with existing failed outbox item is completely silent.
    engine.stop();
    played.length = 0;
    engine = new Engine({
      boot: { version: "v", account: "1", roster: { bots: [bot("scout")] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local,
      session,
    });
    await settle();
    expect(played).toEqual([]);
  });

  test("opening or switching chats ticks once; background SSE, streaming, incoming replies, and reloads stay silent", () => {
    const local = memory();
    const session = memory();
    engine = new Engine({
      boot: { version: "v", account: "1", roster: { bots: [bot("scout"), bot("maple")] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local,
      session,
    });

    // Starting the engine and receiving background roster/needs SSE events is silent.
    engine.start();
    const rosterStream = FakeEventSource.sources[0]!;
    rosterStream.emit("roster", JSON.stringify({ bots: [bot("scout"), bot("maple")] }));
    rosterStream.emit("needs", JSON.stringify({ items: [], total: 0, recent: 0 }));
    expect(played).toEqual([]);

    // Opening a chat ticks once.
    engine.router.go({ bot: "scout" });
    expect(played).toEqual(["tick"]);

    // Receiving streaming activity, incoming bot reply, turns, ready on chat SSE is silent.
    played.length = 0;
    const chatStream = FakeEventSource.sources[1]!;
    chatStream.emit("turns", JSON.stringify({ turns: [{ id: "t1", status: "running", agentId: "a1", agentUrl: "", error: "" }] }));
    chatStream.emit("activity", JSON.stringify({ turnId: "t1", agentId: "a1", text: "Streaming...", html: "<p>Streaming...</p>", doing: "Writing", steps: [] }));
    const incoming: BotStreamMessage = { id: 50, threadId: "th-scout", role: "bot", originClass: "bot", html: "<p>Done</p>", turnId: "t1", createdAt: "2026-12-23T10:00:00Z" } as BotStreamMessage;
    chatStream.emit("message", JSON.stringify(incoming));
    chatStream.emit("ready", JSON.stringify({ status: "active", goals: [] }));
    expect(played).toEqual([]);

    // Navigating to the already-open chat is silent.
    engine.router.go({ bot: "scout" });
    expect(played).toEqual([]);

    // Switching to another bot ticks once.
    engine.router.go({ bot: "maple" });
    expect(played).toEqual(["tick"]);

    // Switching threads within the same bot ticks once.
    played.length = 0;
    engine.router.go({ bot: "maple", thread: "th-2" });
    expect(played).toEqual(["tick"]);

    // Replace navigation (e.g. workspace tab switch handled by tab button) does not double-tick in router.
    played.length = 0;
    engine.router.go({ bot: "maple", thread: "th-2", tab: "goals" }, "replace");
    expect(played).toEqual([]);
  });

  test("decisions follow server response, never press, and deduplicate across NeedsYou and MCP App card views", async () => {
    const local = memory();
    const session = memory();
    engine = new Engine({
      boot: { version: "v", account: "1", roster: { bots: [bot("scout")] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local,
      session,
    });

    // Server answer gates confirm: nothing fires before the fetch resolves.
    let resolveFetch!: (r: Response) => void;
    globalThis.fetch = (() => new Promise<Response>((r) => { resolveFetch = r; })) as unknown as typeof fetch;
    const p1 = proposalNeed("00000000-0000-0000-0000-000000000001");
    const pending = engine.decide(p1, true);
    expect(played).toEqual([]); // never on press!

    resolveFetch(new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } }));
    expect(await pending).toBe(true);
    expect(played).toEqual(["confirm"]);

    // Second view of the same proposal (inline MCP App card) does NOT play confirm again!
    const card: BotStreamCard = {
      id: "card-1", server: "intelligence", resourceUri: "ui://intelligence/review",
      toolName: "show_proposal", appUrl: "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview",
      structuredContent: {},
    };
    const mounted = mountMCPAppCard(card, {
      onDecision: (outcome, key) => { engine!.haptics.once(key, outcome); },
    });
    const fakeFrame = { postMessage: () => {} } as unknown as Window;
    Object.defineProperty(mounted.iframe, "contentWindow", { value: fakeFrame, configurable: true });
    window.dispatchEvent(new MessageEvent("message", {
      source: fakeFrame,
      origin: window.location.origin,
      data: { jsonrpc: "2.0", method: "intelligence/decision-result", params: { outcome: "confirm", targetKind: "proposal", targetId: p1.id } },
    }));
    expect(played).toEqual(["confirm"]); // still only once!

    // A different proposal decided in the MCP App card DOES play confirm once.
    const p2Id = "00000000-0000-0000-0000-000000000002";
    window.dispatchEvent(new MessageEvent("message", {
      source: fakeFrame,
      origin: window.location.origin,
      data: { jsonrpc: "2.0", method: "intelligence/decision-result", params: { outcome: "confirm", targetKind: "proposal", targetId: p2Id } },
    }));
    expect(played).toEqual(["confirm", "confirm"]);

    // First-party undo action plays confirm on server 200 and reject on server error.
    played.length = 0;
    globalThis.fetch = (async () => new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    window.dispatchEvent(new MessageEvent("message", {
      source: fakeFrame,
      origin: window.location.origin,
      data: { jsonrpc: "2.0", id: 9, method: "intelligence/undo-proposal", params: { id: p2Id } },
    }));
    await settle();
    expect(played).toEqual(["confirm"]);

    // External (non-first-party) MCP App iframe cannot trigger haptics.
    const externalCard: BotStreamCard = {
      id: "card-ext", server: "other", resourceUri: "ui://other/widget",
      toolName: "widget", appUrl: "/api/bots/mcp/resource?server=other&uri=ui%3A%2F%2Fother%2Fwidget",
      structuredContent: {},
    };
    const extMounted = mountMCPAppCard(externalCard, {
      onDecision: (outcome, key) => { engine!.haptics.once(key, outcome); },
    });
    const extFrame = { postMessage: () => {} } as unknown as Window;
    Object.defineProperty(extMounted.iframe, "contentWindow", { value: extFrame, configurable: true });
    window.dispatchEvent(new MessageEvent("message", {
      source: extFrame,
      origin: "null",
      data: { jsonrpc: "2.0", method: "intelligence/decision-result", params: { outcome: "confirm", targetKind: "proposal", targetId: "00000000-0000-0000-0000-000000000099" } },
    }));
    expect(played).toEqual(["confirm"]); // unchanged!

    // Refused decision plays reject once; retrying and failing again stays silent.
    played.length = 0;
    globalThis.fetch = (async () => new Response(JSON.stringify({ error: "Conflict" }), { status: 409, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    const p3 = proposalNeed("00000000-0000-0000-0000-000000000003");
    expect(await engine.decide(p3, true)).toBe(false);
    expect(played).toEqual(["reject"]);
    expect(await engine.decide(p3, true)).toBe(false);
    expect(played).toEqual(["reject"]);

    // replyRun and dismiss follow server outcome too.
    played.length = 0;
    globalThis.fetch = (async () => new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    expect(await engine.replyRun(runNeed(), "Sage green", 7)).toBe("ok");
    expect(await engine.dismiss(failedNeed())).toBe(true);
    expect(played).toEqual(["confirm", "confirm"]);

    mounted.destroy();
    extMounted.destroy();
  });

  test("dictation invokes onstart and user onstop without firing on programmatic stop", async () => {
    loadWebScript("dictation.js");
    document.body.innerHTML = `<textarea id="t"></textarea><div id="row"><button id="mic" type="button">Mic</button></div>`;
    const text = document.getElementById("t") as HTMLTextAreaElement;
    const mic = document.getElementById("mic") as HTMLButtonElement;
    const row = document.getElementById("row") as HTMLDivElement;

    // Stub media/audio/ws so dictation starts cleanly and can be stopped.
    Object.defineProperty(navigator, "mediaDevices", {
      configurable: true,
      value: { getUserMedia: async () => ({ getTracks: () => [{ stop: () => {} }] }) },
    });
    class FakeAudioCtx {
      sampleRate = 16000;
      state = "running";
      destination = {};
      audioWorklet = { addModule: async () => {} };
      createMediaStreamSource() { return { connect: () => {} }; }
      close() { return Promise.resolve(); }
    }
    (window as unknown as { AudioContext: unknown }).AudioContext = FakeAudioCtx;
    (globalThis as unknown as { AudioWorkletNode: unknown }).AudioWorkletNode = class {
      port = { onmessage: null };
      connect() {}
    };
    (globalThis as unknown as { WebSocket: unknown }).WebSocket = class {
      static OPEN = 1;
      readyState = 1;
      send() {}
      close() {}
    };
    globalThis.fetch = (async () => new Response(JSON.stringify({ token: "tok", url: "wss://example.com/ws?" }), {
      status: 200, headers: { "Content-Type": "application/json" },
    })) as unknown as typeof fetch;

    const events: string[] = [];
    const ctrl = window.dictation!({
      text,
      tokenPath: "/api/dictation/token",
      mic,
      row,
      large: true,
      label: () => "Send",
      send: () => { events.push("send"); },
      onstart: () => { events.push("start"); },
      onstop: (action: string, willSend: boolean) => { events.push(`stop:${action}:${willSend}`); },
      warn: () => {},
    });

    // User clicks mic -> start; user clicks cancel -> user stop.
    mic.click();
    await settle();
    const cancel = document.querySelector<HTMLButtonElement>('[data-act="cancel"]')!;
    cancel.click();
    await settle();
    expect(events).toEqual(["start", "stop:cancel:false"]);

    // Programmatic stop (switching chats) does NOT fire onstop.
    events.length = 0;
    mic.click();
    await settle();
    ctrl.stop();
    await settle();
    expect(events).toEqual(["start"]);

    ctrl.destroy();
  });
});

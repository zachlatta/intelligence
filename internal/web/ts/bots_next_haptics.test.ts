import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { createElement } from "react";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import { installDom, loadWebScript, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";
import type { BotRosterRow, BotStreamCard, BotStreamMessage } from "./api/types.gen.ts";
import { mountMCPAppCard } from "./bots/mcp_host.ts";
import { ChatPane } from "./bots_next/chat.tsx";
import { emptyThread } from "./bots_next/chatstate.ts";
import { Composer } from "./bots_next/composer.tsx";
import { Engine } from "./bots_next/engine.ts";
import { Settings } from "./bots_next/forms.tsx";
import { GoalsTab } from "./bots_next/goals.tsx";
import { Haptics, type HapticCue } from "./bots_next/haptics.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import type { Need } from "./bots_next/needs.ts";
import { RoutinesTab } from "./bots_next/routines.tsx";
import { EngineContext } from "./bots_next/ui.tsx";
import { Workspace } from "./bots_next/workspace.tsx";
import { opening, resetQueriesForTest } from "./bots_next/workspace_data.ts";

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
  id, slug, name: slug[0]!.toUpperCase() + slug.slice(1), avatar: slug[0]!.toUpperCase(), tone: 0, avatarShape: "", avatarColor: "", role: "helper",
  status: "active", archived: false, primary: false, label: "Idle", unread: 0, preview: "", lastMessageRole: "",
  lastMessageAt: null, fromOwner: false, sender: "", waiting: null, waitingGoals: 0, goalTitle: "", goalStatus: "", runningGoals: [],
  openGoals: 0, model: "claude/claude-opus-5-6", modelIsGroup: false, host: "host-1", defaultThreadId: `th-${slug}`,
});

const noAdvice = {
  adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false, link: "", postId: "", postBotName: "", postText: "", postRequestId: "",
  askerKind: "bot", askerVerified: true, askerRunId: "", askerHost: "", askerClaimed: "", reason: "", operation: "", groupKey: "", groupCount: 1, botUpdate: null,
};

const proposalNeed = (id = "00000000-0000-0000-0000-000000000010"): Need => ({
  key: `proposal:${id}`, kind: "proposal", id, asker: "Scout", text: "Run a test workflow",
  askedAt: "2026-12-23T10:00:00Z", action: "decide", botId: "bot-scout", threadId: "th-scout", revision: 1, older: false, waiting: 0, lostFiles: false, ...noAdvice,
});

const runNeed = (id = "00000000-0000-0000-0000-000000000020"): Need => ({
  key: `run:${id}`, kind: "run", id, asker: "Scout", text: "Which color?",
  askedAt: "2026-12-23T10:00:00Z", action: "answer", botId: "bot-scout", threadId: "th-scout", revision: 0, older: false, waiting: 0, lostFiles: false, ...noAdvice,
});

const failedNeed = (id = "00000000-0000-0000-0000-000000000030"): Need => ({
  key: `failed:${id}`, kind: "failed", id, asker: "Scout", text: "Turn failed",
  askedAt: "2026-12-23T10:00:00Z", action: "retry", botId: "bot-scout", threadId: "th-scout", revision: 0, older: false, waiting: 0, lostFiles: false, ...noAdvice,
});

const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 0));

describe("bots_next haptics", () => {
  let dom: DomEnv;
  let played: string[];
  let engine: Engine | null;
  let origFetch: typeof globalThis.fetch;

  beforeEach(() => {
    resetQueriesForTest();
    dom = installDom({ url: "https://intelligence.example.com/bots" });
    played = [];
    engine = null;
    origFetch = globalThis.fetch;
    (globalThis as unknown as { EventSource: unknown }).EventSource = FakeEventSource;
    FakeEventSource.sources = [];
    window.IntelligenceHaptics = {
      postMessage: (cue: string) => { played.push(cue); },
    };
  });

  afterEach(async () => {
    engine?.stop();
    globalThis.fetch = origFetch;
    await dom.cleanup();
    resetQueriesForTest();
  });

  test("Haptics is a silent no-op without the native bridge and deduplicates across reloads", () => {
    delete window.IntelligenceHaptics;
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

    // Second view of the same proposal revision (inline MCP App card) does NOT play confirm again!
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
    const sendCardDecision = (params: Record<string, unknown>) => {
      window.dispatchEvent(new MessageEvent("message", {
        source: fakeFrame,
        origin: window.location.origin,
        data: { jsonrpc: "2.0", method: "intelligence/decision-result", params },
      }));
    };
    sendCardDecision({ outcome: "confirm", targetKind: "proposal", targetId: p1.id, targetVersion: "1" });
    expect(played).toEqual(["confirm"]); // same revision: still only once!

    // M1: A newer revision of the same proposal DOES play confirm again, and repeat of rev 2 is silent.
    sendCardDecision({ outcome: "confirm", targetKind: "proposal", targetId: p1.id, targetVersion: "2" });
    sendCardDecision({ outcome: "confirm", targetKind: "proposal", targetId: p1.id, targetVersion: "2" });
    expect(played).toEqual(["confirm", "confirm"]);

    // M1: A second sign-off ask on the same run plays confirm again; repeat of the same ask does not.
    played.length = 0;
    const runId = "00000000-0000-0000-0000-000000000044";
    sendCardDecision({ outcome: "confirm", targetKind: "signoff", targetId: runId, targetVersion: "77" });
    sendCardDecision({ outcome: "confirm", targetKind: "signoff", targetId: runId, targetVersion: "77" });
    sendCardDecision({ outcome: "confirm", targetKind: "signoff", targetId: runId, targetVersion: "88" });
    expect(played).toEqual(["confirm", "confirm"]);

    // A sign-off decided in the card shares its key with the same ask answered in Needs you.
    expect(engine.haptics.once(`decision:run:${runId}:77`, "confirm")).toBe(false);

    // M1: A re-edited schedule (new version_us) plays confirm again; repeat of the same version does not.
    played.length = 0;
    const schedId = "00000000-0000-0000-0000-000000000055";
    sendCardDecision({ outcome: "confirm", targetKind: "schedule", targetId: schedId, targetVersion: "1766145600100000" });
    sendCardDecision({ outcome: "confirm", targetKind: "schedule", targetId: schedId, targetVersion: "1766145600100000" });
    sendCardDecision({ outcome: "confirm", targetKind: "schedule", targetId: schedId, targetVersion: "1766145600200000" });
    expect(played).toEqual(["confirm", "confirm"]);

    // M2: Permission requests share one canonical key across NeedsYou and the chat's MCP App card.
    played.length = 0;
    const permId = "00000000-0000-0000-0000-000000000066";
    const permNeed: Need = {
      key: `permission:${permId}:0`, kind: "permission", id: permId, asker: "Scout", text: "Grant temporary access",
      askedAt: "2026-12-23T10:00:00Z", action: "decide", botId: "bot-scout", threadId: "th-scout", revision: 0, older: false, waiting: 0, lostFiles: false, ...noAdvice,
    };
    globalThis.fetch = (async () => new Response(JSON.stringify({ error: "Expired" }), { status: 409, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    expect(await engine.decide(permNeed, true)).toBe(false);
    expect(played).toEqual(["reject"]);
    // Same permission failing in the chat card must NOT play reject a second time.
    sendCardDecision({ outcome: "reject", targetKind: "agent_token", targetId: permId });
    expect(played).toEqual(["reject"]);
    // And approving in the chat card then seeing NeedsYou must play confirm at most once (and survive reload).
    sendCardDecision({ outcome: "confirm", targetKind: "agent_token", targetId: permId });
    globalThis.fetch = (async () => new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    expect(await engine.decide(permNeed, true)).toBe(true);
    expect(played).toEqual(["reject", "confirm"]);

    // Reload after a decision: a new Engine sharing session storage must NOT play confirm again.
    const reloaded = new Engine({
      boot: { version: "v", account: "1", roster: { bots: [bot("scout")] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local,
      session,
    });
    expect(reloaded.haptics.once(`decision:permission:${permId}`, "confirm")).toBe(false);
    expect(reloaded.haptics.once(`decision:proposal:${p1.id}:1`, "confirm")).toBe(false);
    reloaded.stop();
    expect(played).toEqual(["reject", "confirm"]);

    // First-party undo action plays confirm on server 200.
    const p2Id = "00000000-0000-0000-0000-000000000002";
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

  test("M3: dictation stop tick fires immediately on tap over a slow socket, and Composer stop-and-send plays exactly one tick", async () => {
    loadWebScript("dictation.js");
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

    // Slow WebSocket: stays open until the test explicitly emits Termination.
    let activeWs: { onopen?: () => void; onmessage?: (e: { data: string }) => void; onclose?: (e: { code: number }) => void; close: () => void } | null = null;
    (globalThis as unknown as { WebSocket: unknown }).WebSocket = class {
      static OPEN = 1;
      readyState = 1;
      onopen?: () => void;
      onmessage?: (e: { data: string }) => void;
      onclose?: (e: { code: number }) => void;
      constructor() {
        activeWs = this;
        queueMicrotask(() => this.onopen?.());
      }
      send() {}
      close() {}
    };
    globalThis.fetch = (async (url: string | URL) => {
      const s = String(url);
      if (s.includes("/api/dictation/token")) {
        return new Response(JSON.stringify({ token: "tok", url: "wss://example.com/ws?" }), {
          status: 200, headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({ id: 201 }), { status: 200, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;

    engine = new Engine({
      boot: { version: "v", account: "1", roster: { bots: [bot("scout")] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "/api/dictation/token", pingMs: 60_000 },
      local: memory(),
      session: memory(),
    });
    const host = document.createElement("div");
    document.body.append(host);
    const root: Root = createRoot(host);
    flushSync(() => {
      root.render(
        createElement(EngineContext.Provider, { value: engine },
          createElement(Composer, { bot: bot("scout"), threadId: "th-scout", shown: true, onSend: () => {}, resizing: (fn) => fn() }),
        ),
      );
    });

    // Tap mic -> immediate start tick.
    const mic = host.querySelector<HTMLButtonElement>('button[aria-label="Dictate"]')!;
    mic.click();
    await settle();
    expect(played).toEqual(["tick"]);

    // Dictated transcript arrives on the live socket.
    activeWs!.onmessage?.({ data: JSON.stringify({ type: "Turn", turn_order: 0, transcript: "Hello from voice" }) });
    played.length = 0;

    // Tap Send on the dictation bar while the socket is still slow (has NOT sent Termination yet):
    // stop tick MUST fire immediately on tap!
    const sendBtn = host.querySelector<HTMLButtonElement>('[data-act="send"]')!;
    sendBtn.click();
    expect(played).toEqual(["tick"]);

    // Now the slow socket finally terminates and Composer submits the message: MUST NOT play a second tick!
    activeWs!.onmessage?.({ data: JSON.stringify({ type: "Termination" }) });
    await settle();
    await settle();
    expect(played).toEqual(["tick"]);

    // Programmatic stop (hiding the composer when switching chats) must NOT fire a stop tick.
    played.length = 0;
    mic.click();
    await settle();
    expect(played).toEqual(["tick"]);
    played.length = 0;
    flushSync(() => {
      root.render(
        createElement(EngineContext.Provider, { value: engine },
          createElement(Composer, { bot: bot("scout"), threadId: "th-scout", shown: false, onSend: () => {}, resizing: (fn) => fn() }),
        ),
      );
    });
    await settle();
    expect(played).toEqual([]);

    // End the session: it waits up to 8 s for its last words, and would write them to a page that is
    // gone, in the middle of another test.
    activeWs!.onmessage?.({ data: JSON.stringify({ type: "Termination" }) });
    await settle();
    expect(host.querySelector<HTMLElement>(".dictation")!.hidden).toBe(true);

    flushSync(() => root.unmount());
  });

  test("M4/M5: Pause/Resume buttons and representative toggles play one tick per press", async () => {
    const activeBot = bot("scout");
    const pausedBot = { ...bot("maple"), status: "paused" };
    engine = new Engine({
      boot: { version: "v", account: "1", roster: { bots: [activeBot, pausedBot] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local: memory(),
      session: memory(),
    });
    // Seed a chat thread with a running goal so ChatPane renders GoalStrip (with Pause) and ThreadMenu.
    engine.store.set({
      threads: {
        "th-scout": {
          ...emptyThread(),
          ready: true,
          bot: {
            status: "active",
            goals: [{ id: "g1", threadId: "th-scout", title: "Ship haptics", status: "active", question: "", roundCount: 1, maxRounds: 5, elapsedMs: 1000, tokensUsed: 100 }],
          } as never,
        },
      },
    });

    globalThis.fetch = (async (url: string | URL, init?: RequestInit) => {
      const s = String(url);
      if (s === "/api/sql") {
        const body = JSON.parse(String(init?.body ?? "{}")) as { query?: string };
        const q = body.query ?? "";
        if (q.includes("FROM bot_goals")) {
          return new Response(JSON.stringify({
            columns: [],
            rows: [
              ["g1", "bot-scout", "th-scout", "Active goal", "Obj", "Crit", "active", "owner", 1, 5, 0, 0, 0, 100, 1000, "", "", "", ""],
              ["g2", "bot-scout", "th-scout", "Paused goal", "Obj", "Crit", "paused", "owner", 1, 5, 0, 0, 0, 100, 1000, "", "", "", ""],
            ],
          }), { status: 200, headers: { "Content-Type": "application/json" } });
        }
        if (q.includes("FROM bot_routine_status")) {
          return new Response(JSON.stringify({
            columns: [],
            rows: [
              ["r1", "Morning check", "Check inbox", "0 7 * * *", "UTC", "", "skip", "background", "active", "", null, "", "", true, 3, 0, 0],
              ["r2", "Evening check", "Check logs", "0 20 * * *", "UTC", "", "skip", "background", "paused", "", null, "", "", true, 3, 0, 0],
            ],
          }), { status: 200, headers: { "Content-Type": "application/json" } });
        }
        if (q.includes("FROM bot_status")) {
          return new Response(JSON.stringify({
            columns: [],
            rows: [["Scout", "🧭", "Helper", false, "", "", "claude", "claude-opus-5-6", "", "", "", "", "paseo", "", "important", "", "", "", "", "", false, false]],
          }), { status: 200, headers: { "Content-Type": "application/json" } });
        }
        return new Response(JSON.stringify({ columns: [], rows: [] }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;

    const host = document.createElement("div");
    document.body.append(host);
    const root: Root = createRoot(host);

    // 1. ChatPane: GoalStrip Pause button + ThreadMenu toggle.
    flushSync(() => {
      root.render(createElement(EngineContext.Provider, { value: engine }, createElement(ChatPane, { botId: "bot-scout", threadId: "th-scout", shown: true })));
    });
    const chatPause = [...host.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "Pause")!;
    const threadBtn = host.querySelector<HTMLButtonElement>('button[aria-label="Scout: threads"]')!;
    chatPause.click();
    threadBtn.click();
    expect(played).toEqual(["tick", "tick"]);

    // 2. GoalsTab: Pause & Resume buttons + Activity timeline disclosure.
    played.length = 0;
    flushSync(() => {
      root.render(createElement(EngineContext.Provider, { value: engine }, createElement(GoalsTab, { bot: activeBot })));
    });
    await settle();
    await settle();
    const goalPause = [...host.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "Pause")!;
    const goalResume = [...host.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "Resume")!;
    const timelineSummary = [...host.querySelectorAll<HTMLElement>("summary")].find((s) => s.textContent?.includes("Activity timeline"))!;
    goalPause.click();
    goalResume.click();
    timelineSummary.click();
    expect(played).toEqual(["tick", "tick", "tick"]);

    // 3. RoutinesTab: Pause & Resume buttons + Firing log disclosure.
    played.length = 0;
    flushSync(() => {
      root.render(createElement(EngineContext.Provider, { value: engine }, createElement(RoutinesTab, { bot: activeBot })));
    });
    await settle();
    await settle();
    const routinePause = [...host.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "Pause")!;
    const routineResume = [...host.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "Resume")!;
    const firingSummary = [...host.querySelectorAll<HTMLElement>("summary")].find((s) => s.textContent?.includes("Firing log"))!;
    routinePause.click();
    routineResume.click();
    firingSummary.click();
    expect(played).toEqual(["tick", "tick", "tick"]);

    // 4. Settings: Pause bot / Resume bot buttons.
    played.length = 0;
    flushSync(() => {
      root.render(createElement(EngineContext.Provider, { value: engine }, createElement(Settings, { bot: activeBot })));
    });
    await settle();
    await settle();
    const pauseBotBtn = [...host.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "Pause bot")!;
    pauseBotBtn.click();
    expect(played).toEqual(["tick"]);

    played.length = 0;
    flushSync(() => {
      root.render(createElement(EngineContext.Provider, { value: engine }, createElement(Settings, { bot: pausedBot })));
    });
    await settle();
    await settle();
    const resumeBotBtn = [...host.querySelectorAll<HTMLButtonElement>("button")].find((b) => b.textContent === "Resume bot")!;
    resumeBotBtn.click();
    expect(played).toEqual(["tick"]);

    flushSync(() => root.unmount());
  });

  test("workspace tabs tick on a switch, and the current tab still closes an open editor", async () => {
    engine = new Engine({
      boot: { version: "v", account: "1", roster: { bots: [bot("scout")] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 },
      local: memory(),
      session: memory(),
    });
    globalThis.fetch = (async () => new Response(JSON.stringify({ columns: [], rows: [] }), { status: 200, headers: { "Content-Type": "application/json" } })) as unknown as typeof fetch;
    engine.router.go({ bot: "scout", tab: "pages" });
    opening.path = "pages/notes.md";
    const host = document.createElement("div");
    document.body.append(host);
    const root: Root = createRoot(host);
    flushSync(() => {
      root.render(createElement(EngineContext.Provider, { value: engine }, createElement(Workspace, { bot: bot("scout"), threadId: "th-scout", tab: "pages" })));
    });
    await settle();
    expect(host.querySelector("[data-editor]")).not.toBeNull();
    played.length = 0;

    const tab = (selected: boolean) => host.querySelector<HTMLButtonElement>(`[role="tab"][aria-selected="${selected}"]`)!;
    flushSync(() => tab(true).click());
    expect(host.querySelector("[data-editor]")).toBeNull();
    expect(played).toEqual([]);

    flushSync(() => tab(false).click());
    expect(played).toEqual(["tick"]);
    flushSync(() => root.unmount());
  });
});

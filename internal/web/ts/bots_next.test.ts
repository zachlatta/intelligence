import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";
import type { BotRosterRow, BotStreamGoal, BotStreamMessage, BotStreamState, BotStreamTurn } from "./api/types.gen.ts";
import { SKILLS_DIR } from "./bots/logic.ts";
import { applyEvent, chatItems, emptyThread, lastMessageId, threadCancelTarget, threadGoals, threadStatus, type OutMessage, type ThreadState } from "./bots_next/chatstate.ts";
import { Engine } from "./bots_next/engine.ts";
import { patchHTML } from "./bots_next/html.ts";
import { Drafts, ScrollPlaces, type KeyValue } from "./bots_next/memory.ts";
import { Outbox, withFiles, type OutboxDeps } from "./bots_next/outbox.ts";
import { parseRoute, routeURL, Router } from "./bots_next/router.ts";
import { groups, preview } from "./bots_next/roster.tsx";
import { Scroller } from "./bots_next/scroll.ts";
import { followViewport } from "./bots_next/viewport.ts";
import { cadenceText, everyText, firingLabel, groupFiles } from "./bots_next/workspace_data.ts";

// The new Bots app's logic (ts/bots_next/). testdata/bots_next_browser.py tests the app itself.

const msg = (id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage =>
  ({ id, threadId: "th-1", role: "bot", originClass: "bot", html: `<p>${id}</p>`, turnId: "", createdAt: "2026-12-21T10:00:00Z", ...over }) as BotStreamMessage;
const turn = (id: string, status: string, over: Partial<BotStreamTurn> = {}): BotStreamTurn =>
  ({ id, status, agentId: `agent-${id}`, agentUrl: "", error: "", ...over }) as BotStreamTurn;
const activity = (turnId: string, text: string) => ({ turnId, agentId: `agent-${turnId}`, text, html: `<p>${text}</p>`, tools: [] });
const state = (goals: Partial<BotStreamGoal>[] = [], status = "active"): BotStreamState => ({ status, goals }) as unknown as BotStreamState;
const keys = (t: ThreadState, out: OutMessage[] = []): string[] => chatItems(t, out).map((i) => `${i.kind}:${i.key}`);

function memory(): KeyValue & { data: Map<string, string> } {
  const data = new Map<string, string>();
  return {
    data,
    read: <T>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void data.set(k, JSON.stringify(v)),
  };
}

const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 0));

describe("a thread's state", () => {
  test("messages are kept once, in order, and only this thread's", () => {
    let t = emptyThread();
    for (const m of [msg(2), msg(1), msg(2), msg(3, { threadId: "th-2" })]) t = applyEvent(t, "th-1", "message", m);
    expect(t.messages.map((m) => m.id)).toEqual([1, 2]);
    expect(lastMessageId(t)).toBe(2);
    expect(applyEvent(t, "th-1", "message", msg(2))).toBe(t);
  });

  test("a live reply becomes its message in place, though the turn's end arrives first", () => {
    let t = applyEvent(emptyThread(), "th-1", "turns", { turns: [turn("a", "running")] });
    expect(keys(t)).toEqual(["live:turn-a"]);
    t = applyEvent(t, "th-1", "activity", activity("a", "Hello"));
    t = applyEvent(t, "th-1", "turns", { turns: [turn("a", "succeeded")] });
    expect(keys(t)).toEqual(["live:turn-a"]);
    t = applyEvent(t, "th-1", "message", msg(5, { turnId: "a" }));
    expect(keys(t)).toEqual(["message:turn-a"]);
    // the transcript still holds what was posted: it is not shown again
    expect(applyEvent(t, "th-1", "activity", activity("a", "Hello"))).toBe(t);
    expect(keys(applyEvent(t, "th-1", "activity", { ...activity("", ""), turnId: "" }))).toEqual(["message:turn-a"]);
  });

  test("a turn that ended while the stream was away leaves no live reply", () => {
    let t = applyEvent(emptyThread(), "th-1", "turns", { turns: [turn("a", "running")] });
    t = applyEvent(t, "th-1", "activity", activity("a", "Hel"));
    t = applyEvent(t, "th-1", "turns", { turns: [turn("a", "canceled")] });
    t = applyEvent(t, "th-1", "ready", state());
    expect(keys(t)).toEqual([]);
  });

  test("several turns can be live at once, each with its own reply", () => {
    let t = applyEvent(emptyThread(), "th-1", "turns", { turns: [turn("b", "running"), turn("a", "running"), turn("c", "queued")] });
    t = applyEvent(t, "th-1", "activity", activity("a", "First"));
    t = applyEvent(t, "th-1", "activity", activity("b", "Second"));
    expect(chatItems(t, []).map((i) => i.kind === "live" && i.activity?.text)).toEqual(["First", "Second"]);
    expect(threadCancelTarget(t)).toBe("a");
    t = applyEvent(t, "th-1", "message", msg(9, { turnId: "a" }));
    expect(keys(t)).toEqual(["message:turn-a", "live:turn-b"]);
  });

  test("goals and the state shown are the thread's own", () => {
    const t = applyEvent(emptyThread(), "th-1", "bot", state([{ id: "g1", threadId: "th-1" }, { id: "g2", threadId: "th-2" }, { id: "g3", threadId: "th-1" }]));
    expect(threadGoals(t, "th-1").map((g) => g.id)).toEqual(["g1", "g3"]);
    expect(threadStatus(t)).toBe("");
    const queued = applyEvent(t, "th-1", "turns", { turns: [turn("b", "queued"), turn("a", "queued")] });
    expect(threadStatus(queued)).toBe("Queued (2)");
    expect(threadCancelTarget(queued)).toBe("a");
    expect(threadStatus(applyEvent(emptyThread(), "th-1", "bot", state([], "paused")))).toBe("Paused");
  });

  test("a sent message and the one that comes back are one row; a failed turn says so", () => {
    const out = { clientId: "x", threadId: "th-1", status: "sent" } as OutMessage;
    expect(keys(emptyThread(), [out])).toEqual(["out:c-x"]);
    let t = applyEvent(emptyThread(), "th-1", "message", msg(1, { role: "user", clientMessageId: "x", turnId: "a" }));
    expect(keys(t, [out])).toEqual(["message:c-x"]);
    t = applyEvent(t, "th-1", "turns", { turns: [turn("a", "failed")] });
    expect(keys(t)).toEqual(["message:c-x", "failed:failed-a"]);
  });

  test("cards reach the message they belong to", () => {
    const t = applyEvent(emptyThread(), "th-1", "message", msg(1));
    const cards = [{ id: "card-1" }] as NonNullable<BotStreamMessage["cards"]>;
    expect(applyEvent(t, "th-1", "cards", { messageId: 1, cards }).messages[0]?.cards).toEqual(cards);
    expect(applyEvent(t, "th-1", "cards", { messageId: 7, cards })).toBe(t);
  });
});

describe("the outbox", () => {
  const make = (post: OutboxDeps["post"], storage = memory()) => {
    let n = 0;
    const box = new Outbox({ storage, changed: () => {}, post, newId: () => `id-${++n}` });
    return { box, storage };
  };

  test("a retry sends the same id and words", async () => {
    const posts: string[] = [];
    let fail = true;
    const { box } = make(async (_bot, body) => {
      posts.push(`${body.clientMessageId}:${body.text}`);
      if (fail) throw new Error("the server is restarting");
      return { id: 7 };
    });
    await box.send("bot-1", "th-1", "Hello").catch(() => {});
    expect(box.all().map((m) => [m.status, m.error, m.text])).toEqual([["failed", "the server is restarting", "Hello"]]);
    fail = false;
    box.retry("id-1");
    expect(box.all()[0]?.status).toBe("sending");
    await settle();
    expect(posts).toEqual(["id-1:Hello", "id-1:Hello"]);
    expect(box.all()[0]?.status).toBe("sent");
    box.retry("id-1"); // sent: nothing to do
    await settle();
    expect(posts).toHaveLength(2);
    box.arrived("id-1");
    expect(box.all()).toEqual([]);
  });

  test("one thread's messages go in order; another thread does not wait", async () => {
    const started: string[] = [];
    const release: (() => void)[] = [];
    const { box } = make((_b, body) => {
      started.push(body.text);
      return new Promise((r) => release.push(() => r({ id: started.length })));
    });
    const all = [box.send("b", "th-1", "one"), box.send("b", "th-1", "two"), box.send("b", "th-2", "other")];
    await settle();
    expect(started).toEqual(["one", "other"]);
    release[0]?.();
    await settle();
    expect(started).toEqual(["one", "other", "two"]);
    for (const r of release) r();
    await Promise.all(all);
  });

  test("a reload keeps what was not sent, as failed; files not uploaded are asked for again", () => {
    const { box, storage } = make(() => new Promise(() => {}));
    void box.send("b", "th-1", "words");
    void box.send("b", "th-2", "with a file", [{ name: "a.png", isImage: true, reference: "", upload: () => new Promise(() => {}) }]);
    const again = make(() => new Promise(() => {}), storage).box;
    expect(again.all().map((m) => [m.text, m.status, Boolean(m.lostFiles)])).toEqual([["words", "failed", false], ["with a file", "failed", true]]);
    again.keepBots(new Set(["other"]));
    expect(again.all()).toEqual([]);
  });

  test("files are uploaded once, and their references go under the words", async () => {
    let uploads = 0;
    let fail = true;
    const texts: string[] = [];
    const { box } = make(async (_b, body) => {
      texts.push(body.text);
      if (fail) throw new Error("no");
      return { id: 1 };
    });
    const file = { name: "a.png", isImage: true, reference: "", upload: async () => `[attachment:${++uploads}]` };
    await box.send("b", "th-1", "Look", [file]).catch(() => {});
    fail = false;
    box.retry("id-1");
    await settle();
    expect(uploads).toBe(1);
    expect(texts).toEqual(["Look\n\nAttached images:\n[attachment:1]", "Look\n\nAttached images:\n[attachment:1]"]);
    expect(withFiles("", [{ isImage: false, reference: "[attachment:2]" }])).toBe("Attached files:\n[attachment:2]");
  });
});

describe("addresses", () => {
  test("a route and its address are each other's", () => {
    for (const path of ["/bots-next", "/bots-next?new=1", "/bots-next/chief", "/bots-next/chief?thread=th-1#goals", "/bots-next/chief/pages/weekly-plan"]) {
      expect(routeURL(parseRoute(new URL(path, "https://example.com")))).toBe(path);
    }
    expect(parseRoute(new URL("/bots-next/chief#nothing", "https://example.com")).tab).toBe("");
  });
});

test("drafts and places are kept by thread, and dropped with their bot", () => {
  const store = memory();
  const d = new Drafts(store);
  d.set("b1", "th-1", "one");
  d.set("b2", "th-2", "two");
  expect(new Drafts(store).get("th-2")).toBe("two");
  d.keepBots(new Set(["b1"]));
  expect([new Drafts(store).get("th-1"), new Drafts(store).get("th-2")]).toEqual(["one", ""]);
  const p = new ScrollPlaces(store);
  p.set("th-1", { end: false, key: "m-1", top: -4 });
  p.save();
  expect(new ScrollPlaces(store).get("th-1")).toEqual({ end: false, key: "m-1", top: -4 });
  expect(new ScrollPlaces(store).get("th-9")).toEqual({ end: true });
});

test("the roster's rows and groups", () => {
  const row = (over: Partial<BotRosterRow>): BotRosterRow =>
    ({ name: "Chief", slug: "chief", role: "Plans", status: "active", archived: false, label: "Idle", preview: "", lastMessageRole: "", goalTitle: "", goalStatus: "", ...over }) as BotRosterRow;
  expect(preview(row({ goalTitle: "Tidy", goalStatus: "needs_input", label: "Running" }))).toEqual({ text: "Needs input · Tidy", tone: "ask" });
  expect(preview(row({ goalTitle: "Tidy", goalStatus: "active" })).text).toBe("Goal: Tidy");
  expect(preview(row({ label: "Running", preview: "x" })).text).toBe("Working…");
  expect(preview(row({ preview: "Hi", lastMessageRole: "user" })).text).toBe("You: Hi");
  expect(preview(row({})).text).toBe("Plans");
  expect(preview(row({ role: "" })).text).toBe("No messages yet");
  const g = groups([row({}), row({ name: "Helper", status: "paused" }), row({ name: "Gone", archived: true, status: "archived" })], "");
  expect([g.active.length, g.paused[0]?.name, g.archived[0]?.name]).toEqual([1, "Helper", "Gone"]);
  expect(groups([row({}), row({ name: "Scout", slug: "scout", role: "Watches feeds" })], "feeds scout").active.map((b) => b.name)).toEqual(["Scout"]);
});

test("the workspace's words are the classic page's", () => {
  expect([5400, 1800, 45, 7200].map(everyText)).toEqual(["1h30m", "30m", "45s", "2h"]);
  const c = (cron: string): string => cadenceText({ cron, everySeconds: null, runAt: "" });
  expect(["0 7 * * *", "5 18 * * 1-5", "15 * * * *", "*/5 * * * *", "0 9 * * 1"].map(c)).toEqual(
    ["daily at 07:00", "weekdays at 18:05", "hourly at :15", "cron */5 * * * *", "Mondays at 09:00"]);
  expect(cadenceText({ cron: "", everySeconds: 60, runAt: "" })).toBe("every 1m");
  expect(cadenceText({ cron: "", everySeconds: null, runAt: "2026-12-21T10:00:00Z" })).toBe("once");
  expect(firingLabel("gate_skipped", "")).toEqual(["gate skipped · no model run", "green"]);
  expect(firingLabel("started", "failed")).toEqual(["started · turn failed", "red"]);
  const g = groupFiles(["MEMORY.md", "SOUL.md", "notes.txt", "pages/plan.md", "pages/a/b.md", `${SKILLS_DIR}/x/SKILL.md`, "memory/1.md"].map((p) => [p, "bot", 1, 1, ""]));
  expect(g.skills).toHaveLength(1);
  expect([g.pages, g.soul, g.memory].map((x) => x.map((f) => f.path))).toEqual([["pages/plan.md"], ["SOUL.md"], ["MEMORY.md", "memory/1.md", "notes.txt", "pages/a/b.md"]]);
});

describe("in a page", () => {
  let dom: DomEnv;
  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots-next/chief" });
  });
  afterEach(() => dom.cleanup());

  test("patchHTML replaces only the blocks that changed", () => {
    const el = document.createElement("div");
    patchHTML(el, "<p>One</p><p>Tw</p>");
    const [one, two] = [...el.children];
    expect(patchHTML(el, "<p>One</p><p>Two</p><p>Three</p>")).toHaveLength(2);
    expect(el.children[0]).toBe(one as Element);
    expect(el.children[1]).not.toBe(two as Element);
    patchHTML(el, "<p>One</p>");
    expect(el.innerHTML).toBe("<p>One</p>");
  });

  test("the router goes, comes back, and leaves an address opened directly", () => {
    const seen: string[] = [];
    const r = new Router((x) => seen.push(x.bot));
    r.back({ bot: "scout" }); // nothing before it in the app
    expect(window.location.pathname).toBe("/bots-next/scout");
    r.go({ bot: "chief", tab: "memory" });
    r.go({ bot: "chief", tab: "memory" });
    expect(window.location.href).toBe("https://example.com/bots-next/chief#memory");
    expect(seen).toEqual(["scout", "chief"]);
    expect(window.history.state).toEqual({ depth: 1 });
    r.close();
  });

  // a box 100 px high with rows of the given heights, laid out by hand
  function chat(heights: number[]): { box: HTMLElement; s: Scroller; ends: boolean[]; scroll: (top: number, tell?: boolean) => void; heights: number[] } {
    const box = document.createElement("div");
    const content = document.createElement("div");
    box.append(content);
    document.body.append(box);
    let top = 0;
    const total = (): number => heights.reduce((a, b) => a + b, 0);
    const clamp = (v: number): number => Math.min(Math.max(0, v), Math.max(0, total() - 100));
    Object.defineProperties(box, {
      clientHeight: { get: () => 100 }, scrollHeight: { get: total },
      scrollTop: { get: () => (top = clamp(top)), set: (v: number) => (top = clamp(v)) },
    });
    box.getBoundingClientRect = () => ({ top: 0, height: 100 }) as DOMRect;
    heights.forEach((_, i) => {
      const row = document.createElement("div");
      row.dataset.key = `k${i}`;
      row.getBoundingClientRect = () => ({ top: heights.slice(0, i).reduce((a, b) => a + b, 0) - box.scrollTop, height: heights[i] ?? 0 }) as DOMRect;
      content.append(row);
    });
    const ends: boolean[] = [];
    const s = new Scroller(box, content, { end: (v) => ends.push(v) });
    return { box, s, ends, heights, scroll: (v, tell = true) => {
      box.scrollTop = v;
      if (tell) box.dispatchEvent(new Event("scroll"));
    } };
  }

  test("at its end a chat follows; scrolled up, what is read stays put", () => {
    const c = chat([200, 200, 200]);
    c.s.settle();
    expect(c.box.scrollTop).toBe(500);
    c.heights[2] = 300;
    c.s.settle();
    expect(c.box.scrollTop).toBe(600);
    c.scroll(590);
    expect([c.s.atEnd, c.ends]).toEqual([false, [false]]);
    c.heights[2] = 500; // the reply grows below
    c.s.settle();
    expect(c.box.scrollTop).toBe(590);
    c.heights[0] = 250; // an image loads above
    c.s.settle();
    expect(c.box.scrollTop).toBe(640);
    const place = c.s.current();
    c.s.toEnd();
    expect(c.s.current()).toEqual({ end: true });
    c.s.restore(place);
    expect(c.box.scrollTop).toBe(640);
    c.s.restore({ end: false, key: "gone", top: 0 });
    expect(c.s.atEnd).toBe(true);
  });

  test("within a long message too, what is read stays put when something above it grows", () => {
    const c = chat([400, 200]);
    const row = c.box.querySelector("[data-key=k0]") as HTMLElement;
    let above = 50; // an image in the message, still loading
    for (const at of [() => 0, () => above, () => above + 100]) {
      const block = document.createElement("p");
      block.getBoundingClientRect = () => ({ top: row.getBoundingClientRect().top + at(), height: 100 }) as DOMRect;
      row.append(block);
    }
    c.s.settle();
    c.scroll(170);
    above = 90;
    c.heights[0] = 440;
    c.s.settle();
    expect(c.box.scrollTop).toBe(210);
  });

  test("a scroll the page has not been told of yet is not undone", () => {
    const c = chat([200, 200, 200]);
    c.s.settle();
    c.scroll(450, false);
    c.heights[2] = 260;
    c.s.settle();
    expect([c.box.scrollTop, c.s.atEnd]).toEqual([450, false]);
    c.scroll(420, false);
    c.heights[2] = 300;
    c.s.settle();
    expect(c.box.scrollTop).toBe(420);
  });

  test("the app is the part of the screen an iOS keyboard leaves", () => {
    const vv = Object.assign(new dom.window.EventTarget() as unknown as EventTarget, { height: 800, offsetTop: 0, scale: 1 });
    const win = { visualViewport: vv, innerHeight: 800 } as unknown as Window;
    const root = document.createElement("div");
    const stop = followViewport(root, win);
    Object.assign(vv, { height: 450, offsetTop: 30 });
    vv.dispatchEvent(new Event("resize"));
    expect([root.style.getPropertyValue("--app-height"), root.style.getPropertyValue("--app-top"), root.hasAttribute("data-keyboard")]).toEqual(["450px", "30px", true]);
    Object.assign(vv, { height: 200, scale: 2 }); // zoomed in with two fingers
    vv.dispatchEvent(new Event("resize"));
    expect(root.style.getPropertyValue("--app-height")).toBe("450px");
    stop();
  });

  test("the engine shows a chat once it is all there, resumes after its last message, and sleeps well", async () => {
    FakeEventSource.sources.length = 0;
    const real = globalThis.EventSource;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    const realFetch = globalThis.fetch;
    const posts: string[] = [];
    let focused = true;
    document.hasFocus = () => focused;
    globalThis.fetch = (async (url: string) => (posts.push(String(url)), new Response(JSON.stringify({ columns: [], rows: [] }), { headers: { "Content-Type": "application/json" } }))) as unknown as typeof fetch;
    const row = { id: "b1", slug: "chief", name: "Chief", archived: false, defaultThreadId: "th-1" } as BotRosterRow;
    const engine = new Engine({ boot: { version: "v", roster: { bots: [row] }, presets: [], dictation: "", pingMs: 60_000 }, local: memory(), session: memory() });
    try {
      engine.start();
      const live = (): FakeEventSource => {
        const s = FakeEventSource.sources.filter((x) => x.url.startsWith("/api/bots/b1/stream"));
        return s[s.length - 1] as FakeEventSource;
      };
      expect(live().url).toBe("/api/bots/b1/stream?thread=th-1");
      const first = live();
      first.emit("message", msg(4));
      first.emit("message", msg(5));
      expect(engine.store.get().threads["th-1"]?.messages).toEqual([]);
      first.emit("ready", state());
      expect(engine.store.get().threads["th-1"]?.messages.map((m) => m.id)).toEqual([4, 5]);
      engine.reconnect();
      expect(live().url).toBe("/api/bots/b1/stream?thread=th-1&after_event_id=5&cards=all");
      first.emit("message", msg(6)); // the old connection's last words
      live().emit("message", msg(6));
      live().emit("message", msg(6));
      expect(engine.store.get().threads["th-1"]?.messages.map((m) => m.id)).toEqual([4, 5, 6]);
      expect(engine.botOf("chief")?.id).toBe("b1");
      // read once in view and focused, and not before
      const reads = (): number => posts.filter((u) => u === "/api/bots/b1/read").length;
      focused = false;
      const before = reads();
      live().emit("message", msg(7));
      expect(reads()).toBe(before);
      focused = true;
      window.dispatchEvent(new Event("focus"));
      window.dispatchEvent(new Event("focus"));
      expect(reads()).toBe(before + 1);
      expect(engine.botOf("nobody")).toBe(undefined);
      await settle();
    } finally {
      engine.stop();
      globalThis.EventSource = real;
      globalThis.fetch = realFetch;
    }
  });
});

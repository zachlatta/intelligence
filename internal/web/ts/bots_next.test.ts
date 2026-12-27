import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";
import type { BotRosterRow, BotStreamGoal, BotStreamMessage, BotStreamPost, BotStreamStart, BotStreamState, BotStreamTurn } from "./api/types.gen.ts";
import { SKILLS_DIR } from "./bots/logic.ts";
import { applyEvent, chatItems, emptyThread, hasNewer, hasOlder, isOpen, lastMessageId, liveStatus, openAt, startText, threadCancelTarget, threadGoals, threadStatus, withNewer, withOlder, withWindow, type OutMessage, type ThreadState } from "./bots_next/chatstate.ts";
import { hitSpeaker, messageSearchQuery, parseSearchRow, searchTerms, snippetSegments } from "./bots_next/search.ts";
import { answerTo, Engine, type GoalRef } from "./bots_next/engine.ts";
import { hitInDetails, splitDetails } from "./bots_next/details.ts";
import { messageText, tableText } from "./bots_next/copy.ts";
import { colour, tokens } from "./bots_next/highlight.ts";
import { patchHTML } from "./bots_next/html.ts";
import { Drafts, ScrollPlaces, type Draft, type KeyValue } from "./bots_next/memory.ts";
import { Outbox, withFiles, type OutboxDeps } from "./bots_next/outbox.ts";
import { BASE, parseRoute, routeURL, Router } from "./bots_next/router.ts";
import { groups, preview } from "./bots_next/roster.tsx";
import { INACTIVE_MS, Scroller } from "./bots_next/scroll.ts";
import { Tab, type Locks } from "./bots_next/tabs.ts";
import { LocalText } from "./bots_next/ui.tsx";
import { followViewport, touchOnly } from "./bots_next/viewport.ts";
import { cadenceText, everyText, firingLabel, groupFiles, routineRow } from "./bots_next/workspace_data.ts";

// The Bots app's logic (ts/bots_next/). browsertest/testdata/bots_next_browser.py tests the app itself.

const msg = (id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage =>
  ({ id, threadId: "th-1", role: "bot", originClass: "bot", html: `<p>${id}</p>`, turnId: "", createdAt: "2026-12-21T10:00:00Z", ...over }) as BotStreamMessage;
const turn = (id: string, status: string, over: Partial<BotStreamTurn> = {}): BotStreamTurn =>
  ({ id, status, agentId: `agent-${id}`, agentUrl: "", error: "", ...over }) as BotStreamTurn;
const activity = (turnId: string, text: string) => ({ turnId, agentId: `agent-${turnId}`, text, html: `<p>${text}</p>`, doing: "Writing its reply", steps: [] });
const start = (turnId: string, over: Partial<BotStreamStart> = {}): BotStreamStart => ({
  turnId, kind: "message", routineName: "", retrying: false, retryAt: null, reason: "no model was available",
  detail: "could not start: No eligible model", uncertain: false, canRetry: true, createdAt: "2026-12-21T10:30:00Z", ...over,
});
const state = (goals: Partial<BotStreamGoal>[] = [], status = "active"): BotStreamState => ({ status, goals }) as unknown as BotStreamState;
const keys = (t: ThreadState, out: OutMessage[] = []): string[] => chatItems(t, out).map((i) => `${i.kind}:${i.key}`);

function memory(): KeyValue & { data: Map<string, string> } {
  const data = new Map<string, string>();
  return {
    data,
    read: <T>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void (v === null ? data.delete(k) : data.set(k, JSON.stringify(v))),
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

/** browserLocks are one browser's: names held until what was asked to run under them is done. */
function browserLocks(): Locks {
  const held = new Set<string>();
  return {
    request: async (name: string, fn: () => Promise<unknown>) => {
      held.add(name);
      try {
        return await fn();
      } finally {
        held.delete(name);
      }
    },
    query: async () => ({ held: [...held].map((name) => ({ name })), pending: [] }),
  } as unknown as Locks;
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

  for (const open of [false, true]) {
    test(`an answer that was put right takes the place of the cut one in a chat that ${open ? "is open" : "opens"}`, () => {
      let t = emptyThread();
      for (const m of [msg(1, { body: "The boat", rev: "r1" }), msg(2, { body: "Next" })]) t = applyEvent(t, "th-1", "message", m);
      if (open) t = applyEvent(t, "th-1", "ready", state());
      t = applyEvent(t, "th-1", "message", msg(1, { body: "The boathouse is free.", html: "<p>The boathouse is free.</p>", rev: "r2" }));
      expect(t.messages.map((m) => [m.id, m.body])).toEqual([[1, "The boathouse is free."], [2, "Next"]]);
      expect(t.messages[0]?.html).toBe("<p>The boathouse is free.</p>");
    });
  }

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
    // one that waits for an answer is first, and the main chat has every one of them
    const asking = applyEvent(t, "th-1", "bot", state([{ id: "g1", threadId: "th-1", status: "active" }, { id: "g2", threadId: "th-2", status: "needs_input" }, { id: "g3", threadId: "th-1", status: "needs_input" }, { id: "g4", threadId: "th-2", status: "active" }]));
    expect(threadGoals(asking, "th-1").map((g) => g.id)).toEqual(["g3", "g1"]);
    expect(threadGoals(asking, "th-1", true).map((g) => g.id)).toEqual(["g2", "g3", "g1", "g4"]);
    // a main chat that is only the owner's says nothing of what runs elsewhere: the background has that
    const apart = { ...asking, bot: { ...asking.bot, ownerMain: true, background: { threadId: "th-3" } } } as unknown as ThreadState;
    expect(threadGoals(apart, "th-1", true).map((g) => g.id)).toEqual(["g2", "g3", "g1"]);
    expect(threadGoals(apart, "th-3").map((g) => g.id)).toEqual(["g1", "g4"]);
    const posted = { ...asking, bot: { ...asking.bot, goals: (asking.bot?.goals ?? []).map((g) => ({ ...g, posted: true })) } } as ThreadState;
    expect(threadGoals(posted, "th-1", true).map((g) => g.id)).toEqual(["g3", "g1", "g4"]); // its question is a post there
    const p = { id: "p", reason: "decision", status: "posted" } as unknown as BotStreamPost;
    const row = chatItems({ ...asking, messages: [msg(9, { post: p })], bot: { ...asking.bot, posts: [{ ...p, status: "answered" }] } as unknown as BotStreamState }, []);
    expect(row[0]?.kind === "message" && row[0].post?.status).toBe("answered"); // as it is now
    expect(threadStatus(t)).toBe("");
    const queued = applyEvent(t, "th-1", "turns", { turns: [turn("b", "queued"), turn("a", "queued")] });
    expect(threadStatus(queued)).toBe("Queued (2)");
    expect(threadCancelTarget(queued)).toBe("a");
    // two at once, a chat turn and a routine's: Stop ends the one the server says is the thread's
    let both = applyEvent(queued, "th-1", "turns", { turns: [turn("routine", "running"), turn("chat", "running"), turn("old", "succeeded")] });
    expect(threadCancelTarget(both)).toBe("chat");
    both = applyEvent(both, "th-1", "bot", { ...state(), activeTurnId: "routine" });
    expect(threadCancelTarget(both)).toBe("routine");
    both = applyEvent(both, "th-1", "bot", { ...state(), activeTurnId: "old" });
    expect(threadCancelTarget(both)).toBe("chat");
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

  test("an ack is a message of its own: the turn works on, and a failure after it is still said", () => {
    let t = applyEvent(emptyThread(), "th-1", "message", msg(1, { role: "user", turnId: "a", fromOwner: true }));
    t = applyEvent(t, "th-1", "turns", { turns: [turn("a", "running", { startedAt: "2026-12-21T10:00:01Z" })] });
    t = applyEvent(t, "th-1", "activity", activity("a", ""));
    t = applyEvent(t, "th-1", "message", msg(2, { turnId: "a", ack: true }));
    expect(keys(t)).toEqual(["message:m-1", "message:m-2", "live:turn-a"]);
    expect(liveStatus(t)?.text).toBe("Writing its reply"); // not "Finishing up"
    const failed = applyEvent(applyEvent(t, "th-1", "turns", { turns: [turn("a", "failed")] }), "th-1", "ready", state());
    expect(keys(failed)).toEqual(["message:m-1", "message:m-2", "failed:failed-a"]);
    t = applyEvent(applyEvent(t, "th-1", "turns", { turns: [turn("a", "succeeded")] }), "th-1", "message", msg(3, { turnId: "a" }));
    expect(keys(t)).toEqual(["message:m-1", "message:m-2", "message:turn-a"]);
  });

  test("a turn that could not start is said once, under the last message it had", () => {
    let t = emptyThread();
    for (const id of [1, 2]) t = applyEvent(t, "th-1", "message", msg(id, { role: "user", turnId: "a" }));
    t = applyEvent(t, "th-1", "turns", { turns: [turn("a", "failed")] });
    t = applyEvent(t, "th-1", "starts", { starts: [start("a")] });
    expect(keys(t)).toEqual(["message:m-1", "message:m-2"]); // and no "This turn failed" beside it
    expect(chatItems(t, []).map((i) => i.kind === "message" && i.start?.turnId)).toEqual([undefined, "a"]);
    t = applyEvent(t, "th-1", "starts", { starts: [] }); // it started, then failed
    expect(keys(t)).toEqual(["message:m-1", "message:m-2", "failed:failed-a"]);
  });

  test("a routine's or goal's turn that could not start is a notice at its time; a message's waits for its message", () => {
    let t = applyEvent(emptyThread(), "th-1", "message", msg(1));
    t = applyEvent(t, "th-1", "message", msg(2, { createdAt: "2026-12-21T11:00:00Z" }));
    const starts = [
      start("late", { kind: "goal", createdAt: "2026-12-21T12:00:00Z" }),
      start("second", { kind: "heartbeat", createdAt: "2026-12-21T10:40:00Z" }),
      start("first", { kind: "routine", routineName: "Reminder" }),
      start("unseen"),
    ];
    t = applyEvent(t, "th-1", "starts", { starts });
    expect(keys(t)).toEqual(["message:m-1", "start:start-first", "start:start-second", "message:m-2", "start:start-late"]);
    // a goal's round that took a message is said under it
    t = applyEvent(t, "th-1", "message", msg(3, { role: "user", turnId: "late", createdAt: "2026-12-21T12:30:00Z" }));
    expect(keys(t)).toEqual(["message:m-1", "start:start-first", "start:start-second", "message:m-2", "message:m-3"]);
  });

  test("a start's line says why, whether it is tried again, and what to do", () => {
    const said = (over: Partial<BotStreamStart>): string => {
      const l = startText(start("a", over));
      return l.before + (l.at ? `<${l.at}>` : "") + l.after;
    };
    expect(said({ retrying: true, canRetry: false, retryAt: "2026-12-21T10:35:00Z" })).toBe("Not answered yet: no model was available. Trying again at <2026-12-21T10:35:00Z>.");
    expect(said({ retrying: true, canRetry: false })).toBe("Not answered yet: no model was available. Trying again now.");
    expect(said({})).toBe("Not answered: no model was available.");
    expect(said({ uncertain: true })).toBe("Not answered: no model was available. It may have started, so it was not tried again by itself: check before you retry.");
    expect(said({ kind: "routine", routineName: "Reminder" })).toBe("Reminder did not run: no model was available.");
    expect(said({ kind: "heartbeat", retrying: true })).toBe("A scheduled run has not run yet: no model was available. Trying again now.");
    expect(said({ kind: "goal", canRetry: false })).toBe("This goal's next round did not run: no model was available. Resume the goal to go on.");
  });

  test("older messages go on top, and no row below them changes its key", () => {
    let t = applyEvent(emptyThread(), "th-1", "history", { firstId: 1, lastId: 6, unreadId: 6 });
    expect(hasOlder(t)).toBe(false); // nothing to load before
    for (const m of [msg(5, { turnId: "a" }), msg(6, { turnId: "a" })]) t = applyEvent(t, "th-1", "message", m);
    expect([hasOlder(t), t.unreadId]).toEqual([true, 6]);
    t = applyEvent(t, "th-1", "starts", { starts: [start("r", { kind: "routine", createdAt: "2026-12-21T09:00:00Z" })] });
    const was = keys(t);
    expect(was).toEqual(["message:turn-a", "message:turn-a-n1"]); // the notice is from before what is here
    const page = [msg(3, { turnId: "a", createdAt: "2026-12-21T08:00:00Z" }), msg(4, { role: "user", clientMessageId: "x", createdAt: "2026-12-21T08:30:00Z" })];
    expect(withOlder(t, 9, page, 1)).toBe(t); // an answer to another question
    t = withOlder({ ...t, older: "loading" }, 5, page, 1);
    expect(keys(t)).toEqual(["message:m-3", "message:c-x", "start:start-r", ...was]);
    expect([hasOlder(t), t.older]).toEqual([true, ""]);
    t = withOlder(t, 3, [msg(1, { turnId: "a", createdAt: "2026-12-21T07:00:00Z" })], 1);
    expect(keys(t).slice(0, 2)).toEqual(["message:m-1", "message:m-3"]);
    expect(hasOlder(t)).toBe(false);
    // a new connection tries again what did not load
    expect(applyEvent({ ...t, older: "failed" }, "th-1", "ready", state()).older).toBe("");
    expect(openAt(t, 6, true).open).toEqual({ id: 6, jump: true, n: 1, linked: false });
  });

  test("windowed jump supports loading both older and newer messages without gaps and hides live/outbox/future-notice items", () => {
    let t = withWindow(emptyThread(), [msg(50, { createdAt: "2026-12-10T10:00:00Z" }), msg(51, { createdAt: "2026-12-10T10:01:00Z" }), msg(52, { createdAt: "2026-12-10T10:02:00Z" })], 1, 100, 0);
    t = applyEvent(t, "th-1", "turns", { turns: [turn("live-1", "running", { messageIds: [100] })] });
    t = applyEvent(t, "th-1", "starts", { starts: [start("future-r", { kind: "routine", createdAt: "2026-12-23T10:00:00Z" })] });
    expect([hasOlder(t), hasNewer(t), t.windowed, t.windowHasNew]).toEqual([true, true, true, false]);
    // in a window, no live reply, outbox message, or future notice sits under yesterday's messages
    const windowItems = chatItems(t, [{ clientId: "c1", threadId: "th-1", status: "sending" } as OutMessage]);
    expect(windowItems.some((i) => i.kind === "live" || i.kind === "out" || i.kind === "start")).toBe(false);
    // a live message arriving at the tail while windowed updates lastId and marks windowHasNew without creating a gap
    t = applyEvent(t, "th-1", "message", msg(101));
    expect(t.messages.map((m) => m.id)).toEqual([50, 51, 52]);
    expect([t.lastId, t.windowHasNew, hasNewer(t)]).toEqual([101, true, true]);
    // loading a newer page appends below and stays windowed until lastId is reached
    t = withNewer({ ...t, newer: "loading" }, 52, [msg(53), msg(54)], 101);
    expect(t.messages.map((m) => m.id)).toEqual([50, 51, 52, 53, 54]);
    expect([hasNewer(t), t.windowed, t.newer, t.windowHasNew]).toEqual([true, true, "", true]);
    // reaching lastId clears windowed and windowHasNew so live messages resume appending
    t = withNewer(t, 54, [msg(101)], 101);
    expect([hasNewer(t), t.windowed, t.windowHasNew]).toEqual([false, false, false]);
    t = applyEvent(t, "th-1", "message", msg(102));
    expect(t.messages.map((m) => m.id)).toEqual([50, 51, 52, 53, 54, 101, 102]);
  });

  test("a message that arrives while a window loads is still newer than the window", () => {
    let t = applyEvent(emptyThread(), "th-1", "history", { firstId: 1, lastId: 100, unreadId: 0 });
    for (const m of [msg(99), msg(100), msg(101)]) t = applyEvent(t, "th-1", "message", m);
    t = withWindow(t, [msg(98), msg(99), msg(100)], 1, 100, 0); // the server read it before 101 came
    expect([t.lastId, t.windowed, hasNewer(t)]).toEqual([101, true, true]);
  });

  test("message search query requires 2+ chars, parses rows, speakers, and snippet highlights", () => {
    expect(messageSearchQuery("   ")).toBe("");
    expect(messageSearchQuery("a")).toBe("");
    expect(messageSearchQuery("ok", 25)).toBe(
      "SELECT id, bot_id, bot_slug, bot_name, archived, thread_id, is_default_thread, role, from_owner, sender, snippet, created_at, between_bots FROM search_bot_messages('ok', 25)",
    );
    expect(messageSearchQuery("ok", 51, 50)).toBe(
      "SELECT id, bot_id, bot_slug, bot_name, archived, thread_id, is_default_thread, role, from_owner, sender, snippet, created_at, between_bots FROM search_bot_messages('ok', 51, 50)",
    );
    expect(messageSearchQuery("parking 'pass'", 25)).toBe(
      "SELECT id, bot_id, bot_slug, bot_name, archived, thread_id, is_default_thread, role, from_owner, sender, snippet, created_at, between_bots FROM search_bot_messages('parking ''pass''', 25)",
    );
    expect(searchTerms("  Alpha beta ALPHA  gamma  ")).toEqual(["Alpha", "beta", "gamma"]);
    const hit = parseSearchRow([42, "b-1", "maple", "Maple", true, "th-2", false, "user", false, "Scout", "Line one\nBooked north shelter ref-8842", "2026-12-23T08:00:00Z", true]);
    expect(hit).toEqual({
      id: 42, botId: "b-1", botSlug: "maple", botName: "Maple", archived: true,
      threadId: "th-2", isDefaultThread: false, role: "user", fromOwner: false,
      sender: "Scout", snippet: "Line one\nBooked north shelter ref-8842",
      createdAt: "2026-12-23T08:00:00Z", betweenBots: true,
    });
    expect(hitSpeaker({ fromOwner: true, sender: "", role: "user", botName: "Maple" })).toBe("You");
    expect(hitSpeaker({ fromOwner: false, sender: "Scout", role: "user", botName: "Maple" })).toBe("Scout");
    expect(hitSpeaker({ fromOwner: false, sender: "", role: "bot", botName: "Maple" })).toBe("Maple");

    expect(snippetSegments("First line\nBooked north shelter ref-8842 at https://example.org/lot-4", "SHELT 8842")).toEqual([
      { text: "Booked north ", hit: false },
      { text: "shelt", hit: true },
      { text: "er ref-", hit: false },
      { text: "8842", hit: true },
      { text: " at https://example.org/lot-4", hit: false },
    ]);
    // long lines trim around the match with ellipsis
    const long = "a".repeat(120) + " targetword " + "b".repeat(120);
    const parts = snippetSegments(long, "targetword", 60);
    expect(parts.some((p) => p.hit && p.text === "targetword")).toBe(true);
    expect(parts.map((p) => p.text).join("")).toContain("…");
  });

  const at = (min: number): string => new Date(Date.UTC(2026, 0, 2, 10, min)).toISOString();
  const all = (messages: BotStreamMessage[], turns: BotStreamTurn[] = []): ThreadState => {
    let t = applyEvent(emptyThread(), "th-1", "turns", { turns });
    for (const m of messages) t = applyEvent(t, "th-1", "message", m);
    return t;
  };

  test("a message that waits is below the live reply and marked; when it starts the mark goes and nothing moves", () => {
    const first = msg(1, { role: "user", fromOwner: true, turnId: "a", createdAt: at(0), waitedUntil: at(0) });
    const second = msg(2, { role: "user", fromOwner: true, turnId: "b", createdAt: at(1) });
    const next = (t: ThreadState): boolean[] => chatItems(t, []).map((i) => i.kind === "message" && !!i.next);
    let t = all([first, second], [turn("b", "queued", { messageIds: [2] }), turn("a", "running", { messageIds: [1], startedAt: at(0) })]);
    expect(keys(t)).toEqual(["message:m-1", "live:turn-a", "message:m-2"]);
    expect(next(t)).toEqual([false, false, true]);
    // one being sent waits below as well
    expect(keys(t, [{ clientId: "x", threadId: "th-1", status: "sending" } as OutMessage]).at(-1)).toBe("out:c-x");
    t = applyEvent(t, "th-1", "message", msg(3, { turnId: "a", createdAt: at(2) }));
    expect(keys(t)).toEqual(["message:m-1", "message:turn-a", "message:m-2"]);
    t = applyEvent(t, "th-1", "turns", { turns: [turn("b", "running", { messageIds: [2], startedAt: at(3) }), turn("a", "succeeded", { messageIds: [1], startedAt: at(0) })] });
    expect(keys(t)).toEqual(["message:m-1", "message:turn-a", "message:m-2", "live:turn-b"]);
    expect(next(t)).toEqual([false, false, false, false]);
    t = applyEvent(t, "th-1", "message", msg(4, { turnId: "b", createdAt: at(4) }));
    const was = ["message:m-1", "message:turn-a", "message:m-2", "message:turn-b"];
    expect(keys(t)).toEqual(was);
    // the same after a reload, from what the messages say themselves
    expect(keys(all([first, { ...second, waitedUntil: at(3) }, ...t.messages.slice(2)]))).toEqual(was);
  });

  test("a follow-up the running turn took is above its reply, and what a routine posts later moves no message", () => {
    const t = all([
      msg(1, { role: "user", turnId: "a", createdAt: at(0), waitedUntil: at(0) }), msg(2, { role: "user", turnId: "a", createdAt: at(1), waitedUntil: at(0) }),
      msg(3, { turnId: "a", createdAt: at(2) }), msg(4, { turnId: "r", originClass: "routine", createdAt: at(9) }),
    ]);
    expect(keys(t)).toEqual(["message:m-1", "message:m-2", "message:turn-a", "message:turn-r"]);
  });

  test("a message that waited holds back only what was posted meanwhile", () => {
    const ask = (id: number, min: number, until = min): BotStreamMessage => msg(id, { role: "user", fromOwner: true, turnId: `t${id}`, createdAt: at(min), waitedUntil: at(until) });
    // its times are not in the order of the messages, or it waited until after all of them
    expect(keys(all([ask(1, 50, 59), ask(2, 1), msg(3, { createdAt: at(2) }), ask(4, 3), msg(5, { createdAt: at(4) })]))).toEqual([1, 2, 3, 4, 5].map((n) => `message:m-${n}`));
    expect(keys(all([ask(1, 1, 5), msg(2, { createdAt: at(2) }), ask(3, 6), msg(4, { createdAt: at(7) })]))).toEqual([2, 1, 3, 4].map((n) => `message:m-${n}`));
  });

  test("a failed turn's message goes with its retry, and the failure with it", () => {
    let t = all([msg(1, { role: "user", turnId: "a", createdAt: at(0), waitedUntil: at(0) }), msg(2, { turnId: "c", createdAt: at(3) })], [turn("a", "failed", { messageIds: [1] })]);
    expect(keys(t)).toEqual(["message:m-1", "failed:failed-a", "message:turn-c"]);
    t = applyEvent(t, "th-1", "turns", { turns: [turn("b", "queued", { messageIds: [1] }), turn("a", "failed", { messageIds: [] })] });
    expect(keys(t)).toEqual(["message:m-1", "message:turn-c"]);
    t = applyEvent(t, "th-1", "turns", { turns: [turn("b", "running", { messageIds: [1], startedAt: at(5) }), turn("a", "failed", { messageIds: [] })] });
    expect(keys(t)).toEqual(["message:m-1", "message:turn-c", "live:turn-b"]);
  });

  describe("talk between bots", () => {
    const ask = (id: number, turnId: string, over: Partial<BotStreamMessage> = {}): BotStreamMessage => msg(id, { role: "user", originClass: "bot", sender: "Scout", betweenBots: true, about: `About ${id}`, turnId, createdAt: at(id), waitedUntil: at(id), ...over });
    const answer = (id: number, turnId: string, over: Partial<BotStreamMessage> = {}): BotStreamMessage => msg(id, { sender: "Chief", betweenBots: true, turnId, createdAt: at(id), ...over });
    const own = (id: number): BotStreamMessage => msg(id, { role: "user", fromOwner: true, turnId: `o${id}`, createdAt: at(id), waitedUntil: at(id) });
    const folds = (t: ThreadState) => chatItems(t, []).filter((i) => i.kind === "fold");

    test("folds into one line: who, about what, how many", () => {
      const t = all([own(1), msg(2, { turnId: "o1" }), ask(3, "a"), answer(4, "a"), ask(5, "b", { sender: "Helper" }), answer(6, "b"), own(7), msg(8, { originClass: "routine", turnId: "r" }), ask(9, "c")]);
      expect(keys(t)).toEqual(["message:m-1", "message:turn-o1", "fold:fold-3", "message:m-7", "message:turn-r", "fold:fold-9"]);
      expect(folds(t).map((f) => f.kind === "fold" && [f.who, f.about, f.count, f.from, f.to, f.items.length])).toEqual([["Scout and Helper", "About 5", 4, 3, 6, 4], ["Scout", "About 9", 1, 9, 9, 1]]);
    });

    test("never hides a card, what is unread, or what the chat was opened at", () => {
      const t = all([ask(1, "a"), answer(2, "a", { cards: [{ id: "c" }] as NonNullable<BotStreamMessage["cards"]> }), ask(3, "b"), answer(4, "b"), ask(5, "c"), answer(6, "c")]);
      expect(keys(t)).toEqual(["fold:fold-1", "message:turn-a", "fold:fold-3"]);
      expect(keys({ ...t, unreadId: 4 })).toEqual(["fold:fold-1", "message:turn-a", "fold:fold-3", "message:turn-b", "fold:fold-5"]);
      expect(keys(openAt(t, 6, true))).toEqual(["fold:fold-1", "message:turn-a", "fold:fold-3", "message:turn-c"]);
    });

    test("keeps its key as it grows at either end", () => {
      let t = { ...all([ask(10, "a"), answer(11, "a"), own(12), ask(13, "b")]), firstId: 1 };
      expect(keys(t)).toEqual(["fold:fold-10", "message:m-12", "fold:fold-13"]);
      t = applyEvent(t, "th-1", "message", answer(14, "b"));
      t = withOlder(t, 10, [own(6), ask(7, "x"), answer(8, "x"), ask(9, "y")], 1);
      expect(keys(t)).toEqual(["message:m-6", "fold:fold-10", "message:m-12", "fold:fold-13"]);
      t = withOlder(t, 6, [ask(4, "z"), answer(5, "z")], 1);
      expect(keys(t)[0]).toBe("fold:fold-5");
      t = withOlder(t, 4, [ask(2, "w"), answer(3, "w")], 1);
      expect(keys(t)[0]).toBe("fold:fold-5");
    });

    test("never hides that the owner was not answered, also when a bot wrote to the same turn after them", () => {
      const mixed = (over: Partial<BotStreamMessage>) => all([{ ...own(1), turnId: "a" }, ask(2, "a"), ask(3, "b"), answer(4, "b")].map((m, i) => (i ? m : { ...m, ...over })), [turn("a", "failed", { messageIds: [1, 2], canRetry: true })]);
      expect(keys(mixed({}))).toEqual(["message:m-1", "failed:failed-a", "fold:fold-2"]);
      const start = { turnId: "a", kind: "message", reason: "no model was available", canRetry: true, createdAt: at(2) } as BotStreamStart;
      const t = { ...mixed({}), starts: [start] };
      expect(chatItems(t, []).map((i) => [i.key, i.kind === "message" && i.start?.turnId])).toEqual([["m-1", "a"], ["fold-2", false]]);
      // a turn with nothing of the owner's folds with its messages
      const bots = all([ask(1, "a"), ask(2, "a")], [turn("a", "failed", { messageIds: [1, 2] })]);
      expect(folds(bots).map((f) => f.kind === "fold" && f.failed)).toEqual([1]);
      expect(folds({ ...bots, starts: [start] }).map((f) => f.kind === "fold" && f.failed)).toEqual([1]);
    });

    test("one that is open stays open as it grows, and when a message that waited joins it", () => {
      const open = (t: ThreadState, ids: number[]) => folds(t).map((f) => f.kind === "fold" && isOpen(f, new Set(ids)));
      let t = all([ask(1, "a"), answer(2, "a"), own(3), ask(4, "b")], [turn("b", "running", { messageIds: [4], startedAt: at(4) })]);
      expect(open(t, [4])).toEqual([false, true]);
      t = applyEvent(t, "th-1", "turns", { turns: [turn("c", "queued", { messageIds: [5] }), turn("b", "running", { messageIds: [4], startedAt: at(4) })] });
      t = applyEvent(t, "th-1", "message", ask(5, "c", { waitedUntil: undefined }));
      expect(keys(t)).toEqual(["fold:fold-1", "message:m-3", "fold:fold-4", "live:turn-b", "fold:fold-5"]);
      expect(open(t, [5])).toEqual([false, false, true]);
      t = applyEvent(applyEvent(t, "th-1", "message", answer(6, "b")), "th-1", "turns", { turns: [turn("c", "queued", { messageIds: [5] }), turn("b", "succeeded", { messageIds: [4], startedAt: at(4) })] });
      expect(keys(t)).toEqual(["fold:fold-1", "message:m-3", "fold:fold-4"]);
      expect(open(t, [5])).toEqual([false, true]);
    });

    test("says what was not answered, and a turn at work for a bot shows no draft", () => {
      const t = all([ask(1, "a"), ask(2, "b")], [turn("b", "running", { messageIds: [2], startedAt: at(2) }), turn("a", "failed", { messageIds: [1] })]);
      expect(folds(t).map((f) => f.kind === "fold" && [f.count, f.failed])).toEqual([[2, 1]]);
      expect(chatItems(t, []).map((i) => i.kind === "live" && i.to)).toEqual([false, "Scout"]);
    });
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
    const tab = new Tab(storage, storage, browserLocks());
    const box = new Outbox({ stored: tab.entries<OutMessage>("out"), changed: () => {}, post, newId: () => `id-${++n}` });
    return { box, storage, tab };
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

  test("a message says the time zone it was sent in", async () => {
    const zones: unknown[] = [];
    const { box } = make(async (_bot, body) => {
      zones.push(body.timeZone);
      return { id: 7 };
    });
    await box.send("bot-1", "th-1", "Hello");
    expect(zones).toEqual([Intl.DateTimeFormat().resolvedOptions().timeZone]);
  });

  test("an answer carries its goal, also when it is tried again", async () => {
    const goals: unknown[] = [];
    let fail = true;
    const { box } = make(async (_bot, body) => {
      goals.push(body.goalId);
      if (fail) throw new Error("no");
      return { id: 7 };
    });
    await box.send("bot-1", "th-1", "Sunday", [], { goalId: "g" }).catch(() => {});
    fail = false;
    box.retry("id-1");
    await box.send("bot-1", "th-1", "Something else");
    expect(goals).toEqual(["g", "g", undefined]);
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

  test("a reload keeps what was not sent, as waiting; files not uploaded are asked for again when lost", () => {
    const { box, storage, tab } = make(() => new Promise(() => {}));
    void box.send("b", "th-1", "words");
    void box.send("b", "th-2", "with a file", [{ name: "a.png", isImage: true, reference: "", upload: () => new Promise(() => {}) }]);
    tab.hidden();
    const again = make(() => new Promise(() => {}), storage).box;
    expect(again.all().map((m) => [m.text, m.status, Boolean(m.lostFiles)])).toEqual([["words", "waiting", false], ["with a file", "failed", true]]);
    again.keepBots(new Set(["other"]));
    expect(again.all()).toEqual([]);
    box.close();
    again.close();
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
    for (const path of ["/bots", "/bots?new=1", "/bots?about=1", "/bots/chief", "/bots/chief?thread=th-1#goals", "/bots/chief?thread=th-1&message=12", "/bots/chief?message=12", "/bots/chief/pages/weekly-plan"]) {
      expect(routeURL(parseRoute(new URL(path, "https://example.com")))).toBe(path);
    }
    expect(routeURL(parseRoute(new URL("/bots?rules=1", "https://example.com")))).toBe("/bots?about=1"); // its first address
    expect(parseRoute(new URL("/bots/chief#nothing", "https://example.com")).tab).toBe("");
  });
});

test("drafts and places are kept by thread, and dropped with their bot", () => {
  const store = memory();
  const entries = new Tab(store, memory(), undefined).entries<Draft>("draft");
  const d = new Drafts(entries);
  d.set("b1", "th-1", "one");
  d.set("b2", "th-2", "two");
  expect(new Drafts(entries).get("th-2")).toBe("two");
  d.keepBots(new Set(["b1"]));
  expect([new Drafts(entries).get("th-1"), new Drafts(entries).get("th-2")]).toEqual(["one", ""]);
  const p = new ScrollPlaces(store);
  p.set("th-1", { end: false, key: "m-1", top: -4 });
  p.save();
  expect(new ScrollPlaces(store).get("th-1")).toEqual({ end: false, key: "m-1", top: -4 });
  expect(new ScrollPlaces(store).get("th-9")).toEqual({ end: true });
});

describe("two tabs of one browser", () => {
  const never = (): Promise<never> => new Promise(() => {});
  const open = (local: KeyValue, locks: Locks, session = memory()) => {
    const tab = new Tab(local, session, locks);
    const box = new Outbox({ stored: tab.entries<OutMessage>("out"), changed: () => {}, post: never });
    const drafts = new Drafts(tab.entries<Draft>("draft"));
    const adopt = async (): Promise<void> => {
      await tab.adopt<OutMessage>("out", (_, m) => (box.adopt(m), true));
      await tab.adopt<Draft>("draft", (thread, x) => drafts.adopt(thread, x));
    };
    return { tab, box, drafts, adopt, session };
  };

  test("neither writes over the other's drafts and messages, and a reload finds a tab's own", () => {
    const local = memory();
    const locks = browserLocks();
    const a = open(local, locks);
    const b = open(local, locks);
    void a.box.send("b1", "th-1", "from A");
    a.drafts.set("b1", "th-1", "draft A");
    void b.box.send("b1", "th-1", "from B");
    b.drafts.set("b1", "th-1", "draft B");
    b.drafts.set("b1", "th-1", ""); // sent
    a.tab.hidden();
    const again = open(local, locks, a.session);
    expect(again.box.all().map((m) => m.text)).toEqual(["from A"]);
    expect(again.drafts.get("th-1")).toBe("draft A");
    // a duplicated tab has a copy of the first one's session storage, and is still its own tab
    expect(open(local, locks, a.session).tab.id).not.toBe(again.tab.id);
  });

  test("what an open tab is sending is left alone; what a closed one left is taken over, once", async () => {
    const local = memory();
    const locks = browserLocks();
    const a = open(local, locks);
    void a.box.send("b1", "th-1", "on its way");
    a.drafts.set("b1", "th-1", "draft A");
    a.drafts.set("b1", "th-2", "other A");
    const b = open(local, locks);
    b.drafts.set("b1", "th-2", "own words");
    await b.adopt();
    expect(b.box.all()).toEqual([]);
    expect(b.drafts.get("th-1")).toBe("");
    a.tab.close();
    await settle();
    const c = open(local, locks);
    await Promise.all([b.adopt(), c.adopt()]);
    expect([...b.box.all(), ...c.box.all()].map((m) => [m.text, m.status])).toEqual([["on its way", "sending"]]);
    expect([b.drafts.get("th-1"), b.drafts.get("th-2")]).toEqual(["draft A", "own words"]);
    expect(c.drafts.get("th-2")).toBe("other A"); // not lost to B's own words there
    expect(c.drafts.get("th-1")).toBe("");
    b.box.close();
    c.box.close();
  });
});

test("the roster's rows and groups", () => {
  const row = (over: Partial<BotRosterRow>): BotRosterRow =>
    ({ name: "Chief", slug: "chief", role: "Plans", status: "active", archived: false, label: "Idle", preview: "", lastMessageRole: "", goalTitle: "", goalStatus: "", ...over }) as BotRosterRow;
  // a goal that waits shows what it asks, also while another runs
  const waiting = { id: "g", threadId: "t", title: "Plan", question: "Which day?" };
  expect(preview(row({ goalTitle: "Tidy", goalStatus: "active", label: "Running", waiting, waitingGoals: 1 }))).toEqual({ text: "Which day?", tone: "ask" });
  expect(preview(row({ waiting, waitingGoals: 2 })).text).toBe("2 questions · Which day?");
  expect(preview(row({ goalTitle: "Tidy", goalStatus: "active" })).text).toBe("Goal: Tidy");
  expect(preview(row({ goalTitle: "Tidy", goalStatus: "active", runningGoals: ["Sort", "Tidy"] }))).toEqual({ text: "2 goals: Sort · Tidy", tone: "live" });
  expect(preview(row({ label: "Running", preview: "x" })).text).toBe("Working…");
  expect(preview(row({ preview: "Hi", lastMessageRole: "user", fromOwner: true })).text).toBe("You: Hi");
  expect(preview(row({ preview: "Hi", lastMessageRole: "user", sender: "Scout" })).text).toBe("Scout: Hi");
  expect(preview(row({ preview: "Hi", lastMessageRole: "bot", sender: "Chief" })).text).toBe("Hi");
  expect(preview(row({})).text).toBe("Plans");
  expect(preview(row({ role: "" })).text).toBe("No messages yet");
  const g = groups([row({}), row({ name: "Helper", status: "paused" }), row({ name: "Gone", archived: true, status: "archived" })], "");
  expect([g.active.length, g.paused[0]?.name, g.archived[0]?.name]).toEqual([1, "Helper", "Gone"]);
  expect(groups([row({}), row({ name: "Scout", slug: "scout", role: "Watches feeds" })], "feeds scout").active.map((b) => b.name)).toEqual(["Scout"]);
});

test("an instant in the server's words shows in the reader's zone", () => {
  const html = (text: string): string => renderToStaticMarkup(createElement(LocalText, { text }));
  const at = "2026-12-25T01:02:03Z";
  const local = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }).format(new Date(at));
  const shown = html(`attic-box is not connected (last seen ${at})`);
  expect(shown.startsWith(`attic-box is not connected (last seen <time dateTime="${at}"`)).toBe(true);
  expect(shown.endsWith(`>${local}</time>)`)).toBe(true);
  expect(html("last seen never")).toBe("last seen never");
});

test("the workspace's words for a file's origin, a firing and a cadence", () => {
  expect([5400, 1800, 45, 7200].map(everyText)).toEqual(["1h30m", "30m", "45s", "2h"]);
  const c = (cron: string): string => cadenceText({ cron, everySeconds: null, runAt: "" });
  expect(["0 7 * * *", "5 18 * * 1-5", "15 * * * *", "*/5 * * * *", "0 9 * * 1"].map(c)).toEqual(
    ["daily at 07:00", "weekdays at 18:05", "hourly at :15", "cron */5 * * * *", "Mondays at 09:00"]);
  expect(cadenceText({ cron: "", everySeconds: 60, runAt: "" })).toBe("every 1m");
  expect(cadenceText({ cron: "", everySeconds: null, runAt: "2026-12-21T10:00:00Z" })).toBe("once");
  expect(firingLabel("gate_skipped", "")).toEqual(["gate skipped · no model run", "green"]);
  expect(firingLabel("started", "failed")).toEqual(["started · turn failed", "red"]);
  expect(firingLabel("expired", "canceled")).toEqual(["too late · did not run", "orange"]);
  const once = [...Array<unknown>(11).fill(null), "2026-12-21T10:00:00Z", null, true, 3, 0, 0, false];
  expect([routineRow([...once, "2026-12-21T10:30:00Z"]), routineRow([...once, null])].map((r) => r.tooLateAfter)).toEqual(["2026-12-21T10:30:00Z", ""]);
  // its own computer is off: an active one waits for it, and a paused one for its owner
  const off = (status: string): unknown[] => [...Array<unknown>(8).fill(null), status, ...Array<unknown>(10).fill(null), "attic-box", "its computer attic-box is not connected"];
  expect(["active", "paused", "auto_paused", "ended"].map((s) => routineRow(off(s)).hostOff)).toEqual(["its computer attic-box is not connected", "", "", ""]);
  const g = groupFiles(["MEMORY.md", "SOUL.md", "notes.txt", "pages/plan.md", "pages/a/b.md", `${SKILLS_DIR}/x/SKILL.md`, "memory/1.md"].map((p) => [p, "bot", 1, 1, ""]));
  expect(g.skills).toHaveLength(1);
  expect([g.pages, g.soul, g.memory].map((x) => x.map((f) => f.path))).toEqual([["pages/plan.md"], ["SOUL.md"], ["MEMORY.md", "memory/1.md", "notes.txt", "pages/a/b.md"]]);
});

describe("the colours of code", () => {
  const kinds = (code: string, name: string): string[] => tokens(code, name).filter(([k]) => k).map(([k, w]) => `${k}:${w.trim()}`);

  test("each language's words", () => {
    expect(kinds("const a = `x ${1}`; // no", "ts")).toEqual(["key:const", "str:`x ${1}`", "note:// no"]);
    expect(kinds("func f() error { return nil }", "go")).toEqual(["key:func", "fn:f", "key:error", "key:return", "key:nil"]);
    expect(kinds("fn f<'a>(x: &'a str) -> char { 'b' }", "rust")).toEqual(["key:fn", "key:str", "str:'b'"]);
    expect(kinds(`def f():\n  """it's"""\n  return 1 # it's`, "py")).toEqual(["key:def", "fn:f", `str:"""it's"""`, "key:return", "num:1", "note:# it's"]);
    expect(kinds('for f in *.txt; do cp "$f" $HOME --force; done # all', "bash")).toEqual(["key:for", "key:in", "key:do", 'str:"$f"', "num:$HOME", "fn:--force", "key:done", "note:# all"]);
    expect(kinds("select 'it''s' FROM t -- x", "sql")).toEqual(["key:select", "str:'it''s'", "key:FROM", "note:-- x"]);
    expect(kinds('{"a": [1, null]}', "json")).toEqual(['fn:"a"', "num:1", "key:null"]);
    expect(kinds(`<a href="/x">it's</a><!-- y -->`, "html")).toEqual(["key:<a", "fn:href", 'str:="/x"', "key:>", "key:</a", "key:>", "note:<!-- y -->"]);
    expect(kinds("a:hover { color: #fff; width: 10px }", "css")).toEqual(["fn:color", "num:#fff", "fn:width", "num:10px"]);
    expect(kinds("# top\na-b: true\n- c: 'd'", "yaml")).toEqual(["note:# top", "fn:a-b", "key:true", "fn:- c", "str:'d'"]);
    expect(kinds("# Title\n- a `b`", "markdown")).toEqual(["key:# Title", "num:-", "str:`b`"]);
    for (const name of ["", "text", "constructor", "__proto__"]) expect(kinds("return 1", name)).toEqual([]);
  });

  test("a diff's lines, also a removed one that looks like a file's name", () => {
    const code = "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1,2 +1 @@\n keep\n--- old\n+++ new\n--- a/y\n+++ b/y\n@@ -1 +1 @@\n-1";
    expect(tokens(code, "diff").map(([k]) => k)).toEqual(["meta", "meta", "meta", "hunk", "", "del", "add", "meta", "meta", "hunk", "del"]);
    expect(kinds(code, "")).toHaveLength(10);
    expect(tokens("+ a\n- b", "patch").map(([k]) => k)).toEqual(["add", "del"]);
  });

  test("the words stay as they were, in any language, and a hard case takes no time", () => {
    const code = "it's \"open\n\t\\`x\n/* never closed <a b='c\n# d\n'''\n$" + "((((".repeat(5000) + '"\\'.repeat(5000) + " ".repeat(5000);
    for (const name of ["go", "ts", "rust", "c", "python", "ruby", "sh", "sql", "json", "html", "css", "yaml", "md", "diff", "nonsense"]) {
      const at = performance.now();
      expect(tokens(code, name).map(([, w]) => w).join("")).toBe(code);
      expect([name, performance.now() - at < 500]).toEqual([name, true]);
    }
    const digits = `${"1".repeat(1500)}_`;
    const at = performance.now();
    expect(tokens(digits, "css").map(([, w]) => w).join("")).toBe(digits);
    expect(performance.now() - at < 500).toBe(true);
    expect(kinds("a { margin: -.5em 1.25rem 50% 0 }", "css")).toEqual(["fn:margin", "num:-.5em", "num:1.25rem", "num:50%", "num:0"]);
  });
});

describe("in a page", () => {
  let dom: DomEnv;
  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots/chief" });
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

  test("patchHTML fades in only blocks that are new at the end", () => {
    const el = document.createElement("div");
    const marked = (): string[] => [...el.querySelectorAll(".arriving")].map((e) => e.textContent ?? "");
    patchHTML(el, "<p>One</p>", { soft: "new" });
    expect(marked()).toEqual([]); // what was there from the start
    patchHTML(el, "<p>One</p><p>Tw</p>", { soft: "new" });
    expect(marked()).toEqual(["Tw"]);
    patchHTML(el, "<p>One</p><p>Two</p>", { soft: "new" }); // drawn again as it grows: it goes on with the same fade
    expect(marked()).toEqual(["Two"]);
    patchHTML(el, "<p>One!</p><p>Two</p>", { soft: "new" });
    expect(marked()).toEqual(["Two"]);
    const live = document.createElement("div");
    patchHTML(live, "<p>One</p>", { soft: "all" });
    expect(live.querySelectorAll(".arriving")).toHaveLength(1);
    const plain = document.createElement("div");
    patchHTML(plain, "<p>One</p>");
    patchHTML(plain, "<p>One</p><p>Two</p>");
    expect(plain.querySelectorAll(".arriving")).toHaveLength(0);
  });

  test("a block that is dressed is kept as it is, and replaced as one", () => {
    const el = document.createElement("div");
    const dress = (n: ChildNode): ChildNode => {
      const box = document.createElement("div");
      box.append(n);
      return box;
    };
    patchHTML(el, "<p>One</p><p>Two</p>", { dress });
    const one = el.children[0];
    patchHTML(el, "<p>One</p><p>Two!</p>", { dress });
    expect(el.children[0]).toBe(one as Element);
    expect(el.innerHTML).toBe("<div><p>One</p></div><div><p>Two!</p></div>");
  });

  test("a message is copied as it was written, a table with tabs", () => {
    const id = "11111111-2222-4333-8444-555555555555";
    const html = `<p>See <span class="bot-attachment" data-attachment-id="${id}" data-name="plan.png">plan.png</span></p>`;
    expect(messageText({ body: `See **this** [attachment:${id}]\n`, html })).toBe("See **this** plan.png");
    expect(messageText({ body: `[attachment:${id.replace("1", "9")}]`, html })).toBe("(a file that is not available)");
    expect(messageText({ body: "", html })).toBe("See plan.png");
    const el = document.createElement("div");
    el.innerHTML = "<table><thead><tr><th>A</th><th>B</th></tr></thead><tbody><tr><td><code>x</code> y</td><td>1\n 2</td></tr></tbody></table>";
    expect(tableText(el.querySelector("table") as unknown as HTMLTableElement)).toBe("A\tB\nx y\t1 2");
  });

  test("a code block gets its colours once, and keeps its words", () => {
    const el = document.createElement("div");
    el.innerHTML = '<pre><code class="language-go">return &lt;x&gt; // y\n</code></pre><pre><code>return 1</code></pre>';
    const [go, plain] = [...el.children] as [Element, Element];
    colour(go);
    colour(go);
    colour(plain);
    expect(go.innerHTML).toBe('<code class="language-go"><span class="tok-key">return</span> &lt;x&gt; <span class="tok-note">// y</span>\n</code>');
    expect(plain.innerHTML).toBe("<code>return 1</code>");
  });

  test("the router goes, comes back, and leaves an address opened directly", () => {
    const seen: string[] = [];
    const r = new Router((x) => seen.push(x.bot));
    r.back({ bot: "scout" }); // nothing before it in the app
    expect(window.location.pathname).toBe("/bots/scout");
    r.go({ bot: "chief", tab: "memory" });
    r.go({ bot: "chief", tab: "memory" });
    expect(window.location.href).toBe("https://example.com/bots/chief#memory");
    expect(seen).toEqual(["scout", "chief"]);
    expect(window.history.state).toEqual({ depth: 1 });
    r.close();
  });

  // a box 100 px high with rows of the given heights, laid out by hand
  function chat(heights: number[]): { box: HTMLElement; s: Scroller; ends: boolean[]; scroll: (top: number, tell?: boolean) => void; heights: number[]; view: { height: number } } {
    const box = document.createElement("div");
    const content = document.createElement("div");
    box.append(content);
    document.body.append(box);
    let top = 0;
    const view = { height: 100 };
    const total = (): number => heights.reduce((a, b) => a + b, 0);
    const clamp = (v: number): number => Math.min(Math.max(0, v), Math.max(0, total() - view.height));
    Object.defineProperties(box, {
      clientHeight: { get: () => view.height }, scrollHeight: { get: total },
      scrollTop: { configurable: true, get: () => (top = clamp(top)), set: (v: number) => (top = clamp(v)) },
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
    return { box, s, ends, heights, view, scroll: (v, tell = true) => {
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

  test("rows of broken heights that come above one by one do not add up to a move", () => {
    const c = chat([200, 200, 200, 200]);
    // a browser scrolls by whole pixels
    let top = 0;
    Object.defineProperty(c.box, "scrollTop", { get: () => top, set: (v: number) => (top = Math.max(0, Math.round(v))) });
    c.scroll(600);
    c.scroll(450);
    const at = (): number => (c.box.querySelector('[data-key="k3"]') as HTMLElement).getBoundingClientRect().top;
    const was = at();
    for (let n = 0; n < 40; n++) {
      c.heights[0] = (c.heights[0] ?? 0) + 30.4;
      c.s.settle();
      c.box.dispatchEvent(new Event("scroll")); // the browser tells of it later
      expect(Math.abs(at() - was) <= 1).toBe(true);
    }
  });

  test("opened at a message, it stays there while things load, until the reader moves", () => {
    const c = chat([400, 300, 30]);
    c.box.querySelectorAll<HTMLElement>("[data-key]").forEach((el, i) => (el.dataset.messageId = String(10 + i * 10)));
    c.s.openAt(15); // gone: the first after it
    expect([c.box.scrollTop, c.s.atEnd]).toEqual([344, false]);
    c.heights[0] = 500; // an image above loads
    c.s.settle();
    expect(c.box.scrollTop).toBe(444);
    document.body.dispatchEvent(new Event("wheel"));
    c.scroll(470);
    c.s.settle();
    expect(c.box.scrollTop).toBe(470);
    expect(c.s.current()).toEqual({ end: false, key: "k0", top: -470, id: 10 });
    // a short one at the end is in view there, and the chat follows
    c.s.openAt(30);
    expect([c.box.scrollTop, c.s.atEnd]).toEqual([730, true]);
    // a place is found by its message when its row's key is another
    c.s.restore({ end: false, key: "turn-x", top: 5, id: 20 });
    expect(c.box.scrollTop).toBe(495);
    c.s.close();
  });

  test("scrolled up a little, what goes away above does not move what is read", () => {
    const c = chat([60, 50, 100, 100]);
    c.scroll(205);
    c.scroll(200); // 10 px from the end, the last row 10 px down
    c.heights[1] = 0; // more than those 10 px: the browser itself moves the box, to its new end
    c.s.settle();
    expect(c.box.scrollTop).toBe(150);
    c.s.close();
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

  test("what is opened or closed under a row leaves the row where it is, also at the end", () => {
    const c = chat([200, 60, 0, 40]); // the third is what the second opens
    c.s.settle();
    expect([c.box.scrollTop, c.s.atEnd]).toEqual([200, true]);
    c.s.keep("k1");
    c.heights[2] = 500;
    c.s.settle();
    expect([c.box.scrollTop, c.s.atEnd]).toEqual([200, false]);
    c.s.keep("k1");
    c.heights[2] = 0;
    c.s.settle();
    expect([c.box.scrollTop, c.s.atEnd]).toEqual([200, true]); // the end again: it follows what comes
    // closed from below, a row scrolled past is at the top
    c.heights[2] = 500;
    c.scroll(400);
    c.s.keep("k1");
    c.heights[2] = 0;
    c.heights[3] = 400;
    c.s.settle();
    expect(c.box.scrollTop).toBe(200);
  });

  test("a place inside a fold is the fold's row, while it is closed", () => {
    const c = chat([100, 40, 300]);
    const rows = [...c.box.querySelectorAll<HTMLElement>("[data-key]")];
    Object.assign((rows[1] as HTMLElement).dataset, { messageId: "9", fromId: "3" });
    (rows[2] as HTMLElement).dataset.messageId = "10";
    c.s.restore({ end: false, key: "m-5", top: 0, id: 5 });
    expect(c.box.scrollTop).toBe(100);
    c.s.restore({ end: false, key: "m-2", top: 0, id: 2 });
    expect(c.s.atEnd).toBe(true);
  });

  test("the end counts as reached once scrolled down to near it, and any move up lets go", () => {
    const c = chat([200, 400]);
    c.s.settle();
    c.scroll(498);
    expect(c.s.atEnd).toBe(true); // within a rounding of it
    c.scroll(490);
    expect(c.s.atEnd).toBe(false);
    c.scroll(300);
    c.scroll(404); // 96 px short
    expect(c.s.atEnd).toBe(false);
    c.scroll(405);
    expect(c.s.atEnd).toBe(true);
    c.scroll(300);
    c.scroll(450, false); // near it, and not told of yet, when something comes
    c.heights[1] = 440;
    c.s.settle();
    expect([c.s.atEnd, c.box.scrollTop]).toEqual([true, 540]);
  });

  test("a composer that grows is not the reader scrolling", () => {
    const c = chat([200, 400]);
    c.s.settle();
    // measured, the composer is small for a moment: the chat is taller, and its scrollTop is cut
    const grow = (): void => c.s.resizing(() => {
      c.view.height = 140;
      void c.box.scrollTop;
      c.view.height = 80;
    });
    grow();
    c.box.dispatchEvent(new Event("scroll"));
    expect([c.s.atEnd, c.box.scrollTop]).toEqual([true, 520]);
    c.scroll(490); // 30 px up
    grow();
    c.box.dispatchEvent(new Event("scroll"));
    expect([c.s.atEnd, c.box.scrollTop]).toEqual([false, 490]);
  });

  describe("a reader who has gone away", () => {
    const real = Date.now;
    let now = 0;
    beforeEach(() => {
      now = 1_000_000;
      Date.now = () => now;
    });
    afterEach(() => {
      Date.now = real;
    });
    const up = (): ReturnType<typeof chat> => {
      const c = chat([200, 200, 200]);
      c.s.settle();
      c.scroll(100);
      return c;
    };

    test("is taken to the end by the next new message after 2 minutes, not by anything else", () => {
      const c = up();
      now += INACTIVE_MS - 1;
      c.s.arrived();
      expect(c.box.scrollTop).toBe(100);
      now += 1;
      c.heights[2] = 260; // a live reply growing, a card
      c.s.settle();
      expect(c.box.scrollTop).toBe(100);
      c.s.arrived();
      expect([c.box.scrollTop, c.s.atEnd]).toEqual([560, true]);
      c.s.close();
    });

    for (const type of ["wheel", "touchstart", "touchmove", "pointerdown", "pointermove", "keydown", "input", "scroll"]) {
      test(`is back with a ${type}`, () => {
        const c = up();
        now += INACTIVE_MS;
        if (type === "scroll") c.scroll(120);
        else document.body.dispatchEvent(new Event(type));
        const at = c.box.scrollTop;
        now += INACTIVE_MS - 1;
        c.s.arrived();
        expect(c.box.scrollTop).toBe(at);
        now += 1;
        c.s.arrived();
        expect(c.s.atEnd).toBe(true);
        c.s.close();
      });
    }

    test("is not back because the page itself moved the chat", () => {
      const c = up();
      c.scroll(250);
      now += INACTIVE_MS;
      c.heights[0] = 260; // an image above loads
      c.s.settle();
      c.box.dispatchEvent(new Event("scroll"));
      expect(c.box.scrollTop).toBe(310);
      c.s.arrived();
      expect(c.s.atEnd).toBe(true);
      c.s.close();
    });
  });

  for (const told of [true, false]) {
    test(`a small scroll between two picture loads holds the reader's place (scroll event ${told ? "first" : "pending"})`, () => {
      const c = chat([200, 200, 200]);
      c.s.settle();
      c.heights[2] = 313;
      c.s.settle();
      expect(c.box.scrollTop).toBe(613);
      // Just outside rounding, with no input event in this document (e.g. over a card).
      c.scroll(610, told);
      if (told) expect(c.s.atEnd).toBe(false);
      c.heights[2] = 553;
      c.s.settle();
      c.box.dispatchEvent(new Event("scroll"));
      expect([c.box.scrollTop, c.ends, c.s.current().end]).toEqual([610, [false], false]);
      c.s.close();
    });
  }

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

  test("Enter adds a line only where a finger is the only pointer", () => {
    const only = (queries: Record<string, boolean>): boolean =>
      touchOnly({ matchMedia: (q: string) => ({ matches: Boolean(queries[q]), media: q }) } as unknown as Window);
    expect(only({ "(pointer: coarse)": true, "(any-pointer: fine)": false })).toBe(true); // a phone
    expect(only({ "(pointer: coarse)": true, "(any-pointer: fine)": true })).toBe(false); // a tablet with a trackpad
    expect(only({ "(pointer: fine)": true, "(any-pointer: fine)": true })).toBe(false); // a laptop
    expect(touchOnly({} as Window)).toBe(false);
  });

  test("the engine shows a chat once it is all there, resumes after its last message, and sleeps well", async () => {
    FakeEventSource.sources.length = 0;
    const real = globalThis.EventSource;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    const realFetch = globalThis.fetch;
    const posts: string[] = [];
    let focused = true;
    const worker = document.createElement("i"); // any event target of this window's
    Object.defineProperty(navigator, "serviceWorker", { value: worker, configurable: true });
    document.hasFocus = () => focused;
    globalThis.fetch = (async (url: string) => (posts.push(String(url)), new Response(JSON.stringify({ columns: [], rows: [] }), { headers: { "Content-Type": "application/json" } }))) as unknown as typeof fetch;
    const row = { id: "b1", slug: "chief", name: "Chief", archived: false, defaultThreadId: "th-1" } as BotRosterRow;
    const engine = new Engine({ boot: { version: "v", roster: { bots: [row] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local: memory(), session: memory() });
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
      live().emit("ready", state());
      focused = false;
      const before = reads();
      live().emit("message", msg(7));
      expect(reads()).toBe(before);
      focused = true;
      window.dispatchEvent(new Event("focus"));
      window.dispatchEvent(new Event("focus"));
      expect(reads()).toBe(before + 1);
      expect(engine.botOf("nobody")).toBe(undefined);
      // nor under a living page: once it closes
      engine.router.go({ bot: "chief", page: "notes" });
      live().emit("message", msg(8));
      window.dispatchEvent(new Event("focus"));
      expect(reads()).toBe(before + 1);
      engine.router.go({ bot: "chief" });
      expect(reads()).toBe(before + 2);
      // a turn that could not start, and its Retry
      live().emit("starts", { starts: [start("a b")] });
      expect(engine.store.get().threads["th-1"]?.starts.map((x) => x.turnId)).toEqual(["a b"]);
      expect(await engine.retryTurn("b1", "a b")).toBe(true);
      expect(posts[posts.length - 1]).toBe("/api/bots/b1/turns/a%20b/retry");
      // sw.js asks it to go where a tapped notification leads; it answers once there
      const answered: string[] = [];
      const ask = (path: string): void => {
        worker.dispatchEvent(Object.assign(new Event("message"), { data: { type: "open", path }, ports: [{ postMessage: () => answered.push(path) }] }));
      };
      ask(`${BASE}/chief?thread=th-2`);
      live().emit("ready", state());
      expect([engine.router.route.bot, engine.router.route.thread]).toEqual(["chief", "th-2"]);
      for (const path of [`${BASE}/a-new-bot`, "/hosts", "https://example.org/bots"]) ask(path); // not here: the page is loaded
      expect(answered).toEqual([`${BASE}/chief?thread=th-2`]);
      await settle();
    } finally {
      engine.stop();
      globalThis.EventSource = real;
      globalThis.fetch = realFetch;
    }
  });

  describe("a chat opened", () => {
    const realES = globalThis.EventSource;
    const realFetch = globalThis.fetch;
    let engine: Engine;
    let session: KeyValue;
    let posts: string[];
    let visible: string;
    beforeEach(() => {
      FakeEventSource.sources.length = 0;
      globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
      posts = [];
      visible = "visible";
      session = memory();
      document.hasFocus = () => true;
      Object.defineProperty(document, "visibilityState", { get: () => visible, configurable: true });
      globalThis.fetch = (async (url: string) => (posts.push(String(url)), new Response(JSON.stringify({ columns: [], rows: [] }), { headers: { "Content-Type": "application/json" } }))) as unknown as typeof fetch;
    });
    afterEach(() => {
      engine.stop();
      globalThis.EventSource = realES;
      globalThis.fetch = realFetch;
    });
    const begin = (): void => {
      const bots = ["chief", "scout"].map((slug) => ({ id: slug, slug, name: slug, archived: false, defaultThreadId: `th-${slug}` }) as BotRosterRow);
      engine = new Engine({ boot: { version: "v", roster: { bots }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local: memory(), session });
      engine.start();
    };
    const last = (): FakeEventSource => FakeEventSource.sources.filter((x) => x.url.includes("/stream?")).at(-1) as FakeEventSource;
    const m = (id: number): BotStreamMessage => msg(id, { threadId: "th-chief" });
    const thread = (): ThreadState => engine.store.get().threads["th-chief"] as ThreadState;
    const at = (): [number, boolean] => [thread().open.id, thread().open.jump];
    const reads = (): number => posts.filter((u) => u.endsWith("/read")).length;
    const come = (es: FakeEventSource, ids: number[], unreadId: number): void => {
      es.emit("history", { firstId: 1, unreadId });
      for (const id of ids) es.emit("message", m(id));
      es.emit("ready", state());
    };
    const show = (v: string): void => {
      visible = v;
      document.dispatchEvent(new Event("visibilitychange"));
    };

    test("goes to its first unread message, and is read only once it is known which that is", () => {
      begin();
      last().emit("history", { firstId: 1, unreadId: 2 });
      expect(reads()).toBe(0);
      come(last(), [1, 2, 3], 2);
      expect(at()).toEqual([2, true]);
      expect(reads()).toBe(1);
      // what comes while it is read moves nothing
      const { n } = thread().open;
      last().emit("history", { firstId: 1, unreadId: 4 });
      last().emit("message", m(4));
      expect(thread().open.n).toBe(n);
      expect(reads()).toBe(2);
      // opened again with nothing unread: no line
      engine.router.go({ bot: "scout" });
      engine.router.go({ bot: "chief" });
      come(last(), [], 0);
      expect(at()).toEqual([0, false]);
    });

    test("by a link to a message goes there, without the line, also when it is open or the message is old", async () => {
      begin();
      const opened = () => [thread().open.id, thread().open.jump, thread().open.linked];
      come(last(), [5, 6, 7], 7);
      engine.router.go({ bot: "chief", message: 6 });
      expect(opened()).toEqual([6, true, true]);
      engine.router.go({ bot: "chief", message: 2 });
      const es = last();
      expect(es.url).toContain("around_event_id=2");
      es.emit("history", { firstId: 1, lastId: 7, unreadId: 0 });
      for (const id of [2, 3, 4]) es.emit("message", m(id));
      es.emit("ready", {});
      await settle();
      await settle();
      expect(opened()).toEqual([2, true, true]);
      expect(thread().messages.map((x) => x.id)).toEqual([2, 3, 4]);
      expect([hasOlder(thread()), hasNewer(thread())]).toEqual([true, true]);
      void engine.loadNewer("chief", "th-chief");
      const newerEs = last();
      expect(newerEs.url).toContain("newer_than=4");
      newerEs.emit("history", { firstId: 1, lastId: 7, unreadId: 0 });
      for (const id of [5, 6, 7]) newerEs.emit("message", m(id));
      newerEs.emit("ready", {});
      await settle();
      expect(thread().messages.map((x) => x.id)).toEqual([2, 3, 4, 5, 6, 7]);
      expect(hasNewer(thread())).toBe(false);
    });

    test("with the browser's back keeps the reader's place, under the line all the same", () => {
      begin();
      come(last(), [1, 2], 0);
      engine.places.set("th-chief", { end: false, key: "m-1", top: 0, id: 1 });
      engine.router.go({ bot: "scout" });
      window.history.replaceState(null, "", `${BASE}/chief`);
      window.dispatchEvent(new Event("popstate"));
      come(last(), [3], 3);
      expect(at()).toEqual([3, false]);
    });

    test("loads back to where it opens before it shows, then page by page to the first", async () => {
      session.write("scroll", [["th-chief", { end: false, key: "turn-x", top: 0, id: 30 }]]);
      begin();
      const live = last();
      come(live, [80, 81], 0);
      expect(thread().ready).toBe(false);
      const page = last();
      expect(page.url).toBe("/api/bots/chief/stream?thread=th-chief&before_event_id=80&after_event_id=29");
      come(page, [30, 79], 0);
      await settle();
      expect(thread().messages.map((x) => x.id)).toEqual([30, 79, 80, 81]);
      expect([thread().ready, thread().open.id]).toEqual([true, 0]);
      void engine.loadOlder("chief", "th-chief");
      void engine.loadOlder("chief", "th-chief");
      expect(last().url).toBe("/api/bots/chief/stream?thread=th-chief&before_event_id=30");
      const asked = FakeEventSource.sources.length;
      expect(thread().older).toBe("loading");
      last().onerror?.();
      await settle();
      expect(thread().older).toBe("failed");
      expect(FakeEventSource.sources).toHaveLength(asked);
      void engine.loadOlder("chief", "th-chief");
      come(last(), [1, 2], 0);
      await settle();
      expect(thread().messages.map((x) => x.id)).toEqual([1, 2, 30, 79, 80, 81]);
      const n = FakeEventSource.sources.length;
      await engine.loadOlder("chief", "th-chief"); // that was all
      expect(FakeEventSource.sources).toHaveLength(n);
    });

    test("back from sleep at its end goes to what came meanwhile; a lost connection alone moves nothing", () => {
      begin();
      come(last(), [1, 2], 0);
      engine.reconnect();
      come(last(), [3], 3);
      expect(thread().open.id).toBe(0);
      show("hidden");
      show("visible");
      engine.reconnect();
      come(last(), [4, 5], 4);
      expect(at()).toEqual([4, true]);
      // hidden, with the connection alive
      show("hidden");
      last().emit("history", { firstId: 1, unreadId: 6 });
      last().emit("message", m(6));
      expect(at()).toEqual([6, true]);
      // from the middle of the chat they stay where they were
      engine.places.set("th-chief", { end: false, key: "m-1", top: 0, id: 1 });
      show("visible");
      show("hidden");
      last().emit("history", { firstId: 1, unreadId: 7 });
      last().emit("message", m(7));
      expect(at()).toEqual([7, false]);
    });

    test("the box says which goal a message answers, and none once the reader declines", () => {
      begin();
      const asking = (question: string): BotStreamState => state([{ id: "g1", threadId: "th-chief", status: "needs_input", title: "Plan", question }, { id: "g2", threadId: "th-9", status: "needs_input", title: "Other", question: "?" }]);
      const to = (): string => answerTo(engine.store.get(), "th-chief")?.id ?? "";
      const sent = (): unknown[] => engine.store.get().outbox.map((o) => o.goalId ?? (o.notAnswer ? "not" : ""));
      const say = (text: string): void => void engine.send("chief", "th-chief", text, []).catch(() => {});
      last().emit("ready", state());
      say("Before anything asks");
      last().emit("bot", asking("Which day?"));
      expect(to()).toBe("g1"); // as the server takes it
      engine.decline("th-chief");
      expect(to()).toBe("");
      say("What is the weather?");
      say("And tomorrow?");
      last().emit("bot", asking("Which park?")); // another question
      expect(to()).toBe("g1");
      engine.decline("th-chief");
      engine.answering("th-chief", { id: "g1", threadId: "th-chief", title: "Plan" });
      say("Maple Park");
      expect(sent()).toEqual(["", "not", "not", "g1"]);
      expect(to()).toBe(""); // on its way: the next one is not another answer
    });

    test("in a main chat that is only the owner's, a message answers a post only when it is picked", () => {
      begin();
      const post = (id: string, reason: string, status = "posted"): object => ({ id, reason, status, title: id, messageId: 1, about: [] });
      const posts = (...p: object[]): BotStreamState => ({ status: "active", ownerMain: true, goals: [], posts: p }) as unknown as BotStreamState;
      const to = (): string => answerTo(engine.store.get(), "th-chief")?.id ?? "";
      const say = (text: string): void => void engine.send("chief", "th-chief", text, []).catch(() => {});
      const pick = (id: string): void => engine.answering("th-chief", engine.post("th-chief", id) as GoalRef);
      last().emit("ready", posts(post("day", "decision"), post("late", "urgent")));
      expect(to()).toBe(""); // words just typed may be about anything
      say("Is it raining?");
      pick("late");
      expect(to()).toBe("late");
      expect(answerTo(engine.store.get(), "th-chief")).toBe(answerTo(engine.store.get(), "th-chief")); // or the box draws for ever
      say("Sent");
      pick("day");
      engine.decline("th-chief");
      say("And tomorrow?");
      pick("day");
      last().emit("bot", posts(post("place", "decision"), post("day", "decision", "dismissed"))); // on another device
      expect(to()).toBe("");
      pick("place");
      say("The boathouse");
      expect(engine.store.get().outbox.map((o) => o.postId ?? "")).toEqual(["", "late", "", "place"]);
      expect([to(), engine.post("th-chief", "day")]).toEqual(["", undefined]);
    });

    test("an answer opens the goal's thread, and an edit of one that failed answers it still", () => {
      begin();
      const chief = engine.botOf("chief") as BotRosterRow;
      engine.answer(chief, { id: "g", threadId: "th-9", title: "Plan" });
      expect([engine.router.route.thread, engine.store.get().answering["th-9"]?.id]).toEqual(["th-9", "g"]);
      expect(engine.goal("chief", "g")).toBe(undefined);
    });

    test("declining before the thread's stream is ready still declines what was waiting there", () => {
      begin();
      const chief = engine.botOf("chief") as BotRosterRow;
      const asking = (question: string): BotStreamState => state([{ id: "g1", threadId: "th-9", status: "needs_input", title: "Plan", question }]);
      const to = (): string => answerTo(engine.store.get(), "th-9")?.id ?? "";
      engine.answer(chief, { id: "g1", threadId: "th-9", title: "Plan" });
      expect(to()).toBe("g1");
      // Reader taps × before th-9's stream has sent ready.
      engine.decline("th-9");
      expect(to()).toBe("");
      // Stream arrives with the waiting goal: it stays declined.
      last().emit("ready", asking("Which day?"));
      expect(to()).toBe("");
      void engine.send("chief", "th-9", "Unrelated", []).catch(() => {});
      expect(engine.store.get().outbox.map((o) => o.goalId ?? (o.notAnswer ? "not" : ""))).toEqual(["not"]);
      // A later new question still asks for an answer.
      last().emit("bot", asking("Which park?"));
      expect(to()).toBe("g1");
    });

    test("markRead sends the newest message id the page has seen", () => {
      const bodies: { url: string; body: unknown }[] = [];
      globalThis.fetch = (async (url: string, init?: RequestInit) => {
        bodies.push({ url: String(url), body: init?.body ? JSON.parse(String(init.body)) : null });
        return new Response(JSON.stringify({ columns: [], rows: [] }), { headers: { "Content-Type": "application/json" } });
      }) as unknown as typeof fetch;
      begin();
      last().emit("history", { firstId: 1, unreadId: 5, latestId: 9 });
      last().emit("message", m(5));
      last().emit("ready", state());
      const readCall = bodies.find((b) => b.url === "/api/bots/chief/read");
      expect(readCall?.body).toEqual({ lastReadMessageId: 9 });
    });

    test("a notification link to a message opens at that message even inside a fold or when newer than loaded", () => {
      begin();
      const first = last();
      first.emit("history", { firstId: 1, unreadId: 0, latestId: 3 });
      first.emit("message", msg(1, { threadId: "th-chief", betweenBots: true }));
      first.emit("message", msg(2, { threadId: "th-chief", betweenBots: true }));
      first.emit("message", msg(3, { threadId: "th-chief", betweenBots: true }));
      first.emit("ready", state());
      // Initially all three between-bot messages are folded into one FoldItem.
      expect(chatItems(thread(), []).map((i) => i.kind)).toEqual(["fold"]);
      // Navigating to ?message=2 pulls message 2 out of the fold and opens at it.
      engine.router.go({ bot: "chief", message: 2 });
      expect(thread().open.id).toBe(2);
      expect(thread().open.jump).toBe(true);
      expect(chatItems(thread(), []).some((i) => i.kind === "message" && i.message.id === 2)).toBe(true);
      // Navigating to ?message=5 (newer than loaded) reopens the stream and jumps once message 5 arrives.
      engine.router.go({ bot: "chief", message: 5 });
      const reopened = last();
      expect(reopened).not.toBe(first);
      reopened.emit("message", msg(5, { threadId: "th-chief" }));
      reopened.emit("ready", state());
      expect(thread().open.id).toBe(5);
      expect(thread().open.jump).toBe(true);
    });

    test("retryTurn sends resume: true when resuming a paused bot", async () => {
      const bodies: { url: string; body: unknown }[] = [];
      globalThis.fetch = (async (url: string, init?: RequestInit) => {
        bodies.push({ url: String(url), body: init?.body ? JSON.parse(String(init.body)) : null });
        return new Response(JSON.stringify({}), { headers: { "Content-Type": "application/json" } });
      }) as unknown as typeof fetch;
      begin();
      await engine.retryTurn("chief", "t-1");
      await engine.retryTurn("chief", "t-2", true);
      expect(bodies.filter((b) => b.url.endsWith("/retry"))).toEqual([
        { url: "/api/bots/chief/turns/t-1/retry", body: {} },
        { url: "/api/bots/chief/turns/t-2/retry", body: { resume: true } },
      ]);
    });

    test("windowed view never marks latestId as read, and a notification for a new message opens the live chat", async () => {
      const reads: unknown[] = [];
      globalThis.fetch = (async (url: string, init?: RequestInit) => {
        if (String(url).endsWith("/read")) reads.push(init?.body ? JSON.parse(String(init.body)) : null);
        return new Response(JSON.stringify({ columns: [], rows: [] }), { headers: { "Content-Type": "application/json" } });
      }) as unknown as typeof fetch;
      begin();
      // Open chat normally with unread messages 98..100 at the end.
      last().emit("history", { firstId: 1, lastId: 100, unreadId: 98, latestId: 100 });
      last().emit("message", m(98));
      last().emit("message", m(99));
      last().emit("message", m(100));
      last().emit("ready", state());
      reads.length = 0;

      // Put the thread into a historical window around message 20 (latestId is 105).
      engine.store.set({
        threads: {
          ...engine.store.get().threads,
          "th-chief": withWindow(thread(), [m(19), m(20), m(21)], 1, 100, 98),
        },
      });
      // A newer message 105 arrives on the live stream while viewing the old window:
      // it must stay windowed and MUST NOT send /read with latestId 105.
      last().emit("message", m(105));
      expect(thread().windowed).toBe(true);
      expect(thread().windowHasNew).toBe(true);
      expect(reads).toEqual([]);

      // Tapping a notification for the new message (?message=106) exits the window and opens the live chat.
      engine.router.go({ bot: "chief", message: 106 });
      const reopened = last();
      reopened.emit("history", { firstId: 1, lastId: 106, unreadId: 98, latestId: 106 });
      reopened.emit("message", m(105));
      reopened.emit("message", m(106));
      reopened.emit("ready", state());
      expect(thread().windowed).toBe(false);
      expect(thread().open.id).toBe(106);
      expect(reads).toEqual([{ lastReadMessageId: 106 }]);
    });
  });
});

describe("a reply's details", () => {
  let dom: DomEnv;
  beforeEach(() => { dom = installDom({ url: "https://example.com/bots/chief" }); });
  afterEach(() => dom.cleanup());
  const html = '<p>The pump is on.</p>\n<div data-details><p>Details</p>\n<p>Checked at noon by the <b>second valve</b></p>\n</div>';

  test("are what the server marked, and a reply without the mark is shown whole", () => {
    expect(splitDetails(html)).toEqual({ view: "<p>The pump is on.</p>\n", details: "\n<p>Checked at noon by the <b>second valve</b></p>\n" });
    // what an older server sent, or a browser saved then
    const old = "<p>The pump is on.</p>\n<p>Details</p>\n<p>Checked at noon</p>";
    expect(splitDetails(old)).toEqual({ view: old, details: "" });
  });

  test("open for a search whose words are not all in view", () => {
    const { view } = splitDetails(html);
    expect(hitInDetails(view, "pump")).toBe(false);
    expect(hitInDetails(view, "PUMP on")).toBe(false);
    expect(hitInDetails(view, "valve")).toBe(true);
    expect(hitInDetails(view, "pump valve")).toBe(true);
    expect(hitInDetails(view, "")).toBe(false);
  });

  test("the words searched for go along to the message", () => {
    const url = routeURL({ bot: "chief", message: 7, find: "second valve & more" });
    expect(url).toBe("/bots/chief?message=7&find=second%20valve%20%26%20more");
    expect(parseRoute(new URL(url, "https://example.com")).find).toBe("second valve & more");
    expect(parseRoute(new URL("https://example.com/bots/chief?find=x")).find).toBe("");
    expect(routeURL({ bot: "chief", find: "x" })).toBe("/bots/chief");
  });
});

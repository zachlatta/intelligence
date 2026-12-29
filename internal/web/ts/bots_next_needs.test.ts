import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { createElement } from "react";
import { flushSync } from "react-dom";
import { createRoot } from "react-dom/client";
import type { BotRosterRow, NeedsYouRow } from "./api/types.gen.ts";
import type { OutMessage } from "./bots_next/chatstate.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { answeredHere, rowKey, cardURL, foldNeeds, needLists, plainRunQuestion, previewOf, previewQuery, waited, type Need } from "./bots_next/needs.ts";
import { NeedsYou } from "./bots_next/needsyou.tsx";
import { EngineContext } from "./bots_next/ui.tsx";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

// The Needs you list's logic. browsertest/testdata/bots_next_browser.py tests the list itself.

const NOW = Date.parse("2026-12-21T12:00:00Z");
const ago = (minutes: number): string => new Date(NOW - minutes * 60_000).toISOString();
const need = (id: string, over: Partial<NeedsYouRow> = {}): NeedsYouRow =>
  ({ kind: "proposal", id, botId: "", threadId: "", asker: "Scout", askerKind: "bot", askerVerified: true, askerRunId: "", askerHost: "", askerClaimed: "", reason: "", operation: "run", groupKey: "", groupCount: 1, botUpdate: null, text: `ask ${id}`, action: "decide", revision: 1, askedAt: ago(10), older: false, waiting: 0, link: "", adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false, postId: "", postBotName: "", postText: "", postRequestId: "", ...over });
const out = (clientId: string, over: Partial<OutMessage> = {}): OutMessage =>
  ({ clientId, botId: "b1", threadId: "th-1", text: "Water the plants", body: "", files: [], status: "failed", error: "No connection.", createdAt: ago(5), serverId: 0, ...over });
const nameOf = (id: string): string => (id === "b1" ? "Fern" : "a bot");
const keys = (list: Need[]): string[] => list.map((n) => n.key);

describe("needLists", () => {
  test("puts the newest first, the unsent messages among them", () => {
    const l = needLists({ items: [need("a", { askedAt: ago(1) }), need("b", { askedAt: ago(9) })], total: 2, recent: 2 }, [out("x"), out("y", { status: "sending" })], {}, nameOf, NOW);
    expect(keys(l.recent)).toEqual(["proposal:a:1", "unsent:x", "proposal:b:1"]);
    const x = l.recent[1] as Need;
    expect([x.asker, x.text, x.action, x.lostFiles]).toEqual(["To Fern", "Not sent: “Water the plants”", "retry", false]);
    expect(l.olderCount).toBe(0);
  });

  test("folds what waits for over a week, and counts what the server left out", () => {
    const week = 8 * 24 * 60;
    const l = needLists({ items: [need("a"), need("old", { askedAt: ago(week), older: true })], total: 5, recent: 1 }, [out("x", { createdAt: ago(week) })], {}, nameOf, NOW);
    expect(keys(l.recent)).toEqual(["proposal:a:1"]);
    expect(keys(l.older)).toEqual(["proposal:old:1", "unsent:x"]);
    expect(l.olderCount).toBe(5);
  });

  test("leaves out what was settled here, but not a changed proposal", () => {
    const settled = { "proposal:a:1": true } as const;
    expect(keys(needLists({ items: [need("a")], total: 1, recent: 1 }, [], settled, nameOf, NOW).recent)).toEqual([]);
    expect(keys(needLists({ items: [need("a", { revision: 2 })], total: 1, recent: 1 }, [], settled, nameOf, NOW).recent)).toEqual(["proposal:a:2"]);
  });

  test("names the files of an unsent message without words, and cuts a long one", () => {
    const l = needLists({ items: [], total: 0, recent: 0 }, [out("x", { text: "", files: ["a.png", "b.png"], lostFiles: true }), out("y", { text: "word ".repeat(80) })], {}, nameOf, NOW);
    expect([l.recent[0]?.text, l.recent[0]?.lostFiles]).toEqual(["Not sent: “a.png, b.png”", true]);
    expect((l.recent[1]?.text ?? "").length < 215).toBe(true);
  });
});

describe("foldNeeds", () => {
  const row = (id: string): Need => ({ ...need(id), key: id, lostFiles: false });
  const lists = (recent: string[], older: string[] = []) => ({
    recent: recent.map((id): Need => ({ ...need(id), key: id, lostFiles: false })),
    older: older.map((id): Need => ({ ...need(id, { older: true }), key: id, lostFiles: false })), olderCount: older.length,
  });
  const quiet = { all: false, olderOpen: false, touched: {}, active: () => false };

  test("shows the 3 newest, and says how many more there are", () => {
    const f = foldNeeds(lists(["g", "f", "e", "d", "c", "b", "a"], ["old"]), quiet);
    expect([keys(f.shown), f.hidden, f.showOlder]).toEqual([["g", "f", "e"], 4, false]);
    const all = foldNeeds(lists(["g", "f", "e", "d", "c", "b", "a"], ["old"]), { ...quiet, all: true });
    expect([all.shown.length, all.hidden, all.showOlder]).toEqual([7, 0, true]);
  });

  test("with 3 or fewer nothing hides the older ones", () => {
    for (const recent of [[], ["a"], ["c", "b", "a"]]) {
      const f = foldNeeds(lists(recent, ["old"]), quiet);
      expect([f.shown.length, f.hidden, f.showOlder]).toEqual([recent.length, 0, true]);
    }
    expect(foldNeeds(lists(["a"]), quiet).showOlder).toBe(false);
  });

  test("a row that the reader opened or pressed stays when newer ones arrive", () => {
    const f = foldNeeds(lists(["g", "f", "e", "d", "c", "mine", "a"]), { ...quiet, touched: { [rowKey(row("mine"))]: true } });
    expect([keys(f.shown), f.hidden]).toEqual([["g", "f", "e", "mine"], 3]);
  });

  test("so do the older ones that the reader opened, though they or a row in use turn a week old", () => {
    const four = ["d", "c", "b", "a"];
    expect(foldNeeds(lists(four, ["old"]), { ...quiet, olderOpen: true }).showOlder).toBe(true);
    expect(foldNeeds(lists(four, ["old"]), { ...quiet, active: (key) => key === rowKey(row("old")) }).showOlder).toBe(true);
    const f = foldNeeds(lists(four, ["mine", "old"]), { ...quiet, touched: { [rowKey(row("mine"))]: true } });
    expect([keys(f.shown), f.showOlder]).toEqual([["d", "c", "b", "mine"], false]);
  });
});

test("waited says how long in the biggest unit", () => {
  expect(waited(ago(0), NOW)).toEqual({ short: "now", long: "less than a minute" });
  expect(waited(ago(1), NOW)).toEqual({ short: "1m", long: "1 minute" });
  expect(waited(ago(59), NOW).short).toBe("59m");
  expect(waited(ago(150), NOW)).toEqual({ short: "2h", long: "2 hours" });
  expect(waited(ago(3 * 1440), NOW)).toEqual({ short: "3d", long: "3 days" });
});

test("cardURL is an ask's own page", () => {
  expect([cardURL({ kind: "proposal", id: "p" }), cardURL({ kind: "permission", id: "t" }), cardURL({ kind: "run", id: "r" }), cardURL({ kind: "goal", id: "g" })])
    .toEqual(["/workflow-proposals/p", "/agent-tokens#token-t", "/workflow-runs/r", ""]);
});

describe("a row that opens in place", () => {
  const run = (over: Partial<Record<"repo" | "mode" | "directory" | "host" | "after", unknown>> = {}): unknown[][] => {
    const v = { repo: "", mode: "fixed", directory: "/w/app", host: "", after: 0, ...over };
    return [["Print the signs", "Print them\n\nand paint them", "Example task", v.repo, v.mode, v.directory, v.host, "host-1", v.after]];
  };
  const fact = (rows: unknown[][], label: string): string | undefined => previewOf("proposal", rows)?.facts.find(([l]) => l === label)?.[1];

  test("shows a run's whole prompt, its workflow, repository and computer", () => {
    expect(previewOf("proposal", run())).toEqual({
      facts: [["What", "Print the signs"], ["Workflow", "Example task"], ["Repository", "/w/app"], ["Computer", "host-1"]],
      textLabel: "Prompt", text: "Print them\n\nand paint them",
    });
    expect([fact(run({ repo: "/w/other" }), "Repository"), fact(run({ mode: "match", directory: null }), "Repository"), fact(run({ mode: "map", directory: null }), "Repository")])
      .toEqual(["/w/other", "Found by the workflow", "Chosen by the workflow from its list"]);
    expect([fact(run({ host: "auto" }), "Computer"), fact(run({ after: 1 }), "Starts"), fact(run({ after: 2 }), "Starts")])
      .toEqual(["Whichever is free", "after another run or request", "after 2 other runs or requests"]);
  });

  test("shows all of a permission", () => {
    expect(previewOf("permission", [["May I answer asks for The made-up job, for 2 hours?", "Because"]]))
      .toEqual({ facts: [["Asks", "May I answer asks for The made-up job, for 2 hours?"]], textLabel: "Why", text: "Because" });
  });

  test("reads only the revision that the row names, and shows nothing of one that is gone", () => {
    expect(previewQuery({ kind: "proposal", id: "a'b", revision: 3 })).toContain("p.id = 'a''b'::uuid AND p.revision = 3 AND p.status = 'pending'");
    expect(previewOf("proposal", [])).toBe(null);
  });
});

describe("settling", () => {
  let dom: DomEnv;
  let engine: Engine;
  let calls: { url: string; body: unknown }[];
  let status: number;
  const realES = globalThis.EventSource;
  const realFetch = globalThis.fetch;
  const memory = (): KeyValue => ({ read: () => null, write: () => {}, keys: () => [] });
  beforeEach(() => {
    dom = installDom({ html: "<main></main>", url: "https://intelligence.test/bots" });
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    FakeEventSource.sources.length = 0;
    calls = [];
    status = 200;
    globalThis.fetch = (async (url: string, init: RequestInit) => {
      calls.push({ url, body: JSON.parse(String(init.body)) });
      return new Response(JSON.stringify({ error: "proposal changed" }), { status, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;
    const bot = { id: "b1", slug: "fern", name: "Fern", archived: false, defaultThreadId: "th-1" } as BotRosterRow;
    engine = new Engine({ boot: { version: "v", roster: { bots: [bot] }, needs: { items: [need("a")], total: 1, recent: 1 }, presets: [], dictation: "", pingMs: 60_000 }, local: memory(), session: memory() });
    engine.start();
  });
  afterEach(async () => {
    engine.stop();
    globalThis.EventSource = realES;
    globalThis.fetch = realFetch;
    await dom.cleanup();
  });
  const shown = (): Need[] => {
    const s = engine.store.get();
    return needLists(s.needs, s.outbox, s.settled, nameOf, NOW).recent;
  };
  const first = (): Need => shown()[0] as Need;

  test("the roster never decides requests through the page API", () => {
    expect("decide" in engine).toBe(false);
    expect("decideBotUpdateGroup" in engine).toBe(false);
    expect("undoProposal" in engine).toBe(false);
    expect(calls).toEqual([]);
  });

  test("Retry has the bot try the message again, and the stream brings new rows", async () => {
    FakeEventSource.sources[0]?.emit("needs", { items: [need("turn-1", { kind: "failed", botId: "b1", action: "retry", revision: 0 })], total: 1 });
    await engine.retryNeed(first());
    expect(calls).toEqual([{ url: "/api/bots/b1/turns/turn-1/retry", body: {} }]);
    expect(shown()).toEqual([]);
  });

  test("Never mind takes a failed message off for good, on the server", async () => {
    FakeEventSource.sources[0]?.emit("needs", { items: [need("turn-1", { kind: "failed", botId: "b1", action: "retry", revision: 0 })], total: 1 });
    await engine.dismiss(first());
    expect(calls).toEqual([{ url: "/api/bots/b1/turns/turn-1/dismiss", body: {} }]);
    expect(shown()).toEqual([]);
  });

  test("Dismiss closes a bot's open decision, on the server", async () => {
    FakeEventSource.sources[0]?.emit("needs", { items: [need("post-1", { kind: "decision", botId: "b1", action: "answer_post", revision: 0, waiting: 2 })], total: 1 });
    await engine.dismiss(first());
    expect(calls).toEqual([{ url: "/api/bots/b1/posts/post-1/dismiss", body: {} }]);
    expect(shown()).toEqual([]);
  });

  test("a decision has Answer, Dismiss and how many wait behind it; a row of a kind this page does not know is only read", () => {
    FakeEventSource.sources[0]?.emit("needs", { items: [
      need("post-1", { kind: "decision", botId: "b1", threadId: "th-1", text: "Which day?", action: "answer_post", revision: 0, waiting: 2, askedAt: ago(1) }),
      need("x", { kind: "made_up_later", botId: "b1", threadId: "th-1", text: "Something new", action: "made_up_too", askedAt: ago(2) }),
      need("y", { kind: "made_up_later", text: "Of no bot", action: "", askedAt: ago(3) }),
    ], total: 3, recent: 3 });
    const host = document.createElement("div");
    const root = createRoot(host);
    flushSync(() => root.render(createElement(EngineContext.Provider, { value: engine }, createElement(NeedsYou))));
    const rows = [...host.querySelectorAll("[data-need]")];
    const buttons = rows.map((r) => [...r.querySelectorAll("button")].map((b) => b.textContent));
    expect(buttons).toEqual([["Answer", "Dismiss"], [], []]);
    expect(rows.map((r) => r.querySelector("[data-ask]")?.textContent)).toEqual(["Which day?", "Something new", "Of no bot"]);
    expect(rows.map((r) => r.querySelector("[data-more-waiting]")?.textContent)).toEqual(["2 more wait", undefined, undefined]);
    expect(rows.map((r) => r.querySelector("a")?.getAttribute("href"))).toEqual(["/bots/fern", "/bots/fern", undefined]);
    rows[0]?.querySelector<HTMLButtonElement>("[data-answer]")?.click();
    expect(engine.store.get().answering["th-1"]).toEqual({ id: "post-1", threadId: "th-1", title: "Which day?", post: true });
    flushSync(() => root.unmount());
  });

  test("the menu's badge counts the bots with unread messages, but no archived one", () => {
    document.body.insertAdjacentHTML("beforeend", '<span id="nav-sw-bots" hidden></span>');
    const sw = document.getElementById("nav-sw-bots") as HTMLElement;
    const row = (id: string, over: Partial<BotRosterRow>): BotRosterRow => ({ id, slug: id, name: id, archived: false, unread: 0, defaultThreadId: id, ...over }) as BotRosterRow;
    const stream = FakeEventSource.sources[0];
    stream?.emit("needs", { items: [], total: 0, recent: 0 });
    stream?.emit("roster", { bots: [row("old", { archived: true, unread: 2 }), row("fern", { unread: 1 })] });
    expect([sw.hidden, sw.title]).toEqual([false, "1 bot with unread messages"]);
    stream?.emit("roster", { bots: [row("old", { archived: true, unread: 2 }), row("fern", {})] });
    expect(sw.hidden).toBe(true);
  });

  test("plainRunQuestion strips Blocked by prefix and Markdown while keeping code spans, fenced blocks, and link URLs", () => {
    const raw = "**Blocked by:** other: Should we use **sage green** or `slate-blue` for [the shed](https://example.com/shed)?\n\nSecond paragraph with _details_.";
    expect(plainRunQuestion(raw)).toBe("Should we use sage green or slate-blue for the shed (https://example.com/shed)?\n\nSecond paragraph with details.");
    expect(plainRunQuestion("Rename `__init__.py` to `main.py`?")).toBe("Rename __init__.py to main.py?");
    expect(plainRunQuestion("Run it at `0 * * * *` or `*/5 * * * *`?")).toBe("Run it at 0 * * * * or */5 * * * *?");
    expect(plainRunQuestion("Use `SELECT * FROM a` or `SELECT * FROM b`?")).toBe("Use SELECT * FROM a or SELECT * FROM b?");
    expect(plainRunQuestion("See [https://example.com/a](https://example.com/a)\n```sql\nSELECT * FROM __tbl__;\n```")).toBe(
      "See https://example.com/a\nSELECT * FROM __tbl__;",
    );
    expect(plainRunQuestion("Read [docs](https://example.com/__init__.py) or https://example.com/__init__.py and https://example.com/*foo*")).toBe(
      "Read docs (https://example.com/__init__.py) or https://example.com/__init__.py and https://example.com/*foo*",
    );
    expect(plainRunQuestion("Run ```npm test``` and **check** it.")).toBe("Run npm test and check it.");
    expect(plainRunQuestion("```npm test```\nThen **check** it.")).toBe("npm test\nThen check it.");
    expect(plainRunQuestion("Open **https://example.com/a** now")).toBe("Open https://example.com/a now");
    expect(plainRunQuestion("**See https://example.com/a** now")).toBe("See https://example.com/a now");
    expect(plainRunQuestion("_https://example.com/a_")).toBe("https://example.com/a");
    expect(plainRunQuestion("~~https://example.com/a~~")).toBe("https://example.com/a");
    expect(plainRunQuestion("https://example.com/`x`")).toBe("https://example.com/x");
    expect(plainRunQuestion("[a](`x`)")).toBe("a (x)");
    expect(plainRunQuestion("* Allow https://example.com/*")).toBe("* Allow https://example.com/*");
    expect(plainRunQuestion("* Allow https://example.com/* for this token?")).toBe("* Allow https://example.com/* for this token?");
    expect(plainRunQuestion("2 * 3 https://example.com/*")).toBe("2 * 3 https://example.com/*");
    expect(plainRunQuestion("See **https://example.com/a**.")).toBe("See https://example.com/a.");
    expect(plainRunQuestion("**Merge https://example.com/pull/12**?")).toBe("Merge https://example.com/pull/12?");
    expect(plainRunQuestion("**See https://example.com/a**, then go")).toBe("See https://example.com/a, then go");
    expect(plainRunQuestion("**https://example.com/a**: ok")).toBe("https://example.com/a: ok");
    expect(plainRunQuestion("_https://example.com/a_.")).toBe("https://example.com/a.");
    expect(plainRunQuestion("~~https://example.com/a~~.")).toBe("https://example.com/a.");
    expect(plainRunQuestion("**_https://example.com/a_**")).toBe("https://example.com/a");
    expect(plainRunQuestion("**_https://example.com/a_**.")).toBe("https://example.com/a.");
    expect(plainRunQuestion("**_See https://example.com/a_** ok")).toBe("See https://example.com/a ok");
    expect(plainRunQuestion("__*https://example.com/a*__")).toBe("https://example.com/a");
    const pv = previewOf("run", [["Paint the shed", raw, 42]]);
    expect(pv).toEqual({
      facts: [["Run", "Paint the shed"]],
      textLabel: "Question",
      text: "Should we use sage green or slate-blue for the shed (https://example.com/shed)?\n\nSecond paragraph with details.",
      askEventId: 42,
    });
  });

  test("previewOf reads the choices a run offered, and only with the ask they go with", () => {
    const raw = JSON.stringify([{ key: "A", text: "Sage" }, { key: "B", text: "Slate" }]);
    expect(previewOf("run", [["Paint the shed", "Which?", 42, raw]])?.choices).toEqual([{ key: "A", text: "Sage" }, { key: "B", text: "Slate" }]);
    for (const row of [["Paint the shed", "Which?", 42, null], ["Paint the shed", "Which?", 0, raw], ["Paint the shed", "Which?", 42, "{"], ["Paint the shed", "Which?", 42]]) {
      expect(previewOf("run", [row])?.choices).toBeUndefined();
    }
  });

  test("an answer clears and settles only what belongs to the ask it answered", async () => {
    const run = (ask: number): NeedsYouRow => need("r-1", { kind: "run", action: "answer", revision: 0, exposureRevision: ask });
    FakeEventSource.sources[0]?.emit("needs", { items: [run(42)], total: 1 });
    let done: (r: Response) => void = () => {};
    globalThis.fetch = (() => new Promise((resolve) => { done = resolve; })) as unknown as typeof fetch;
    engine.setRunAnswerDraft("r-1", "Sage", 42);
    const late = engine.replyRun(first(), "Sage", 42);
    // The run went on and asks again before the answer to the first question is known here.
    FakeEventSource.sources[0]?.emit("needs", { items: [run(50)], total: 1 });
    engine.setRunAnswerDraft("r-1", "Slate", 50);
    done(new Response(null, { status: 204 }));
    expect(await late).toBe("ok");
    expect(engine.store.get().runAnswerDrafts["r-1"]).toEqual({ text: "Slate", askEventId: 50 });
    expect(shown()).toHaveLength(1);
    expect(answeredHere(first(), engine.store.get().answered)).toBe(false);
    expect(answeredHere({ ...first(), exposureRevision: 42 }, engine.store.get().answered)).toBe(true);
    // Words written for an earlier question and sent for this one are gone with it.
    engine.setRunAnswerDraft("r-1", "Slate", 42);
    const next = engine.replyRun(first(), "Slate", 50);
    done(new Response(null, { status: 204 }));
    expect(await next).toBe("ok");
    expect(engine.store.get().runAnswerDrafts["r-1"]).toBeUndefined();
    expect(answeredHere(first(), engine.store.get().answered)).toBe(true);
  });

  test("replyRun sends askEventId and returns stale without settling on 409 stale ask", async () => {
    FakeEventSource.sources[0]?.emit("needs", { items: [need("r-1", { kind: "run", action: "answer", revision: 0 })], total: 1 });
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url: String(url), body: init?.body ? JSON.parse(String(init.body)) : null });
      return new Response(JSON.stringify({ error: "This question was answered. Here is the new one." }), {
        status: 409,
        headers: { "Content-Type": "application/json" },
      });
    }) as unknown as typeof fetch;
    const res = await engine.replyRun(first(), "Sage green", 42);
    expect(res).toBe("stale");
    expect(calls).toEqual([{ url: "/api/workflow-runs/r-1/reply", body: { text: "Sage green", askEventId: 42 } }]);
    expect(shown()).toHaveLength(1); // not settled
    expect(engine.store.get().toast?.text).toBe("This question was answered. Here is the new one.");
  });
});

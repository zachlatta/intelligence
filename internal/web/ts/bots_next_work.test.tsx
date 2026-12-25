import { describe, expect, test } from "bun:test";
import type { BotStreamActivity, BotStreamMessage, BotStreamStep, BotStreamTurn, BotStreamWork } from "./api/types.gen.ts";
import { applyEvent, chatItems, emptyThread, liveStatus, type ThreadState } from "./bots_next/chatstate.ts";
import { sanitizeThread } from "./bots_next/offline_cache.ts";
import { allSteps, detailQuery, headOf, workText } from "./bots_next/work_data.ts";

// What a turn did, as the chat keeps and says it. testdata/bots_next_browser.py (work, work_scroll) tests it on the page.

const step = (seq: number, over: Partial<BotStreamStep> = {}): BotStreamStep => ({ seq, text: `Step ${seq}`, status: "completed", ...over });
const turn = (id: string, status: string, work?: BotStreamWork): BotStreamTurn =>
  ({ id, status, host: "host-1", agentId: "a", agentUrl: "/hosts/host-1/agents/a", createdAt: "2026-12-21T10:00:00Z", startedAt: "2026-12-21T10:00:00Z", messageIds: [], ...(work && { work }) }) as unknown as BotStreamTurn;
const reply = (id: number, turnId: string): BotStreamMessage => ({ id, threadId: "th", role: "bot", html: "<p>Done</p>", turnId, createdAt: "2026-12-21T10:00:14Z" }) as BotStreamMessage;
const act = (steps: BotStreamStep[], earlier = false): BotStreamActivity => ({ turnId: "t", agentId: "a", text: "", html: "", doing: "Running tests", steps, ...(earlier && { earlier }) });
const seqs = (t: ThreadState): number[] => t.live.t?.steps.map((s) => s.seq) ?? [];

describe("the line a turn's work folds to", () => {
  const cases: [BotStreamWork | undefined, number, string][] = [
    [{ files: 2, commands: 3, reads: 4, thoughts: 1 }, 14_000, "Changed 2 files and ran 3 commands · 14s"],
    [{ files: 1, commands: 1 }, 200, "Changed 1 file and ran 1 command"],
    [{ reads: 1, searches: 2 }, 61_000, "Read 1 file and searched 2 times · 1m"],
    [{ searches: 1, pages: 3 }, 2000, "Searched once and read 3 web pages · 2s"],
    [{ other: 1 }, 2000, "Used 1 tool · 2s"],
    [{ thoughts: 3 }, 9000, "Thought for 9s"],
    [{ thoughts: 3 }, 0, "Thought it through"],
    [undefined, 9000, "Worked for 9s"],
    [undefined, NaN, "What it did"],
  ];
  for (const [work, ms, text] of cases) test(text, () => expect(workText(work, ms)).toBe(text));
});

describe("a turn's steps", () => {
  test("the ones the stream no longer sends stay, unless some between are not known", () => {
    let t = applyEvent(emptyThread(), "th", "activity", act([step(1), step(2), step(3)]));
    t = applyEvent(t, "th", "activity", act([step(2), step(3, { n: 2, end: 4 }), step(5)], true));
    expect([seqs(t), t.live.t?.earlier]).toEqual([[1, 2, 3, 5], undefined]);
    expect(t.live.t?.steps[2]?.n).toBe(2);
    t = applyEvent(t, "th", "activity", act([step(9), step(10)], true));
    expect([seqs(t), t.live.t?.earlier]).toEqual([[9, 10], true]);
  });

  test("a thought is in the chat, and not in what the header says the bot does", () => {
    let t = applyEvent(emptyThread(), "th", "turns", { turns: [turn("t", "running")] });
    t = applyEvent(t, "th", "activity", act([step(1, { thinking: true, text: "Private" }), step(2)]));
    expect(liveStatus(t)?.steps.map((s) => s.seq)).toEqual([2]);
    expect(liveStatus(t)?.text).toBe("Running tests");
    expect(seqs(t)).toEqual([1, 2]);
  });

  test("a reply keeps what its turn did once that is no longer among the newest, and in the copy saved here", () => {
    let t: ThreadState = { ...emptyThread(), ready: true };
    t = applyEvent(t, "th", "turns", { turns: [turn("t", "succeeded", { files: 1 }), turn("f", "failed", { files: 1 }), turn("n", "succeeded")] });
    t = applyEvent(t, "th", "message", reply(1, "t"));
    t = applyEvent(t, "th", "turns", { turns: [turn("later", "running")] });
    expect(t.turns.map((x) => x.id)).toEqual(["later", "t", "f"]);
    const did = (s: ThreadState): unknown => chatItems(s, []).map((i) => i.kind === "message" && i.did?.work);
    expect(did(t)).toContainEqual({ files: 1 });
    const saved = sanitizeThread(t);
    expect(saved.turns.map((x) => x.id)).toEqual(["t"]);
    expect(did(saved)).toEqual([{ files: 1 }]);
  });

  const ask = (id: number, turnId: string, createdAt = "2026-12-21T10:00:00Z"): BotStreamMessage => ({ ...reply(id, turnId), role: "user", fromOwner: true, createdAt });
  const kinds = (t: ThreadState): string[] => chatItems(t, []).map((i) => `${i.kind}:${i.key}`);

  for (const status of ["canceled", "failed"]) {
    test(`a turn that is ${status} without a reply keeps its row, its steps and what it had written`, () => {
      const failed = status === "failed" ? ["failed:failed-t"] : [];
      let t: ThreadState = { ...emptyThread(), ready: true };
      t = applyEvent(t, "th", "turns", { turns: [turn("t", "running")] });
      t = applyEvent(t, "th", "message", ask(1, "t"));
      t = applyEvent(t, "th", "activity", { ...act([step(1), step(2)]), text: "Half", html: "<p>Half</p>" });
      expect(kinds(t)).toEqual(["message:m-1", "live:turn-t"]);
      t = applyEvent(t, "th", "turns", { turns: [turn("t", status, { files: 1 })] });
      const shows = (): unknown[] => chatItems(t, []).flatMap((i) => (i.kind === "ended" ? [[i.key, i.html, i.steps]] : []));
      const had = [["turn-t", "<p>Half</p>", [step(1), step(2)]]];
      expect(shows()).toEqual(had);
      t = applyEvent(t, "th", "activity", { ...act([]), turnId: "", agentId: "" });
      expect(shows()).toEqual(had);
      expect(kinds(t)).toEqual(["message:m-1", "ended:turn-t", ...failed]);
      expect(kinds(sanitizeThread(t))).toEqual(["message:m-1", "ended:turn-t", ...failed]);
      // one that did nothing leaves no row, and one that had replied has it with the reply
      expect(kinds({ ...t, turns: [turn("t", status)] })).toEqual(["message:m-1", ...failed]);
      expect(kinds(applyEvent(t, "th", "message", reply(2, "t")))).toEqual(["message:m-1", "message:turn-t"]);
    });
  }

  test("one with no message of its own is at its time, and not over what is not loaded", () => {
    const routine = { ...turn("r", "canceled", { commands: 1 }), finishedAt: "2026-12-21T10:05:00Z" };
    const t: ThreadState = { ...emptyThread(), ready: true, messages: [ask(5, "x"), ask(6, "y", "2026-12-21T10:10:00Z")], turns: [routine], firstId: 5 };
    expect(kinds(t)).toEqual(["message:m-5", "ended:turn-r", "message:m-6"]);
    expect(kinds({ ...t, windowed: true })).toEqual(["message:m-5", "message:m-6"]);
    expect(kinds({ ...t, turns: [{ ...routine, messageIds: [2] }] })).toEqual(["message:m-5", "message:m-6"]);
    expect(kinds({ ...t, firstId: 1, messages: [ask(6, "y", "2026-12-21T10:10:00Z")] })).toEqual(["message:m-6"]);
  });
});

test("a list read while the turn ran has none of what came after it, so the steps known here go on from it", () => {
  const list = (...at: number[]): { turnId: string; steps: BotStreamStep[] } => ({ turnId: "t", steps: at.map((n) => step(n)) });
  const all = (known: number[], did: ReturnType<typeof list> | null, whole: boolean): number[] => allSteps(known.map((n) => step(n)), did, whole).map((s) => s.seq);
  expect(all([3, 4], null, false)).toEqual([3, 4]);
  expect(all([3, 4, 5], list(1, 2, 3, 4), false)).toEqual([1, 2, 3, 4, 5]);
  expect(all([], list(1, 2), false)).toEqual([1, 2]);
  expect(all([3, 4], list(1, 2, 3, 4, 5), true)).toEqual([1, 2, 3, 4, 5]);
});

test("a step's query names its entries alone, and quotes what it is given", () => {
  const q = detailQuery({ host: "host-1", agentId: "a'b" }, step(3, { n: 2, end: 5 }), 5, 4000);
  expect(q).toContain("agent_id = 'a''b' AND seq_start BETWEEN 3 AND 5 AND kind = 'tool_call'");
  expect(q).toContain("LIMIT 6");
  expect(detailQuery({ host: "h", agentId: "a" }, step(3, { thinking: true }), 5, 4000)).toContain("BETWEEN 3 AND 3 AND kind = 'reasoning'");
});

test("a text's first lines", () => {
  expect([headOf("a\nb", 2), headOf("a\nb\nc", 2), headOf("", 2)]).toEqual([["a\nb", false], ["a\nb", true], ["", false]]);
});

import { describe, expect, test } from "bun:test";
import type { BotStreamMessage } from "./api/types.gen.ts";
import type { ChatItem } from "./bots_next/chatstate.ts";
import { fewBefore } from "./bots_next/rows.ts";

const msg = (id: number, size: number): BotStreamMessage => ({ id, role: "bot", html: "x".repeat(size) }) as BotStreamMessage;

describe("the rows drawn first", () => {
  const items = (sizes: number[]): ChatItem[] => sizes.map((n, i) => ({ kind: "message", key: `m-${i}`, message: msg(i + 1, n), steps: [], agentUrl: "" }));
  test("fill a screen: a few long ones, or more short ones", () => {
    expect(fewBefore(items(Array(100).fill(4000)), 100)).toBe(92);
    expect(fewBefore(items(Array(100).fill(50)), 100)).toBe(70);
    expect(fewBefore(items(Array(100).fill(600)), 50)).toBe(30);
    expect(fewBefore(items([1, 2, 3]), 3)).toBe(0);
    expect(fewBefore([], 0)).toBe(0);
  });
});

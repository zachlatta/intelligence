import { expect, test } from "bun:test";
import { withGroupResults } from "./needs";
import type { BotStreamCard } from "../api/types.gen";

test("group outcomes belong to the reviewed requests, even when the first was left waiting", () => {
  const card = (id: string): BotStreamCard => ({
    id, server: "intelligence", resourceUri: "ui://intelligence/review", appUrl: "/review",
    structuredContent: { id }, _meta: { "intelligence/review": { embedURL: "/embed/workflow-proposals/" + id } },
  });
  const first = card("first"), second = card("second"), third = card("third");
  const members = [first.id, second.id];
  const results = [{ members, cards: [first, second] }];
  expect(withGroupResults([first], results)).toEqual([first, second]);
  expect(withGroupResults([first, second], results)).toEqual([first, second]);
  const invocation = { ...first, id: "message", _meta: undefined };
  expect(withGroupResults([invocation], results)).toEqual([{ ...first, id: "message" }, second]);
  expect(withGroupResults([third], results)).toEqual([third]);
  expect(withGroupResults([first], [{ members, cards: [second] }])).toEqual([first, second]);
});

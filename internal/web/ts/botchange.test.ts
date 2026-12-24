import { expect, test } from "bun:test";
import { botSummaries, longChange } from "./lib/botchange.ts";

const said = (...of: Array<[string, string]>) => botSummaries(of.map(([botName, summary]) => ({ botName, summary })));

test("the filer's words are said once only when they differ by nothing but each bot's own name", () => {
  expect(said(["Fern", "Move them"], ["Maple", "Move them"])).toEqual([{ bots: "", text: "Move them" }]);
  expect(said(["Fern", "Move Fern"])).toEqual([{ bots: "", text: "Move Fern" }]);
  expect(said(["Fern", "Move Fern."], ["C++ (v2)", "Move C++ (v2)."])).toEqual([{ bots: "Fern, C++ (v2), each by its own name", text: "Move Fern." }]);
  expect(said(["Fern", "Move Fern"], ["Maple", "Move Maple now"])).toEqual([{ bots: "Fern", text: "Move Fern" }, { bots: "Maple", text: "Move Maple now" }]);
  expect(said(["A", "Add"], ["B", "Bdd"])).toEqual([{ bots: "A", text: "Add" }, { bots: "B", text: "Bdd" }]); // a name inside a word is not a name
  expect(said(["Fern", ""], ["Maple", "Move Maple"])).toEqual([{ bots: "Maple", text: "Move Maple" }]);
});

test("a file added, emptied or deleted, and a value of 120 characters", () => {
  const file = (before: string, after: string) => longChange({ key: "file:A.md", old: before, new: after });
  expect(file("(not present)", "one\ntwo")).toEqual({ diff: "+ one\n+ two", size: "2 lines added", tooLarge: false });
  expect(file("one", "(not present)")).toEqual({ diff: "- one", size: "1 line removed", tooLarge: false });
  expect(longChange({ key: "role", old: "", new: "x".repeat(120) })).toBeNull();
  expect(longChange({ key: "role", old: "", new: "x".repeat(121) })?.size).toBe("1 line added, 1 line removed");
});

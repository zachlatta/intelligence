import { describe, expect, test } from "bun:test";
import { completeBoot } from "./bots_next/boot.ts";
import { componentOf, safeMessage } from "./bots_next/guard.tsx";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { installDom } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

const bot = { id: "b1", slug: "example", name: "Example", defaultThreadId: "t1" };

describe("a page's data", () => {
  test("has a default for all it lacks", () => {
    for (const raw of [null, undefined, 3, "x", {}, { roster: null, needs: 1, presets: {} }, { roster: {}, needs: { items: null } }]) {
      const { boot, complete } = completeBoot(raw);
      expect(complete).toBe(false);
      expect([boot.roster.bots, boot.needs, boot.presets, boot.pingMs]).toEqual([[], { items: [], total: 0, recent: 0 }, [], 30_000]);
    }
    const { boot, complete } = completeBoot({ version: "older", roster: { bots: [bot, { name: "No id" }, null] } });
    expect(complete).toBe(false);
    expect(boot.version).toBe("older");
    expect(boot.roster.bots.map((b) => [b.slug, b.waiting, b.openGoals, b.label])).toEqual([["example", null, 0, ""]]);
  });

  test("is kept as it is when whole", () => {
    const whole = completeBoot({ roster: { bots: [bot] } }).boot;
    const need = { kind: "run", id: "1", botId: "", threadId: "", asker: "a", askerKind: "run", askerVerified: true, askerRunId: "1", askerHost: "", askerClaimed: "", reason: "", operation: "", groupKey: "", groupCount: 1, botUpdate: null, text: "t", action: "review", revision: 0, askedAt: "2026-01-01T00:00:00Z", older: false, adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false, waiting: 0, link: "", postId: "", postBotName: "", postText: "", postRequestId: "" };
    whole.needs = { items: [need], total: 1, recent: 1 };
    expect(completeBoot(whole)).toEqual({ boot: whole, complete: true });
    const { older: _, ...lacking } = need;
    const partly = completeBoot({ ...whole, needs: { items: [need, lacking], total: 2, recent: 2 } });
    expect([partly.complete, partly.boot.needs.items]).toEqual([false, [need]]);
  });

  test("of an older version costs no draft or unsent message", async () => {
    const dom = installDom({ url: "https://intelligence.test/bots", html: "<body></body>" });
    (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
    try {
      const data = new Map<string, string>([["draft:tab:t9", JSON.stringify({ botId: "newer", text: "half a thought" })]]);
      const store = (m: Map<string, string>): KeyValue => ({
        read: <T>(k: string) => (m.has(k) ? (JSON.parse(m.get(k) ?? "") as T) : null),
        write: (k, v) => void (v === null ? m.delete(k) : m.set(k, JSON.stringify(v))),
        keys: (prefix) => [...m.keys()].filter((k) => k.startsWith(prefix)),
      });
      const { boot, complete } = completeBoot({ roster: { bots: [bot] } });
      const engine = new Engine({ boot, stale: !complete, local: store(data), session: store(new Map([["tab", '"tab"']])) });
      expect(engine.drafts.get("t9")).toBe("half a thought");
      engine.stop();
    } finally {
      await dom.cleanup();
    }
  });
});

describe("a page error report", () => {
  test("says what failed, not what was read", () => {
    const say = (m: string) => safeMessage(new TypeError(m));
    expect(say("Cannot read properties of undefined (reading 'items')")).toBe("TypeError: Cannot read properties of undefined (reading 'items')");
    expect(say(`Unexpected token 'h', "hello "you" there" is not valid JSON`)).toBe("TypeError: Unexpected token 'h', …");
    expect(say("'#a private thing' is not a valid selector")).toBe("TypeError: …");
    expect(say("Minified React error #31; visit https://react.dev/errors/31?args[]=words")).toBe("TypeError: Minified React error #31; visit …");
    expect(safeMessage("private words")).toBe("not an Error");
  });

  test("names the components", () => {
    expect(componentOf("\n    at NeedsYou (https://a/bots_next.js:1:2)\n    at div (<anonymous>)\n    at Roster (https://a/b.js)")).toBe("NeedsYou < Roster");
    expect(componentOf("NeedsYou@https://a/b.js:1:2\ndiv@\nRoster@https://a/b.js")).toBe("NeedsYou < Roster");
    expect(componentOf(undefined)).toBe("");
  });
});

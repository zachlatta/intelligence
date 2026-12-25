import { describe, expect, test } from "bun:test";
import {
  attachmentDataQuery,
  botPatch,
  botSpec,
  cancelTarget,
  elapsed,
  HIT_START,
  HIT_STOP,
  highlightSegments,
  inboxTime,
  matchesRosterFilter,
  newFilePath,
  routineSpec,
  searchQuery,
  SKILLS_DIR,
  slugify,
  splitModel,
  sqlLiteral,
  streamURL,
  type BotFormValues,
} from "./logic.ts";

// logic.ts: the Bots app's request bodies, SQL and chat words.

const form = (extra: Partial<BotFormValues> = {}): BotFormValues => ({
  name: "Example Chief", emoji: " 🧭 ", role: " Keeps the week. ", template: "chief-of-staff", primary: true,
  modelGroup: "", bgModelGroup: "", preferModel: false, bgPreferModel: false,
  model: "claude/claude-opus-5-5", thinking: "", bgModel: "claude/claude-haiku-5-5", bgThinking: "low", runtime: "paseo",
  host: "", notifyPolicy: "important", quietStart: "", quietEnd: "", quietTz: "", ...extra,
});

// has: the fields of want that got has, compared as a whole (bun's toMatchObject is not in its typings here).
function has(got: object, want: Record<string, unknown>): void {
  const picked: Record<string, unknown> = {};
  for (const k of Object.keys(want)) picked[k] = (got as Record<string, unknown>)[k];
  expect(picked).toEqual(want);
}

describe("logic", () => {
  test("attachmentDataQuery reads only well-formed attachment ids' bytes", () => {
    const a = "00000000-0000-4000-8000-000000000001";
    const b = "00000000-0000-4000-8000-00000000000b";
    expect(attachmentDataQuery([a, "x'); DROP TABLE bots; --", b, a])).toBe(
      `SELECT id::text, media_type, encode(data, 'base64') FROM attachments WHERE id IN ('${a}', '${b}')`);
    expect(attachmentDataQuery(["nope"])).toBe("");
  });

  test("slugify makes a valid slug", () => {
    expect(slugify("Example Chief!")).toBe("example-chief");
    expect(slugify("  Café   Ops  ")).toBe("cafe-ops");
    expect(slugify("🤖")).toBe("bot");
    expect(slugify("a".repeat(60))).toHaveLength(48);
    expect(slugify("x" + "-".repeat(60) + "y")).toBe("x-y");
  });

  test("splitModel reads provider/model", () => {
    expect(splitModel("claude/claude-opus-5-5")).toEqual({ provider: "claude", model: "claude-opus-5-5" });
    expect(splitModel("openrouter/vendor/model-1")).toEqual({ provider: "openrouter", model: "vendor/model-1" });
    expect(splitModel("bare")).toEqual({ provider: "", model: "bare" });
  });

  test("botSpec is POST /api/bots's body", () => {
    const s = botSpec(form(), "America/New_York");
    has(s, { slug: "example-chief", name: "Example Chief", emoji: "🧭", role: "Keeps the week.", primary: true,
      template: "chief-of-staff", provider: "claude", model: "claude-opus-5-5", bgProvider: "claude", bgModel: "claude-haiku-5-5",
      bgThinking: "low", runtime: "paseo", quietHours: {} });
    has(botSpec(form({ slug: "own", quietStart: "22:00", quietEnd: "07:00" }), "America/New_York"), {
      slug: "own", quietHours: { start: "22:00", end: "07:00", tz: "America/New_York" } });
    expect("ownerMain" in s).toBe(false);
    has(botSpec(form({ ownerMain: true })), { ownerMain: true });
    has(botSpec(form({ ownerMain: false })), { ownerMain: false });
  });

  test("botPatch sends every settings field", () => {
    const p = botPatch(form({ runtime: "container", host: "host-1", repo: " /srv/example ", repoUrl: "github.com/example/app" }));
    has(p, { runtime: "container", host: "host-1", repo: "/srv/example", repoUrl: "github.com/example/app", quietHours: {} });
    expect("slug" in p).toBe(false);
  });

  test("a model group goes with or without a fixed model, and clears with empty", () => {
    const g = "00000000-0000-4000-8000-0000000000aa";
    has(botSpec(form({ modelGroup: g, model: "", bgModel: "" })), { modelGroup: g, bgModelGroup: "", provider: "", model: "",
      bgProvider: "", bgModel: "" });
    has(botPatch(form({ modelGroup: g, bgModelGroup: g })), { modelGroup: g, bgModelGroup: g, provider: "claude", model: "claude-opus-5-5" });
    has(botPatch(form()), { modelGroup: "", bgModelGroup: "" });
  });

  test("the fixed model goes first only with a group to back it up", () => {
    const g = "00000000-0000-4000-8000-000000000001";
    for (const body of [botSpec, botPatch]) {
      has(body(form({ modelGroup: g, preferModel: true })), { preferModel: true, bgPreferModel: false });
      has(body(form({ bgModelGroup: g, bgPreferModel: true })), { preferModel: false, bgPreferModel: true });
      has(body(form({ preferModel: true, bgPreferModel: true })), { preferModel: false, bgPreferModel: false });
    }
  });

  test("routineSpec sends exactly one cadence", () => {
    const base = { name: " Sweep ", instructions: "Check.", cron: "0 7 * * *", tz: "", every: "1h", at: "2026-12-21T07:00", tooLateAfter: "2026-12-21T07:30",
      gateCommand: " test -s q ", overlapPolicy: "", modelClass: "", maxConsecutiveFailures: "0", isolatedSession: true, postsToMain: true, host: "attic-box" };
    const cron = routineSpec({ ...base, cadence: "cron" }, "Europe/Paris");
    expect(cron).toEqual({ name: "Sweep", instructions: "Check.", gateCommand: "test -s q", overlapPolicy: "skip", modelClass: "background",
      isolatedSession: true, postsToMain: true, host: "attic-box", maxConsecutiveFailures: 0, cron: "0 7 * * *", tz: "Europe/Paris" });
    const every = routineSpec({ ...base, cadence: "every" });
    expect(every.every).toBe("1h");
    expect(every.cron).toBeUndefined();
    expect(every.tooLateAfter).toBeUndefined();
    const at = routineSpec({ ...base, cadence: "at", maxConsecutiveFailures: "" });
    expect(at.at).toBe(new Date("2026-12-21T07:00").toISOString());
    expect(at.tooLateAfter).toBe(new Date("2026-12-21T07:30").toISOString());
    expect(routineSpec({ ...base, cadence: "at", tooLateAfter: "" }).tooLateAfter).toBe(""); // clears one it had
    expect(at.maxConsecutiveFailures).toBeUndefined();
  });

  test("sqlLiteral quotes, so a search cannot leave its string", () => {
    expect(sqlLiteral("it's")).toBe("'it''s'");
    expect(sqlLiteral("a\0b\\")).toBe("'ab\\'");
    const q = searchQuery("00000000-0000-0000-0000-000000000001", "x'); DROP TABLE bots; --");
    expect(q).toContain("'x''); DROP TABLE bots; --'");
    expect(q).toContain("bot_id = '00000000-0000-0000-0000-000000000001'::uuid");
  });

  test("highlightSegments splits a headline into text and hits", () => {
    expect(highlightSegments(`the ${HIT_START}launch${HIT_STOP} plan ${HIT_START}notes${HIT_STOP}`)).toEqual([
      { text: "the ", hit: false }, { text: "launch", hit: true }, { text: " plan ", hit: false }, { text: "notes", hit: true }]);
    expect(highlightSegments("<b>plain</b>")).toEqual([{ text: "<b>plain</b>", hit: false }]);
  });

  test("newFilePath keeps new files where the bot reads them", () => {
    expect(newFilePath("pages", "Weekly plan")).toBe("pages/Weekly-plan.md");
    expect(newFilePath("memory", "2026-12-20.md")).toBe("memory/2026-12-20.md");
    expect(newFilePath("skills", "Triage Inbox")).toBe([SKILLS_DIR, "triage-inbox", "SKILL.md"].join("/"));
    expect(newFilePath("pages", "../../etc")).toBe("pages/etc.md");
    expect(newFilePath("pages", "  ")).toBe("");
    expect(newFilePath("other", "x")).toBe("");
  });

  test("cancelTarget is the running turn, else the oldest queued one", () => {
    expect(cancelTarget({ activeTurnId: "t-run" }, [{ id: "t-q", status: "queued" }])).toBe("t-run");
    expect(cancelTarget({ activeTurnId: "" }, [{ id: "t-new", status: "queued" }, { id: "t-old", status: "queued" }])).toBe("t-old");
    expect(cancelTarget({ activeTurnId: "" }, [{ id: "t", status: "succeeded" }])).toBe("");
  });

  test("inboxTime says when, like a messaging inbox, in the reader's own days", () => {
    const now = new Date(2026, 11, 21, 15, 0, 0); // a Monday, local
    expect(inboxTime(new Date(now.getTime() - 20_000), now)).toBe("Just now");
    expect(inboxTime(new Date(now.getTime() + 60_000), now)).toBe("Just now");
    expect(inboxTime(new Date(now.getTime() - 2 * 60_000), now)).toBe("2m");
    expect(inboxTime(new Date(now.getTime() - 3 * 3600_000), now)).toBe("3h");
    expect(inboxTime(new Date(2026, 11, 20, 23, 0), now)).toBe("Yesterday");
    expect(inboxTime(new Date(2026, 11, 19, 9, 0), now)).toBe("Saturday");
    expect(inboxTime(new Date(2026, 11, 2, 9, 0), now)).toBe("Dec 2");
    expect(inboxTime(new Date(2025, 11, 2, 9, 0), now)).toBe("Dec 2, 2025");
  });

  test("elapsed is short", () => {
    expect([0, 12_900, 60_000, 3_599_000, 3_600_000, 3_900_000].map(elapsed)).toEqual(["0s", "12s", "1m", "59m", "1h", "1h 5m"]);
  });

  test("streamURL is a thread's stream, after what the page has", () => {
    expect(streamURL("chief", "th-1", 7)).toBe("/api/bots/chief/stream?thread=th-1&after_event_id=7");
    expect(streamURL("chief", "th-1", 0)).toBe("/api/bots/chief/stream?thread=th-1");
  });

  test("matchesRosterFilter matches case-insensitively across words", () => {
    expect(matchesRosterFilter("Chief chief Primary front door", "")).toBe(true);
    expect(matchesRosterFilter("Chief chief Primary front door", "chief door")).toBe(true);
    expect(matchesRosterFilter("Ops Monitor ops Watches hosts", "hosts ops")).toBe(true);
    expect(matchesRosterFilter("Ops Monitor ops Watches hosts", "travel")).toBe(false);
  });

  test("only a checked box allows emergency notices", () => {
    has(botPatch(form({ allowEmergencyNotices: true })), { allowEmergencyNotices: true });
    has(botPatch(form({ allowEmergencyNotices: false })), { allowEmergencyNotices: false });
    has(botSpec(form()), { allowEmergencyNotices: false });
  });

  test("botPatch includes primary when toggled in Settings", () => {
    has(botPatch(form({ primary: true })), { primary: true });
    has(botPatch(form({ primary: false })), { primary: false });
  });

  test("botPatch changes legacyPrompt only when the form has it", () => {
    has(botPatch(form({ legacyPrompt: true })), { legacyPrompt: true });
    has(botPatch(form({ legacyPrompt: false })), { legacyPrompt: false });
    expect("legacyPrompt" in botPatch(form())).toBe(false);
  });

  test("a new bot's empty turns at once is left to the server, and an emptied setting goes back to the default", () => {
    has(botSpec(form({ maxTurns: "2" })), { maxTurns: 2 });
    has(botSpec(form({ maxTurns: "1" })), { maxTurns: 1 });
    expect("maxTurns" in botSpec(form({ maxTurns: "" }))).toBe(false);
    has(botSpec(form({ maxGoals: "3" })), { maxGoals: 3 });
    expect("maxGoals" in botSpec(form({ maxGoals: "" }))).toBe(false);
    has(botPatch(form({ maxGoals: "1" })), { maxGoals: 1 });
    has(botPatch(form({ maxGoals: "" })), { maxGoals: 0 });
    expect("maxGoals" in botPatch(form())).toBe(false);
    has(botPatch(form({ maxTurns: "3" })), { maxTurns: 3 });
    has(botPatch(form({ maxTurns: "" })), { maxTurns: 0 });
    expect("maxTurns" in botPatch(form())).toBe(false);
  });

  test("botPatch changes reflection only when the form has it, and a new bot keeps the defaults", () => {
    has(botPatch(form({ reflectEnabled: false, reflectEveryHours: "48" })), { reflectEnabled: false, reflectEveryHours: 48 });
    has(botPatch(form({ reflectEnabled: true, reflectEveryHours: "" })), { reflectEnabled: true });
    for (const body of [botPatch(form()), botPatch(form({ reflectEveryHours: "" })), botSpec(form({ reflectEnabled: false }))]) expect(Object.keys(body).filter((k) => k.startsWith("reflect"))).toEqual([]);
  });
});

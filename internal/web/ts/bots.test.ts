import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { installDom, loadTSModule, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";
import { addCopyButtons, INACTIVE_MS, mountBotChat, type BotChat } from "./bots/chat.ts";
import { fillRoutineForm, mountInspector, newRoutineForm, selectTab } from "./bots/inspector.ts";
import { gateTestView, mountGateTests } from "./bots/gatetest.ts";
import { mountGoals } from "./bots/goals.ts";
import { mountRoster } from "./bots/roster.ts";
import {
  attachmentDataQuery,
  botPatch,
  botSpec,
  cancelTarget,
  headerStatus,
  HIT_START,
  HIT_STOP,
  highlightSegments,
  inboxTime,
  matchesRosterFilter,
  MessageLog,
  newFilePath,
  routineSpec,
  searchQuery,
  SKILLS_DIR,
  slugify,
  splitModel,
  sqlLiteral,
  stateText,
  streamURL,
  toolSummary,
  type BotFormValues,
} from "./bots/logic.ts";
import type { BotGateTest, BotStreamMessage, BotStreamStart, BotStreamState } from "./api/types.gen.ts";

// bots/logic.ts: the bot pages' request bodies, SQL and chat bookkeeping; bots/chat.ts: the live
// chat fed by GET /api/bots/{id}/stream; bots/inspector.ts: tabs and the routine form.

const form = (extra: Partial<BotFormValues> = {}): BotFormValues => ({
  name: "Example Chief", emoji: " 🧭 ", role: " Keeps the week. ", template: "chief-of-staff", primary: true,
  modelGroup: "", bgModelGroup: "",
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

  test("routineSpec sends exactly one cadence", () => {
    const base = { name: " Sweep ", instructions: "Check.", cron: "0 7 * * *", tz: "", every: "1h", at: "2026-12-21T07:00",
      gateCommand: " test -s q ", overlapPolicy: "", modelClass: "", maxConsecutiveFailures: "0", isolatedSession: true };
    const cron = routineSpec({ ...base, cadence: "cron" }, "Europe/Paris");
    expect(cron).toEqual({ name: "Sweep", instructions: "Check.", gateCommand: "test -s q", overlapPolicy: "skip", modelClass: "background",
      isolatedSession: true, maxConsecutiveFailures: 0, cron: "0 7 * * *", tz: "Europe/Paris" });
    const every = routineSpec({ ...base, cadence: "every" });
    expect(every.every).toBe("1h");
    expect(every.cron).toBeUndefined();
    const at = routineSpec({ ...base, cadence: "at", maxConsecutiveFailures: "" });
    expect(at.at).toBe(new Date("2026-12-21T07:00").toISOString());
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

  test("cancelTarget and stateText", () => {
    expect(cancelTarget({ activeTurnId: "t-run" }, [{ id: "t-q", status: "queued" }])).toBe("t-run");
    expect(cancelTarget({ activeTurnId: "" }, [{ id: "t-new", status: "queued" }, { id: "t-old", status: "queued" }])).toBe("t-old");
    expect(cancelTarget({ activeTurnId: "" }, [{ id: "t", status: "succeeded" }])).toBe("");
    expect(stateText({ label: "Running", agentStatus: "running", queuedTurns: 0 })).toBe("Running · thinking…");
    expect(stateText({ label: "Queued", agentStatus: "", queuedTurns: 2 })).toBe("Queued (2)");
    expect(stateText({ label: "Idle", agentStatus: "", queuedTurns: 0 })).toBe("Idle");
  });

  test("headerStatus is the chat header's quiet line: nothing when idle, Working… while it runs", () => {
    expect(headerStatus({ label: "Idle", agentStatus: "", queuedTurns: 0 })).toBe("");
    expect(headerStatus({ label: "Running", agentStatus: "running", queuedTurns: 0 })).toBe("Working…");
    expect(headerStatus({ label: "Running", agentStatus: "", queuedTurns: 0 })).toBe("Working…");
    expect(headerStatus({ label: "Queued", agentStatus: "", queuedTurns: 2 })).toBe("Queued (2)");
    expect(headerStatus({ label: "Paused", agentStatus: "", queuedTurns: 0 })).toBe("Paused");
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

  test("toolSummary is one quiet line for a turn's tool steps", () => {
    const t = (label: string, status: string) => ({ seq: 1, tool: "Bash", label, status });
    expect(toolSummary([])).toBe("");
    expect(toolSummary([t("Reading MEMORY.md", "completed")])).toBe("Reading MEMORY.md");
    expect(toolSummary([t("Reading MEMORY.md", "completed"), t("Searching PDW", "running")])).toBe("Searching PDW · 2 steps");
    expect(toolSummary([t("Reading MEMORY.md", "completed"), t("Searching PDW", "completed")])).toBe("Ran 2 steps · Searching PDW");
  });

  test("MessageLog and streamURL", () => {
    const log = new MessageLog([1, 2]);
    expect(log.add(2)).toBe(false);
    expect(log.add(3)).toBe(true);
    expect(log.add(3)).toBe(false);
    expect(streamURL("chief", "th-1", 7)).toBe("/api/bots/chief/stream?thread=th-1&after_event_id=7");
    expect(streamURL("chief", "th-1", 0)).toBe("/api/bots/chief/stream?thread=th-1");
  });
});

const PAGE = `<main data-page="bot" data-bot-id="b-1" data-bot-slug="chief" data-thread-id="th-1" data-after="5">
  <details data-thread-menu><summary><h1>Chief</h1></summary>
    <button type="button" data-new-thread>New chat</button>
    <a data-thread-link href="/bots/chief?thread=th-1" aria-current="true">Main</a><a data-thread-link href="/bots/chief?thread=th-2">Other</a></details>
  <button type="button" data-new-thread aria-label="New chat"></button><span id="bot-state"></span>
  <div id="bot-chat"><article class="msg user" data-message-id="5"><div class="md"><p>hi</p></div></article>
    <article class="msg bot" data-message-id="4" data-turn-id="t-0"><div class="md"><p>earlier</p></div><div class="msg-meta"></div></article></div>
  <button type="button" data-jump-new hidden>New messages</button>
  <div id="bot-live" hidden><span data-live-label></span><a data-live-link href="#">live</a><div data-live-blocks></div></div>
  <form id="bot-composer" data-empty><div id="bot-attachments"></div><span id="bot-attach-slot"></span><textarea name="text"></textarea>
    <button type="submit" class="send-btn">Send</button><button type="button" class="stop-btn" data-cancel-turn hidden>Stop</button></form>
  <div class="tabs"><button data-tab="pages" aria-selected="true"></button><button data-tab="memory" aria-selected="false"></button></div>
  <div data-panel="pages"></div><div data-panel="memory" hidden></div>
  <form data-routine-form><input name="id"><input name="name"><textarea name="instructions"></textarea>
    <input type="radio" name="cadence" value="cron" checked><input type="radio" name="cadence" value="every"><input type="radio" name="cadence" value="at">
    <div data-cadence="cron"><input name="cron"><input name="tz"></div><div data-cadence="every" hidden><input name="every"></div>
    <div data-cadence="at" hidden><input name="at"></div><input name="gateCommand"><button type="button" data-test-gate>Test gate</button><div data-gate-result hidden></div><select name="overlapPolicy"><option value="skip"></option><option value="queue"></option></select>
    <select name="modelClass"><option value="background"></option><option value="foreground"></option></select><input name="maxConsecutiveFailures">
    <input type="checkbox" name="isolatedSession"><h3 data-routine-form-title>New routine</h3></form>
  <div class="routine" data-routine="r-1"><button type="button" data-test-gate="r-1">Test gate</button><div data-gate-result hidden></div></div>
</main>`;

const msg = (id: number, role: string, html: string, thread = "th-1"): BotStreamMessage => ({
  id, threadId: thread, role, originClass: role === "bot" ? "bot" : "owner", author: "", body: "", html, turnId: "",
  createdAt: "2026-12-20T12:00:00Z",
});
const state = (extra: Partial<BotStreamState> = {}): BotStreamState => ({
  botId: "b-1", slug: "chief", threadId: "th-1", status: "active", label: "Idle", queuedTurns: 0, activeTurnId: "",
  activeTurnStatus: "", host: "", agentId: "", agentStatus: "", agentUrl: "", openGoals: 0, workingThreads: [], ...extra,
});

describe("chat", () => {
  let dom: DomEnv | undefined;
  let chat: BotChat;
  let went: string[];
  let fetched: { url: string; init: RequestInit }[];

  beforeEach(() => {
    dom = installDom({ html: PAGE, url: "https://intelligence.test/bots/chief" });
    FakeEventSource.sources = [];
    (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
    went = [];
    fetched = [];
    (globalThis as Record<string, unknown>).fetch = async (url: string, init: RequestInit) => {
      fetched.push({ url, init });
      return new Response(JSON.stringify({ id: "th-9" }), { status: 201 });
    };
    const main = document.querySelector("main") as HTMLElement;
    chat = mountBotChat(main, { botId: "b-1", slug: "chief", threadId: "th-1", after: 5, go: (u) => went.push(u) });
  });

  afterEach(async () => {
    chat.close();
    await dom?.cleanup();
    dom = undefined;
  });

  const es = (): FakeEventSource => FakeEventSource.sources[0] as FakeEventSource;

  test("it opens the thread's stream after the newest message shown, and adds each new one once", () => {
    expect(es().url).toBe("/api/bots/b-1/stream?thread=th-1&after_event_id=5");
    es().emit("message", msg(5, "user", "<p>hi</p>"), "v1:5");
    es().emit("message", msg(6, "bot", "<p><strong>Two</strong> things</p>"), "v1:6");
    es().emit("message", msg(6, "bot", "<p>again</p>"), "v1:6");
    es().emit("message", msg(7, "bot", "<p>other thread</p>", "th-2"), "v1:7");
    const shown = [...document.querySelectorAll("#bot-chat [data-message-id]")].map((e) => (e as HTMLElement).dataset.messageId);
    expect(shown).toEqual(["5", "4", "6"]);
    const last = document.querySelector('#bot-chat [data-message-id="6"]') as HTMLElement;
    expect(last.className).toBe("msg bot");
    expect(last.querySelector("strong")?.textContent).toBe("Two");
    expect(last.querySelector("time")?.getAttribute("datetime")).toBe("2026-12-20T12:00:00Z");
    // borderless editorial: no banner header, a quiet meta line under the prose
    expect(last.querySelector("header")).toBeNull();
    expect(last.lastElementChild?.className).toBe("msg-meta");
    // a plain div, so the site's footer rule (a hairline, padding, monospace) never reaches it
    expect(last.lastElementChild?.tagName).toBe("DIV");
    expect(last.querySelector(".msg-meta")?.textContent).not.toContain("Bot");
    // a message from the Chief of Staff (a bot speaking as the owner) says who
    es().emit("message", { ...msg(8, "user", "<p>delegated</p>"), originClass: "bot" }, "v1:8");
    expect(document.querySelector('[data-message-id="8"] .msg-who')?.textContent).toBe("Chief of Staff");
  });

  test("a running turn shows its state, live activity and Cancel turn", () => {
    es().emit("turns", { turns: [{ id: "t-1", kind: "message", status: "queued", outcome: "", error: "", summary: "", routineName: "",
      host: "", agentId: "", agentUrl: "", createdAt: "2026-12-20T12:00:00Z", finishedAt: null }] });
    es().emit("bot", state({ label: "Queued", queuedTurns: 1 }));
    expect(document.getElementById("bot-state")?.textContent).toBe("Queued");
    expect((document.querySelector("[data-cancel-turn]") as HTMLElement).hidden).toBe(false);
    expect(document.getElementById("bot-composer")?.hasAttribute("data-busy")).toBe(true);
    es().emit("bot", state({ label: "Running", activeTurnId: "t-1", activeTurnStatus: "running", host: "host-1", agentId: "a-1",
      agentStatus: "running", agentUrl: "/hosts/host-1/agents/a-1" }));
    expect((document.getElementById("bot-live") as HTMLElement).hidden).toBe(false);
    expect(document.querySelector("[data-live-link]")?.getAttribute("href")).toBe("/hosts/host-1/agents/a-1");
    expect(document.getElementById("bot-state")?.textContent).toBe("Working…");
    expect((document.querySelector("main") as HTMLElement).dataset.turn).toBe("running");
    es().emit("blocks", { agentId: "a-1", epoch: "e", from: 1, reset: true, truncated: false, url: "", blocks: [
      { seq: 1, at: null, kind: "assistant", html: "<p>Looking</p>" }, { seq: 2, at: null, kind: "tools", html: "<p>tool running</p>" }] });
    es().emit("blocks", { agentId: "a-1", epoch: "e", from: 2, reset: false, truncated: false, url: "", blocks: [
      { seq: 2, at: null, kind: "tools", html: "<p>tool done</p>" }] });
    expect(document.querySelector("[data-live-blocks]")?.textContent).toBe("Lookingtool done");
    es().emit("bot", state());
    expect((document.getElementById("bot-live") as HTMLElement).hidden).toBe(true);
    expect((document.querySelector("[data-cancel-turn]") as HTMLElement).hidden).toBe(false); // the queued turn is still listed
    es().emit("turns", { turns: [] });
    expect((document.querySelector("[data-cancel-turn]") as HTMLElement).hidden).toBe(true);
    expect(document.getElementById("bot-composer")?.hasAttribute("data-busy")).toBe(false);
    expect(document.getElementById("bot-state")?.textContent).toBe("");
    expect((document.querySelector("main") as HTMLElement).dataset.turn).toBe("");
  });

  test("the thread switcher marks the threads at work", () => {
    const main = document.querySelector("main") as HTMLElement;
    for (const id of ["th-8", "th-9"]) {
      const a = document.createElement("a");
      a.dataset.threadLink = "";
      a.href = `/bots/chief?thread=${id}`;
      main.append(a);
    }
    const working = (): string[] => [...document.querySelectorAll<HTMLAnchorElement>("[data-thread-link][data-working]")]
      .map((a) => new URL(a.href).searchParams.get("thread") ?? "");
    es().emit("bot", state({ workingThreads: ["th-9"] }));
    expect(working()).toEqual(["th-9"]);
    es().emit("bot", state({ workingThreads: [] }));
    expect(working()).toEqual([]);
  });

  test("a new goal names no thread, so it gets its own, and its card links there", async () => {
    const main = document.querySelector("main") as HTMLElement;
    main.dataset.botSlug = "chief";
    const form = document.createElement("form");
    form.dataset.goalForm = "";
    form.innerHTML = '<textarea name="objective">Plan the launch</textarea><input name="title"><textarea name="criteria"></textarea>';
    const list = document.createElement("div");
    list.id = "bot-goals-list";
    main.append(form, list);
    const sent: unknown[] = [];
    (globalThis as Record<string, unknown>).fetch = async (url: string, init: RequestInit) => {
      if (String(url).includes("/goals")) sent.push(JSON.parse(String(init.body)));
      const goal = ["g-1", "b-1", "th-goal", "Plan the launch", "Plan it", "", "active", "owner", 1, 10, 0, 3, false, 0, 0, "", "", "", ""];
      return new Response(JSON.stringify({ columns: [], rows: [goal] }), { status: 200, headers: { "Content-Type": "application/json" } });
    };
    mountGoals(main, "b-1", () => {});
    form.dispatchEvent(new Event("submit", { cancelable: true }));
    for (let i = 0; i < 20 && !list.querySelector("a"); i++) await new Promise((r) => setTimeout(r, 5));
    expect(sent).toEqual([{ objective: "Plan the launch", title: "", criteria: "" }]);
    expect(list.querySelector("[data-goal-thread]")?.getAttribute("href")).toBe("/bots/chief?thread=th-goal");
  });

  test("a code block gets one quiet Copy button that copies its code", async () => {
    let copied = "";
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: async (t: string) => { copied = t; } } });
    es().emit("message", msg(9, "bot", "<pre><code>make test\n</code></pre>"), "v1:9");
    const el = document.querySelector('[data-message-id="9"]') as HTMLElement;
    addCopyButtons(el);
    const buttons = el.querySelectorAll<HTMLButtonElement>("pre .code-copy");
    expect(buttons.length).toBe(1);
    buttons[0]?.click();
    await new Promise((r) => setTimeout(r, 0));
    expect(copied).toBe("make test\n");
    expect(buttons[0]?.textContent).toBe("Copied");
  });

  test("a finished turn's reply gets a quiet Transcript link to its agent", () => {
    const turn = { id: "t-0", kind: "message", status: "succeeded", outcome: "", error: "", summary: "", routineName: "",
      host: "host-1", agentId: "a-0", agentUrl: "/hosts/host-1/agents/a-0", createdAt: "2026-12-20T12:00:00Z", finishedAt: null };
    es().emit("turns", { turns: [turn] });
    es().emit("turns", { turns: [turn] });
    const links = document.querySelectorAll('[data-message-id="4"] .msg-meta a[data-transcript]');
    expect(links.length).toBe(1);
    expect(links[0]?.getAttribute("href")).toBe("/hosts/host-1/agents/a-0");
    expect(links[0]?.textContent).toBe("Transcript");
  });

  const start = (extra: Partial<BotStreamStart> = {}): BotStreamStart => ({
    turnId: "t-1", kind: "message", routineName: "", retrying: false, retryAt: null, reason: "no model was available",
    detail: "could not start: No eligible model", uncertain: false, canRetry: true, createdAt: "2026-12-20T12:00:00Z", ...extra,
  });
  const statuses = (): string[] => [...document.querySelectorAll(".msg-start")].map((e) => e.textContent?.replace(/\s+/g, " ").trim() ?? "");

  test("a message whose turn cannot start says why under it, and whether it is being retried", () => {
    es().emit("starts", { starts: [start({ retrying: true, canRetry: false, retryAt: "2026-12-20T12:05:00Z" })] });
    expect(statuses()).toEqual([]); // its message is on its way
    es().emit("message", { ...msg(6, "user", "<p>one</p>"), turnId: "t-1" }, "v1:6");
    es().emit("message", { ...msg(7, "user", "<p>two</p>"), turnId: "t-1" }, "v1:7");
    const line = document.querySelector('[data-message-id="7"] .msg-start') as HTMLElement; // once, under its last message
    expect(statuses()).toHaveLength(1);
    expect(line.textContent).toContain("Not answered yet: no model was available. Trying again at");
    expect(line.title).toBe("could not start: No eligible model");
    expect(line.querySelector("time")?.getAttribute("datetime")).toBe("2026-12-20T12:05:00Z");
    expect(line.querySelector("button")).toBeNull();
    es().emit("starts", { starts: [] }); // it started
    expect(statuses()).toEqual([]);
  });

  test("a message given up on has a Retry button that retries its turn", async () => {
    es().emit("message", { ...msg(6, "user", "<p>one</p>"), turnId: "t-1" }, "v1:6");
    es().emit("starts", { starts: [start()] });
    expect(statuses()).toEqual(["Not answered: no model was available. Retry"]);
    (document.querySelector(".msg-start button") as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    const post = fetched.find((f) => f.url.endsWith("/retry"));
    expect(post?.url).toBe("/api/bots/b-1/turns/t-1/retry");
    expect(post?.init.method).toBe("POST");
    es().emit("starts", { starts: [start({ retrying: true, canRetry: false })] });
    expect(statuses()).toEqual(["Not answered yet: no model was available. Trying again now."]);
    es().emit("starts", { starts: [start({ uncertain: true })] });
    expect(statuses()[0]).toContain("It may have started, so it was not tried again by itself");
  });

  test("a routine's run that could not start is a notice of its own, among the messages by time", () => {
    es().emit("message", { ...msg(6, "user", "<p>later</p>"), createdAt: "2026-12-20T13:00:00Z" }, "v1:6");
    es().emit("starts", { starts: [start({ kind: "routine", routineName: "Reminder", createdAt: "2026-12-20T12:30:00Z" })] });
    const notice = document.querySelector(".msg.system.start-notice") as HTMLElement;
    expect(notice.textContent).toContain("Reminder did not run: no model was available.");
    expect((notice.nextElementSibling as HTMLElement).dataset.messageId).toBe("6");
    es().emit("starts", { starts: [] });
    expect(document.querySelector(".start-notice")).toBeNull();
  });

  test("the round Send button dims while the box is empty, and Stop stands in for it while a turn runs", () => {
    const form = document.getElementById("bot-composer") as HTMLFormElement;
    const box = form.querySelector("textarea") as HTMLTextAreaElement;
    expect(form.hasAttribute("data-empty")).toBe(true);
    box.value = "steer it";
    box.dispatchEvent(new Event("input"));
    expect(form.hasAttribute("data-empty")).toBe(false);
    box.value = " ";
    box.dispatchEvent(new Event("input"));
    expect(form.hasAttribute("data-empty")).toBe(true);
  });

  test("a running turn's reply streams into a live bubble with its tool steps, and its posted reply replaces it", () => {
    const tools = [
      { seq: 2, tool: "Read", label: "Reading MEMORY.md", status: "completed" },
      { seq: 3, tool: "Bash", label: "Searching PDW", status: "running" },
    ];
    es().emit("activity", { turnId: "t-1", agentId: "a-1", text: "", html: "", tools: tools.slice(0, 1) });
    let live = document.querySelector('#bot-chat [data-live-turn="t-1"]') as HTMLElement;
    expect(live.className).toBe("msg bot streaming");
    expect(live.querySelector(".md")?.textContent).toBe("Thinking…");
    es().emit("activity", { turnId: "t-1", agentId: "a-1", text: "Pong", html: "<p><strong>Pong</strong></p>", tools });
    live = document.querySelector('#bot-chat [data-live-turn="t-1"]') as HTMLElement;
    expect(document.querySelectorAll("#bot-chat [data-live-turn]").length).toBe(1);
    expect(live.querySelector(".md strong")?.textContent).toBe("Pong");
    expect(live.querySelector(".bot-tools .tool-sum")?.textContent).toBe("Searching PDW · 2 steps");
    const steps = [...live.querySelectorAll(".bot-tools li")].map((li) => `${li.textContent}/${li.className}`);
    expect(steps).toEqual(["Reading MEMORY.md/tool-step completed", "Searching PDW/tool-step running"]);
    // one quiet line, folded until tapped, above the prose; it stays open across updates once opened
    expect(live.firstElementChild?.classList.contains("bot-tools")).toBe(true);
    const box = live.querySelector(".bot-tools") as HTMLDetailsElement;
    expect(box.open).toBe(false);
    box.open = true;
    es().emit("activity", { turnId: "t-1", agentId: "a-1", text: "Pong", html: "<p><strong>Pong</strong></p>", tools });
    expect((document.querySelector('#bot-chat [data-live-turn="t-1"] .bot-tools') as HTMLDetailsElement).open).toBe(true);
    // a message posted meanwhile goes above the live bubble
    es().emit("message", msg(6, "user", "<p>also this</p>"), "v1:6");
    expect((document.querySelector("#bot-chat")?.lastElementChild as HTMLElement).dataset.liveTurn).toBe("t-1");
    // the turn's reply arrives: it takes the bubble's place
    es().emit("message", { ...msg(7, "bot", "<p>Pong</p>"), turnId: "t-1" }, "v1:7");
    expect(document.querySelector("#bot-chat [data-live-turn]")).toBeNull();
    // what it was writing when its reply was posted does not come back; what it writes next does
    es().emit("activity", { turnId: "t-1", agentId: "a-1", text: "Pong", html: "<p><strong>Pong</strong></p>", tools });
    expect(document.querySelector("#bot-chat [data-live-turn]")).toBeNull();
    // an empty activity clears a bubble too
    es().emit("activity", { turnId: "t-2", agentId: "a-1", text: "Hm", html: "<p>Hm</p>", tools: [] });
    expect(document.querySelector('#bot-chat [data-live-turn="t-2"]')).not.toBeNull();
    es().emit("activity", { turnId: "", agentId: "", text: "", html: "", tools: [] });
    expect(document.querySelector("#bot-chat [data-live-turn]")).toBeNull();
  });

  test("the composer posts to the API, and New thread and the switcher move to the thread", async () => {
    const box = document.querySelector("textarea") as HTMLTextAreaElement;
    box.value = "  What needs me?  ";
    (document.getElementById("bot-composer") as HTMLFormElement).requestSubmit();
    await new Promise((r) => setTimeout(r, 0));
    const writes = (): { url: string; init: RequestInit }[] => fetched.filter((f) => !f.url.endsWith("/read"));
    expect(writes()[0]?.url).toBe("/api/bots/b-1/messages");
    expect(JSON.parse(String(writes()[0]?.init.body))).toEqual({ text: "What needs me?", threadId: "th-1" });
    expect(box.value).toBe("");
    // New chat, from the header's icon or the thread menu
    const [inMenu, icon] = [...document.querySelectorAll<HTMLButtonElement>("[data-new-thread]")];
    icon?.click();
    await new Promise((r) => setTimeout(r, 0));
    expect(writes()[1]?.url).toBe("/api/bots/b-1/threads");
    expect(went).toEqual(["/bots/chief?thread=th-9"]);
    inMenu?.click();
    await new Promise((r) => setTimeout(r, 0));
    expect(writes()[2]?.url).toBe("/api/bots/b-1/threads");
    // the thread menu closes on Escape and on a click outside it
    const menu = document.querySelector("[data-thread-menu]") as HTMLDetailsElement;
    menu.open = true;
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape" }));
    expect(menu.open).toBe(false);
    menu.open = true;
    document.getElementById("bot-chat")?.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    expect(menu.open).toBe(false);
  });

  test("the composer sends images and files, with or without words, through the shared picker", async () => {
    chat.close(); // a fresh page, so the picker is set up before the chat mounts
    await dom?.cleanup();
    dom = installDom({ html: PAGE, url: "https://intelligence.test/bots/chief" });
    FakeEventSource.sources = [];
    (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
    let files = true;
    let cleared = 0;
    const panels: (HTMLElement | undefined)[] = [];
    const options: unknown[] = [];
    (globalThis as Record<string, unknown>).imageAttachments = (_t: HTMLElement, _z: HTMLElement, o: { panel?: HTMLElement }) => {
      panels.push(o?.panel);
      options.push(o);
      return {
        hasImages: () => files, hasFiles: () => files, setDisabled() {},
        clear() { cleared++; files = false; },
        prompt: async (v: string) => (files ? (v ? v + "\n\n" : "") + "Attached images:\n[attachment:00000000-0000-4000-8000-000000000001]" : v),
      };
    };
    const posted: unknown[] = [];
    (globalThis as Record<string, unknown>).fetch = async (url: string, init: RequestInit) => {
      if (!url.endsWith("/read")) posted.push(JSON.parse(String(init.body)));
      return new Response(JSON.stringify({ id: 1 }), { status: 201 });
    };
    const main = document.querySelector("main") as HTMLElement;
    chat = mountBotChat(main, { botId: "b-1", slug: "chief", threadId: "th-1", after: 5 });
    expect(panels).toEqual([document.getElementById("bot-attachments") as HTMLElement]);
    expect(options[0]).toEqual({ panel: document.getElementById("bot-attachments"), action: document.getElementById("bot-attach-slot"), compact: true });
    // a picked file is something to send: the round Send button is not dimmed
    expect(document.getElementById("bot-composer")?.hasAttribute("data-empty")).toBe(false);
    (document.getElementById("bot-composer") as HTMLFormElement).requestSubmit();
    await new Promise((r) => setTimeout(r, 0));
    expect(posted).toEqual([{ text: "Attached images:\n[attachment:00000000-0000-4000-8000-000000000001]", threadId: "th-1" }]);
    expect(cleared).toBe(1);
    // with nothing attached and no words, nothing is sent
    (document.getElementById("bot-composer") as HTMLFormElement).requestSubmit();
    await new Promise((r) => setTimeout(r, 0));
    expect(posted).toHaveLength(1);
    delete (globalThis as Record<string, unknown>).imageAttachments;
  });

  test("plain Enter sends once and clears the box; Shift+Enter, IME, repeat, empty, and in-flight do not", async () => {
    const box = document.querySelector("#bot-composer textarea") as HTMLTextAreaElement;
    const writes = (): { url: string; init: RequestInit }[] => fetched.filter((f) => f.url.endsWith("/messages"));
    const pressEnter = (init: KeyboardEventInit = {}): KeyboardEvent => {
      const ev = new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true, ...init });
      box.dispatchEvent(ev);
      return ev;
    };

    // Plain Enter submits once and clears the box.
    box.value = "  Hello bot  ";
    const plain = pressEnter();
    await new Promise((r) => setTimeout(r, 0));
    expect(plain.defaultPrevented).toBe(true);
    expect(writes()).toHaveLength(1);
    expect(JSON.parse(String(writes()[0]?.init.body))).toEqual({ text: "Hello bot", threadId: "th-1" });
    expect(box.value).toBe("");

    // Shift+Enter does not submit and keeps default newline behavior.
    box.value = "line 1";
    const shift = pressEnter({ shiftKey: true });
    await new Promise((r) => setTimeout(r, 0));
    expect(shift.defaultPrevented).toBe(false);
    expect(writes()).toHaveLength(1);

    // Alt+Enter and key repeat do not submit.
    expect(pressEnter({ altKey: true }).defaultPrevented).toBe(false);
    expect(pressEnter({ repeat: true }).defaultPrevented).toBe(false);
    await new Promise((r) => setTimeout(r, 0));
    expect(writes()).toHaveLength(1);

    // IME composition (isComposing and keyCode 229) does not submit.
    expect(pressEnter({ isComposing: true }).defaultPrevented).toBe(false);
    const ime229 = new KeyboardEvent("keydown", { key: "Enter", keyCode: 229, bubbles: true, cancelable: true });
    box.dispatchEvent(ime229);
    await new Promise((r) => setTimeout(r, 0));
    expect(ime229.defaultPrevented).toBe(false);
    expect(writes()).toHaveLength(1);

    // Empty / whitespace-only box with no files does not submit.
    box.value = "   ";
    expect(pressEnter().defaultPrevented).toBe(true);
    await new Promise((r) => setTimeout(r, 0));
    expect(writes()).toHaveLength(1);

    // Enter while a send is in flight (send button disabled) does not double-send.
    let resolveSend!: () => void;
    const inflight = new Promise<void>((r) => { resolveSend = r; });
    (globalThis as Record<string, unknown>).fetch = async (url: string, init: RequestInit) => {
      fetched.push({ url, init });
      await inflight;
      return new Response(JSON.stringify({ id: 2 }), { status: 201 });
    };
    box.value = "first";
    pressEnter();
    expect((document.querySelector("#bot-composer button[type=submit]") as HTMLButtonElement).disabled).toBe(true);
    pressEnter();
    pressEnter({ metaKey: true });
    resolveSend();
    await new Promise((r) => setTimeout(r, 0));
    expect(writes()).toHaveLength(2);
    expect(box.value).toBe("");
    expect((document.querySelector("#bot-composer button[type=submit]") as HTMLButtonElement).disabled).toBe(false);
  });

  test("plain Enter sends when a file is picked even with an empty box", async () => {
    chat.close();
    await dom?.cleanup();
    dom = installDom({ html: PAGE, url: "https://intelligence.test/bots/chief" });
    FakeEventSource.sources = [];
    (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
    let hasFiles = true;
    (globalThis as Record<string, unknown>).imageAttachments = () => ({
      hasImages: () => hasFiles, hasFiles: () => hasFiles, setDisabled() {},
      clear() { hasFiles = false; },
      prompt: async () => "Attached files:\n[attachment:00000000-0000-4000-8000-000000000001]",
    });
    const posted: unknown[] = [];
    (globalThis as Record<string, unknown>).fetch = async (url: string, init: RequestInit) => {
      if (url.endsWith("/messages")) posted.push(JSON.parse(String(init.body)));
      return new Response(JSON.stringify({ id: 1 }), { status: 201 });
    };
    chat = mountBotChat(document.querySelector("main") as HTMLElement, { botId: "b-1", slug: "chief", threadId: "th-1", after: 5 });
    const box = document.querySelector("#bot-composer textarea") as HTMLTextAreaElement;
    box.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
    await new Promise((r) => setTimeout(r, 0));
    expect(posted).toEqual([{ text: "Attached files:\n[attachment:00000000-0000-4000-8000-000000000001]", threadId: "th-1" }]);
    delete (globalThis as Record<string, unknown>).imageAttachments;
  });

  test("Cmd+Enter and Ctrl+Enter still submit once even with submitkeys.ts loaded", async () => {
    loadTSModule("submitkeys.ts");
    const box = document.querySelector("#bot-composer textarea") as HTMLTextAreaElement;
    const writes = (): { url: string; init: RequestInit }[] => fetched.filter((f) => f.url.endsWith("/messages"));

    box.value = "via cmd";
    box.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", metaKey: true, bubbles: true, cancelable: true }));
    await new Promise((r) => setTimeout(r, 0));
    expect(writes()).toHaveLength(1);
    expect(JSON.parse(String(writes()[0]?.init.body))).toEqual({ text: "via cmd", threadId: "th-1" });

    box.value = "via ctrl";
    box.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", ctrlKey: true, bubbles: true, cancelable: true }));
    await new Promise((r) => setTimeout(r, 0));
    expect(writes()).toHaveLength(2);
    expect(JSON.parse(String(writes()[1]?.init.body))).toEqual({ text: "via ctrl", threadId: "th-1" });
  });

  test("touch-only (coarse pointer, no fine pointer) keeps Enter as a newline; coarse+fine still sends", async () => {
    const box = document.querySelector("#bot-composer textarea") as HTMLTextAreaElement;
    const writes = (): { url: string; init: RequestInit }[] => fetched.filter((f) => f.url.endsWith("/messages"));
    const setPointer = (queries: Record<string, boolean>): void => {
      (window as unknown as { matchMedia: (q: string) => MediaQueryList }).matchMedia = (q: string) =>
        ({ matches: Boolean(queries[q]), media: q }) as MediaQueryList;
    };

    // Touch-only: coarse pointer only, no fine pointer -> Enter inserts newline, does not submit.
    setPointer({ "(pointer: coarse)": true, "(pointer: fine)": false, "(any-pointer: fine)": false });
    box.value = "mobile line";
    const touchEv = new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true });
    box.dispatchEvent(touchEv);
    await new Promise((r) => setTimeout(r, 0));
    expect(touchEv.defaultPrevented).toBe(false);
    expect(writes()).toHaveLength(0);

    // Hybrid device (e.g. touchscreen laptop): coarse + fine -> Enter submits.
    setPointer({ "(pointer: coarse)": true, "(pointer: fine)": true, "(any-pointer: fine)": true });
    const hybridEv = new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true });
    box.dispatchEvent(hybridEv);
    await new Promise((r) => setTimeout(r, 0));
    expect(hybridEv.defaultPrevented).toBe(true);
    expect(writes()).toHaveLength(1);

    // Hybrid device where primary pointer is coarse but any-pointer is fine (e.g. tablet with trackpad): Enter submits.
    setPointer({ "(pointer: coarse)": true, "(pointer: fine)": false, "(any-pointer: fine)": true });
    box.value = "tablet with mouse";
    const tabletEv = new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true });
    box.dispatchEvent(tabletEv);
    await new Promise((r) => setTimeout(r, 0));
    expect(tabletEv.defaultPrevented).toBe(true);
    expect(writes()).toHaveLength(2);
  });

  test("a message's attached image shows as a preview and a file as a download, read through /api/sql", async () => {
    const img = "00000000-0000-4000-8000-000000000001";
    const doc = "00000000-0000-4000-8000-000000000002";
    const queries: string[] = [];
    (globalThis as Record<string, unknown>).fetch = async (url: string, init: RequestInit) => {
      const q = (JSON.parse(String(init.body)) as { query: string }).query;
      queries.push(url + " " + q);
      const rows = [];
      if (q.includes(img)) rows.push([img, "image/png", "iVBO\nRw0K"]);
      if (q.includes(doc)) rows.push([doc, "text/csv", "YSxi"]);
      return new Response(JSON.stringify({ columns: ["id", "media_type", "encode"], rows, rowCount: rows.length, truncated: false }), { status: 200 });
    };
    es().emit("message", msg(6, "user", `<p>See<br><span class="bot-attachment" data-attachment-id="${img}" data-media-type="image/png" data-name="board.png">board.png</span>` +
      `<br><span class="bot-attachment" data-attachment-id="${doc}" data-media-type="text/csv" data-name="q4.csv">q4.csv</span></p>`), "v1:6");
    await new Promise((r) => setTimeout(r, 0));
    await new Promise((r) => setTimeout(r, 0));
    expect(queries).toHaveLength(1);
    expect(queries[0]).toContain("/api/sql");
    expect(queries[0]).toContain(img);
    expect(queries[0]).not.toContain(doc); // a file's bytes are read only when it is downloaded
    const preview = document.querySelector(`[data-attachment-id="${img}"] img`) as HTMLImageElement;
    expect(preview?.alt).toBe("board.png");
    expect(preview?.getAttribute("src")?.startsWith("blob:")).toBe(true);
    const link = document.querySelector(`[data-attachment-id="${img}"] a`) as HTMLAnchorElement;
    expect(link?.getAttribute("href")).toBe(preview.getAttribute("src"));
    const dl = document.querySelector(`[data-attachment-id="${doc}"] button`) as HTMLButtonElement;
    expect(dl?.textContent).toBe("q4.csv");
    dl.click();
    await new Promise((r) => setTimeout(r, 0));
    await new Promise((r) => setTimeout(r, 0));
    expect(queries).toHaveLength(2);
    expect(queries[1]).toContain(doc);
  });

  test("tabs and the routine form", () => {
    const main = document.querySelector("main") as HTMLElement;
    selectTab(main, "memory");
    expect((document.querySelector('[data-panel="memory"]') as HTMLElement).hidden).toBe(false);
    expect((document.querySelector('[data-panel="pages"]') as HTMLElement).hidden).toBe(true);
    selectTab(main, "nope");
    expect((document.querySelector('[data-panel="memory"]') as HTMLElement).hidden).toBe(false);
    const f = document.querySelector("form[data-routine-form]") as HTMLFormElement;
    fillRoutineForm(f, { routineEdit: "r-1", name: "Sweep", every: "1h0m0s", isolated: "true", overlap: "queue", modelClass: "foreground", maxFailures: "0" });
    expect((f.elements.namedItem("id") as HTMLInputElement).value).toBe("r-1");
    expect((f.querySelector('[name=cadence][value="every"]') as HTMLInputElement).checked).toBe(true);
    expect((f.querySelector('[data-cadence="every"]') as HTMLElement).hidden).toBe(false);
    expect((f.querySelector('[data-cadence="cron"]') as HTMLElement).hidden).toBe(true);
    expect((f.elements.namedItem("isolatedSession") as HTMLInputElement).checked).toBe(true);
    expect(f.querySelector("[data-routine-form-title]")?.textContent).toBe("Edit Sweep");
  });

  test("a new routine is isolated by default; editing one shows what it has", () => {
    const f = document.querySelector("form[data-routine-form]") as HTMLFormElement;
    const iso = (): boolean => (f.elements.namedItem("isolatedSession") as HTMLInputElement).checked;
    newRoutineForm(f);
    expect(iso()).toBe(true);
    expect(f.querySelector("[data-routine-form-title]")?.textContent).toBe("New routine");
    fillRoutineForm(f, { routineEdit: "r-2", name: "Shared", every: "1h0m0s", isolated: "false" });
    expect(iso()).toBe(false);
    expect((f.elements.namedItem("id") as HTMLInputElement).value).toBe("r-2");
    newRoutineForm(f); // back to a new routine: isolated again, no id
    expect(iso()).toBe(true);
    expect((f.elements.namedItem("id") as HTMLInputElement).value).toBe("");
    fillRoutineForm(f, { routineEdit: "r-3", name: "Own", every: "1h0m0s", isolated: "true" });
    expect(iso()).toBe(true);
  });
});

// happy-dom lays nothing out: here each child of the chat log is 300px tall (or its data-h), in a
// log 400px high, so what the chat does to the reader's place can be read.
describe("chat scrolling", () => {
  const CLIENT = 400;
  const MAX_START = 200; // the page's two messages: 600px of them, 400 in view
  let dom: DomEnv | undefined;
  let chat: BotChat;
  let log: HTMLElement;
  let jump: HTMLButtonElement;
  let now: number;
  let resized: () => void;
  let observed: Element[];
  let origDateNow: typeof Date.now;
  let origResizeObserver: PropertyDescriptor | undefined;
  let rectProto: Record<string, unknown> | undefined;
  let origRectDesc: PropertyDescriptor | undefined;

  const height = (el: Element): number => Number((el as HTMLElement).dataset.h ?? 300);
  const total = (): number => [...log.children].reduce((sum, el) => sum + height(el), 0);
  // the log loses what the composer's box grows by, past its one line (38px)
  const composerGrown = (): number =>
    Math.max(0, (parseFloat((document.querySelector("#bot-composer textarea") as HTMLElement).style.height) || 38) - 38);
  const client = (): number => CLIENT - composerGrown();
  const bottom = (): number => total() - client();

  beforeEach(() => {
    dom = installDom({ html: PAGE, url: "https://intelligence.test/bots/chief" });
    FakeEventSource.sources = [];
    const g = globalThis as Record<string, unknown>;
    g.EventSource = FakeEventSource;
    g.fetch = async () => new Response(JSON.stringify({ id: 9 }), { status: 201 });
    observed = [];
    origResizeObserver = Object.getOwnPropertyDescriptor(g, "ResizeObserver");
    g.ResizeObserver = class {
      constructor(fn: () => void) { resized = fn; }
      observe(el: Element): void { observed.push(el); }
      disconnect(): void {}
    };
    now = 1_000_000;
    origDateNow = Date.now;
    Date.now = () => now;
    log = document.getElementById("bot-chat") as HTMLElement;
    jump = document.querySelector("[data-jump-new]") as HTMLButtonElement;
    let top = 0;
    Object.defineProperty(log, "scrollHeight", { configurable: true, get: total });
    Object.defineProperty(log, "clientHeight", { configurable: true, get: client });
    Object.defineProperty(log, "scrollTop", {
      configurable: true,
      get: () => (top = Math.max(0, Math.min(top, bottom()))),
      set: (v: number) => { top = Math.max(0, Math.min(v, bottom())); },
    });
    const proto = (dom.window as unknown as { HTMLElement: { prototype: HTMLElement } }).HTMLElement.prototype;
    rectProto = proto as unknown as Record<string, unknown>;
    origRectDesc = Object.getOwnPropertyDescriptor(proto, "getBoundingClientRect");
    proto.getBoundingClientRect = function (this: HTMLElement): DOMRect {
      const i = [...log.children].indexOf(this);
      if (i < 0) return { top: 0, bottom: 0 } as DOMRect;
      const y = [...log.children].slice(0, i).reduce((sum, el) => sum + height(el), 0) - log.scrollTop;
      return { top: y, bottom: y + height(this) } as DOMRect;
    };
    chat = mountBotChat(document.querySelector("main") as HTMLElement, { botId: "b-1", slug: "chief", threadId: "th-1", after: 5 });
  });

  afterEach(async () => {
    chat.close();
    if (rectProto) {
      if (origRectDesc) Object.defineProperty(rectProto, "getBoundingClientRect", origRectDesc);
      else delete rectProto.getBoundingClientRect;
      rectProto = undefined;
      origRectDesc = undefined;
    }
    Date.now = origDateNow;
    const g = globalThis as Record<string, unknown>;
    if (origResizeObserver) Object.defineProperty(g, "ResizeObserver", origResizeObserver);
    else delete g.ResizeObserver;
    await dom?.cleanup();
    dom = undefined;
  });

  const emit = (ev: string, data: unknown): void => (FakeEventSource.sources[0] as FakeEventSource).emit(ev, data);
  const activity = (text: string, turnId = "t-1"): void =>
    emit("activity", { turnId, agentId: "a-1", text, html: text && `<p>${text}</p>`, tools: [] });
  const scrollTo = (y: number): void => {
    log.scrollTop = y;
    log.dispatchEvent(new Event("scroll"));
  };

  test("at the bottom, it follows messages, live activity, cards and what grows", () => {
    expect(log.scrollTop).toBe(MAX_START);
    emit("message", msg(6, "bot", "<p>new</p>"));
    expect(log.scrollTop).toBe(500);
    activity("Writing");
    expect(log.scrollTop).toBe(800);
    (log.lastElementChild as HTMLElement).dataset.h = "700"; // an update that makes the reply longer
    activity("Writing more");
    expect(log.scrollTop).toBe(1200);
    emit("cards", { messageId: 6, cards: [] });
    expect(log.scrollTop).toBe(1200);
    (document.querySelector('[data-message-id="6"]') as HTMLElement).dataset.h = "500"; // its image loads
    expect(observed).toContain(document.querySelector('[data-message-id="6"]') as Element);
    resized();
    expect(log.scrollTop).toBe(bottom());
    expect(jump.hidden).toBe(true);
  });

  test("it follows a message much taller than the threshold, as it was at the bottom before it came", () => {
    log.dispatchEvent(new Event("scroll")); // our own scroll's event, late: the page has grown since
    (log.lastElementChild as HTMLElement).dataset.h = "900";
    log.dispatchEvent(new Event("scroll"));
    emit("message", msg(6, "bot", "<p>new</p>"));
    expect(log.scrollTop).toBe(bottom());
  });

  test("near the bottom counts as at the bottom once the reader scrolls down to it", () => {
    scrollTo(0);
    scrollTo(MAX_START - 90);
    emit("message", msg(6, "bot", "<p>new</p>"));
    expect(log.scrollTop).toBe(bottom());
  });

  test("scrolled up, nothing that arrives or grows moves the reader", () => {
    scrollTo(20);
    activity("Writing");
    expect(log.scrollTop).toBe(20);
    activity("Writing more");
    emit("message", msg(6, "bot", "<p>new</p>"));
    emit("cards", { messageId: 6, cards: [] });
    (log.lastElementChild as HTMLElement).dataset.h = "900";
    resized();
    expect(log.scrollTop).toBe(20);
  });

  test("a scroll up counts at once, before its event comes and however small", () => {
    log.scrollTop = MAX_START - 40; // no scroll event yet
    activity("Writing");
    expect(log.scrollTop).toBe(MAX_START - 40);
  });

  test("scrolled up, what loads above keeps the message being read in its place", () => {
    emit("message", msg(6, "bot", "<p>new</p>"));
    scrollTo(350); // reading the second message, 50px into it
    (log.firstElementChild as HTMLElement).dataset.h = "480"; // an image above it loads
    resized();
    expect(log.scrollTop).toBe(530);
  });

  test("scrolled up, a line about a turn that could not start moves nothing the reader has in view", () => {
    emit("message", { ...msg(6, "user", "<p>new</p>"), createdAt: "2099-01-01T00:00:00Z" });
    (log.lastElementChild as HTMLElement).dataset.h = "900";
    scrollTo(0);
    scrollTo(650); // reading the last message, 50px into it
    const starts = [{ turnId: "t-9", kind: "routine", routineName: "Reminder", retrying: false, retryAt: null, reason: "no model was available",
      detail: "", uncertain: false, canRetry: true, createdAt: "2098-01-01T00:00:00Z" }];
    emit("starts", { starts }); // a notice of its own, 300px, above that message
    expect(log.querySelector(".start-notice")?.nextElementSibling).toBe(document.querySelector('[data-message-id="6"]'));
    expect(log.scrollTop).toBe(950);
    emit("starts", { starts: [] });
    expect(log.scrollTop).toBe(650);
  });

  test("a button says there are new messages while scrolled up, and goes to them", () => {
    expect(readFileSync("internal/web/bots.html", "utf8")).toContain("data-jump-new hidden>New messages");
    scrollTo(0);
    expect(jump.hidden).toBe(true);
    emit("message", msg(6, "bot", "<p>new</p>"));
    expect(jump.hidden).toBe(false);
    jump.click();
    expect(log.scrollTop).toBe(bottom());
    expect(jump.hidden).toBe(true);
    emit("message", msg(7, "bot", "<p>newer</p>"));
    expect(log.scrollTop).toBe(bottom()); // and it follows again
    expect(jump.hidden).toBe(true);
  });

  test("the button goes away once the reader scrolls to the bottom", () => {
    scrollTo(0);
    activity("Writing"); // a reply that begins is new too
    expect(jump.hidden).toBe(false);
    scrollTo(100);
    expect(jump.hidden).toBe(false);
    scrollTo(bottom());
    expect(jump.hidden).toBe(true);
  });

  test("a reply the reader has seen begin is not new as it grows", () => {
    activity("Writing");
    scrollTo(0);
    activity("Writing more");
    expect(jump.hidden).toBe(true);
  });

  test("after 2 minutes without a move, the next new message goes to the bottom; live activity does not", () => {
    expect(INACTIVE_MS).toBe(120_000);
    scrollTo(0);
    now += INACTIVE_MS;
    activity("Writing");
    activity("Writing more");
    expect(log.scrollTop).toBe(0);
    emit("cards", { messageId: 4, cards: [] });
    expect(log.scrollTop).toBe(0);
    emit("message", msg(6, "bot", "<p>new</p>"));
    expect(log.scrollTop).toBe(bottom());
    expect(jump.hidden).toBe(true);
  });

  test("scrolling, touching, typing and moving the pointer each keep the reader's place", () => {
    scrollTo(0);
    let id = 6;
    for (const type of ["wheel", "touchstart", "touchmove", "pointerdown", "pointermove", "keydown", "input", "scroll"]) {
      now += INACTIVE_MS - 1;
      if (type === "scroll") scrollTo(30);
      else document.getElementById("bot-composer")?.dispatchEvent(new Event(type, { bubbles: true }));
      const at = log.scrollTop;
      now += INACTIVE_MS - 1;
      emit("message", msg(id++, "bot", "<p>new</p>"));
      expect(`${type} ${log.scrollTop}`).toBe(`${type} ${at}`);
    }
    now += 1;
    emit("message", msg(id, "bot", "<p>new</p>"));
    expect(log.scrollTop).toBe(bottom());
  });

  test("sending your own message goes to the bottom, and its reply is followed", async () => {
    emit("message", msg(6, "bot", "<p>new</p>"));
    scrollTo(0);
    (document.querySelector("textarea") as HTMLTextAreaElement).value = "And this";
    (document.getElementById("bot-composer") as HTMLFormElement).requestSubmit();
    expect(log.scrollTop).toBe(bottom());
    expect(jump.hidden).toBe(true);
    await new Promise((r) => setTimeout(r, 0));
    emit("message", msg(7, "user", "<p>And this</p>"));
    expect(log.scrollTop).toBe(bottom());
    activity("Writing");
    expect(log.scrollTop).toBe(bottom());
  });

  // typeLines types a draft of n lines. Measuring the box shrinks it for a moment, so the log is
  // taller and the browser may lower its scrollTop, and says so with a scroll event later.
  const typeLines = (n: number): void => {
    const box = document.querySelector("#bot-composer textarea") as HTMLTextAreaElement;
    // reading a height lays the page out, which clamps the log's scrollTop
    Object.defineProperty(box, "scrollHeight", { configurable: true, get: () => (void log.scrollTop, 16 + 22 * box.value.split("\n").length) });
    box.value = Array.from({ length: n }, () => "line").join("\n");
    box.dispatchEvent(new Event("input", { bubbles: true }));
    resized();
    log.dispatchEvent(new Event("scroll"));
  };

  test("typing a draft of several lines at the bottom keeps following", () => {
    for (const lines of [1, 2, 3, 3, 4]) typeLines(lines);
    expect(composerGrown()).toBe(66);
    expect(log.scrollTop).toBe(bottom());
    emit("message", msg(6, "bot", "<p>new</p>"));
    activity("Writing");
    expect(log.scrollTop).toBe(bottom());
    expect(jump.hidden).toBe(true);
  });

  test("typing a draft of several lines while scrolled up keeps the reader's place, however near the bottom", () => {
    typeLines(4);
    const at = bottom() - 30;
    scrollTo(at);
    for (const lines of [4, 4, 5, 4]) typeLines(lines);
    expect(log.scrollTop).toBe(at);
    emit("message", msg(6, "bot", "<p>new</p>"));
    activity("Writing");
    expect(log.scrollTop).toBe(at);
    expect(jump.hidden).toBe(false);
  });

  test("a turn that ends keeps its reply on the page until the posted one takes its place", () => {
    emit("bot", state({ label: "Running", activeTurnId: "t-1", agentId: "a-1" }));
    activity("Long reply");
    (log.lastElementChild as HTMLElement).dataset.h = "2000";
    scrollTo(700); // reading the start of it
    emit("bot", state()); // the stream says the turn ended, then sends its reply
    expect(log.scrollTop).toBe(700);
    emit("message", { ...msg(6, "bot", "<p>Long reply</p>"), turnId: "t-1" });
    expect(document.querySelector("[data-live-turn]")).toBeNull();
    // a page that reconnects after the turn ended drops what is left of it
    activity("Other", "t-2");
    emit("ready", state());
    expect(document.querySelector("[data-live-turn]")).toBeNull();
  });
});

const gateTest = (extra: Partial<BotGateTest> = {}): BotGateTest => ({
  ok: true, validJson: true, wakeAgent: false, exitCode: 0, summary: "nothing new", data: null, stdout: '{"wakeAgent": false}',
  stderr: "", error: "", durationMs: 42, host: "host-1", commandId: "c-1", ...extra,
});

describe("gate tests", () => {
  let dom: DomEnv | undefined;
  let fetched: { url: string; init: RequestInit }[];
  let answer: BotGateTest;
  const said: string[] = [];

  beforeEach(() => {
    dom = installDom({ html: PAGE, url: "https://intelligence.test/bots/chief" });
    fetched = [];
    answer = gateTest();
    (globalThis as Record<string, unknown>).fetch = async (url: string, init: RequestInit) => {
      fetched.push({ url, init });
      return new Response(JSON.stringify(answer), { status: 200 });
    };
    mountGateTests(document.querySelector("main") as HTMLElement, "/api/bots/b-1", (t) => said.push(t));
  });

  afterEach(async () => {
    await dom?.cleanup();
    dom = undefined;
  });

  test("gateTestView shows the verdict, exit code, JSON validity and both streams", () => {
    const ok = gateTestView(gateTest({ wakeAgent: true, summary: "2 new PRs", data: { prs: [1, 2] } }));
    expect(ok.querySelector("[data-gate-verdict]")?.textContent).toBe("Wakes the agent");
    expect(ok.textContent).toContain("2 new PRs");
    expect(ok.textContent).toContain('{"prs":[1,2]}');
    expect(ok.textContent).toContain("exit 0");
    expect(ok.textContent).toContain("valid JSON");
    const quiet = gateTestView(gateTest());
    expect(quiet.querySelector("[data-gate-verdict]")?.textContent).toBe("Skips: no model run");
    const bad = gateTestView(gateTest({ ok: false, validJson: false, exitCode: 2, stdout: "", stderr: "sh: Syntax error",
      error: "gate exited 2" }));
    expect(bad.querySelector("[data-gate-verdict]")?.textContent).toBe("Fails: the routine would not run");
    expect(bad.querySelector("[data-gate-verdict]")?.className).toContain("red");
    expect(bad.textContent).toContain("gate exited 2");
    expect(bad.textContent).toContain("not valid JSON");
    expect(bad.querySelector("[data-gate-stderr]")?.textContent).toBe("sh: Syntax error");
    expect(bad.querySelector("[data-gate-stdout]")?.textContent).toBe("(empty)");
  });

  test("Test gate on a routine tests its saved gate; on the form, the command being written", async () => {
    (document.querySelector('[data-routine="r-1"] [data-test-gate]') as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    expect(fetched[0]?.url).toBe("/api/bots/b-1/routines/r-1/test-gate");
    expect(JSON.parse(String(fetched[0]?.init.body))).toEqual({});
    const out = document.querySelector('[data-routine="r-1"] [data-gate-result]') as HTMLElement;
    expect(out.hidden).toBe(false);
    expect(out.textContent).toContain("nothing new");

    const form = document.querySelector("form[data-routine-form]") as HTMLFormElement;
    (form.elements.namedItem("gateCommand") as HTMLInputElement).value = "  ./check-prs  ";
    answer = gateTest({ ok: false, validJson: false, error: "gate printed no output" });
    (form.querySelector("[data-test-gate]") as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    expect(fetched[1]?.url).toBe("/api/bots/b-1/test-gate");
    expect(JSON.parse(String(fetched[1]?.init.body))).toEqual({ gateCommand: "./check-prs" });
    expect((form.querySelector("[data-gate-result]") as HTMLElement).textContent).toContain("gate printed no output");

    (form.elements.namedItem("gateCommand") as HTMLInputElement).value = " ";
    (form.querySelector("[data-test-gate]") as HTMLButtonElement).click();
    await new Promise((r) => setTimeout(r, 0));
    expect(fetched).toHaveLength(2);
    expect(said.at(-1)).toBe("Write a gate command to test first.");
  });
});

describe("reading", () => {
  let dom: DomEnv | undefined;
  let chat: BotChat | undefined;
  let reads: string[];
  let active: boolean;

  beforeEach(() => {
    dom = installDom({ html: PAGE, url: "https://intelligence.test/bots/chief" });
    FakeEventSource.sources = [];
    (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
    reads = [];
    active = true;
    (globalThis as Record<string, unknown>).fetch = async (url: string) => {
      if (url.endsWith("/read")) reads.push(url);
      return new Response(JSON.stringify({ lastReadMessageId: 9 }), { status: 200 });
    };
  });

  afterEach(async () => {
    chat?.close();
    await dom?.cleanup();
    dom = undefined;
  });

  test("opening a bot marks it read, and so does each new reply while it is in view", async () => {
    chat = mountBotChat(document.querySelector("main") as HTMLElement, { botId: "b-1", slug: "chief", threadId: "th-1", after: 5,
      isActive: () => active });
    await new Promise((r) => setTimeout(r, 0));
    expect(reads).toEqual(["/api/bots/b-1/read"]);
    const es = FakeEventSource.sources[0] as FakeEventSource;
    es.emit("message", msg(6, "bot", "<p>news</p>"), "v1:6");
    await new Promise((r) => setTimeout(r, 0));
    expect(reads).toHaveLength(2);
    es.emit("message", msg(7, "user", "<p>mine</p>"), "v1:7");
    await new Promise((r) => setTimeout(r, 0));
    expect(reads).toHaveLength(2); // the owner's own message is not unread

    // Out of view, a reply waits until the page is back in view.
    active = false;
    es.emit("message", msg(8, "bot", "<p>later</p>"), "v1:8");
    await new Promise((r) => setTimeout(r, 0));
    expect(reads).toHaveLength(2);
    active = true;
    document.dispatchEvent(new Event("visibilitychange"));
    await new Promise((r) => setTimeout(r, 0));
    expect(reads).toHaveLength(3);
    window.dispatchEvent(new Event("focus"));
    await new Promise((r) => setTimeout(r, 0));
    expect(reads).toHaveLength(3); // nothing new since
  });

  test("a page opened in the background waits until it is seen", async () => {
    active = false;
    chat = mountBotChat(document.querySelector("main") as HTMLElement, { botId: "b-1", slug: "chief", threadId: "th-1", after: 5,
      isActive: () => active });
    await new Promise((r) => setTimeout(r, 0));
    expect(reads).toHaveLength(0);
    active = true;
    window.dispatchEvent(new Event("focus"));
    await new Promise((r) => setTimeout(r, 0));
    expect(reads).toEqual(["/api/bots/b-1/read"]);
  });
});

describe("chat-first layout, roster search, starter pills and workspace drawer", () => {
  let dom: DomEnv | undefined;

  afterEach(async () => {
    await dom?.cleanup();
    dom = undefined;
  });

  test("matchesRosterFilter matches case-insensitively across words", () => {
    expect(matchesRosterFilter("Chief chief Primary front door", "")).toBe(true);
    expect(matchesRosterFilter("Chief chief Primary front door", "chief door")).toBe(true);
    expect(matchesRosterFilter("Ops Monitor ops Watches hosts", "hosts ops")).toBe(true);
    expect(matchesRosterFilter("Ops Monitor ops Watches hosts", "travel")).toBe(false);
  });

  test("botPatch includes primary when toggled in Settings", () => {
    has(botPatch(form({ primary: true })), { primary: true });
    has(botPatch(form({ primary: false })), { primary: false });
  });

  test("mountRoster filters bots, toggles the modal, and applies starter pills", () => {
    dom = installDom({
      html: `<main data-page="bots">
        <button type="button" data-bots-new aria-expanded="false">+ New bot</button>
        <input type="search" data-roster-search>
        <a class="bot-hero" href="/bots/chief" data-bot-hero>Chief</a>
        <ul>
          <li class="bot-row" data-bot="chief" data-bot-search="Chief chief Primary front door"><time data-inbox-time datetime="${new Date(Date.now() - 5 * 60_000).toISOString()}">x</time></li>
          <li class="bot-row" data-bot="ops" data-bot-search="Ops ops Watches hosts"></li>
        </ul>
        <div id="bot-new-modal" hidden>
          <form data-bot-form="create">
            <input name="name">
            <button type="button" data-starter="chief-of-staff" aria-pressed="false">Chief of Staff</button>
            <button type="button" data-starter="blank" aria-pressed="true">Blank</button>
            <textarea name="role"></textarea>
            <select name="preset">
              <option value="blank" data-template="blank" data-emoji="🤖" data-role="">Blank</option>
              <option value="chief-of-staff" data-template="chief-of-staff" data-emoji="🧭" data-role="Runs the week.">Chief of staff</option>
            </select>
            <input name="slug"><input name="emoji">
          </form>
        </div>
      </main>`,
      url: "https://intelligence.test/bots",
    });
    const main = document.querySelector("main") as HTMLElement;
    mountRoster(main, () => {});

    // Search filters rows live.
    const search = main.querySelector("[data-roster-search]") as HTMLInputElement;
    search.value = "hosts";
    search.dispatchEvent(new Event("input"));
    expect((main.querySelector('[data-bot="chief"]') as HTMLElement).hidden).toBe(true);
    expect((main.querySelector('[data-bot="ops"]') as HTMLElement).hidden).toBe(false);
    // the primary bot's hero steps aside while searching, so its row can match like any other
    expect((main.querySelector("[data-bot-hero]") as HTMLElement).hidden).toBe(true);
    expect(main.hasAttribute("data-searching")).toBe(true);
    search.value = "";
    search.dispatchEvent(new Event("input"));
    expect((main.querySelector("[data-bot-hero]") as HTMLElement).hidden).toBe(false);
    expect(main.hasAttribute("data-searching")).toBe(false);
    // inbox times are said again in the reader's own days
    expect(main.querySelector("[data-inbox-time]")?.textContent).toBe("5m");

    // Clicking + New bot opens the modal; clicking a starter pill fills preset, emoji and role.
    const modal = main.querySelector("#bot-new-modal") as HTMLElement;
    expect(modal.hidden).toBe(true);
    (main.querySelector("[data-bots-new]") as HTMLButtonElement).click();
    expect(modal.hidden).toBe(false);
    (main.querySelector('[data-starter="chief-of-staff"]') as HTMLButtonElement).click();
    expect((main.querySelector('select[name="preset"]') as HTMLSelectElement).value).toBe("chief-of-staff");
    expect((main.querySelector('input[name="emoji"]') as HTMLInputElement).value).toBe("🧭");
    expect((main.querySelector('textarea[name="role"]') as HTMLTextAreaElement).value).toBe("Runs the week.");
    expect(main.querySelector('[data-starter="chief-of-staff"]')?.getAttribute("aria-pressed")).toBe("true");
  });

  test("mountInspector toggles the slide-over workspace drawer", () => {
    dom = installDom({
      html: `<main data-page="bot" data-bot-id="b-1">
        <button type="button" data-workspace-toggle aria-expanded="false">Workspace</button>
        <button type="button" data-workspace-tab="routines" aria-label="Routines"></button>
        <div id="bot-workspace-drawer" hidden>
          <button type="button" data-workspace-close>Close</button>
          <button type="button" data-tab="pages" aria-selected="true">Pages</button>
          <button type="button" data-tab="routines" aria-selected="false">Routines</button>
          <div data-panel="pages"></div>
          <div data-panel="routines" hidden></div>
        </div>
      </main>`,
      url: "https://intelligence.test/bots/chief",
    });
    const main = document.querySelector("main") as HTMLElement;
    mountInspector(main, "b-1", () => {});
    const drawer = main.querySelector("#bot-workspace-drawer") as HTMLElement;
    const toggle = main.querySelector("[data-workspace-toggle]") as HTMLButtonElement;
    expect(drawer.hidden).toBe(true);
    toggle.click();
    expect(drawer.hidden).toBe(false);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    (main.querySelector("[data-workspace-close]") as HTMLButtonElement).click();
    expect(drawer.hidden).toBe(true);
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    // the header's settings icon opens it at its tab
    (main.querySelector('[data-workspace-tab="routines"]') as HTMLButtonElement).click();
    expect(drawer.hidden).toBe(false);
    expect((main.querySelector('[data-panel="routines"]') as HTMLElement).hidden).toBe(false);
    expect((main.querySelector('[data-panel="pages"]') as HTMLElement).hidden).toBe(true);
  });

  test("dictation.large stays hidden at load and wraps to its own full-width line when recording", () => {
    const css = readFileSync("internal/web/ui.css", "utf8");
    const html = readFileSync("internal/web/bots.html", "utf8");
    // [hidden] overrides .dictation.large and .dictation.large .dbtn display rules (later in cascade).
    const hiddenRule = css.lastIndexOf(".dictation.large[hidden], .dictation.large .dbtn[hidden] { display: none; }");
    const largeRule = css.indexOf(".dictation.large {");
    const btnRule = css.indexOf(".dictation.large .dbtn {");
    expect(hiddenRule).toBeGreaterThan(largeRule);
    expect(hiddenRule).toBeGreaterThan(btnRule);
    // Composer wraps the voice bar onto its own full-width line so the textarea is never squeezed.
    expect(html).toContain(".composer-input-row { display: flex; flex-wrap: wrap;");
    expect(html).toContain(".composer-input-row > .dictation { flex: 1 0 100%; }");

    // Verify computed style in DOM: hidden dictation bar and hidden retry button are display: none at load.
    dom = installDom({
      html: `<style>${css}</style><form id="bot-composer"><div class="composer-input-row">
        <textarea id="bot-text"></textarea>
        <div class="composer-actions" id="bot-composer-actions"><button type="button" id="dictate"></button><button type="submit">Send</button></div>
        <div class="dictation large" hidden><button type="button" class="dbtn dretry" hidden>Retry</button></div>
      </div></form>`,
      url: "https://intelligence.test/bots/chief",
    });
    const bar = document.querySelector(".dictation.large") as HTMLElement;
    const retry = document.querySelector(".dbtn.dretry") as HTMLElement;
    expect(getComputedStyle(bar).display).toBe("none");
    expect(getComputedStyle(retry).display).toBe("none");
    bar.hidden = false;
    expect(getComputedStyle(bar).display).toBe("flex");
    expect(getComputedStyle(retry).display).toBe("none");
  });

  test("composer submit resets multiline height cleanly and does not focus the textarea", async () => {
    dom = installDom({
      html: `<main data-page="bot" data-bot-id="b-1" data-bot-slug="chief" data-thread-id="t-1" data-after="0">
        <div id="bot-chat"></div>
        <form id="bot-composer" data-empty>
          <div id="bot-attachments"></div><span id="bot-attach-slot"></span>
          <textarea name="text" id="bot-text" rows="1"></textarea>
          <button type="submit">Send</button>
        </form>
      </main>`,
      url: "https://intelligence.test/bots/chief",
    });
    (globalThis as unknown as { EventSource: unknown }).EventSource = FakeEventSource;
    (globalThis as unknown as { fetch: unknown }).fetch = async () =>
      new Response(JSON.stringify({ id: 1, threadId: "t-1", role: "user", text: "line1\nline2" }), { status: 200 });
    const main = document.querySelector("main") as HTMLElement;
    const chat = mountBotChat(main, { botId: "b-1", slug: "chief", threadId: "t-1", after: 0, say: () => {} });
    try {
      const form = document.getElementById("bot-composer") as HTMLFormElement;
      const box = document.getElementById("bot-text") as HTMLTextAreaElement;
      box.value = "line 1\nline 2\nline 3";
      box.style.height = "120px";
      expect(document.activeElement).not.toBe(box);

      form.requestSubmit();
      await new Promise((r) => setTimeout(r, 20));

      expect(box.value).toBe("");
      expect(box.style.height).toBe("");
      expect(form.hasAttribute("data-empty")).toBe(true);
      expect(document.activeElement).not.toBe(box);
    } finally {
      chat.close();
    }
  });
});

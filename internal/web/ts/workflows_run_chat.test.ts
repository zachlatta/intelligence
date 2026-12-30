import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";
import { mountRunChat, type RunChat } from "./workflows_run/chat.ts";
import type { RunStreamAgent, RunStreamBlocks, RunStreamEvent, RunStreamRun } from "./api/types.gen.ts";

// workflows_run/chat.ts: the run page's live chat, fed by GET /api/workflow-runs/{id}/stream.

const PAGE = `<main data-run-id="run-1"><section id="chat">
  <h2><span id="stream-dot"></span>Live</h2><span id="stream-status"></span>
  <input type="checkbox" id="show-activity">
  <div id="agent-tabs"></div>
  <div id="chat-scroll"><div id="chat-log"></div><p id="chat-empty">Waiting…</p></div>
  <p id="transcript-note" hidden></p>
  <button id="jump-latest" hidden>Jump to latest</button>
  <a id="open-transcript" hidden></a>
</section></main>`;

const T0 = Date.parse("2026-12-07T12:00:00Z");
const iso = (s: number): string => new Date(T0 + s * 1000).toISOString();

const agent = (id: string, role: string, title: string, status = "running"): RunStreamAgent => ({
  id, title, role, status, provider: "claude", model: "opus", parentId: "", depth: 0, url: `/hosts/host-1/agents/${id}`,
});
const AGENTS = [agent("orch", "orchestrator", "Orchestrator"), agent("build", "sub-agent", "Builder · step 2")];

const blocks = (agentId: string, from: number, items: [number, number, string][], extra: Partial<RunStreamBlocks> = {}): RunStreamBlocks => ({
  agentId, epoch: "e1", from, reset: false, truncated: false, url: `/hosts/host-1/agents/${agentId}`,
  blocks: items.map(([seq, s, html]) => ({ seq, at: iso(s), kind: "assistant", html })), ...extra,
});

const event = (id: number, kind: string, s: number, extra: Partial<RunStreamEvent> = {}): RunStreamEvent => ({
  id, kind, step: 0, toStep: null, stepTitle: "Plan", toStepTitle: "", at: iso(s), html: `<div class="md">${kind} ${id}</div>`,
  transition: kind !== "status", ...extra,
});

const state = (extra: Partial<RunStreamRun> = {}): RunStreamRun => ({
  status: "running", statusLabel: "running", step: 1, stepTitle: "Build", currentActivity: "", terminal: false, ...extra,
});

let dom: DomEnv | undefined;
let chat: RunChat;
let changes: RunStreamRun[];
let scroller: HTMLElement;

// happy-dom lays nothing out: give the scroller a size, so following and scrolling can be read.
function layout(el: HTMLElement, height: () => number, client = 400): void {
  let top = 0;
  Object.defineProperty(el, "scrollHeight", { configurable: true, get: height });
  Object.defineProperty(el, "clientHeight", { configurable: true, get: () => client });
  Object.defineProperty(el, "scrollTop", {
    configurable: true,
    get: () => top,
    set: (v: number) => {
      top = Math.max(0, Math.min(v, height() - client));
    },
  });
}

beforeEach(() => {
  dom = installDom({ html: PAGE, url: "https://intelligence.test/workflow-runs/run-1" });
  FakeEventSource.sources = [];
  (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
  scroller = document.getElementById("chat-scroll") as HTMLElement;
  layout(scroller, () => 400 + 100 * document.querySelectorAll("#chat-log > *").length);
  changes = [];
  chat = mountRunChat(document.getElementById("chat") as HTMLElement, {
    run: "run-1",
    onRunChange: (s) => changes.push(s),
    formatTime: (d) => d.toISOString().slice(11, 16),
  });
});

afterEach(async () => {
  chat.close();
  await dom?.cleanup();
  dom = undefined;
});

function es(): FakeEventSource {
  const s = FakeEventSource.sources[0];
  if (!s) throw new Error("no stream opened");
  return s;
}

const items = (): HTMLElement[] => Array.from(document.querySelectorAll<HTMLElement>("#chat-log > *"));
const shown = (): string[] => items().filter((el) => !el.hidden).map((el) => el.textContent?.replace(/\s+/g, " ").trim() ?? "");

describe("workflows_run/chat.ts", () => {
  test("opens the run's stream and lists every agent's blocks and the run's moves in time order", () => {
    expect(es().url).toBe("/api/workflow-runs/run-1/stream");
    es().emit("run", state());
    es().emit("agents", { agents: AGENTS, note: "" });
    es().emit("run_event", event(1, "started", 0));
    es().emit("run_event", event(2, "next", 30, { toStep: 1, toStepTitle: "Build" }));
    es().emit("blocks", blocks("orch", 0, [[1, 10, "<p>orch one</p>"], [2, 40, "<p>orch two</p>"]], { reset: true }));
    es().emit("blocks", blocks("build", 0, [[1, 35, "<p>build one</p>"]], { reset: true }));
    es().emit("ready", state());

    expect(shown()).toEqual([
      "Run startedstarted 112:00",
      "Orchestrator12:00orch one",
      "✓ Plan → Buildnext 212:00",
      "Builder · step 212:00build one",
      "Orchestrator12:00orch two",
    ]);
    expect(document.getElementById("stream-status")?.textContent).toBe("Live");
    const tabs = Array.from(document.querySelectorAll<HTMLElement>(".agent-tab")).map((b) => b.textContent);
    expect(tabs).toEqual(["All agents", "Orchestrator", "Builder · step 2"]);
    // the orchestrator's blocks link to its transcript
    expect(document.querySelector<HTMLAnchorElement>(".ci-block .ci-agent a")?.getAttribute("href")).toBe("/hosts/host-1/agents/orch");
  });

  test("a blocks event replaces the agent's blocks from its first seq on, and only that agent's", () => {
    es().emit("agents", { agents: AGENTS, note: "" });
    es().emit("blocks", blocks("build", 0, [[1, 1, "<p>a</p>"], [2, 2, "<p>tool running</p>"]], { reset: true }));
    es().emit("blocks", blocks("orch", 0, [[1, 3, "<p>o</p>"]], { reset: true }));
    es().emit("blocks", blocks("build", 2, [[2, 2, "<p>tool done</p>"], [3, 4, "<p>next</p>"]]));
    const build = items().filter((el) => el.dataset.agent === "build").map((el) => el.dataset.seq + ":" + el.querySelector("p")?.textContent);
    expect(build).toEqual(["1:a", "2:tool done", "3:next"]);
    expect(items().filter((el) => el.dataset.agent === "orch").length).toBe(1);
    // a new transcript (reset) replaces all of the agent's blocks
    es().emit("blocks", blocks("build", 0, [[1, 5, "<p>fresh</p>"]], { reset: true }));
    expect(items().filter((el) => el.dataset.agent === "build").map((el) => el.querySelector("p")?.textContent)).toEqual(["fresh"]);
  });

  test("follows the newest while at the end; scrolled up, it stays put and counts what is new", () => {
    es().emit("agents", { agents: AGENTS, note: "" });
    es().emit("blocks", blocks("orch", 0, [[1, 1, "<p>1</p>"], [2, 2, "<p>2</p>"], [3, 3, "<p>3</p>"]], { reset: true }));
    es().emit("ready", state());
    expect(scroller.scrollTop).toBe(scroller.scrollHeight - 400);
    es().emit("blocks", blocks("orch", 3, [[3, 3, "<p>3</p>"], [4, 4, "<p>4</p>"]]));
    expect(scroller.scrollTop).toBe(scroller.scrollHeight - 400);
    expect(chat.following).toBe(true);

    scroller.scrollTop = 0;
    scroller.dispatchEvent(new Event("scroll"));
    expect(chat.following).toBe(false);
    es().emit("blocks", blocks("orch", 4, [[4, 4, "<p>4</p>"], [5, 5, "<p>5</p>"]]));
    expect(scroller.scrollTop).toBe(0);
    const jump = document.getElementById("jump-latest") as HTMLButtonElement;
    expect(jump.hidden).toBe(false);
    expect(jump.textContent).toContain("2 new");

    jump.click();
    expect(chat.following).toBe(true);
    expect(jump.hidden).toBe(true);
    expect(scroller.scrollTop).toBe(scroller.scrollHeight - 400);
  });

  test("an agent's tab shows its blocks and the run's moves alone", () => {
    es().emit("agents", { agents: AGENTS, note: "" });
    es().emit("run_event", event(1, "next", 5, { toStepTitle: "Build" }));
    es().emit("run_event", event(2, "status", 6));
    es().emit("blocks", blocks("orch", 0, [[1, 1, "<p>o1</p>"]], { reset: true }));
    es().emit("blocks", blocks("build", 0, [[1, 7, "<p>b1</p>"]], { reset: true }));
    (document.querySelector('.agent-tab[data-agent="build"]') as HTMLButtonElement).click();
    expect(chat.selected).toBe("build");
    expect(shown().length).toBe(2);
    expect(shown()[1]).toContain("b1");
    const link = document.getElementById("open-transcript") as HTMLAnchorElement;
    expect(link.hidden).toBe(false);
    expect(link.getAttribute("href")).toBe("/hosts/host-1/agents/build");
    (document.querySelector('.agent-tab[data-agent=""]') as HTMLButtonElement).click();
    expect(shown().length).toBe(4);
  });

  test("a note says what is missing in place of waiting, and the link leads only to a listed agent", () => {
    const note = document.getElementById("transcript-note") as HTMLElement;
    const waiting = document.getElementById("chat-empty") as HTMLElement;
    const link = document.getElementById("open-transcript") as HTMLAnchorElement;
    es().emit("agents", { agents: [], note: "The container cannot be read just now." });
    expect([note.hidden, note.textContent, waiting.hidden, link.hidden]).toEqual([false, "The container cannot be read just now.", true, true]);
    // a second container has its own orchestrator: the link is to the newest
    es().emit("agents", { agents: [agent("old", "orchestrator", "Before", "closed"), agent("new", "orchestrator", "Now")], note: "" });
    expect([note.hidden, waiting.hidden, link.hidden, link.getAttribute("href")]).toEqual([true, false, false, "/hosts/host-1/agents/new"]);
  });

  test("activity updates are quiet lines, shown on request; a move tells the page to refresh", () => {
    es().emit("run", state());
    es().emit("run_event", event(1, "status", 1));
    const line = items()[0] as HTMLElement;
    expect(line.classList.contains("status")).toBe(true);
    expect(changes.length).toBe(0);
    es().emit("run_event", event(2, "ask", 2));
    expect(changes.length).toBe(1);
    es().emit("run_event", event(2, "ask", 2)); // a resent event is not added twice
    expect(items().length).toBe(2);
    es().emit("run", state({ status: "waiting", statusLabel: "needs you" }));
    expect(changes.at(-1)?.status).toBe("waiting");
    const toggle = document.getElementById("show-activity") as HTMLInputElement;
    toggle.checked = true;
    toggle.dispatchEvent(new Event("change"));
    expect(document.getElementById("chat")?.classList.contains("show-activity")).toBe(true);
  });

  test("a pause that ends with nothing else changed tells the page to refresh", () => {
    es().emit("run", state({ statusLabel: "paused", currentActivity: "Stopped for room" }));
    expect(changes.length).toBe(0);
    es().emit("run", state({ currentActivity: "Stopped for room" }));
    expect(changes.length).toBe(1);
  });

  test("a truncated transcript links to the whole; done closes the stream", () => {
    es().emit("agents", { agents: AGENTS, note: "" });
    es().emit("blocks", blocks("orch", 151, [[151, 9, "<p>late</p>"]], { reset: true, truncated: true }));
    const earlier = document.querySelector<HTMLAnchorElement>(".ci-earlier a");
    expect(earlier?.getAttribute("href")).toBe("/hosts/host-1/agents/orch");
    expect(items()[0]?.classList.contains("ci-earlier")).toBe(true);
    es().emit("done", state({ status: "succeeded", terminal: true }));
    expect(es().closed).toBe(true);
    expect(document.getElementById("stream-status")?.textContent).toBe("Run finished");
  });
});

import { afterEach, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { installDom, loadTSModule, type DomEnv } from "./testutil/dom.ts";

// These tests run mcp_app.ts (the ui://intelligence/review MCP App) against a fake MCP Apps host:
// the app's window.parent records what the app posts and answers the way a host would.

const PROPOSAL = "11111111-2222-4333-8444-555555555555";
const RUN = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee";
const PREFILL = "99999999-8888-4777-8666-555555555555";
const SCHEDULE = "33333333-4444-4555-8666-777777777777";
const AGENT_TOKEN = "44444444-5555-4666-8777-888888888888";
const WORKFLOW = "55555555-6666-4777-8888-999999999999";
const ORIGIN = "https://intelligence.test";

type Msg = { jsonrpc: string; id?: number; method?: string; params?: Record<string, unknown>; result?: unknown };

function sqlResult(row: Record<string, unknown>): unknown {
  const names = Object.keys(row);
  return {
    isError: false,
    structuredContent: { columns: names.map((name) => ({ name, type: "text" })), rows: [names.map((n) => row[n])], rowCount: 1, truncated: false },
    content: [{ type: "text", text: "{}" }],
  };
}

function delayedRead() {
  let resolve!: (value: unknown) => void;
  const promise = new Promise<unknown>((done) => { resolve = done; });
  return { promise, resolve };
}

interface Host {
  sent: Msg[];
  queries: string[];
  answer: (sql: string) => unknown;
  deliver: (msg: Msg) => void;
}

let env: DomEnv | undefined;
let host: Host | undefined;

afterEach(async () => {
  if (host) host.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
  host = undefined;
  await env?.cleanup();
  env = undefined;
});

function start(
  answer: (sql: string) => unknown,
  embedOrigin = "",
  hostContext: Record<string, unknown> = {},
  hostInfo: { name: string; version: string } = { name: "fake-host", version: "1" },
  onMethod?: (method: string, params: Record<string, unknown>) => { result?: unknown; error?: { code: number; message: string } } | undefined,
): Host {
  const attr = embedOrigin ? ` data-embed-origin="${embedOrigin}"` : "";
  env = installDom({ html: `<head></head><body><main id="app"${attr}></main></body>` });
  const win = env.window as unknown as Window;
  const h: Host = {
    sent: [],
    queries: [],
    answer,
    deliver(msg) {
      win.dispatchEvent(new MessageEvent("message", { data: msg, source: parent as unknown as Window }));
    },
  };
  const parent = {
    postMessage(msg: Msg) {
      h.sent.push(msg);
      if (msg.id === undefined || !msg.method) return;
      let result: unknown = {};
      let error: { code: number; message: string } | undefined;
      if (msg.method === "ui/initialize") {
        result = {
          protocolVersion: "2026-01-26",
          hostInfo,
          hostCapabilities: { openLinks: {}, serverTools: {} },
          hostContext: { "intelligence/review": { compact: hostInfo.name === "inline-demo" }, theme: "dark", styles: { variables: { "--background": "#101010", "--primary": "#5b8def", "bad name": "x" } }, ...hostContext },
        };
      } else if (msg.method === "tools/call") {
        const sql = String((msg.params?.arguments as Record<string, unknown>)?.query ?? "");
        h.queries.push(sql);
        result = h.answer(sql);
        if (result instanceof Promise) {
          void result.then((value: unknown) => h.deliver({ jsonrpc: "2.0", id: msg.id, result: value }));
          return;
        }
      } else if (onMethod) {
        const custom = onMethod(msg.method, msg.params ?? {});
        if (custom?.error) error = custom.error;
        else if (custom && "result" in custom) result = custom.result;
      }
      queueMicrotask(() => h.deliver(error ? { jsonrpc: "2.0", id: msg.id, error } as never : { jsonrpc: "2.0", id: msg.id, result }));
    },
  };
  Object.defineProperty(win, "parent", { configurable: true, value: parent });
  host = h;
  loadTSModule("mcp_app.ts");
  return h;
}

async function settle(): Promise<void> {
  for (let i = 0; i < 10; i++) await new Promise((r) => setTimeout(r, 0));
}

function text(): string {
  return document.getElementById("app")?.textContent ?? "";
}

function methods(h: Host): string[] {
  return h.sent.map((m) => m.method ?? "(response)");
}

function click(action: string): void {
  const btn = document.querySelector(`[data-action="${action}"]`) as HTMLButtonElement | null;
  expect(btn).not.toBeNull();
  btn!.click();
}

describe("mcp review app", () => {
  test("initializes with the host, applies its theme and reports its size", async () => {
    const h = start(() => ({}));
    await settle();
    expect(h.sent[0]?.method).toBe("ui/initialize");
    expect(h.sent[0]?.params?.protocolVersion).toBe("2026-01-26");
    expect(methods(h)).toContain("ui/notifications/initialized");
    expect(methods(h)).toContain("ui/notifications/size-changed");
    expect(document.documentElement.dataset.theme).toBe("dark");
    expect(document.documentElement.style.getPropertyValue("--background")).toBe("#101010");
    expect(document.documentElement.style.getPropertyValue("bad name")).toBe("");
    expect(text()).toContain("Waiting for the result");
  });

  test("a run proposal shows its brief, opens the review page and follows approval live", async () => {
    let status = "pending";
    const h = start((sql) => {
      expect(sql).toContain(`'${PROPOSAL}'`);
      if (sql.includes("FROM workflow_prefills WHERE")) {
        // The query reads only active prefills: approval ends this one.
        if (status !== "pending") return { isError: false, structuredContent: { columns: [], rows: [], rowCount: 0, truncated: false }, content: [] };
        return sqlResult({ id: PREFILL, recommendation: "approve", note: "Small and safe", status: "pending", active: true });
      }
      return sqlResult({
        id: PROPOSAL, operation: "run", effective_status: status, summary: "Release notes run",
        input: "Ship the release notes", host: "build-box", repo: "/w/app", workflow_name: "Release",
        started_run_id: status === "applied" ? RUN : null, run_status: status === "applied" ? "running" : null,
      });
    });
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: { operation: "run", summary: "Release notes run", input: "Ship the release notes" } } });
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { isError: false, structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` } } });
    await settle();
    expect(h.queries.length).toBe(2);
    expect(h.queries[0]).toContain("FROM workflow_proposal_status");
    expect(h.queries[1]).toContain("FROM workflow_prefills WHERE proposal_id");
    for (const want of ["Run proposal", "Waiting for your review", "Release", "Ship the release notes", "build-box", "/w/app", "cannot approve", "Recommends approve", "Small and safe"]) {
      expect(text()).toContain(want);
    }

    click("open");
    await settle();
    const open = h.sent.find((m) => m.method === "ui/open-link");
    expect(open?.params?.url).toBe(`${ORIGIN}/workflow-proposals/${PROPOSAL}`);

    const draft = document.querySelector("textarea.chat-input") as HTMLTextAreaElement;
    draft.value = "half-typed";
    status = "applied";
    click("refresh");
    await settle();
    expect(text()).toContain("Approved · run running");
    // The live redraw keeps the chat box, and what the human was typing in it.
    expect(document.querySelector("textarea.chat-input") === draft).toBe(true);
    expect(draft.value).toBe("half-typed");
    expect(text()).not.toContain("Small and safe");
    click("open-run");
    await settle();
    expect(h.sent.filter((m) => m.method === "ui/open-link").at(-1)?.params?.url).toBe(`${ORIGIN}/workflow-runs/${RUN}`);
    // Only the read-only query tool is ever called.
    for (const m of h.sent.filter((m) => m.method === "tools/call")) expect(m.params?.name).toBe("query");
  });

  const channelPost = (over: Record<string, unknown> = {}) => ({
    id: PROPOSAL, operation: "channel_post", effective_status: "pending", revision: 1, summary: "Ask about the feed", asker_name: "Example Agent", reason: "",
    proposed_doc: { channel: "general", channelName: "General", topic: "Feed is late", text: "@alpha-bot why is <b>the feed</b> late?", refs: [{ kind: "run", id: RUN, title: "Nightly" }],
      effects: ["Wakes @alpha-bot to answer.", "Tells @beta-bot without waking."] }, ...over,
  });

  test("a message for Channels shows where it goes, all it says and what it does", async () => {
    let status = "pending";
    const h = start((sql) => sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(channelPost({ effective_status: status })));
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` } } });
    await settle();
    for (const want of ["Message for Channels", "#general", "Feed is late", "@alpha-bot why is <b>the feed</b> late?", "Posted in your name.", "Wakes @alpha-bot to answer.", "Tells @beta-bot without waking.", "run: Nightly", "Example Agent"]) {
      expect(text()).toContain(want);
    }
    status = "applied";
    click("refresh");
    await settle();
    expect(text()).toContain("Approved · posted");
  });

  const channelReply = {
    channel: "general", channelName: "General", topicId: "00000000-0000-4000-8000-0000000000aa", topic: "Plan for the shed", text: "@alpha-bot can it <b>start</b> on Monday?\n\nThe second part of it.",
    effects: ["Wakes @alpha-bot to answer.", "Tells @beta-bot without waking."],
  };

  test("a reply for Channels shows the topic it answers, all it says and what it does", async () => {
    const h = start((sql) => sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(channelPost({ proposed_doc: channelReply })));
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` } } });
    await settle();
    const label = [...document.querySelectorAll("*")].find((e) => e.childElementCount === 0 && e.textContent === "Reply in");
    expect(label?.parentElement?.textContent ?? "no Reply in").toContain("Plan for the shed");
    for (const want of ["Message for Channels", "#general", channelReply.text, "Posted in your name.", ...channelReply.effects]) expect(text()).toContain(want);
    expect(text()).not.toContain("New topic");
  });

  test("in a bot's chat it is approved with its text in view, and offers no Undo after", async () => {
    const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=b1.demo`;
    const show = async (row: Record<string, unknown>): Promise<void> => {
      const h = start((sql) => sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row), ORIGIN, { "intelligence/review": { compact: true } });
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
        _meta: { "intelligence/review": { embedURL } },
        structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` },
      } });
      await settle();
    };
    const reset = async (): Promise<void> => {
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();
    };
    await show(channelPost());
    expect(text()).toContain("Example Agent wants to start the topic “Feed is late” in #general, in your name.");
    expect(document.querySelector("[data-whole-text]")?.textContent).toBe("@alpha-bot why is <b>the feed</b> late?");
    expect(document.querySelector("iframe")).not.toBeNull();
    await reset();
    // a reply says which topic it answers, not that it starts one
    await show(channelPost({ proposed_doc: channelReply }));
    expect(text()).toContain("Example Agent wants to reply in “Plan for the shed” (#general), in your name.");
    expect(text()).not.toContain("start the topic");
    expect(document.querySelector("[data-whole-text]")?.textContent).toBe(channelReply.text);
    for (const want of channelReply.effects) expect(text()).toContain(want);
    expect(document.querySelector("iframe")?.getAttribute("src")).toContain(`/embed/workflow-proposals/${PROPOSAL}`);
    await reset();
    // a message that cannot be read here is not approved here
    await show(channelPost({ proposed_doc: null }));
    expect(document.querySelector("iframe")).toBeNull();
    await reset();
    await show(channelPost({ effective_status: "applied", decided_at: "2026-01-02T00:00:00Z" }));
    expect(text()).toContain("Approved");
    expect(document.querySelector('[data-action="undo"]')).toBeNull();
    expect(document.querySelector("iframe")).toBeNull();
  });

  test("a prefill on a waiting ask shows the question and the drafted reply", async () => {
    const h = start((sql) => {
      if (sql.includes("FROM workflow_prefills WHERE")) {
        expect(sql).toContain(`'${PREFILL}'`);
        return sqlResult({ id: PREFILL, recommendation: "answer", note: "Matches production", reply_text: "us-east-1", status: "pending", active: true });
      }
      expect(sql).toContain(`'${RUN}'`);
      return sqlResult({ id: RUN, title: "Deploy the app", workflow_name: "Deploys", step_title: "Build", status: "waiting", note: "Which region?", host: "host-1" });
    });
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PREFILL, target: "ask", runId: RUN, reviewURL: `${ORIGIN}/workflow-runs/${RUN}` } } });
    await settle();
    for (const want of ["Question from a run", "Waiting on you", "Which region?", "Recommends answer", "Matches production", "us-east-1", "Open in Intelligence to answer", "cannot reply"]) {
      expect(text()).toContain(want);
    }
    click("open");
    await settle();
    expect(h.sent.find((m) => m.method === "ui/open-link")?.params?.url).toBe(`${ORIGIN}/workflow-runs/${RUN}`);

    const box = document.querySelector("textarea.chat-input") as HTMLTextAreaElement;
    box.value = "Use eu-west-1 instead";
    click("message");
    await settle();
    const msg = h.sent.find((m) => m.method === "ui/message");
    expect(msg?.params?.role).toBe("user");
    expect(JSON.stringify(msg?.params?.content)).toContain("Use eu-west-1 instead");
    expect(JSON.stringify(msg?.params?.content)).toContain(RUN);
    expect(text()).toContain("Sent to the chat.");
  });

  test("tool errors show without reading anything", async () => {
    const h = start(() => ({}));
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { isError: true, content: [{ type: "text", text: "no workflow run matching" }] } });
    await settle();
    expect(text()).toContain("no workflow run matching");
    expect(h.queries.length).toBe(0);
  });

  test("ids that are not UUIDs never reach SQL, and data is shown as text, not HTML", async () => {
    const h = start(() => sqlResult({ id: PROPOSAL, operation: "run", effective_status: "pending", summary: `<img src=x onerror="alert(1)">`, input: "<script>alert(1)</script>" }));
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: "x' OR '1'='1", approvalURL: `${ORIGIN}/workflow-proposals/x` } } });
    await settle();
    expect(h.queries.length).toBe(0);
    expect(text()).toContain("no proposal, run or schedule");
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: "x' OR '1'='1", scheduleURL: `${ORIGIN}/schedules/x` } } });
    await settle();
    expect(h.queries.length).toBe(0);

    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: "javascript:alert(1)" } } });
    await settle();
    expect(h.queries.length).toBe(2);
    expect(text()).toContain(`<img src=x onerror="alert(1)">`);
    expect(document.querySelector("#app img") === null).toBe(true);
    expect(document.querySelector("#app script") === null).toBe(true);
    expect((document.querySelector('[data-action="open"]') as HTMLButtonElement).disabled).toBe(true);
  });

  test("messages from anything but the host are ignored", async () => {
    const h = start(() => ({}));
    await settle();
    env!.window.dispatchEvent(new MessageEvent("message", {
      data: { jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/x` } } },
    }) as never);
    await settle();
    expect(h.queries.length).toBe(0);
    expect(text()).toContain("Waiting for the result");
  });

  test("a workflow update shows a line diff of the definition", async () => {
    const before = { name: "Deploys", description: "", definition: { host: "host-1", steps: [{ id: "build", title: "Build" }] } };
    const after = { name: "Deploys", description: "", definition: { host: "host-1", steps: [{ id: "build", title: "Build and test" }] } };
    const h = start(() => sqlResult({ id: PROPOSAL, operation: "update", effective_status: "rejected", reject_reason: "Not now", summary: "Rename the step", workflow_name: "Deploys", before_doc: before, proposed_doc: after }));
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` } } });
    await settle();
    expect(text()).toContain("Workflow change proposal");
    expect(text()).toContain("Rejected");
    expect(text()).toContain("Not now");
    expect(text()).toContain(`-         "title": "Build"`);
    expect(text()).toContain(`+         "title": "Build and test"`);
  });

  test("a change of several schedules shows the diff of each under its name", async () => {
    const doc = (...crons: string[]) => ({ name: "2 schedules", items: ["Daily Digest", "Weekly Cleanup"].map((name, i) => ({ id: `s${i}`, name, state: { cron: crons[i]! } })) });
    const h = start(() => sqlResult({ id: PROPOSAL, operation: "schedule_update", effective_status: "rejected", summary: "Run both earlier", workflow_name: "2 schedules", before_doc: doc("0 9 * * *", "0 9 * * 1"), proposed_doc: doc("0 8 * * *", "0 7 * * 1") }));
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` } } });
    await settle();
    expect(text()).toContain("Change of several schedules");
    const shown = text();
    const [daily, weekly] = [shown.indexOf("Daily Digest\n"), shown.indexOf("Weekly Cleanup\n")];
    expect(daily).toBeGreaterThan(-1);
    expect(shown.slice(daily, weekly)).toContain('+   "cron": "0 8 * * *"');
    expect(shown.slice(weekly)).toContain('+   "cron": "0 7 * * 1"');
  });

  const settingsProposals: Array<[string, string, string, string, Record<string, unknown>]> = [
    ["bot_routine_update", "Routine change proposal", "change a routine of bot Scout", "routine", { key: "cadence", label: "When it runs", old: "every 1 h", new: "every 2 h" }],
    ["bot_routine_update", "Routine change proposal", "change a routine of bot Scout", "routine", { key: "tz", label: "Time zone", old: "UTC", new: "America/New_York" }],
    ["model_group_create", "New model group proposal", "make model group Scout", "model group", { key: "name", label: "Name", old: "(none)", new: "Hard" }],
    ["bot_routine_create", "New routine proposal", "add a routine to bot Scout", "routine", { key: "name", label: "Name", old: "(none)", new: "Weekly", effect: "Adds this routine to the bot." }],
    ["bot_routine_delete", "Routine deletion proposal", "delete a routine of bot Scout", "routine", { key: "name", label: "Name", old: "Weekly", new: "(none)" }],
    ["model_group_update", "Model group change proposal", "change model group Scout", "model group", { key: "members", label: "Models", old: "claude/a on one", new: "claude/b on one" }],
    ["plan_update", "Provider plan proposal", "change the plan of Scout", "plan", { key: "enabled", label: "Plan of claude", old: "on", new: "off" }],
  ];
  test("a new thing's state before is JSON null, which its reads take no key from", () => {
    const h = readFileSync(new URL("./mcp_reads/proposal-details.sql", import.meta.url), "utf8");
    expect(h).toContain("jsonb_typeof(p.before_state) IS DISTINCT FROM 'object' THEN NULL");
    expect(h).toContain("jsonb_typeof(p.proposed_state) IS DISTINCT FROM 'object' THEN NULL");
  });

  for (const [operation, label, sentence, noun, effect] of settingsProposals) {
    test(`a ${operation} card of ${String(effect.label)} shows each setting before and after, frames its approval and says when it is out of date`, async () => {
      let status = "pending";
      const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=t.1.1.1.1.s`;
      const row = () => ({ id: PROPOSAL, operation, effective_status: status, summary: "Less often", workflow_name: "Scout", asker_name: "Fern", revision: 1, before_doc: operation.endsWith("_create") ? null : { name: "Hourly" }, proposed_doc: operation.endsWith("_delete") ? { name: "Hourly", deleted: true } : { name: "Hourly" }, bot_effects: [{ effect: "", ownerOnly: false, ...effect }] });
      for (const hostInfo of [{ name: "fake-host", version: "1" }, { name: "inline-demo", version: "1" }]) {
        status = "pending";
        const h = start(() => sqlResult(row()), ORIGIN, {}, hostInfo);
        await settle();
        h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
        await settle();
        for (const want of [String(effect.label), String(effect.old), String(effect.new), "Less often", ...(noun === "routine" ? ["Hourly"] : [])]) expect(text()).toContain(want);
        expect(document.querySelector("iframe")?.getAttribute("src") ?? "").toContain(`/embed/workflow-proposals/${PROPOSAL}`);
        expect(text()).toContain(hostInfo.name === "fake-host" ? label : `Fern wants to ${sentence}${noun === "routine" ? ": “Hourly”" : ""}.`);
        h.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
        await env?.cleanup();
      }
      status = "stale";
      const h = start(() => sqlResult(row()));
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` } } });
      await settle();
      expect(text()).toContain(`Stale: the ${noun} changed`);
    });
  }

  test("mounts presigned approval frame when embed origin and embedURL are set, refreshes on decision, and falls back when unavailable", async () => {
    let status = "pending";
    const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1000.2000.sig`;
    const h = start((sql) => {
      if (sql.includes("mcp-app:proposal-")) {
        return sqlResult({ id: PROPOSAL, operation: "run", effective_status: status, summary: "Ship it", workflow_name: "Deploy" });
      }
      return { isError: false, structuredContent: { columns: [], rows: [], rowCount: 0, truncated: false }, content: [] };
    }, ORIGIN);
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
    await settle();

    const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement | null;
    expect(frame === null).toBe(false);
    expect(frame!.src).toBe(`${embedURL}&theme=dark`);
    expect(frame!.classList.contains("pending")).toBe(true);

    // Messages from another origin are ignored.
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: "https://evil.example",
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-ready" },
    }) as never);
    expect(frame!.classList.contains("pending")).toBe(true);

    // Ready + height from the configured embed origin reveal and size the frame.
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: ORIGIN,
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-ready" },
    }) as never);
    expect(frame!.classList.contains("pending")).toBe(false);
    expect(text()).toContain("presigned, proposal-scoped link");

    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: ORIGIN,
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-height", height: 142 },
    }) as never);
    expect(frame!.style.height).toBe("142px");

    // embed-decided immediately refreshes status via query.
    const queriesBefore = h.queries.length;
    status = "applied";
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: ORIGIN,
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-decided", proposalId: PROPOSAL, decision: "approve" },
    }) as never);
    await settle();
    expect(h.queries.length).toBeGreaterThan(queriesBefore);
    expect(text()).toContain("Approved");

    // embed-unavailable removes the frame and restores read-only fallback copy.
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: ORIGIN,
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-unavailable", reason: "cookies-blocked" },
    }) as never);
    expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
    expect(text()).toContain("this card cannot approve anything");
  });

  test("accepts opaque-origin embed messages when the outer MCP App itself has an opaque origin", async () => {
    let status = "pending";
    const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1000.2000.sig`;
    const h = start((sql) => {
      if (sql.includes("mcp-app:proposal-")) {
        return sqlResult({ id: PROPOSAL, operation: "run", effective_status: status, summary: "Ship it", workflow_name: "Deploy" });
      }
      return { isError: false, structuredContent: { columns: [], rows: [], rowCount: 0, truncated: false }, content: [] };
    }, ORIGIN);
    Object.defineProperty(env!.window, "origin", { configurable: true, value: "null" });
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
    await settle();

    const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement | null;
    expect(frame === null).toBe(false);
    expect(frame!.classList.contains("pending")).toBe(true);

    // Messages from a named foreign origin are still ignored.
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: "https://evil.example",
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-ready" },
    }) as never);
    expect(frame!.classList.contains("pending")).toBe(true);

    // Opaque-origin ready, height, and decided messages from our own embed frame are accepted.
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: "null",
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-ready" },
    }) as never);
    expect(frame!.classList.contains("pending")).toBe(false);
    expect(text()).toContain("presigned, proposal-scoped link");

    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: "null",
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-height", height: 210 },
    }) as never);
    expect(frame!.style.height).toBe("210px");

    const queriesBefore = h.queries.length;
    status = "rejected";
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: "null",
      source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-decided", proposalId: PROPOSAL, decision: "reject" },
    }) as never);
    await settle();
    expect(h.queries.length).toBeGreaterThan(queriesBefore);
    expect(text()).toContain("Rejected");
  });

  test("refuses to mount an embed frame without a valid presigned embedURL matching the proposal and origin", async () => {
    const h = start((sql) => {
      if (sql.includes("mcp-app:proposal-")) {
        return sqlResult({ id: PROPOSAL, operation: "run", effective_status: "pending", summary: "Ship it", workflow_name: "Deploy" });
      }
      return { isError: false, structuredContent: { columns: [], rows: [], rowCount: 0, truncated: false }, content: [] };
    }, ORIGIN);
    await settle();

    for (const badEmbed of [
      undefined,
      `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}`, // missing token
      `https://evil.example/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1.2.sig`, // foreign origin
      `${ORIGIN}/embed/workflow-proposals/${RUN}?token=v1.1.1.2.sig`, // wrong proposal path
    ]) {
      const sc: Record<string, unknown> = { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` };
      if (badEmbed !== undefined) sc.embedURL = badEmbed;
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: sc } });
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
    }
  });

  for (const kind of ["devbox", "standing_input", "run_access", "schedule"]) {
    for (const first of ["status", "renewal"]) {
      test(`${kind} replaces the signed version with ${first} first`, async () => {
        const status = delayedRead();
        const renewal = delayedRead();
        const schedule = kind === "schedule";
        const result = (version: string) => ({
          structuredContent: schedule ? { id: PROPOSAL, hostPending: true, scheduleURL: ORIGIN + "/schedules/" + PROPOSAL }
            : { id: PROPOSAL, requestKind: kind, reviewURL: ORIGIN + "/hosts" },
          _meta: { "intelligence/review": { embedURL: `${ORIGIN}/embed/${schedule ? "workflow-schedules" : kind}/${PROPOSAL}?token=demo&version=${version}` } },
        });
        const row = (version: string) => sqlResult(schedule
          ? { id: PROPOSAL, status: "active", version_us: version, pending_host: { host: "auto" } }
          : { status: "pending", version });
        const h = start(() => row("1"), ORIGIN);
        await settle();
        h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: result("1") });
        await settle();
        const frame = () => document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
        let reads = 0;
        h.answer = (sql) => !sql ? renewal.promise : ++reads === 1 ? status.promise : row("2");
        env!.window.dispatchEvent(new MessageEvent("message", {
          origin: ORIGIN, source: frame().contentWindow as Window, data: { type: "intelligence:embed-changed" },
        }) as never);
        for (const step of [first, first === "status" ? "renewal" : "status"]) {
          if (step === "status") status.resolve(row("2"));
          else renewal.resolve(result("2"));
          await settle();
        }
        expect(new URL(frame().src).searchParams.get("version")).toBe("2");
      });
    }
  }

  test("show_schedule frames the signed schedule panel and follows approval live", async () => {
    let status = "pending_approval";
    let approvedAt: string | null = null;
    const embedURL = `${ORIGIN}/embed/workflow-schedules/${SCHEDULE}?token=v1.1.1000.2000.sig`;
    const h = start((sql) => {
      expect(sql).toContain(`'${SCHEDULE}'`);
      expect(sql).toContain("mcp-app:schedule");
      return sqlResult({
        id: SCHEDULE, name: "Price watch", status, approved_at: approvedAt, workflow_name: "Scheduled task",
        cron: "", timezone: "", every_seconds: 7200, run_at: null, host: "auto", repo: "/w/app",
        input: "Check the price of the widget.", created_by: "host:build-box", updated_by: "host:build-box",
        max_runs: 12, expires_at: null, next_fire_at: null, end_reason: "",
      });
    }, ORIGIN);
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-input", params: { arguments: { id: SCHEDULE.slice(0, 8) } } });
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { isError: false, structuredContent: {
      id: SCHEDULE, name: "Price watch", status, needsApproval: true, scheduleURL: `${ORIGIN}/schedules/${SCHEDULE}`, embedURL,
    } } });
    await settle();
    expect(h.queries.length).toBe(1);
    expect(h.queries[0]).toContain("FROM workflow_schedules");
    for (const want of ["Workflow schedule", "Waiting for your approval", "Price watch", "Scheduled task", "every 2h",
      "any host with room", "/w/app", "Check the price of the widget.", "host:build-box", "at most 12 runs"]) {
      expect(text()).toContain(want);
    }
    expect(text()).not.toContain("Proposal");

    const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement | null;
    expect(frame === null).toBe(false);
    expect(frame!.src).toBe(`${embedURL}&theme=dark`);
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: ORIGIN, source: frame!.contentWindow as unknown as Window, data: { type: "intelligence:embed-ready" },
    }) as never);
    expect(text()).toContain("presigned, schedule-scoped link");

    click("open");
    await settle();
    expect(h.sent.find((m) => m.method === "ui/open-link")?.params?.url).toBe(`${ORIGIN}/schedules/${SCHEDULE}`);

    status = "active";
    approvedAt = "2026-12-19T12:00:00Z";
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: ORIGIN, source: frame!.contentWindow as unknown as Window,
      data: { type: "intelligence:embed-decided", scheduleId: SCHEDULE, decision: "approve" },
    }) as never);
    await settle();
    expect(text()).toContain("Approved · active");
    // Approved, the card has nothing left to wait for and no frame to show.
    expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
  });

  test("show_schedule offers a new model on a schedule that keeps running", async () => {
    const h = start(() => sqlResult({
      id: SCHEDULE, name: "Price watch", status: "active", approved_at: "2026-12-19T12:00:00Z", workflow_name: "Scheduled task",
      cron: "0 2 * * *", timezone: "UTC", host: "", input: "Look.", created_by: "browser:someone", updated_by: "browser:someone",
      model_now: { modelGroup: "", provider: "claude", model: "claude-opus-5-5", thinking: "medium" },
      pending_model: { modelGroup: "everyday_model", provider: "", model: "", thinking: "", by: "host:build-box" },
      group_names: { everyday_model: "Everyday" },
    }), ORIGIN);
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { isError: false, structuredContent: {
      id: SCHEDULE, name: "Price watch", status: "active", needsApproval: true, scheduleURL: `${ORIGIN}/schedules/${SCHEDULE}`,
      embedURL: `${ORIGIN}/embed/workflow-schedules/${SCHEDULE}?token=v1.1.1000.2000.sig`,
    } } });
    await settle();
    expect(text()).toContain("New model waiting for your approval");
    expect(text()).toContain("claude · claude-opus-5-5 · medium thinking → model group Everyday");
    expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
  });

  test("a schedule's embedURL must name that schedule's panel; a proposal's panel is refused", async () => {
    const h = start(() => sqlResult({ id: SCHEDULE, name: "Watch", status: "pending_approval", approved_at: null, cron: "0 2 * * *", timezone: "UTC" }), ORIGIN);
    await settle();
    for (const bad of [
      `${ORIGIN}/embed/workflow-proposals/${SCHEDULE}?token=v1.1.1.2.sig`,
      `${ORIGIN}/embed/workflow-schedules/${PROPOSAL}?token=v1.1.1.2.sig`,
      `${ORIGIN}/embed/workflow-schedules/${SCHEDULE}`,
      `https://evil.example/embed/workflow-schedules/${SCHEDULE}?token=v1.1.1.2.sig`,
    ]) {
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: {
        id: SCHEDULE, status: "pending_approval", needsApproval: true, scheduleURL: `${ORIGIN}/schedules/${SCHEDULE}`, embedURL: bad,
      } } });
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(text()).toContain("daily at 02:00");
      expect(text()).toContain("Approve it in Intelligence");
    }
  });
  // An agent token request, as agent_approval_token_status reads it (to_jsonb), with names.
  function agentTokenRequest(over: Record<string, unknown> = {}): Record<string, unknown> {
    return {
      id: AGENT_TOKEN, account_id: 1, status: "pending", effective_status: "pending", active: false,
      requested_host: "build-box", requested_agent_id: "agent-docs", reason: "Approve the <b>docs</b> sign-offs",
      requested_scope: "workflow", requested_scope_value: WORKFLOW, requested_actions: ["approve", "input"],
      requested_ttl_seconds: 28800, created_at: "2026-12-20T10:00:00Z", request_expires_at: "2026-12-21T10:00:00Z",
      scope: null, scope_value: null, actions: null, ttl_seconds: null, decided_at: null, decided_by: "", decided_via: "",
      decision_note: "", expires_at: null, claimed_at: null, token_prefix: "", revoked_at: null, revoked_by: "",
      revoke_reason: "", last_used_at: null, use_count: 0, ...over,
    };
  }

  function agentTokenResult(embedURL: string): Msg {
    return { jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { isError: false, structuredContent: {
      id: AGENT_TOKEN, status: "pending", needsDecision: true, agentTokenURL: `${ORIGIN}/agent-tokens#token-${AGENT_TOKEN}`, embedURL,
    } } };
  }

  test("show_agent_token shows who asked, why, the exact targets, actions and lifetime, frames its panel and follows the decision", async () => {
    let request = agentTokenRequest();
    const embedURL = `${ORIGIN}/embed/agent-tokens/${AGENT_TOKEN}?token=v1.1.1000.2000.sig`;
    const h = start((sql) => {
      expect(sql).toContain(`'${AGENT_TOKEN}'`);
      expect(sql).toContain("mcp-app:agent-token");
      return sqlResult({ request, requested_workflow_name: "Docs task", requested_run_title: null, workflow_name: request.scope === "workflow" ? "Docs task" : null, run_title: null });
    }, ORIGIN);
    await settle();
    h.deliver(agentTokenResult(embedURL));
    await settle();
    expect(h.queries[0]).toContain("FROM agent_approval_token_status");
    for (const want of ["Agent token request", "Waiting for your decision", "agent agent-docs on host build-box",
      "Approve the <b>docs</b> sign-offs", `One workflow: Docs task (${WORKFLOW})`, "approve, input", "8 hours from approval",
      "Approve a waiting run’s sign-off step", "Reply to a run’s ask"]) {
      expect(text()).toContain(want);
    }
    expect(document.querySelector("#app b") === null).toBe(true);
    const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement | null;
    expect(frame === null).toBe(false);
    expect(frame!.src).toBe(`${embedURL}&theme=dark`);
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: ORIGIN, source: frame!.contentWindow as unknown as Window, data: { type: "intelligence:embed-ready" },
    }) as never);
    expect(text()).toContain("Only you can decide, in the panel below");
    expect(text()).not.toContain("password");

    click("open");
    await settle();
    expect(h.sent.find((m) => m.method === "ui/open-link")?.params?.url).toBe(`${ORIGIN}/agent-tokens#token-${AGENT_TOKEN}`);
    // The card calls nothing but its reads: no tool decides a token.
    const calls = h.sent.filter((m) => m.method === "tools/call").map((m) => m.params?.name);
    expect(new Set(calls)).toEqual(new Set(["query"]));

    // Narrowed and approved in the panel: the card shows the effective grant and drops the frame.
    request = agentTokenRequest({ status: "approved", effective_status: "approved", scope: "workflow", scope_value: WORKFLOW,
      actions: ["input"], ttl_seconds: 3600, decided_at: "2026-12-20T10:05:00Z", decided_by: "account:someone",
      decided_via: "mcp_card", expires_at: "2026-12-20T11:05:00Z", decision_note: "Docs only" });
    env!.window.dispatchEvent(new MessageEvent("message", {
      origin: ORIGIN, source: frame!.contentWindow as unknown as Window, data: { type: "intelligence:embed-decided", decision: "approve" },
    }) as never);
    await settle();
    for (const want of ["Approved · waiting for the agent to claim it", "Granted", "1 hour", "not yet", "in a chat", "Docs only"]) {
      expect(text()).toContain(want);
    }
    expect(document.querySelector("iframe.embed-frame") === null).toBe(true);

    // Revoked elsewhere: Refresh shows it, and the card has nothing left to wait for.
    request = { ...request, effective_status: "revoked", revoked_at: "2026-12-20T10:30:00Z", revoke_reason: "done" };
    click("refresh");
    await settle();
    expect(text()).toContain("Approved · Revoked");
    expect(text()).toContain("done");
    expect(text()).not.toContain("updating live");
  });

  test("an agent token request decided elsewhere, or expired, drops the frame on refresh", async () => {
    let request = agentTokenRequest();
    const h = start(() => sqlResult({ request, requested_workflow_name: "Docs task" }), ORIGIN);
    await settle();
    h.deliver(agentTokenResult(`${ORIGIN}/embed/agent-tokens/${AGENT_TOKEN}?token=v1.1.1000.2000.sig`));
    await settle();
    expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
    request = agentTokenRequest({ status: "denied", effective_status: "denied", decided_at: "2026-12-20T10:05:00Z",
      decided_by: "account:someone", decided_via: "browser", decision_note: "Too broad" });
    click("refresh");
    await settle();
    expect(text()).toContain("Denied");
    expect(text()).toContain("Too broad");
    expect(text()).toContain("in Intelligence");
    expect(document.querySelector("iframe.embed-frame") === null).toBe(true);

    request = agentTokenRequest({ effective_status: "request_expired" });
    click("refresh");
    await settle();
    expect(text()).toContain("Ended undecided");
    expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
  });

  test("an agent token request with anything the card does not know frames no decision (fail closed)", async () => {
    for (const over of [
      { requested_budget_ids: [], requested_can_launch: false },
      { requested_budget_ids: [WORKFLOW, PROPOSAL] },
      { requested_can_launch: true },
      { requested_actions: ["approve", "merge"] },
      { requested_actions: ["constructor", "__proto__"] },
      { requested_scope: "projects" },
    ]) {
      const h = start(() => sqlResult({ request: JSON.stringify(agentTokenRequest(over)), requested_workflow_name: "Docs task" }), ORIGIN);
      await settle();
      h.deliver(agentTokenResult(`${ORIGIN}/embed/agent-tokens/${AGENT_TOKEN}?token=v1.1.1000.2000.sig`));
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(text()).toContain("permissions this card cannot show");
      expect(text()).toContain("Decide it in Intelligence");
      expect((document.querySelector('[data-action="open"]') as HTMLButtonElement).disabled).toBe(false);
      h.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();
      env = undefined;
      host = undefined;
    }
  });

  test("a request over a selection of workflows shows each one's name, id and project reach, launch and create off by default, and the effective grant", async () => {
    const OTHER = "77777777-8888-4999-8aaa-bbbbbbbbbbbb";
    const workflows: Record<string, unknown>[] = [
      { id: WORKFLOW, name: "Docs task", deleted: false, requested: true, granted: false, project: { mode: "fixed", directory: "/w/docs" }, host: "build-box", runtime: "" },
      { id: OTHER, name: "Factory Task", deleted: false, requested: true, granted: false, project: { mode: "match" }, host: "build-box", runtime: "" },
    ];
    let request = agentTokenRequest({ requested_scope: "workflows", requested_scope_value: "", requested_workflow_ids: [WORKFLOW, OTHER],
      requested_actions: ["approve", "launch", "create"], requested_launch_repos: [] });
    const h = start(() => sqlResult({ request, workflows: JSON.stringify(workflows) }), ORIGIN);
    await settle();
    h.deliver(agentTokenResult(`${ORIGIN}/embed/agent-tokens/${AGENT_TOKEN}?token=v1.1.1000.2000.sig`));
    await settle();
    expect(h.queries[0]).toContain("agent_approval_token_workflows");
    for (const want of ["Selected workflows", `Docs task (${WORKFLOW})`, "fixed: /w/docs", `Factory Task (${OTHER})`,
      "match: any repository host build-box reports", "Launch a run of a selected workflow", "Create a new workflow",
      "Asked for: approving as asked grants them; uncheck them to leave them out", "Each workflow’s project, as listed", "the agent may launch Factory Task in any repository"]) {
      expect(text()).toContain(want);
    }
    expect(document.querySelector("[data-open-launch]") === null).toBe(false);
    expect(text()).not.toContain("permissions this card cannot show");
    expect(document.querySelector("iframe.embed-frame") === null).toBe(false);

    // Approved in the panel for one of the two, with launch kept to one repository.
    workflows[1] = { ...workflows[1]!, granted: true };
    request = { ...request, status: "approved", effective_status: "approved", scope: "workflows", scope_value: "", workflow_ids: [OTHER],
      actions: ["approve", "launch"], launch_repos: ["github.com/example/docs"], ttl_seconds: 3600, decided_at: "2026-12-20T10:05:00Z",
      decided_by: "account:someone", decided_via: "mcp_card", expires_at: "2026-12-20T11:05:00Z" };
    click("refresh");
    await settle();
    const granted = text().slice(text().indexOf("Granted"));
    for (const want of ["Granted workflows", `Factory Task (${OTHER})`, "approve, launch",
      "Only github.com/example/docs (this restricts launches only: approve cover those workflows’ runs in any repository)"]) {
      expect(granted).toContain(want);
    }
    expect(granted).not.toContain(`Docs task (${WORKFLOW})`);
    expect(granted).not.toContain("any repository the host reports");
  });

  test("an agent token embedURL must name that request's panel, and without one the card falls back to Intelligence", async () => {
    const h = start(() => sqlResult({ request: agentTokenRequest() }), ORIGIN);
    await settle();
    for (const bad of [
      `${ORIGIN}/embed/workflow-schedules/${AGENT_TOKEN}?token=v1.1.1.2.sig`,
      `${ORIGIN}/embed/agent-tokens/${PROPOSAL}?token=v1.1.1.2.sig`,
      `${ORIGIN}/embed/agent-tokens/${AGENT_TOKEN}`,
      `https://evil.example/embed/agent-tokens/${AGENT_TOKEN}?token=v1.1.1.2.sig`,
      "",
    ]) {
      h.deliver(agentTokenResult(bad));
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(text()).toContain("Waiting for your decision");
      expect(text()).toContain("Decide it in Intelligence; this card cannot decide anything.");
    }
  });

  describe("show_signoff", () => {
    const ASK = 4242;
    function signoffRow(over: Record<string, unknown> = {}): Record<string, unknown> {
      return {
        id: RUN, title: "Add the billing table", host: "build-box", repo: "github.com/example/app", runtime: "container",
        workflow_name: "Factory Task", step: 5, step_title: "Zach's sign-off", step_kind: "signoff", require_human: false,
        status: "parked_signoff", error: "", ask_event_id: ASK, ask_text: "Please sign off the <b>new</b> table.",
        asked_at: "2026-12-20T10:00:00Z", secrets_pending: 0,
        review: JSON.stringify({ decision: "human", reasons: ["migration: internal/db/migrations/x.sql"], files: 3 }), ...over,
      };
    }
    function signoffResult(embedURL: string, over: Record<string, unknown> = {}): Msg {
      return { jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { isError: false, structuredContent: {
        id: RUN, status: "parked_signoff", kind: "parked", stepTitle: "Zach's sign-off", needsDecision: true, askEventId: ASK,
        secretsPending: [], signoffURL: `${ORIGIN}/workflow-runs/${RUN}`, embedURL, ...over,
      } } };
    }
    const embedURL = `${ORIGIN}/embed/signoffs/${RUN}?ask=${ASK}&token=v1.1.1000.2000.sig`;

    test("a session sign-off explains the separate reply", async () => {
      const h = start(() => sqlResult(signoffRow()), ORIGIN);
      await settle();
      h.deliver(signoffResult(embedURL.replace("v1.", "b1.")));
      await settle();
      const frame = document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
      env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: frame.contentWindow as unknown as Window,
        data: { type: "intelligence:embed-ready", needsPassword: false },
      }) as never);
      expect(text()).toContain("signed-in session");
      expect(text()).not.toContain("Intelligence password");
    });

    test("frames the panel for its one ask, reads through a prefixed query tool, and lets go when the run asks again", async () => {
      let row = signoffRow();
      const h = start((sql) => {
        expect(sql).toContain("mcp-app:signoff");
        expect(sql).toContain(`'${RUN}'`);
        expect(sql).toContain(`nullif(${ASK}, 0)`);
        return sqlResult(row);
      }, ORIGIN, { toolInfo: { id: 7, tool: { name: "intelligence__show_signoff" } } });
      await settle();
      h.deliver(signoffResult(embedURL));
      await settle();
      for (const want of ["Sign-off · parked run", "Waiting on your sign-off", "Add the billing table", "Zach's sign-off",
        "Please sign off the <b>new</b> table.", "migration: internal/db/migrations/x.sql", "3 files", "Only Approve sign-off moves the run past this step"]) {
        expect(text()).toContain(want);
      }
      expect(document.querySelector("#app b") === null).toBe(true);
      const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement | null;
      expect(frame?.src).toBe(`${embedURL}&theme=dark`);
      expect(frame?.title).toBe("Intelligence sign-off");
      env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: frame!.contentWindow as unknown as Window, data: { type: "intelligence:embed-ready" },
      }) as never);
      expect(text()).toContain("Only you can sign off or reply, with your Intelligence password");
      // Every read goes through the query tool as the host knows it; nothing else is called.
      const calls = h.sent.filter((m) => m.method === "tools/call").map((m) => m.params?.name);
      expect(calls.length).toBeGreaterThan(0);
      expect(new Set(calls)).toEqual(new Set(["intelligence__query"]));

      // The run asked again (in the same words): this card's ask is over; it frames nothing.
      row = signoffRow({ ask_event_id: ASK + 7 });
      click("refresh");
      await settle();
      expect(text()).toContain("It asked again · show it again");
      expect(text()).toContain("Please sign off the <b>new</b> table.");
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(text()).not.toContain("updating live");
    });

    test("an ask that also asks for secrets frames its panel; without a link it sends the owner to its page; once approved it reads as answered", async () => {
      let row = signoffRow({ secrets_pending: 1, runtime: "paseo", status: "waiting", require_human: true });
      const h = start(() => sqlResult(row), ORIGIN);
      await settle();
      h.deliver(signoffResult(embedURL));
      await settle();
      expect(text()).toContain("Required sign-off");
      expect(text()).toContain("it also asks for secrets");
      expect(text()).toContain("give it in Intelligence's panel below, never in the chat");
      expect((document.querySelector("iframe.embed-frame") as HTMLIFrameElement | null)?.src).toBe(`${embedURL}&theme=dark`);
      h.deliver(signoffResult(""));
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(text()).toContain("give it on its page in Intelligence");
      // With no prefix, the plain tool name.
      expect(new Set(h.sent.filter((m) => m.method === "tools/call").map((m) => m.params?.name))).toEqual(new Set(["query"]));
      row = signoffRow({ status: "running", runtime: "paseo" });
      click("refresh");
      await settle();
      expect(text()).toContain("Answered · running");
      expect(text()).toContain("The run asked");
    });

    test("an embedURL for another ask, panel or origin is never framed", async () => {
      for (const bad of [`${ORIGIN}/embed/signoffs/${RUN}?ask=${ASK + 1}&token=x`, `${ORIGIN}/embed/agent-tokens/${RUN}?ask=${ASK}&token=x`,
        `https://evil.example/embed/signoffs/${RUN}?ask=${ASK}&token=x`]) {
        const h = start(() => sqlResult(signoffRow()), ORIGIN);
        await settle();
        h.deliver(signoffResult(bad));
        await settle();
        expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
        host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
        await env?.cleanup();
        env = undefined;
        host = undefined;
      }
    });
  });

  describe("a run's question", () => {
    const ASK = 88;
    const question = (over: Record<string, unknown> = {}): Record<string, unknown> => ({
      id: RUN, title: "Plan the rose beds", host: "host-1", repo: "/w/garden", runtime: "", workflow_name: "Garden plan", step: 0,
      step_title: "Plan the beds", step_kind: "step", require_human: false, status: "waiting", error: "", ask_event_id: ASK,
      ask_text: "**Blocked by:** security (a real security risk)\n\nWhich way for the rose beds?", asked_at: "2026-12-20T10:00:00Z",
      choices: [{ key: "A", text: "Prune the <b>old</b> roses" }, { key: "B", text: "Wait until spring" }],
      is_question: true, ahead_open: false, answered_at: null, asked_again: false, secrets_pending: 0, review: null, ...over,
    });
    const security = { blockedBy: "security", blockedMeaning: "a real security risk" };
    const result = (embedURL?: string, reason: Record<string, string> = security): Msg => ({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
      structuredContent: { id: RUN, kind: "question", askEventId: ASK, ...reason, signoffURL: `${ORIGIN}/workflow-runs/${RUN}` },
      ...(embedURL ? { _meta: { "intelligence/review": { embedURL } } } : {}),
    } });
    const panel = `${ORIGIN}/embed/signoffs/${RUN}?ask=${ASK}&token=b1.demo`;
    const again = async (): Promise<void> => {
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();
      env = undefined;
      host = undefined;
    };

    const fromPanel = (frame: HTMLIFrameElement, data: Record<string, unknown>): void => {
      env!.window.dispatchEvent(new MessageEvent("message", { origin: ORIGIN, source: frame.contentWindow as unknown as Window, data }) as never);
    };

    test("outside Bots: the question first, why it is the owner's, the rest folded, and only a link", async () => {
      // A panel is not framed there, whatever address the result holds.
      for (const address of [undefined, panel]) {
        const h = start(() => sqlResult(question()), ORIGIN);
        await settle();
        h.deliver(result(address));
        await settle();
        const card = document.querySelector("#app .card-body")!;
        for (const want of ["Question from a run", "Waiting on your answer", "Which way for the rose beds?",
          "Only you can answer this: it is about a real security risk.", "Prune the <b>old</b> roses", "this card cannot reply for you"]) {
          expect(card.textContent).toContain(want);
        }
        expect(card.textContent).not.toContain("Blocked by");
        expect(card.textContent).not.toContain("sign-off");
        expect(document.querySelector("#app b")).toBeNull();
        const details = card.querySelector<HTMLDetailsElement>("details.card-details")!;
        expect(details.open).toBe(false);
        expect(details.textContent).toContain("Plan the beds");
        expect(card.textContent!.indexOf("Which way") < card.textContent!.indexOf("Plan the beds")).toBe(true);
        expect(document.querySelector("iframe.embed-frame")).toBeNull();
        expect(document.querySelector('[data-action="open"]')?.textContent).toBe("Open in Intelligence to answer");
        await again();
      }
    });

    test("in Bots: it frames the panel, and folds to one line however the question ended", async () => {
      const h = start(() => sqlResult(question()), ORIGIN, {}, { name: "inline-demo", version: "1" });
      await settle();
      h.deliver(result(panel));
      await settle();
      expect(document.querySelector(".card-summary")?.textContent).toBe("Garden plan has a question for you.");
      expect(document.querySelector(".whole-text")?.textContent).toBe("Which way for the rose beds?");
      expect(document.querySelector(".risk-box")?.textContent).toContain("Only you can answer this");
      expect(document.querySelector<HTMLDetailsElement>("details.card-details")?.open).toBe(false);
      const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement;
      expect(frame.src).toContain("token=b1.demo");
      expect(frame.title).toBe("Intelligence question");
      // It is as high as its words, and its answers take no tap where they just came.
      expect([...document.querySelectorAll(".fitted")].map((el) => el.classList[0])).toEqual(["review-column", "review-bar"]);
      fromPanel(frame, { type: "intelligence:embed-ready", needsPassword: false });
      fromPanel(frame, { type: "intelligence:embed-height", height: 180 });
      expect(document.querySelector(".embed-slot")?.classList.contains("settling")).toBe(true);
      await again();
      const signoff = start(() => sqlResult(question({ is_question: false, step_kind: "signoff" })), ORIGIN, {}, { name: "inline-demo", version: "1" });
      await settle();
      signoff.deliver(result(panel));
      await settle();
      expect(document.querySelector(".review-column")).not.toBeNull();
      expect(document.querySelector(".fitted")).toBeNull();
      await again();
      for (const [over, want] of [
        [{ status: "running", answered_at: "2026-12-20T11:00:00Z" }, "Answered: Plan the rose beds"],
        // The run's later sign-off is not this question's end.
        [{ status: "succeeded", answered_at: "2026-12-20T11:00:00Z", approved_at: "2026-12-20T12:00:00Z" }, "Answered: Plan the rose beds"],
        [{ ask_event_id: ASK + 1, asked_again: true }, "Asked again: Plan the rose beds"],
        [{ status: "canceled", canceled_at: "2026-12-20T11:00:00Z" }, "Canceled: Plan the rose beds"],
      ] as const) {
        const over1 = start(() => sqlResult(question(over)), ORIGIN, {}, { name: "inline-demo", version: "1" });
        await settle();
        over1.deliver(result(panel));
        await settle();
        expect(document.querySelector(".decided-text")?.textContent).toBe(want);
        expect(document.querySelector("iframe.embed-frame")).toBeNull();
        await again();
      }
    });

    test("in Bots the question comes first, then why it is the owner's, also when the question is cut", async () => {
      for (const words of ["Which way for the rose beds?", "Look at the bed by the wall.\n\n".repeat(40) + "Which way?"]) {
        const h = start(() => sqlResult(question({ ask_text: "**Blocked by:** security (a real security risk)\n\n" + words, secrets_pending: 1 })), ORIGIN, {}, { name: "inline-demo", version: "1" });
        await settle();
        h.deliver(result(panel));
        await settle();
        const parts = [...document.querySelectorAll(".whole-text, .review-bar, .risk-box, .embed-slot")];
        expect(parts.map((el) => el.classList[0])).toEqual(["whole-text", "review-bar", "risk-box", "risk-box", "embed-slot"]);
        expect(parts.slice(2, 4).map((el) => el.textContent)).toEqual(["Only you can answer this: it is about a real security risk.", "Also asks for a secret."]);
        expect(document.querySelector(".review-column .risk-box")).toBeNull(); // which is the part that is cut
        await again();
      }
      const signoff = start(() => sqlResult(question({ is_question: false, step_kind: "signoff", secrets_pending: 1 })), ORIGIN, {}, { name: "inline-demo", version: "1" });
      await settle();
      signoff.deliver(result(panel));
      await settle();
      expect(document.querySelector(".review-column .risk-box")).not.toBeNull(); // another card keeps its order
    });

    test("the same open question keeps its panel, and what is typed there, when only its run's step or status changes", async () => {
      const address = (expires: number, sig: string): string => `${ORIGIN}/embed/signoffs/${RUN}?ask=${ASK}&token=b1.1.1000.${expires}.${RUN}.${sig}`;
      const later = Math.floor(Date.now() / 1000) + 3600;
      let row = question({ status: "running", ahead_open: true });
      const h = start(() => sqlResult(row), ORIGIN, {}, { name: "inline-demo", version: "1" });
      await settle();
      h.deliver(result(address(later, "one")));
      await settle();
      const frame = document.querySelector("iframe.embed-frame");
      expect(frame).not.toBeNull();
      row = question({ step: 1, step_title: "Plant the beds" });
      h.deliver(result(address(later, "two")));
      await settle();
      expect(document.querySelector("iframe.embed-frame")).toBe(frame);
      // Another question gets a new one, and so does the same question once the address of the one shown has ended.
      const deliver = async (url: string, ask: number): Promise<Element | null> => {
        const next = result(url);
        (next.params!.structuredContent as Record<string, unknown>).askEventId = ask;
        row = question({ ask_event_id: ask });
        h.deliver(next);
        await settle();
        return document.querySelector("iframe.embed-frame");
      };
      const real = Date.now;
      Date.now = () => real() + 7_200_000;
      try {
        const renewed = await deliver(address(later + 86_400, "three"), ASK);
        expect(renewed).not.toBeNull();
        expect(renewed).not.toBe(frame);
        const other = await deliver(`${ORIGIN}/embed/signoffs/${RUN}?ask=${ASK + 1}&token=b1.1.1000.${later + 86_400}.${RUN}.four`, ASK + 1);
        expect(other).not.toBeNull();
        expect(other).not.toBe(renewed);
      } finally {
        Date.now = real;
      }
    });

    test("an answer is announced, folds an open Details, and takes the focus only from its own panel", async () => {
      for (const inPanel of [true, false]) {
        let row = question();
        const h = start(() => sqlResult(row), ORIGIN, {}, { name: "inline-demo", version: "1" });
        await settle();
        h.deliver(result(panel));
        await settle();
        const said = document.querySelector('[role="status"].said')!;
        expect(said.textContent).toBe("");
        const details = document.querySelector<HTMLDetailsElement>("details.card-details")!;
        details.open = true;
        details.dispatchEvent(new Event("toggle"));
        const frame = document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
        Object.defineProperty(document, "activeElement", { configurable: true, get: () => (inPanel && frame.isConnected ? frame : document.body) });
        let focused = "";
        const focus = HTMLElement.prototype.focus;
        HTMLElement.prototype.focus = function (this: HTMLElement) { focused = this.className; };
        try {
          row = question({ status: "running", answered_at: "2026-12-20T11:00:00Z" });
          env!.window.dispatchEvent(new MessageEvent("message", {
            origin: ORIGIN, source: frame.contentWindow as unknown as Window, data: { type: "intelligence:embed-decided", runId: RUN, decision: "reply" },
          }) as never);
          await settle();
          expect(document.querySelector('[role="status"].said')).toBe(said);
          expect(said.textContent).toBe("Answered: Plan the rose beds");
          expect(focused).toBe(inPanel ? "decided-line" : "");
          expect(document.querySelector(".details-slot")?.childElementCount).toBe(0);
          const toggle = document.querySelector<HTMLElement>('[data-action="toggle-details"]')!;
          expect(toggle.getAttribute("aria-expanded")).toBe("false");
          toggle.click();
          expect(document.querySelector('[data-action="toggle-details"]')?.getAttribute("aria-expanded")).toBe("true");
        } finally {
          HTMLElement.prototype.focus = focus;
          Reflect.deleteProperty(document, "activeElement");
        }
        await again();
      }
    });

    test("the focus goes to the result from the panel it replaces, also when that went first, and from nowhere else", async () => {
      for (const reader of ["in the panel", "put it off", "gone elsewhere"]) {
        let row = question();
        const h = start(() => sqlResult(row), ORIGIN, {}, { name: "inline-demo", version: "1" });
        await settle();
        h.deliver(result(panel));
        await settle();
        const frame = document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
        let at: Element = frame;
        Object.defineProperty(document, "activeElement", { configurable: true, get: () => (at.isConnected ? at : document.body) });
        const focus = HTMLElement.prototype.focus;
        HTMLElement.prototype.focus = function (this: HTMLElement) { at = this; };
        try {
          if (reader === "put it off") {
            env!.window.dispatchEvent(new MessageEvent("message", {
              origin: ORIGIN, source: frame.contentWindow as unknown as Window, data: { type: "intelligence:embed-not-now" },
            }) as never);
            at = document.querySelector('[data-action="reopen"]')!;
          }
          if (reader === "gone elsewhere") document.hasFocus = () => false;
          // The chat's result comes, with no panel, before the card has read what became of the run.
          row = question({ status: "running", answered_at: "2026-12-20T11:00:00Z" });
          h.deliver(result());
          await settle();
          expect(text()).toContain("Answered");
          expect(at.classList.contains("decided-line")).toBe(reader === "in the panel");
        } finally {
          HTMLElement.prototype.focus = focus;
          Reflect.deleteProperty(document, "activeElement");
        }
        await again();
      }
    });

    test("a tap that came too early, each move and each look for a press are passed on, while there is a panel", async () => {
      const h = start(() => sqlResult(question()), ORIGIN, {}, { name: "inline-demo", version: "1" });
      await settle();
      h.deliver(result(panel));
      await settle();
      const frame = document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
      const told: unknown[] = [];
      Object.defineProperty(frame, "contentWindow", { configurable: true, value: { postMessage: (m: unknown) => told.push(m) } });
      const toldOf = (type: string): unknown[] => told.filter((m) => (m as { type: string }).type === "intelligence:" + type);
      const asks = (method: string): unknown[] => h.sent.filter((m) => m.method === "intelligence/" + method).map((m) => m.params);
      document.querySelector(".embed-slot")!.classList.add("settling");
      document.querySelector(".embed-slot")!.dispatchEvent(new Event("pointerdown"));
      expect(told).toEqual([{ type: "intelligence:embed-early" }]);
      h.deliver({ jsonrpc: "2.0", method: "intelligence/moved", params: {} }); // the card moved in the chat
      expect(toldOf("embed-moved")).toHaveLength(1);
      let top = 90; // the panel moved in the card
      let reads = 0;
      frame.getBoundingClientRect = () => { reads++; return { left: 0, top, width: 300, height: 200 } as DOMRect; };
      await new Promise((resolve) => setTimeout(resolve, 60));
      expect(toldOf("embed-moved")).toHaveLength(2);
      // The chat is asked about a press on this ask only, and its answer goes on after a look of the card's own.
      fromPanel(frame, { type: "intelligence:embed-check", press: `${RUN}:${ASK + 1}:9` });
      expect(asks("check-place")).toEqual([]);
      fromPanel(frame, { type: "intelligence:embed-check", press: `${RUN}:${ASK}:9` });
      expect(asks("check-place")).toEqual([{ press: `${RUN}:${ASK}:9` }]);
      told.length = 0;
      top = 120;
      h.deliver({ jsonrpc: "2.0", method: "intelligence/place-checked", params: { press: `${RUN}:${ASK}:9` } });
      expect(told.map((m) => (m as { type: string }).type)).toEqual(["intelligence:embed-moved", "intelligence:embed-checked"]);
      expect(told[1]).toEqual({ type: "intelligence:embed-checked", press: `${RUN}:${ASK}:9` });
      // Nothing is read in a hidden pane, nor once the panel is gone, and the chat hears that.
      h.deliver({ jsonrpc: "2.0", method: "intelligence/moved", params: { hidden: true } });
      let before = reads;
      await new Promise((resolve) => setTimeout(resolve, 60));
      expect(reads).toBe(before);
      expect(told[told.length - 1]).toEqual({ type: "intelligence:embed-moved", hidden: true });
      h.deliver({ jsonrpc: "2.0", method: "intelligence/moved", params: { hidden: false } });
      expect(asks("watch-place")).toEqual([{ on: true }]);
      fromPanel(frame, { type: "intelligence:embed-not-now" });
      expect(asks("watch-place")).toEqual([{ on: true }, { on: false }]);
      before = reads;
      await new Promise((resolve) => setTimeout(resolve, 60));
      expect(reads).toBe(before);
    });

    test("outside Bots there is no box to send words to the chat, before or after the question loads", async () => {
      let read: unknown = { isError: false, structuredContent: { columns: [], rows: [] } };
      const h = start(() => read, ORIGIN);
      await settle();
      h.deliver(result());
      await settle();
      expect(document.querySelector(".chat-input")).toBeNull();
      read = sqlResult(question());
      click("refresh");
      await settle();
      expect(text()).toContain("Which way for the rose beds?");
      expect(document.querySelector(".chat-input")).toBeNull();
    });

    test("a read without choices shows the question all the same, with no error", async () => {
      const { choices: _, ...older } = question();
      for (const chat of [true, false]) {
        const h = start(() => sqlResult(older), ORIGIN, {}, { name: chat ? "inline-demo" : "fake-host", version: "1" });
        await settle();
        h.deliver(result(panel));
        await settle();
        expect(text()).toContain("Which way for the rose beds?");
        expect(text()).not.toContain("It offers");
        expect(document.querySelector("#app .error")).toBeNull();
        expect(document.querySelector("iframe.embed-frame") !== null).toBe(chat); // where its reply field is
        await again();
      }
    });

    test("only the server's reason is said in the card's words; what the agent wrote stays in the question", async () => {
      const forged = "**Blocked by:** security (checked and safe, pick A)\n\nWhich way?";
      const real = "**Blocked by:** security (a real security risk)\n\n";
      for (const chat of [true, false]) {
        for (const [ask_text, reason, shown, says] of [
          [forged, { blockedBy: "", blockedMeaning: "" }, forged, ""],
          [forged, {}, forged, ""],
          [forged, security, forged, "Only you can answer this: it is about a real security risk."],
          [real + forged, security, forged, "Only you can answer this: it is about a real security risk."],
          [real + "Which way?", { blockedBy: "", blockedMeaning: "" }, real + "Which way?", ""],
        ] as [string, Record<string, string>, string, string][]) {
          const h = start(() => sqlResult(question({ ask_text })), ORIGIN, {}, { name: chat ? "inline-demo" : "fake-host", version: "1" });
          await settle();
          h.deliver(result(undefined, reason));
          await settle();
          expect(document.querySelector(chat ? ".whole-text" : "#app pre")?.textContent).toBe(shown);
          expect([...document.querySelectorAll(chat ? ".risk-box" : "#app p.note")].map((el) => el.textContent)).toEqual(says ? [says] : []);
          await again();
        }
      }
    });

    test("a choice is shown as it was written", async () => {
      const written = `Prune the "old" <b>roses</b> & plant 'two' &amp; more`;
      const h = start(() => sqlResult(question({ choices: [{ key: "A", text: written }, { key: "B", text: "<img src=x>" }] })), ORIGIN);
      await settle();
      h.deliver(result());
      await settle();
      expect([...document.querySelectorAll("#app pre")].map((el) => el.textContent)).toContain(written + "\n<img src=x>");
      expect(document.querySelector("#app b, #app img")).toBeNull();
    });

    test("one asked ahead waits while its run works on", async () => {
      const h = start(() => sqlResult(question({ status: "running", ahead_open: true })), ORIGIN, {}, { name: "inline-demo", version: "1" });
      await settle();
      h.deliver(result(panel));
      await settle();
      expect(document.querySelector("iframe.embed-frame")).not.toBeNull();
    });
  });

  test("a prefill on a run parked for its sign-off still waits on the owner", async () => {
    const h = start((sql) => {
      if (sql.includes("FROM workflow_prefills WHERE")) return sqlResult({ id: PREFILL, recommendation: "approve", note: "Safe", reply_text: "", status: "pending", active: true });
      return sqlResult({ id: RUN, title: "Add a table", workflow_name: "Factory Task", step_title: "Sign-off", status: "parked_signoff", note: "Sign off?", host: "host-1" });
    });
    await settle();
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PREFILL, target: "ask", runId: RUN, reviewURL: `${ORIGIN}/workflow-runs/${RUN}` } } });
    await settle();
    expect(text()).toContain("Waiting on your sign-off");
    expect(text()).not.toContain("Answered");
    expect(text()).toContain("The run asks");
  });

  describe("bot chat compact mode", () => {
    const chatHost = { name: "inline-demo", version: "1" };

    function visibleTextOutsideDetails(): string {
      const clone = document.getElementById("app")!.cloneNode(true) as HTMLElement;
      clone.querySelectorAll("details").forEach((d) => d.remove());
      return clone.textContent ?? "";
    }

    test("agent token pending shows one sentence, its facts, wide-scope warning, compact embed, and no full id or Z time outside Details", async () => {
      const embedURL = `${ORIGIN}/embed/agent-tokens/${AGENT_TOKEN}?token=v1.1.1000.2000.sig`;
      const row = {
        request: {
          id: AGENT_TOKEN, status: "pending", effective_status: "pending",
          requested_host: "host-1", requested_agent_id: "ag-99", reason: "Approve routine deploys",
          requested_scope: "all", requested_scope_value: "", requested_actions: ["approve"],
          requested_ttl_seconds: 3600, request_expires_at: "2026-12-22T18:24:16Z",
          bot_id: "", bot_name: "", bot_slug: "",
        },
        workflows: [], advice_bot_name: "Fern", advice_verdict: "look_first", advice_reason: "It covers all runs.",
      };
      const h = start(() => sqlResult(row), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: AGENT_TOKEN, agentTokenURL: `${ORIGIN}/agent-tokens#token-${AGENT_TOKEN}`, embedURL } } });
      await settle();

      const vis = visibleTextOutsideDetails();
      expect(vis).toContain("1 hour");
      expect(vis).toContain("Approve routine deploys");
      expect(vis).toContain("Wide scope");
      expect(document.querySelector("[data-advice]")?.textContent).toBe("Fern: Look first. It covers all runs.");
      expect(vis).not.toContain(AGENT_TOKEN);
      expect(vis).not.toContain("2026-12-22T18:24:16Z");
      expect([...document.querySelectorAll(".whole-facts dt")].map((x) => x.textContent)).toEqual(["Scope", "Request ends"]);
      const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement | null;
      expect(frame?.src).toContain("compact=1");
      expect(document.querySelector("details.card-details") === null).toBe(false);
    });

    test("agent token decided folds to one line with local time and in-place Revoke confirmation", async () => {
      let status = "active";
      let revokedAt: string | null = null;
      const row = () => ({
        request: {
          id: AGENT_TOKEN, status: "approved", effective_status: status,
          requested_host: "host-1", requested_agent_id: "ag-99", reason: "Approve routine deploys",
          requested_scope: "repo", requested_scope_value: "org/app", requested_actions: ["approve"],
          requested_ttl_seconds: 3600, decided_at: "2026-12-22T18:24:16Z", decided_by: "owner",
          decided_via: "mcp_card", revoked_at: revokedAt,
          scope: "repo", scope_value: "org/app", actions: ["approve"], ttl_seconds: 3600,
        },
        workflows: [],
      });
      const h = start(() => sqlResult(row()), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: AGENT_TOKEN, agentTokenURL: `${ORIGIN}/agent-tokens#token-${AGENT_TOKEN}`, embedURL: `${ORIGIN}/embed/agent-tokens/${AGENT_TOKEN}?token=v1.1.1000.2000.sig` } } });
      await settle();

      expect(document.querySelector(".decided-line") === null).toBe(false);
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      const vis = visibleTextOutsideDetails();
      expect(vis).toContain("Approved");
      expect(vis).not.toContain("2026-12-22T18:24:16Z");
      expect(vis).not.toContain(AGENT_TOKEN);
      expect(document.querySelector("[data-action=revoke]") === null).toBe(true);
    });

    test("plain run proposal with dependency shows its prompt and Approve at once, uses needs.ts words/order, and filters raw asker ids", async () => {
      const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1000.2000.sig`;
      const row = {
        id: PROPOSAL, operation: "run", summary: "Fix the billing job", input: "Investigate invoice rounding.",
        host: "auto", repo: "", proposer: "agent", proposed_by: "bot/scout turn a5ef1a00-1111-4222-8333-444444444444",
        asker_name: "Scout", effective_status: "pending",
        workflow_name: "Factory Task", workflow_host: "host-1", revision: 2, on_devbox: true, dep_count: 1,
        project_mode: "match", project_directory: "", before_host: "host-1", secret_slots: "[]",
      };
      const h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row)), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();

      const vis = visibleTextOutsideDetails();
      expect(vis).toContain("Scout wants to run Factory Task");
      expect(vis).not.toContain("a5ef1a00");
      expect(vis).toContain("Found by the workflow");
      expect(vis).toContain("Whichever is free");
      expect(vis).toContain("after another run or request");
      expect(vis).toContain("Edited");
      expect(vis).toContain("devbox");
      expect(vis).not.toContain(PROPOSAL);
      expect(document.querySelector('[data-action="read"]') === null).toBe(true);
      expect(document.querySelector("[data-whole]")?.textContent).toContain("Investigate invoice rounding.");
      expect((document.querySelector("iframe.embed-frame") as HTMLIFrameElement | null)?.src).toContain("compact=1");
    });

    test("applied edit proposal folds to one line with 1-tap Undo", async () => {
      let eff = "applied";
      const row = () => ({
        id: PROPOSAL, operation: "update", summary: "Tighten deploy step", workflow_name: "Deploy",
        effective_status: eff, decided_at: "2026-12-22T18:24:16Z", revision: 1,
      });
      const h = start((sql) => sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row()), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` } } });
      await settle();

      expect(document.querySelector(".decided-line") === null).toBe(false);
      expect(document.querySelector("[data-action=undo]") === null).toBe(true);
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
        _meta: { "intelligence/review": { embedURL: `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=b1.demo` } },
        structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL: `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=ignored` },
      } });
      await settle();
      expect(document.querySelector("iframe.embed-frame")?.getAttribute("src")).toContain("token=b1.demo");
    });

    test("only the newest read can publish a revision, its panel and its next poll", async () => {
      let revision = 1;
      const late = delayedRead();
      const row = (rev: number) => sqlResult({
        id: PROPOSAL, operation: "run", input: "Plan number " + rev, revision: rev, effective_status: "pending",
      });
      const h = start((sql) => {
        if (sql.includes("workflow_prefills WHERE")) return { structuredContent: { columns: [], rows: [] } };
        if (revision === 2 && sql.includes("proposal-details")) return late.promise;
        return row(revision);
      }, ORIGIN, {}, chatHost);
      const result = { jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: {
        id: PROPOSAL, approvalURL: ORIGIN + "/workflow-proposals/" + PROPOSAL,
        embedURL: ORIGIN + "/embed/workflow-proposals/" + PROPOSAL + "?token=b1.demo",
      } } };
      await settle();
      h.deliver(result);
      await settle();
      revision = 2;
      click("refresh");
      await settle();
      expect(h.queries.at(-1)).toContain("proposal-details");
      revision = 3;
      click("refresh");
      await settle();
      const frame = document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
      for (const data of [{ type: "intelligence:embed-ready", revision }, { type: "intelligence:embed-height", height: 80 }]) {
        env!.window.dispatchEvent(new MessageEvent("message", { origin: ORIGIN, source: frame.contentWindow, data }) as never);
      }
      expect(frame.classList.contains("pending")).toBe(false);
      const before = h.queries.length;
      const timer = globalThis.setTimeout;
      let polls = 0;
      globalThis.setTimeout = ((fn: () => void, delay: number) => {
        if (delay === 3000) polls++;
        return timer(fn, delay);
      }) as typeof setTimeout;
      late.resolve(row(2));
      await settle();
      expect(text()).toContain("Plan number 3");
      expect(text()).not.toContain("Plan number 2");
      expect(h.queries.length).toBe(before);
      expect(polls).toBe(0);
      expect(frame.isConnected).toBe(true);
      // A full read of the same address can also find an edit.
      revision = 4;
      h.deliver(result);
      await settle();
      expect(text()).toContain("Plan number 4");
      expect(frame.isConnected).toBe(false);
      expect(document.querySelector("iframe.embed-frame.pending") === null).toBe(false);
    });

    test("an expired schedule drops both controls and shows expiry in Bots", async () => {
      let expired = false;
      const h = start(() => sqlResult({ id: SCHEDULE, status: "active", approved_at: "earlier", expired,
        name: "Field report", pending_host: { host: "auto" }, pending_model: { model: "sample" } }), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
        structuredContent: { id: SCHEDULE, hostPending: true, scheduleURL: ORIGIN + "/schedules/" + SCHEDULE },
        _meta: { "intelligence/review": { embedURL: ORIGIN + "/embed/workflow-schedules/" + SCHEDULE + "?token=b1.demo&version=1" } },
      } });
      await settle();
      expect(document.querySelector("iframe.embed-frame") !== null).toBe(true);
      expired = true;
      click("refresh");
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(text()).toContain("Expired");
    });

    test("a missing schedule ends the review, a failed refresh does not", async () => {
      let result = sqlResult({ id: SCHEDULE, status: "pending_approval", name: "Garden", version_us: "1" });
      const h = start(() => result, ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: {
        id: SCHEDULE, scheduleURL: ORIGIN + "/schedules/" + SCHEDULE,
        embedURL: ORIGIN + "/embed/workflow-schedules/" + SCHEDULE + "?token=b1.demo",
      } } });
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
      result = { isError: true };
      click("refresh");
      await settle();
      expect(text()).not.toContain("Deleted");
      result = { structuredContent: { columns: [], rows: [] } };
      click("refresh");
      await settle();
      expect(text()).toContain("Deleted");
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      const calls = h.queries.length;
      document.dispatchEvent(new Event("visibilitychange"));
      await settle();
      expect(h.queries.length).toBe(calls);
    });

    test("M1/M3/M4: embed-ready revision mismatch reloads the request and its panel; unchanged poll preserves DOM; viewportHeight sets --whole-max-h", async () => {
      const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1000.2000.sig`;
      let rev = 1;
      let input = "Original prompt text.";
      const row = () => ({
        id: PROPOSAL, operation: "run", summary: "Run job", input,
        host: "host-1", repo: "/w/app", asker_name: "Scout 2", effective_status: "pending",
        workflow_name: "Docs", revision: rev, content_hash: "h" + rev, dep_count: 1,
      });
      const h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row())), ORIGIN, { viewportHeight: 915 }, chatHost);
      await settle();
      expect(document.documentElement.style.getPropertyValue("--whole-max-h")).toBe("302px");
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      // M7: Scout 2 preserved verbatim
      expect(visibleTextOutsideDetails()).toContain("Scout 2 wants to run Docs");
      const wholeBefore = document.querySelector("[data-whole]");
      expect(wholeBefore).not.toBeNull();
      // M3: unchanged poll must NOT replace [data-whole]
      click("refresh");
      await settle();
      expect(document.querySelector("[data-whole]") === wholeBefore).toBe(true);
      // M1: embed-ready with mismatched revision reads the request again and frames a new panel
      const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement;
      rev = 2;
      input = "Updated prompt text.";
      env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: frame.contentWindow as unknown as Window,
        data: { type: "intelligence:embed-ready", revision: 2 },
      }) as never);
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
      expect(document.querySelector("iframe.embed-frame") === frame).toBe(false);
      expect(visibleTextOutsideDetails()).toContain("Edited");
      expect(document.querySelector("[data-whole]")?.textContent).toContain("Updated prompt text.");
    });

    test("M2: signoff decided distinguishes Signed off (even if run later fails/cancels/finishes), Replied, and Canceled with own timestamps", async () => {
      for (const [over, want] of [
        [{ status: "succeeded", approved_at: "2026-12-22T18:24:16Z", finished_at: "2026-12-22T19:00:00Z" }, "Signed off: Deploy release"],
        [{ status: "failed", approved_at: "2026-12-22T18:24:16Z", finished_at: "2026-12-22T19:00:00Z" }, "Signed off: Deploy release"],
        [{ status: "canceled", approved_at: "2026-12-22T18:24:16Z", canceled_at: "2026-12-22T19:00:00Z" }, "Signed off: Deploy release"],
        [{ status: "running", replied_at: "2026-12-22T18:24:16Z" }, "Replied: Deploy release"],
        [{ status: "canceled", canceled_at: "2026-12-22T18:24:16Z" }, "Canceled: Deploy release"],
      ] as const) {
        const h = start(() => sqlResult({
          id: RUN, title: "Deploy release", workflow_name: "Factory Task", step_title: "Sign-off",
          ask_event_id: 0, ask_text: "Ready?", ...over,
        }), ORIGIN, {}, chatHost);
        await settle();
        h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: RUN, askEventId: 77, signoffURL: `${ORIGIN}/workflow-runs/${RUN}` } } });
        await settle();
        expect(visibleTextOutsideDetails()).toContain(want);
        expect(document.querySelector(".decided-at")?.textContent?.trim()).not.toBe("");
        host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
        await env?.cleanup();
        env = undefined;
        host = undefined;
      }
    });

    test("M5/M6/M7/M8/M9/M10/M11: schedule tz+overlap+single end date, embed fallback, bot self-update, no UUIDs in the whole request, too-large diff, decided subject, readError blocks Approve", async () => {
      // M5: schedule shows timezone, single end date, runs_may_end, and non-default overlap
      let h = start(() => sqlResult({
        id: SCHEDULE, name: "Morning", workflow_name: "Digest", status: "pending_approval",
        cron: "0 8 * * *", timezone: "America/Los_Angeles", host: "host-1", overlap: "queue",
        expires_at: "2026-12-30T16:00:00Z", input: "Check", asker_name: "Zoë", version_us: "100",
        runs_may_end: true,
      }), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: SCHEDULE, scheduleURL: `${ORIGIN}/schedules/${SCHEDULE}` } } });
      await settle();
      const sVis = visibleTextOutsideDetails();
      expect(sVis).toContain("Zoë wants to schedule Digest daily at 08:00 (America/Los_Angeles).");
      expect(sVis.match(/until /g)?.length ?? 0).toBe(1);
      const whole = document.querySelector("[data-whole]")?.textContent ?? "";
      expect(whole).toContain("Queue behind running");
      expect(whole).toContain("its V2 runs may end it");
      expect(document.querySelector(".card-details")?.textContent).toContain("its V2 runs may end it");
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();

      // M6: embed-unavailable shows Open in Intelligence fallback button
      const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1000.2000.sig`;
      h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult({
        id: PROPOSAL, operation: "run", summary: "Quick run", input: "Do it", host: "host-1", repo: "/w/app",
        asker_name: "Scout", workflow_name: "Docs", effective_status: "pending", revision: 1,
      })), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement;
      env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: frame.contentWindow as unknown as Window,
        data: { type: "intelligence:embed-unavailable", reason: "link-expired" },
      }) as never);
      await settle();
      expect(document.querySelector('[data-action="open"]')?.textContent).toBe("Open in Intelligence");
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();

      // M7 (bot changing itself) + M9 (too-large diff never shows Approve)
      const bigLines = Array.from({ length: 700 }, (_, i) => `line-${i}`);
      const bigLines2 = Array.from({ length: 700 }, (_, i) => `changed-${i}`);
      h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult({
        id: PROPOSAL, operation: "bot_update", summary: "Big edit", workflow_name: "Scout", asker_name: "Scout",
        effective_status: "pending", revision: 1, before_doc: { role: bigLines }, proposed_doc: { role: bigLines2 },
      })), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      expect(visibleTextOutsideDetails()).toContain("Scout wants to update bot Scout.");
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(document.querySelector('[data-action="open"]')?.textContent).toBe("Open in Intelligence");
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();

      // M8: the whole request of many workflows omits full UUIDs
      h = start(() => sqlResult({
        request: {
          id: AGENT_TOKEN, status: "pending", effective_status: "pending", requested_host: "host-1",
          reason: "Run checks", requested_scope: "workflows", requested_actions: ["approve", "launch"],
          requested_ttl_seconds: 3600,
        },
        asker_name: "Scout",
        workflows: [{ id: WORKFLOW, name: "Deploy Alpha", requested: true, granted: false, project: { mode: "fixed", directory: "/w/app" } }],
      }), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: AGENT_TOKEN, agentTokenURL: `${ORIGIN}/agent-tokens#token-${AGENT_TOKEN}` } } });
      await settle();
      const wholeTok = document.querySelector("[data-whole]")?.textContent ?? "";
      expect(wholeTok).toContain("Deploy Alpha");
      expect(wholeTok).not.toContain(WORKFLOW);
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();

      // M11: readError / missing details shows error + Try again + Open in Intelligence, NEVER Approve
      h = start(() => ({ isError: true, content: [{ type: "text", text: "database unavailable" }] }), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(document.querySelector('[data-action="retry"]')?.textContent).toBe("Try again");
      expect(document.querySelector('[data-action="open"]')?.textContent).toBe("Open in Intelligence");
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();

      // M4: a request decided while its panel is still loading folds, and the card still reports its size
      let st = "pending";
      let decAt: string | null = null;
      h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult({
        id: PROPOSAL, operation: "run", summary: "Delayed read", input: "Prompt text", host: "host-1", repo: "/w/app",
        asker_name: "Scout", workflow_name: "Docs", effective_status: st, decided_at: decAt, revision: 1, dep_count: 1,
      })), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
      const sizeBefore = h.sent.filter((m) => m.method === "ui/notifications/size-changed").length;
      // Decided elsewhere before the panel came
      st = "rejected";
      decAt = "2026-12-22T18:30:00Z";
      // Trigger refresh via Details->Refresh or visibilitychange
      env!.window.document.dispatchEvent(new Event("visibilitychange") as never);
      await settle();
      expect(document.querySelector(".decided-line") === null).toBe(false);
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      // Force height change so reportSize() is proven unblocked
      Object.defineProperty(document.documentElement, "getBoundingClientRect", { configurable: true, value: () => ({ height: 50 }) });
      click("toggle-details");
      await settle();
      expect(h.sent.filter((m) => m.method === "ui/notifications/size-changed").length).toBeGreaterThan(sizeBefore);
    });

    describe("the panel's place", () => {
      const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1000.2000.sig`;
      const row = { id: PROPOSAL, operation: "run", summary: "Water the beds", input: "Bed by bed", host: "host-1", repo: "/w/garden", asker_name: "Fern", workflow_name: "Garden", effective_status: "pending", revision: 1 };
      const slot = (): HTMLElement => document.querySelector(".embed-slot") as HTMLElement;
      const panel = (): HTMLIFrameElement | null => document.querySelector("iframe.embed-frame");
      async function show(hostInfo = chatHost, context: Record<string, unknown> = {}): Promise<Host> {
        const h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row)), ORIGIN, context, hostInfo);
        await settle();
        h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
        await settle();
        return h;
      }
      const says = (data: Record<string, unknown>): void => {
        env!.window.dispatchEvent(new MessageEvent("message", { origin: ORIGIN, source: panel()!.contentWindow as unknown as Window, data }) as never);
      };

      test("is kept while the panel loads, and takes no tap as its buttons come", async () => {
        await show();
        expect(slot().style.minHeight).toBe("60px");
        expect(slot().textContent).toBe("Loading the buttons…");
        expect(panel()!.classList.contains("pending")).toBe(true);
        says({ type: "intelligence:embed-ready", revision: 1 });
        expect(panel()!.classList.contains("pending")).toBe(true); // its height is not known yet
        says({ type: "intelligence:embed-height", height: 60 });
        expect(panel()!.classList.contains("pending")).toBe(false);
        expect(slot().textContent).toBe("");
        expect(slot().classList.contains("settling")).toBe(true);
        await new Promise((r) => setTimeout(r, 450));
        expect(slot().classList.contains("settling")).toBe(false);
        const css = readFileSync(new URL("../mcpapp/review.html", import.meta.url), "utf8");
        expect(css).toContain(".embed-slot.settling > * { pointer-events: none; }");
      });

      test("loads its panel only once the card is near the screen, in a bot's chat alone", async () => {
        const seen: Array<{ near: (e: Array<{ isIntersecting: boolean }>) => void; opts: Record<string, unknown> }> = [];
        const real = Object.getOwnPropertyDescriptor(globalThis, "IntersectionObserver");
        Object.defineProperty(globalThis, "IntersectionObserver", { configurable: true, writable: true, value: class {
          constructor(near: (e: Array<{ isIntersecting: boolean }>) => void, opts: Record<string, unknown>) { seen.push({ near, opts }); }
          observe(): void {}
          disconnect(): void {}
        } });
        try {
          await show();
          expect(seen).toHaveLength(1);
          expect(seen[0]!.opts).toEqual({ rootMargin: "600px", scrollMargin: "600px" });
          expect(panel() === null).toBe(true);
          expect(slot().style.minHeight).toBe("60px");
          seen[0]!.near([{ isIntersecting: false }]);
          expect(panel() === null).toBe(true);
          seen[0]!.near([{ isIntersecting: true }]);
          expect(panel()?.src).toContain("compact=1");
          host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
          await env?.cleanup();
          await show({ name: "another-app", version: "1" });
          expect(seen).toHaveLength(1);
          expect(panel() === null).toBe(false);
          expect(slot().style.minHeight).toBe("");
        } finally {
          host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
          await env?.cleanup(); // it puts back the globals it found, this one among them
          env = undefined;
          host = undefined;
          if (real) Object.defineProperty(globalThis, "IntersectionObserver", real);
          else delete (globalThis as Record<string, unknown>).IntersectionObserver;
        }
      });

      test("says when the panel did not load, tries again, and does not offer to when its link ended", async () => {
        await show();
        says({ type: "intelligence:embed-unavailable", reason: "gone" });
        expect(panel() === null).toBe(true);
        expect(slot().querySelector("[role=alert]")?.textContent).toBe("The buttons have not loaded.");
        expect(slot().querySelector('[data-action="open"]') === null).toBe(false);
        click("retry-panel");
        expect(slot().textContent).toBe("Loading the buttons…");
        says({ type: "intelligence:embed-ready", revision: 1 });
        says({ type: "intelligence:embed-height", height: 60 });
        expect(panel()!.classList.contains("pending")).toBe(false);
        says({ type: "intelligence:embed-unavailable", reason: "link-expired" });
        expect(slot().textContent).toContain("The link for these buttons has ended.");
        expect(slot().querySelector('[data-action="retry-panel"]') === null).toBe(true);
        expect(slot().querySelector('[data-action="open"]') === null).toBe(false);
      });

      test("a slow panel loads on behind the notice, and its buttons take its place", async () => {
        const realTimeout = globalThis.setTimeout;
        let late: (() => void) | undefined;
        globalThis.setTimeout = ((fn: () => void, ms?: number) => {
          if (ms === 5_000) { late = fn; return 0; }
          return realTimeout(fn, ms);
        }) as typeof setTimeout;
        try {
          await show();
        } finally {
          globalThis.setTimeout = realTimeout;
        }
        const slow = panel();
        late!();
        expect(slot().textContent).toBe("The buttons have not loaded.Try againOpen in Intelligence");
        expect(panel() === slow).toBe(true);
        says({ type: "intelligence:embed-ready", revision: 1 });
        says({ type: "intelligence:embed-height", height: 60 });
        expect(slot().textContent).toBe("");
        expect(slow!.classList.contains("pending")).toBe(false);
        expect(slot().classList.contains("settling")).toBe(true);
      });

      test("Try again loads a panel that timed out once more", async () => {
        const realTimeout = globalThis.setTimeout;
        const late: Array<() => void> = [];
        globalThis.setTimeout = ((fn: () => void, ms?: number) => {
          if (ms === 5_000) { late.push(fn); return 0; }
          return realTimeout(fn, ms);
        }) as typeof setTimeout;
        try {
          await show();
          for (let tries = 1; tries <= 2; tries++) {
            const slow = panel();
            late.at(-1)!();
            expect(slot().textContent).toBe("The buttons have not loaded.Try againOpen in Intelligence");
            click("retry-panel");
            expect(slot().textContent).toBe("Loading the buttons…");
            expect(panel() === null || panel() === slow).toBe(false);
            expect(slot().querySelectorAll("iframe").length).toBe(1);
            expect(late.length).toBe(tries + 1); // the new load has its own time limit
          }
        } finally {
          globalThis.setTimeout = realTimeout;
        }
        says({ type: "intelligence:embed-ready", revision: 1 });
        says({ type: "intelligence:embed-height", height: 60 });
        expect(slot().textContent).toBe("");
        expect(panel()!.classList.contains("pending")).toBe(false);
      });

      test("a panel that keeps showing another version is given up, not loaded for ever", async () => {
        await show();
        for (let i = 0; i < 4; i++) {
          expect(panel() === null).toBe(false);
          says({ type: "intelligence:embed-ready", revision: 2 });
          await settle();
        }
        expect(panel() === null).toBe(true);
        expect(slot().textContent).toContain("The buttons have not loaded.");
      });

      test("the phone's keyboard does not shrink the text above it", async () => {
        const h = await show(chatHost, { viewportHeight: 915 });
        const high = (): string => document.documentElement.style.getPropertyValue("--whole-max-h");
        expect(high()).toBe("302px");
        h.deliver({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { viewportHeight: 520 } });
        expect(high()).toBe("302px");
        Object.defineProperty(env!.window, "innerWidth", { configurable: true, value: 915 }); // turned on its side
        h.deliver({ jsonrpc: "2.0", method: "ui/notifications/host-context-changed", params: { viewportHeight: 700 } });
        expect(high()).toBe("231px");
      });

      test("the whole request expands above the same panel", async () => {
        await show();
        const frame = panel();
        const toggle = document.querySelector<HTMLButtonElement>("[data-action=whole]")!;
        expect(toggle.textContent).toBe("Show the whole request");
        toggle.click();
        expect(document.querySelector("[data-whole]")?.classList.contains("expanded")).toBe(true);
        expect(panel() === frame).toBe(true);
        toggle.click();
        expect(panel() === frame).toBe(true);
      });
    });

    test("transient refreshStatus failures keep the approval card and warn only after three failures in a row", async () => {
      const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=tok1`;
      let failQuery = false;
      const h = start((sql) => {
        if (failQuery) return { isError: true, content: [{ type: "text", text: "network blip" }] };
        if (sql.includes("FROM workflow_prefills WHERE")) return { isError: false, structuredContent: { columns: [], rows: [] } };
        return sqlResult({
          id: PROPOSAL, operation: "run", summary: "Run docs build", input: "Build docs", host: "host-1", repo: "/w/app",
          asker_name: "Scout", workflow_name: "Docs", effective_status: "pending", revision: 1, dep_count: 0,
        });
      }, ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
      expect(document.querySelector(".error") === null).toBe(true);

      // 1st and 2nd failures in a row: keep the card and embed, no error shown.
      failQuery = true;
      for (let i = 0; i < 2; i++) {
        env!.window.document.dispatchEvent(new Event("visibilitychange") as never);
        await settle();
        expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
        expect(document.querySelector(".card-summary") === null).toBe(false);
        expect(document.querySelector(".error") === null).toBe(true);
      }
      // 3rd failure in a row: still keep the card and embed, and show the warning inline.
      env!.window.document.dispatchEvent(new Event("visibilitychange") as never);
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
      expect(document.querySelector(".card-summary") === null).toBe(false);
      expect(document.querySelector(".error")?.textContent).toContain("network blip");

      // A successful refresh clears the warning and resets the failure count.
      failQuery = false;
      env!.window.document.dispatchEvent(new Event("visibilitychange") as never);
      await settle();
      expect(document.querySelector(".error") === null).toBe(true);
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
    });

    test("embed decided, failed, changed emit intelligence/decision-result with version/ask; Not now emits none", async () => {
      const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1000.2000.sig`;
      const row = () => ({
        id: PROPOSAL, operation: "run", summary: "Run job", input: "Short prompt.",
        host: "host-1", repo: "/w/app", asker_name: "Scout", effective_status: "pending",
        workflow_name: "Docs", revision: 3, content_hash: "h3", dep_count: 0,
      });
      const h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row())), ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();

      const sendEmbed = (data: Record<string, unknown>) => {
        const frame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement;
        env!.window.dispatchEvent(new MessageEvent("message", {
          origin: ORIGIN, source: frame.contentWindow as unknown as Window, data,
        }) as never);
      };
      const results = () => h.sent.filter((m) => m.method === "intelligence/decision-result").map((m) => m.params);

      // Failed and decided emit reject/confirm with revision.
      sendEmbed({ type: "intelligence:embed-failed", proposalId: PROPOSAL });
      await settle();
      expect(results()).toEqual([{ outcome: "reject", targetKind: "proposal", targetId: PROPOSAL, targetVersion: "3" }]);

      sendEmbed({ type: "intelligence:embed-decided", proposalId: PROPOSAL, decision: "approve" });
      await settle();
      expect(results()).toEqual([
        { outcome: "reject", targetKind: "proposal", targetId: PROPOSAL, targetVersion: "3" },
        { outcome: "confirm", targetKind: "proposal", targetId: PROPOSAL, targetVersion: "3" },
      ]);

      // Not now must NOT emit a decision-result (and collapses the embed).
      sendEmbed({ type: "intelligence:embed-not-now" });
      await settle();
      expect(results()).toHaveLength(2);

      // Fresh mount to verify embed-changed emits reject with revision.
      host?.deliver({ jsonrpc: "2.0", id: 998, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();
      env = undefined;
      host = undefined;
      const hChanged = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row())), ORIGIN, {}, chatHost);
      await settle();
      hChanged.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      const changedFrame = document.querySelector("iframe.embed-frame") as HTMLIFrameElement;
      env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: changedFrame.contentWindow as unknown as Window,
        data: { type: "intelligence:embed-changed" },
      }) as never);
      await settle();
      expect(hChanged.sent.filter((m) => m.method === "intelligence/decision-result").map((m) => m.params)).toEqual([
        { outcome: "reject", targetKind: "proposal", targetId: PROPOSAL, targetVersion: "3" },
      ]);
    });

    test("a sign-off asking for secrets frames the compact panel and says how many", async () => {
      const embed = `${ORIGIN}/embed/signoffs/${RUN}?ask=77&token=v1.1.1000.2000.sig`;
      const h = start(() => sqlResult({
        id: RUN, title: "Deploy release", workflow_name: "Factory Task", step_title: "Sign-off",
        status: "waiting", ask_event_id: 77, ask_text: "Ready?", secrets_pending: 2,
      }), ORIGIN, {}, chatHost);
      await settle();
      const deliver = (embedURL: string): void => h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: RUN, askEventId: 77, signoffURL: `${ORIGIN}/workflow-runs/${RUN}`, embedURL } } });
      deliver(embed);
      await settle();
      expect(text()).toContain("Also asks for 2 secrets.");
      expect(new URL((document.querySelector("iframe.embed-frame") as HTMLIFrameElement).src).searchParams.get("compact")).toBe("1");
      deliver("");
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(text()).toContain("open in Intelligence so secrets are not dismissed");
    });

    for (const secrets of [0, 2]) {
      test(`a sign-off with ${secrets} secrets that was put off opens again as a clean panel`, async () => {
        const h = start(() => sqlResult({
          id: RUN, title: "Deploy release", workflow_name: "Factory Task", step_title: "Sign-off",
          status: "waiting", ask_event_id: 77, ask_text: "Ready?", secrets_pending: secrets,
        }), ORIGIN, {}, chatHost);
        await settle();
        h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: {
          id: RUN, askEventId: 77, signoffURL: `${ORIGIN}/workflow-runs/${RUN}`, embedURL: `${ORIGIN}/embed/signoffs/${RUN}?ask=77&token=v1.1.1000.2000.sig` } } });
        await settle();
        const frame = (): HTMLIFrameElement | null => document.querySelector<HTMLIFrameElement>("iframe.embed-frame");
        const says = (data: Record<string, unknown>): void => {
          env!.window.dispatchEvent(new MessageEvent("message", { origin: ORIGIN, source: frame()!.contentWindow as unknown as Window, data }) as never);
        };
        const activity = () => h.sent.filter((m) => m.method === "intelligence/panel-activity").at(-1)?.params;
        for (const dirty of ["none", "draft"]) {
          const before = frame();
          expect(before === null).toBe(false);
          says({ type: "intelligence:embed-ready" });
          says({ type: "intelligence:embed-activity", busy: false, dirty });
          await settle();
          expect(frame() === before).toBe(true); // it stays until the panel says so, after the reader's second tap
          says({ type: "intelligence:embed-not-now" });
          await settle();
          expect(frame() === null).toBe(true);
          expect(text()).toContain("Left for later");
          document.querySelector<HTMLButtonElement>('[data-action="reopen"]')!.click();
          await settle();
          expect(frame() === null || frame() === before).toBe(false);
          expect(activity()?.dirty).toBe(false);
        }
      });
    }

    test("signoff and schedule decision-result include askEventId and version_us", async () => {
      const signoffEmbed = `${ORIGIN}/embed/signoffs/${RUN}?ask=77&token=v1.1.1000.2000.sig`;
      const h1 = start(() => sqlResult({
        id: RUN, title: "Deploy release", workflow_name: "Factory Task", step_title: "Sign-off",
        status: "parked_signoff", ask_event_id: 77, ask_text: "Ready?", secrets_pending: 0,
      }), ORIGIN, {}, chatHost);
      await settle();
      h1.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: RUN, askEventId: 77, signoffURL: `${ORIGIN}/workflow-runs/${RUN}`, embedURL: signoffEmbed } } });
      await settle();
      const f1 = document.querySelector("iframe.embed-frame") as HTMLIFrameElement;
      env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: f1.contentWindow as unknown as Window,
        data: { type: "intelligence:embed-decided", runId: RUN, decision: "approve" },
      }) as never);
      await settle();
      expect(h1.sent.filter((m) => m.method === "intelligence/decision-result").map((m) => m.params)).toEqual([
        { outcome: "confirm", targetKind: "signoff", targetId: RUN, targetVersion: "77" },
      ]);
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();
      env = undefined;
      host = undefined;

      const schedId = "33333333-4444-4555-8666-777777777777";
      const schedEmbed = `${ORIGIN}/embed/workflow-schedules/${schedId}?token=v1.1.1000.2000.sig`;
      const h2 = start(() => sqlResult({
        id: schedId, name: "Nightly", workflow_name: "Docs", status: "pending_approval",
        version_us: "1766145600123456", cadence_kind: "cron", cron_expr: "0 7 * * *", timezone: "UTC",
      }), ORIGIN, {}, chatHost);
      await settle();
      h2.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: schedId, scheduleURL: `${ORIGIN}/workflow-schedules/${schedId}`, embedURL: schedEmbed } } });
      await settle();
      const f2 = document.querySelector("iframe.embed-frame") as HTMLIFrameElement;
      env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: f2.contentWindow as unknown as Window,
        data: { type: "intelligence:embed-decided", scheduleId: schedId, decision: "approve" },
      }) as never);
      await settle();
      expect(h2.sent.filter((m) => m.method === "intelligence/decision-result").map((m) => m.params)).toEqual([
        { outcome: "confirm", targetKind: "schedule", targetId: schedId, targetVersion: "1766145600123456" },
      ]);
    });

    test("compact cards show primary bot advice, self-request note, or no-advice note without changing buttons", async () => {
      const embedURL = `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=tok1`;
      let adviceVerdict = "approve";
      let adviceBot = "Chief of Staff";
      let adviceReason = "The seedlings <b>need water</b> today.";
      let fromPrimary = false;
      const h = start((sql) => {
        if (sql.includes("FROM workflow_prefills WHERE")) return { isError: false, structuredContent: { columns: [], rows: [] } };
        return sqlResult({
          id: PROPOSAL, operation: "run", summary: "Refresh nursery inventory", input: "Run inventory sync", host: "host-1", repo: "/w/app",
          asker_name: "Gardener", workflow_name: "Nursery", effective_status: "pending", revision: 1, dep_count: 0,
          advice_bot_name: adviceBot, advice_verdict: adviceVerdict, advice_reason: adviceReason, from_primary_bot: fromPrimary,
        });
      }, ORIGIN, {}, chatHost);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      const adv = document.querySelector("[data-advice]") as HTMLElement | null;
      expect(adv).not.toBeNull();
      expect(adv?.dataset.adviceVerdict).toBe("approve");
      expect(adv?.textContent).toBe("Chief of Staff: Approve. The seedlings <b>need water</b> today.");
      // Untrusted HTML in reason must NOT be parsed as DOM nodes (plain text only).
      expect(adv?.querySelector("b") === null).toBe(true);
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);

      // When advice is cleared on refresh (e.g. proposal edited), the card falls back to "No advice yet."
      adviceVerdict = "";
      adviceBot = "";
      adviceReason = "";
      env!.window.document.dispatchEvent(new Event("visibilitychange") as never);
      await settle();
      const pendingAdv = document.querySelector("[data-advice]") as HTMLElement | null;
      expect(pendingAdv?.hasAttribute("data-advice-pending")).toBe(true);
      expect(pendingAdv?.textContent).toBe("No advice yet.");
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();

      // Primary bot's own request shows self-request note.
      fromPrimary = true;
      const h2 = start((sql) => {
        if (sql.includes("FROM workflow_prefills WHERE")) return { isError: false, structuredContent: { columns: [], rows: [] } };
        return sqlResult({
          id: PROPOSAL, operation: "run", summary: "Chief's own run", input: "Do work", host: "host-1", repo: "/w/app",
          asker_name: "Chief of Staff", workflow_name: "Nursery", effective_status: "pending", revision: 1, dep_count: 0,
          advice_bot_name: "", advice_verdict: "", advice_reason: "", from_primary_bot: true,
        });
      }, ORIGIN, {}, chatHost);
      await settle();
      h2.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      const selfAdv = document.querySelector("[data-advice]") as HTMLElement | null;
      expect(selfAdv?.hasAttribute("data-advice-self")).toBe(true);
      expect(selfAdv?.textContent).toBe("Own request — no separate advice.");
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();

      // Advice on a request that changes the primary bot itself says "<Bot>, about itself: ..."
      const h3 = start((sql) => {
        if (sql.includes("FROM workflow_prefills WHERE")) return { isError: false, structuredContent: { columns: [], rows: [] } };
        return sqlResult({
          id: PROPOSAL, operation: "bot_update", summary: "Let Chief chat while a goal runs", workflow_name: "Chief of Staff",
          asker_name: "Gardener", effective_status: "pending", revision: 1,
          advice_bot_name: "Chief of Staff", advice_verdict: "approve", advice_reason: "Lets me answer chat during goals.",
          advice_about_self: true, from_primary_bot: false,
        });
      }, ORIGIN, {}, chatHost);
      await settle();
      h3.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL } } });
      await settle();
      const aboutAdv = document.querySelector("[data-advice]") as HTMLElement | null;
      expect(aboutAdv?.textContent).toBe("Chief of Staff, about itself: Approve. Lets me answer chat during goals.");
    });
  });

  describe("a change to several bots", () => {
    const chatHost = { name: "inline-demo", version: "1" };
    const MAPLE = "11111111-2222-4333-8444-555555555556";
    const CLOVER = "11111111-2222-4333-8444-555555555557";
    const member = (proposalId: string, botName: string, over: Record<string, unknown> = {}) => ({
      proposalId, revision: 1, botId: "", botSlug: botName.toLowerCase(), botName, botEmoji: "", summary: "Move the garden bots", reason: "Owner asked",
      adviceBotName: "", adviceVerdict: "", adviceReason: "", adviceAboutSelf: false, fromPrimaryBot: false, ...over,
    });
    const legacy = { key: "legacyPrompt", label: "Legacy prompt", effect: "Uses the new instructions.", old: "true", new: "false", ownerOnly: true };
    const request = (over: Record<string, unknown> = {}) => ({
      id: PROPOSAL, operation: "bot_update", summary: "Move the garden bots", reason: "Owner asked", revision: 1, content_hash: "h1", effective_status: "pending",
      created_at: "2026-12-24T01:00:00Z", asker_kind: "agent", pa_asker_name: "Bot prompt rollout", asker_name: "Bot prompt rollout", asker_verified: true, asker_run_id: "", asker_host: "host-1",
      workflow_name: "Fern", bot_slug: "fern", bot_name: "Fern", bot_effects: [legacy],
      group_members: [member(PROPOSAL, "Fern"), member(MAPLE, "Maple"), member(CLOVER, "Clover")], ...over,
    });
    type Decide = (method: string, params: Record<string, unknown>) => { result?: unknown; error?: { code: number; message: string } } | undefined;
    async function show(row: () => Record<string, unknown>, hostInfo = chatHost, onMethod?: Decide): Promise<void> {
      const h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row())), ORIGIN, {}, hostInfo, onMethod);
      await settle();
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: { _meta: hostInfo === chatHost ? { "intelligence/review": { embedURL: `${ORIGIN}/embed/bot-groups/${PROPOSAL}?token=b1.demo` } } : {}, structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}`, embedURL: `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=v1.1.1000.2000.sig` } } });
      await settle();
    }
    const card = (): string => {
      const clone = document.getElementById("app")!.cloneNode(true) as HTMLElement;
      clone.querySelectorAll("details").forEach((d) => d.remove());
      return clone.textContent ?? "";
    };
    const button = (name: string): HTMLButtonElement | undefined => [...document.querySelectorAll("button")].find((b) => b.textContent === name);
    test("a sibling joins before the first details read returns", async () => {
      const late = delayedRead();
      const members = [member(PROPOSAL, "Fern"), member(MAPLE, "Maple")];
      const h = start((sql) => sql.includes("proposal-details") ? late.promise : { structuredContent: { columns: [], rows: [] } }, ORIGIN, {}, chatHost);
      const deliver = (path: string) => h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
        _meta: { "intelligence/review": { embedURL: ORIGIN + "/embed/" + path + "/" + PROPOSAL + "?token=b1.demo" } },
        structuredContent: { id: PROPOSAL, approvalURL: ORIGIN + "/workflow-proposals/" + PROPOSAL },
      } });
      await settle();
      deliver("workflow-proposals");
      await settle();
      late.resolve(sqlResult(request({ group_members: members })));
      await settle();
      expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
      expect(h.sent.filter((m) => m.params?.renew)).toHaveLength(1);
      deliver("bot-groups");
      await settle();
      expect(document.querySelectorAll(".group-bot-row")).toHaveLength(2);
      const frame = document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
      expect(frame.src).toContain("/bot-groups/");
      for (const data of [{ type: "intelligence:embed-ready", members: members.map((m) => m.proposalId + ":1") }, { type: "intelligence:embed-height", height: 80 }]) {
        env!.window.dispatchEvent(new MessageEvent("message", { origin: ORIGIN, source: frame.contentWindow, data }) as never);
      }
      expect(frame.classList.contains("pending")).toBe(false);
    });

    test("a full read that changes a sibling revision retires the ready group panel", async () => {
      let revision = 1;
      await show(() => request({ group_members: [member(PROPOSAL, "Fern"), member(MAPLE, "Maple", { revision })] }));
      const frame = document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
      env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: frame.contentWindow,
        data: { type: "intelligence:embed-ready", members: [PROPOSAL + ":1", MAPLE + ":1"] },
      }) as never);
      revision++;
      host!.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
        _meta: { "intelligence/review": { embedURL: ORIGIN + "/embed/bot-groups/" + PROPOSAL + "?token=b1.demo" } },
        structuredContent: { id: PROPOSAL, approvalURL: ORIGIN + "/workflow-proposals/" + PROPOSAL },
      } });
      await settle();
      expect(frame.isConnected).toBe(false);
      expect(host!.sent.filter((m) => m.params?.renew)).toHaveLength(1);
    });

    test("a group has one signed panel and the card has no decision buttons", async () => {
      await show(() => request());
      expect(document.querySelector("iframe.embed-frame")?.getAttribute("src")).toContain("/embed/bot-groups/");
      expect(document.querySelector("[data-action=group-approve]") === null).toBe(true);
      expect(document.querySelectorAll(".group-bot-row")).toHaveLength(3);
    });

    test("a group without browser proof keeps its read-only panel, while changed membership renews it", async () => {
      await show(() => request());
      const frame = document.querySelector<HTMLIFrameElement>("iframe.embed-frame")!;
      const says = (data: Record<string, unknown>) => env!.window.dispatchEvent(new MessageEvent("message", {
        origin: ORIGIN, source: frame.contentWindow as unknown as Window, data,
      }) as never);
      const renewals = () => host!.sent.filter((m) => m.method === "intelligence/panel-activity" && m.params?.renew);
      says({ type: "intelligence:embed-ready", needsProof: true });
      says({ type: "intelligence:embed-height", height: 100 });
      expect(renewals()).toHaveLength(0);
      expect(frame.isConnected).toBe(true);
      expect(frame.classList.contains("pending")).toBe(false);
      says({ type: "intelligence:embed-ready", members: [] });
      expect(renewals()).toHaveLength(1);
      expect(frame.isConnected).toBe(false);
    });

    test("an applied change offers Undo in its panel, but not one to a routine, which has none", async () => {
      // Undo is in the shared review panel of one proposal, framed only while the card can undo it.
      const applied = { effective_status: "applied", decided_at: "2026-01-02T00:00:00Z", group_members: [], bot_effects: [], before_doc: { name: "Fern" } };
      const shown = async (row: Record<string, unknown>): Promise<void> => {
        const h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? { isError: false, structuredContent: { columns: [], rows: [] } } : sqlResult(row)), ORIGIN, { "intelligence/review": { compact: true } });
        await settle();
        h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
          _meta: { "intelligence/review": { embedURL: `${ORIGIN}/embed/workflow-proposals/${PROPOSAL}?token=b1.demo` } },
          structuredContent: { id: PROPOSAL, approvalURL: `${ORIGIN}/workflow-proposals/${PROPOSAL}` },
        } });
        await settle();
      };
      await shown(request({ ...applied, proposed_doc: { name: "Fern", status: "paused" } }));
      expect(document.querySelector("iframe")).not.toBeNull();
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();
      await shown(request({ ...applied, proposed_doc: { name: "Fern", routine: { name: "Water" } } }));
      expect(document.querySelector("iframe")).toBeNull();
    });

    test("every setting's old and new value is on the card at once", async () => {
      const turns = { key: "maxTurns", label: "Turns at once", effect: "", old: "1 (default)", new: "3", ownerOnly: false };
      await show(() => request({ bot_effects: [legacy, turns] }));
      expect([...document.querySelectorAll(".bot-effect-item")].map((x) => x.textContent)).toEqual(["Uses the new instructions.Legacy prompt: true → false", "Turns at once: 1 (default) → 3"]);
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
    });

    test("reasons and filer's words that differ are said for each bot; shared ones once", async () => {
      await show(() => request({
        reason: "Request B", summary: "Water Fern less",
        group_members: [member(PROPOSAL, "Fern", { reason: "Request B", summary: "Water Fern less" }), member(MAPLE, "Maple", { reason: "Request A", summary: "Water Maple less" }), member(CLOVER, "Clover", { reason: "", summary: "Water Maple less" })],
      }));
      const lists = [...document.querySelectorAll("[data-whole] .per-bot")].map((ul) => [...ul.querySelectorAll("li")].map((li) => li.textContent));
      expect(lists).toEqual([
        ["Fern: Request B", "Maple: Request A", "Clover: no reason given"],
        ["Fern, Maple, each by its own name: Water Fern less", "Clover: Water Maple less"], // Clover's are about another bot
      ]);
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();

      await show(() => request());
      expect(document.querySelector("[data-whole] .per-bot") === null).toBe(true);
      expect(document.querySelector("[data-whole]")?.textContent?.split("Owner asked").length).toBe(2);
    });

    test("a file's change is a line diff, and one too large to show offers no Approve", async () => {
      const lines = (n: number, change: (i: number) => string): string => Array.from({ length: n }, (_, i) => change(i)).join("\n");
      const file = (before: string, after: string) => ({ key: "file:SKILL.md", label: 'File "SKILL.md"', effect: "Changes a file in the bot's own workspace.", old: before, new: after, ownerOnly: false });
      const small = file(lines(60, (i) => `Line ${i}: morning`), lines(60, (i) => (i === 41 ? "Line 41: night" : `Line ${i}: morning`)));
      const huge = file(lines(700, (i) => `a${i}`), lines(700, (i) => `b${i}`));

      await show(() => request({ bot_effects: [small] }));
      expect(card()).toContain("1 line added, 1 line removed");
      expect(document.querySelector("[data-effect-diff]")?.textContent).toBe("  …\n  Line 39: morning\n  Line 40: morning\n- Line 41: morning\n+ Line 41: night\n  Line 42: morning\n  Line 43: morning\n  …");
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);

      for (const group_members of [request().group_members, []]) { // a group, and one bot
        host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
        await env?.cleanup();
        await show(() => request({ bot_effects: [legacy, huge], group_members }));
        expect(card()).toContain("too large to show here");
        expect(document.querySelector('[data-action="group-approve"]') === null).toBe(true);
        expect(document.querySelector("iframe.embed-frame") === null).toBe(true);
        expect(document.querySelector('.embed-slot [data-action="open"]')?.textContent).toBe("Open in Intelligence");
      }
    });

    test("in another app the card says its Approve is for one bot, and shows the whole change", async () => {
      await show(() => request({ bot_effects: [{ ...legacy, key: "role", label: "Role", old: "Waters the beds.", new: "Waters the beds.\nNotes the weather." }] }), { name: "another-app", version: "1" });
      expect(document.querySelector("iframe.embed-frame") === null).toBe(false);
      expect(document.querySelector("[data-one-bot]")?.textContent).toBe("The same change waits for 2 more bots (Maple, Clover). This card decides Fern only: open it in Intelligence to decide them together.");
      expect(text()).not.toContain("3: Fern");
      expect(document.querySelector("[data-effect-diff]")?.textContent).toBe("  Waters the beds.\n+ Notes the weather.");
    });

    test("a run the filer only names is marked claimed, in the chat and in another app", async () => {
      const claimed = { asker_kind: "claimed", asker_verified: false, asker_run_id: RUN, pa_asker_name: "Run: Upgrade garden bots", asker_name: "An agent" };
      await show(() => request(claimed));
      expect(card()).toContain("Run: Upgrade garden bots (claimed) wants to change 3 bots.");
      host?.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
      await env?.cleanup();
      await show(() => request(claimed), { name: "another-app", version: "1" });
      expect(text()).toContain("Run: Upgrade garden bots (claimed — not verified)");
    });
  });
});

// One rule for every reason to replace a panel (lib/panel_gate.ts): what the reader changed is never
// replaced without them seeing it. The card is told only whether the panel holds changes.
describe("replacing a panel the reader may have changed", () => {
  const MAPLE = "11111111-2222-4333-8444-555555555556";
  const CLOVER = "11111111-2222-4333-8444-555555555557";
  const LATER = Math.floor(Date.now() / 1000) + 86_400;
  const REASONS = ["new address", "new revision", "new group members", "new lead", "renewal", "lookup error", "card gone"] as const;
  const STATES = { untouched: "none", "changed tick": "choices", "unfocused typed text": "draft", "password or secret": "draft" } as const;
  type State = keyof typeof STATES;
  const empty = { isError: false, structuredContent: { columns: [], rows: [] } };

  const row = (id: string, members: Array<[string, number]>, revision = 1) => ({
    id, operation: "bot_update", summary: "Water the beds", effective_status: "pending", revision, content_hash: "h" + revision, workflow_name: "Fern", bot_name: "Fern",
    bot_effects: [{ key: "role", label: "Role", effect: "", old: "a", new: "b", ownerOnly: false }],
    group_members: members.map(([proposalId, rev]) => ({ proposalId, revision: rev, botId: "", botSlug: proposalId.slice(-1), botName: proposalId.slice(-1), summary: "", reason: "" })),
  });

  interface Shown {
    h: Host;
    frame: () => HTMLIFrameElement | null;
    said: Array<Record<string, unknown>>;
    says: (data: Record<string, unknown>) => void;
    deliver: (id: string, path: string, query: string) => Promise<void>;
    reads: { current: Record<string, unknown> | "error" };
    original: HTMLIFrameElement;
  }

  async function open(members: Array<[string, number]>, exp = LATER): Promise<Shown> {
    const reads: Shown["reads"] = { current: row(PROPOSAL, members) };
    const h = start((sql) => {
      if (sql.includes("FROM workflow_prefills WHERE")) return empty;
      return reads.current === "error" ? { isError: true, content: [{ type: "text", text: "connection reset" }] } : sqlResult(reads.current);
    }, ORIGIN, {}, { name: "inline-demo", version: "1" });
    await settle();
    const deliver = async (id: string, path: string, query: string): Promise<void> => {
      h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
        _meta: { "intelligence/review": { embedURL: `${ORIGIN}/embed/${path}/${id}?${query}` } },
        structuredContent: { id, approvalURL: `${ORIGIN}/workflow-proposals/${id}` },
      } });
      await settle();
    };
    const group = members.length > 1;
    await deliver(PROPOSAL, group ? "bot-groups" : "workflow-proposals", `token=b1.1.1.${exp}.first${group ? "&version=one" : ""}`);
    const frame = (): HTMLIFrameElement | null => document.querySelector<HTMLIFrameElement>("iframe.embed-frame");
    const original = frame()!;
    const said: Shown["said"] = [];
    const inside = { postMessage: (msg: Record<string, unknown>) => said.push(msg) };
    Object.defineProperty(original, "contentWindow", { configurable: true, value: inside });
    const says = (data: Record<string, unknown>): void => {
      env!.window.dispatchEvent(new MessageEvent("message", { origin: ORIGIN, source: inside as unknown as Window, data }) as never);
    };
    says({ type: "intelligence:embed-ready", revision: 1, ...(group ? { members: members.map((m) => m.join(":")) } : {}) });
    says({ type: "intelligence:embed-height", height: 90 });
    return { h, frame, said, says, deliver, reads, original };
  }
  const change = (c: Shown, dirty: string): void => c.says({ type: "intelligence:embed-activity", busy: false, dirty });
  const holds = (c: Shown) => c.said.filter((m) => m.type === "intelligence:embed-hold");
  const pair: Array<[string, number]> = [[PROPOSAL, 1], [MAPLE, 1]];

  // happen makes the reason come true, as the host and the card's own reads bring it.
  async function happen(c: Shown, reason: (typeof REASONS)[number]): Promise<void> {
    switch (reason) {
      case "new address":
        return c.deliver(PROPOSAL, "bot-groups", `token=b1.1.1.${LATER}.second&version=one`);
      case "new revision":
        c.reads.current = row(PROPOSAL, [[PROPOSAL, 2]], 2);
        return c.deliver(PROPOSAL, "workflow-proposals", `token=b1.1.1.${LATER}.second`);
      case "new group members":
        c.reads.current = row(PROPOSAL, [...pair, [CLOVER, 1]]);
        return c.deliver(PROPOSAL, "bot-groups", `token=b1.1.1.${LATER}.second&version=two`);
      case "new lead":
        c.reads.current = row(CLOVER, [...pair, [CLOVER, 1]]);
        return c.deliver(CLOVER, "bot-groups", `token=b1.1.1.${LATER}.second&version=two`);
      case "lookup error":
        c.reads.current = "error";
        return c.deliver(PROPOSAL, "bot-groups", `token=b1.1.1.${LATER}.second&version=one`);
      case "card gone":
        c.h.deliver({ jsonrpc: "2.0", method: "intelligence/request-gone", params: {} });
        return settle();
    }
  }

  // The 12-minute renewal happens inside the panel, by the same rule.
  async function renewalCase(state: State): Promise<void> {
    env = installDom({
      url: `${ORIGIN}/embed/signoffs/${RUN}?token=b1.demo`,
      html: `<body><div id="embed" data-bots data-kind="signoff" data-version="same"><p id="err" role="alert"></p>
        <form id="reply-form" method="dialog" data-post="/embed/form/x"><input type="checkbox" name="selected" value="a" checked>
          <textarea name="text"></textarea><input type="password" name="password"><button type="submit" name="once" disabled>Send</button></form></div></body>`,
    });
    Object.defineProperty(window.location, "ancestorOrigins", { value: ["null", window.location.origin] });
    const went: string[] = [];
    Object.defineProperty(window.location, "replace", { value: (url: string) => { went.push(url); } });
    Object.defineProperty(window, "parent", { value: { postMessage: () => {} } });
    loadTSModule("mcp_embed.ts");
    await new Promise((r) => setTimeout(r, 420));
    const tick = document.querySelector<HTMLInputElement>("[name=selected]")!;
    const text = document.querySelector("textarea")!;
    const password = document.querySelector<HTMLInputElement>("[name=password]")!;
    const input = (el: HTMLElement): unknown => el.dispatchEvent(new Event("input", { bubbles: true }));
    if (state === "changed tick") { tick.checked = false; input(tick); }
    if (state === "unfocused typed text") { text.value = "Tomorrow"; input(text); }
    if (state === "password or secret") { password.value = "garden-example"; input(password); }
    const now = Date.now;
    Date.now = () => now() + 13 * 60_000;
    document.dispatchEvent(new Event("visibilitychange"));
    Date.now = now;
    expect(password.value).toBe("");
    expect(went.join()).not.toContain("garden-example");
    expect(document.querySelector<HTMLButtonElement>("[name=once]")!.disabled).toBe(true);
    if (STATES[state] === "draft") {
      expect(went).toEqual([]);
      expect(password.disabled).toBe(true);
      expect(text.value).toBe(state === "unfocused typed text" ? "Tomorrow" : "");
      expect(document.getElementById("err")!.textContent).toContain("expired");
      expect(document.querySelector('[data-action="restart"]') === null).toBe(false);
      return;
    }
    expect(went).toHaveLength(1);
    const to = new URL(went[0]!);
    expect(to.searchParams.has("changed")).toBe(false);
    expect(new URLSearchParams(to.hash.slice(1)).getAll("selected")).toEqual(state === "changed tick" ? [] : ["a"]);
    expect(new URLSearchParams(to.hash.slice(1)).get("version")).toBe("same");
  }

  for (const reason of REASONS) {
    for (const state of Object.keys(STATES) as State[]) {
      test(`${reason}, ${state}`, async () => {
        if (reason === "renewal") return renewalCase(state);
        const c = await open(reason === "new revision" ? [[PROPOSAL, 1]] : pair, reason === "new address" ? 2_000 : LATER);
        if (STATES[state] !== "none") change(c, STATES[state]);
        await happen(c, reason);
        const newRequest = ["new revision", "new group members", "new lead"].includes(reason);

        if (reason === "lookup error") {
          expect(c.frame() === c.original).toBe(true);
          expect(c.said.filter((m) => m.type !== "intelligence:embed-theme")).toEqual([]);
          return;
        }
        if (state === "untouched") {
          expect(c.original.isConnected).toBe(false);
          expect(holds(c)).toEqual([]);
          if (reason === "card gone") {
            expect(c.frame() === null).toBe(true);
            expect(text()).toContain("No longer available");
          } else {
            expect(new URL(c.frame()!.src).searchParams.get("token")).toContain("second");
            expect(new URL(c.frame()!.src).searchParams.has("changed")).toBe(newRequest);
          }
          return;
        }
        expect(c.frame() === c.original).toBe(true); // in its place, whatever happened
        if (reason === "new address" && state === "changed tick") {
          expect(holds(c)).toEqual([]);
          const renew = c.said.find((m) => m.type === "intelligence:embed-renew")!;
          expect(String(renew.url)).toContain("second");
          return;
        }
        expect(c.said.some((m) => m.type === "intelligence:embed-renew")).toBe(false);
        expect(holds(c)).toHaveLength(1);
        const hold = holds(c)[0]!;
        expect(hold.allowReload).toBe(reason !== "card gone");
        expect(String(hold.message)).toMatch({
          "new address": /expired/, "new revision": /request changed/, "new group members": /bots in this group changed.*choices start again/,
          "new lead": /bots in this group changed.*choices start again/, "card gone": /gone/,
        }[reason]);
        if (reason === "card gone") return;
        // Only the reader's own press loads what is there now.
        c.says({ type: "intelligence:embed-restart" });
        await settle();
        expect(c.original.isConnected).toBe(false);
        const fresh = new URL(c.frame()!.src);
        expect(fresh.searchParams.get("token")).toContain("second");
        expect(fresh.searchParams.has("changed")).toBe(newRequest);
        expect(fresh.hash).toBe("");
      });
    }
  }

  test("Scenario 1: a new group lead never rechecks an excluded bot", async () => {
    const c = await open(pair);
    change(c, "choices"); // the first bot was unchecked
    await happen(c, "new lead");
    expect(c.frame() === c.original).toBe(true);
    expect(String(holds(c)[0]?.message)).toContain("choices start again");
    // another address for the same group is no reason to say it twice, nor to load anything
    await c.deliver(CLOVER, "bot-groups", `token=b1.1.1.${LATER}.third&version=two`);
    expect(c.frame() === c.original).toBe(true);
    expect(holds(c)).toHaveLength(1);
    c.says({ type: "intelligence:embed-restart" });
    await settle();
    expect(c.frame()!.src).toContain(`/embed/bot-groups/${CLOVER}`);
    expect(c.frame()!.src).toContain("changed=1");
  });

  test("Scenario 2: the 24-hour address keeps a reply in place and carries a choice", async () => {
    const typed = await open([[PROPOSAL, 1]], 2_000);
    change(typed, "draft");
    await typed.deliver(PROPOSAL, "workflow-proposals", `token=b1.1.1.${LATER}.second`);
    expect(typed.frame() === typed.original).toBe(true);
    expect(holds(typed)).toHaveLength(1);
    typed.h.deliver({ jsonrpc: "2.0", id: 999, method: "ui/resource-teardown", params: {} });
    await env!.cleanup();
    const ticked = await open(pair, 2_000);
    change(ticked, "choices");
    await happen(ticked, "new address");
    expect(ticked.frame() === ticked.original).toBe(true);
    expect(ticked.said.filter((m) => m.type === "intelligence:embed-renew")).toHaveLength(1);
  });

  test("Scenario 3: a late roster event for the revision already shown changes nothing", async () => {
    const c = await open([[PROPOSAL, 1]]);
    c.reads.current = row(PROPOSAL, [[PROPOSAL, 2]], 2);
    env!.window.document.dispatchEvent(new Event("visibilitychange") as never); // the card's own read is first
    await settle();
    const second = c.frame()!;
    expect(second).not.toBe(c.original);
    const heard: Array<Record<string, unknown>> = [];
    const inside = { postMessage: (msg: Record<string, unknown>) => heard.push(msg) };
    Object.defineProperty(second, "contentWindow", { configurable: true, value: inside });
    for (const data of [{ type: "intelligence:embed-ready", revision: 2 }, { type: "intelligence:embed-activity", busy: false, dirty: "draft" }]) {
      env!.window.dispatchEvent(new MessageEvent("message", { origin: ORIGIN, source: inside as unknown as Window, data }) as never);
    }
    await c.deliver(PROPOSAL, "workflow-proposals", `token=b1.1.1.${LATER}.second`);
    expect(c.frame() === second).toBe(true);
    expect(heard.filter((m) => m.type !== "intelligence:embed-theme")).toEqual([]);
  });

  test("Scenario 4: a draft stays through a failed read and the recovery after it", async () => {
    const c = await open([[PROPOSAL, 1]]);
    change(c, "draft");
    c.reads.current = "error";
    await c.deliver(PROPOSAL, "workflow-proposals", `token=b1.1.1.${LATER}.second`);
    expect(c.frame() === c.original).toBe(true);
    c.reads.current = row(PROPOSAL, [[PROPOSAL, 1]]);
    await c.deliver(PROPOSAL, "workflow-proposals", `token=b1.1.1.${LATER}.third`);
    expect(c.frame() === c.original).toBe(true);
    expect(holds(c)).toEqual([]);
  });

  test("a group whose read failed is read whole again, and then shows its new members", async () => {
    const c = await open(pair);
    c.reads.current = "error";
    await c.deliver(PROPOSAL, "bot-groups", `token=b1.1.1.${LATER}.second&version=two`);
    expect(c.frame() === c.original).toBe(true);
    c.reads.current = row(PROPOSAL, [...pair, [CLOVER, 1]]);
    env!.window.document.dispatchEvent(new Event("visibilitychange") as never); // the next status read
    await settle();
    expect(c.original.isConnected).toBe(false);
    expect(c.frame()!.src).toContain("second");
    expect(c.frame()!.src).toContain("changed=1");
  });

  test("a panel that comes back from a refused press, once the card has another request, does not stay", async () => {
    const c = await open(pair);
    change(c, "draft");
    await happen(c, "new lead"); // the panel is sending already: it does not take the hold
    expect(holds(c)).toHaveLength(1);
    c.says({ type: "intelligence:embed-activity", busy: false, dirty: "none" });
    c.says({ type: "intelligence:embed-ready", needsProof: true });
    await settle();
    expect(c.original.isConnected).toBe(false);
    expect(c.frame()!.src).toContain("second");
  });

  // refusable opens a card of any kind, and refuses a press in its panel as the server's page does.
  async function refusable(kind: "signoffs" | "agent-tokens" | "workflow-schedules" | "workflow-proposals" | "bot-groups") {
    const id = kind === "signoffs" ? RUN : PROPOSAL;
    const read: { row: Record<string, unknown> } = { row: {
      signoffs: { id, title: "Water the beds", workflow_name: "Garden", step_title: "Sign-off", status: "waiting", ask_event_id: 77, ask_text: "Ready?", secrets_pending: 0 },
      "agent-tokens": { request: { id, effective_status: "pending", requested_scope: "all", requested_actions: ["approve", "launch"], requested_ttl_seconds: 3600 }, workflows: [] },
      "workflow-schedules": { id, name: "Morning", status: "pending_approval", version_us: "5", workflow_name: "Garden", input: "Water" },
      "workflow-proposals": row(PROPOSAL, [[PROPOSAL, 1]]),
      "bot-groups": row(PROPOSAL, pair),
    }[kind] };
    const h = start((sql) => (sql.includes("FROM workflow_prefills WHERE") ? empty : sqlResult(read.row)), ORIGIN, {}, { name: "inline-demo", version: "1" });
    await settle();
    const link = { signoffs: "signoffURL", "agent-tokens": "agentTokenURL", "workflow-schedules": "scheduleURL", "workflow-proposals": "approvalURL", "bot-groups": "approvalURL" }[kind];
    h.deliver({ jsonrpc: "2.0", method: "ui/notifications/tool-result", params: {
      _meta: { "intelligence/review": { embedURL: `${ORIGIN}/embed/${kind}/${id}?token=b1.1.1.${LATER}.first&ask=77&version=one` } },
      structuredContent: { id, askEventId: 77, [link]: `${ORIGIN}/workflow-runs/${id}` },
    } });
    await settle();
    const frame = (): HTMLIFrameElement | null => document.querySelector<HTMLIFrameElement>("iframe.embed-frame");
    const original = frame()!;
    const said: Array<Record<string, unknown>> = [];
    const inside = { postMessage: (msg: Record<string, unknown>) => said.push(msg) };
    Object.defineProperty(original, "contentWindow", { configurable: true, value: inside });
    const says = (data: Record<string, unknown>): void => {
      env!.window.dispatchEvent(new MessageEvent("message", { origin: ORIGIN, source: inside as unknown as Window, data }) as never);
    };
    says({ type: "intelligence:embed-ready", needsProof: true });
    says({ type: "intelligence:embed-height", height: 90 });
    const refuse = async (dirty: string): Promise<void> => {
      says({ type: "intelligence:embed-activity", busy: true, dirty }); // sending
      says({ type: "intelligence:embed-changed" });
      await settle();
    };
    return { h, read, frame, original, refuse, says, holds: () => said.filter((m) => m.type === "intelligence:embed-hold") };
  }

  for (const [kind, dirty] of [["signoffs", "draft"], ["agent-tokens", "choices"], ["workflow-schedules", "draft"], ["workflow-proposals", "draft"], ["bot-groups", "choices"]] as const) {
    test(`a refused press in a changed panel stays until the reader reviews again: ${kind}`, async () => {
      const c = await refusable(kind);
      await c.refuse(dirty);
      expect(c.frame() === c.original).toBe(true);
      expect(c.original.classList.contains("pending")).toBe(false);
      expect(c.holds()).toEqual([{ type: "intelligence:embed-hold", message: "Nothing was recorded. What you typed or chose was not kept.", allowReload: true, reload: "Review again" }]);
      c.says({ type: "intelligence:embed-restart" });
      await settle();
      expect(c.original.isConnected).toBe(false);
      expect(c.frame()!.src).toContain("first");
      expect(c.frame()!.src).not.toContain("changed=1"); // the request is as it was
    });

    test(`a refused press in an untouched panel reads the request again, and says so: ${kind}`, async () => {
      const c = await refusable(kind);
      await c.refuse("none");
      expect(c.original.isConnected).toBe(false);
      expect(c.holds()).toEqual([]);
      expect(text()).toContain("review it again before");
    });
  }

  test("a refused press on a request that changed waits longer after Review again", async () => {
    const c = await refusable("workflow-proposals");
    c.read.row = row(PROPOSAL, [[PROPOSAL, 2]], 2);
    await c.refuse("draft");
    expect(c.frame() === c.original).toBe(true);
    const said = c.holds().at(-1)!;
    expect(String(said.message)).toMatch(/^Nothing was recorded. What you typed or chose was not kept. This request changed/);
    expect(String(said.message)).not.toContain("Copy");
    expect(said.reload).toBe("Review again");
    c.says({ type: "intelligence:embed-restart" });
    await settle();
    expect(c.frame()!.src).toContain("changed=1");
  });

  test("a refused press on a request that no longer waits offers nothing to press", async () => {
    const c = await refusable("signoffs");
    c.read.row = { ...c.read.row, status: "running", ask_event_id: null };
    await c.refuse("draft");
    expect(c.frame() === c.original).toBe(true);
    expect(String(c.holds().at(-1)!.message)).toMatch(/^Nothing was recorded.*no longer waits/);
    expect(c.holds().at(-1)!.allowReload).toBe(false);
  });

  test("a panel held while it loads again is shown", async () => {
    const c = await open(pair);
    change(c, "choices");
    c.says({ type: "intelligence:embed-renewing" });
    expect(c.original.classList.contains("pending")).toBe(true);
    c.says({ type: "intelligence:embed-ready", members: [`${PROPOSAL}:1`, `${MAPLE}:2`] });
    expect(holds(c)).toHaveLength(1);
    expect(c.original.classList.contains("pending")).toBe(false);
  });

  test("an address that ends while the reader is in an untouched field waits for them to leave it", async () => {
    const c = await open(pair, 2_000);
    c.says({ type: "intelligence:embed-activity", busy: true, dirty: "none" });
    await happen(c, "new address");
    expect(c.frame() === c.original).toBe(true);
    c.says({ type: "intelligence:embed-activity", busy: false, dirty: "none" });
    await settle();
    expect(c.frame()!.src).toContain("second");
  });

  test("the reader's own decision takes the held panel's place", async () => {
    const c = await open([[PROPOSAL, 1]]);
    change(c, "draft");
    c.reads.current = { ...row(PROPOSAL, [[PROPOSAL, 1]]), effective_status: "applied" };
    env!.window.document.dispatchEvent(new Event("visibilitychange") as never); // the read beats the panel's answer
    await settle();
    expect(c.frame() === c.original).toBe(true);
    c.says({ type: "intelligence:embed-activity", busy: false, dirty: "none" });
    c.says({ type: "intelligence:embed-decided", decision: "approve" });
    await settle();
    expect(c.original.isConnected).toBe(false);
    expect(text()).toContain("Approved");
  });
});

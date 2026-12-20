import { afterEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, type DomEnv } from "./testutil/dom.ts";

// These tests run mcp_app.ts (the ui://intelligence/review MCP App) against a fake MCP Apps host:
// the app's window.parent records what the app posts and answers the way a host would.

const PROPOSAL = "11111111-2222-4333-8444-555555555555";
const RUN = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee";
const PREFILL = "99999999-8888-4777-8666-555555555555";
const SCHEDULE = "33333333-4444-4555-8666-777777777777";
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

function start(answer: (sql: string) => unknown, embedOrigin = ""): Host {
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
      if (msg.method === "ui/initialize") {
        result = {
          protocolVersion: "2026-01-26",
          hostInfo: { name: "fake-host", version: "1" },
          hostCapabilities: { openLinks: {}, serverTools: {} },
          hostContext: { theme: "dark", styles: { variables: { "--background": "#101010", "--primary": "#5b8def", "bad name": "x" } } },
        };
      } else if (msg.method === "tools/call") {
        const sql = String((msg.params?.arguments as Record<string, unknown>)?.query ?? "");
        h.queries.push(sql);
        result = h.answer(sql);
      }
      queueMicrotask(() => h.deliver({ jsonrpc: "2.0", id: msg.id, result }));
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
      if (sql.includes("workflow_prefills")) {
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
    expect(document.querySelector("textarea.chat-input")).toBe(draft);
    expect(draft.value).toBe("half-typed");
    expect(text()).not.toContain("Small and safe");
    click("open-run");
    await settle();
    expect(h.sent.filter((m) => m.method === "ui/open-link").at(-1)?.params?.url).toBe(`${ORIGIN}/workflow-runs/${RUN}`);
    // Only the read-only query tool is ever called.
    for (const m of h.sent.filter((m) => m.method === "tools/call")) expect(m.params?.name).toBe("query");
  });

  test("a prefill on a waiting ask shows the question and the drafted reply", async () => {
    const h = start((sql) => {
      if (sql.includes("workflow_prefills")) {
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
    expect(document.querySelector("#app img")).toBeNull();
    expect(document.querySelector("#app script")).toBeNull();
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
    expect(frame).not.toBeNull();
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
    expect(document.querySelector("iframe.embed-frame")).toBeNull();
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
    expect(frame).not.toBeNull();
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
      expect(document.querySelector("iframe.embed-frame")).toBeNull();
    }
  });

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
    expect(frame).not.toBeNull();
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
    expect(document.querySelector("iframe.embed-frame")).toBeNull();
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
      expect(document.querySelector("iframe.embed-frame")).toBeNull();
      expect(text()).toContain("daily at 02:00");
      expect(text()).toContain("Approve it in Intelligence");
    }
  });
});

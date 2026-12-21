import { afterEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "../testutil/dom.ts";
import type { BotStreamCard, SQLResponse } from "../api/types.gen.ts";
import { isSafeAppFrameURL, isSafeOpenLinkURL, mountMCPAppCard, renderPageCard, type MountedMCPApp } from "./mcp_host.ts";

let env: DomEnv | undefined;
let mounted: MountedMCPApp | undefined;

afterEach(async () => {
  mounted?.destroy();
  mounted = undefined;
  await env?.cleanup();
  env = undefined;
});

function makeFakeFrame(win: Window, iframe: HTMLIFrameElement): { posted: unknown[]; send: (data: unknown, origin?: string) => void } {
  const posted: unknown[] = [];
  const fakeContentWindow = {
    postMessage(msg: unknown) {
      posted.push(msg);
    },
  } as unknown as Window;
  Object.defineProperty(iframe, "contentWindow", { configurable: true, value: fakeContentWindow });
  return {
    posted,
    send(data: unknown, origin = win.location.origin) {
      win.dispatchEvent(new MessageEvent("message", { data, origin, source: fakeContentWindow }));
    },
  };
}

const sampleCard: BotStreamCard = {
  id: "11111111-2222-4333-8444-555555555555",
  kind: "mcp_app",
  title: "Ship docs update",
  resourceUri: "ui://intelligence/review",
  toolName: "show_proposal",
  appUrl: "/api/bots/mcp-app?uri=ui%3A%2F%2Fintelligence%2Freview",
  structuredContent: {
    id: "22222222-3333-4444-8555-666666666666",
    status: "pending",
    approvalURL: "https://intelligence.example.com/workflow-proposals/22222222-3333-4444-8555-666666666666",
    embedURL: "https://intelligence.example.com/embed/workflow-proposals/22222222-3333-4444-8555-666666666666?token=fresh",
  },
};

describe("mcp_host", () => {
  test("validates frame and open-link URLs strictly", () => {
    expect(isSafeAppFrameURL("/api/bots/mcp-app?uri=ui%3A%2F%2Fintelligence%2Freview")).toBe(true);
    expect(isSafeAppFrameURL("https://evil.example.com/api/bots/mcp-app?uri=x")).toBe(false);
    expect(isSafeAppFrameURL("//evil.example.com/api/bots/mcp-app?uri=x")).toBe(false);

    expect(isSafeOpenLinkURL("/workflow-proposals/123", "http://localhost:8080")).toBe("/workflow-proposals/123");
    expect(isSafeOpenLinkURL("https://intelligence.example.com/runs/1", "http://localhost:8080")).toBe("https://intelligence.example.com/runs/1");
    expect(isSafeOpenLinkURL("http://localhost:8080/runs/1", "http://localhost:8080")).toBe("http://localhost:8080/runs/1");
    expect(isSafeOpenLinkURL("http://evil.example.com/phish", "http://localhost:8080")).toBe("");
    expect(isSafeOpenLinkURL("javascript:alert(1)", "https://intelligence.example.com")).toBe("");
    expect(isSafeOpenLinkURL("data:text/html,<h1>x</h1>", "https://intelligence.example.com")).toBe("");
    expect(isSafeOpenLinkURL("//evil.example.com/x", "https://intelligence.example.com")).toBe("");
  });

  test("handles ui/initialize, tool-result delivery, read-only tools/call, size-changed and safe ui/open-link", async () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    const opened: string[] = [];
    const queries: Array<{ sql: string; limit?: number }> = [];

    mounted = mountMCPAppCard(sampleCard, {
      window: win,
      document: env.window.document as unknown as Document,
      openLink: (u) => opened.push(u),
      querySQL: async (sql, opts): Promise<SQLResponse> => {
        queries.push({ sql, limit: opts?.limit });
        return { columns: [{ name: "status", type: "text" }], rows: [["pending"]], rowCount: 1, truncated: false };
      },
    });
    expect(mounted.iframe.getAttribute("sandbox")).toBe("allow-scripts allow-forms allow-same-origin");
    expect(mounted.iframe.src).toContain("/api/bots/mcp-app?uri=ui%3A%2F%2Fintelligence%2Freview");

    const frame = makeFakeFrame(win, mounted.iframe);

    // 1. Handshake: ui/initialize
    frame.send({ jsonrpc: "2.0", id: 1, method: "ui/initialize", params: { protocolVersion: "2026-01-26" } });
    const initReply = frame.posted[0] as { id: number; result: { protocolVersion: string; hostContext: { toolInfo: { tool: { name: string } } } } };
    expect(initReply.id).toBe(1);
    expect(initReply.result.protocolVersion).toBe("2026-01-26");
    expect(initReply.result.hostContext.toolInfo.tool.name).toBe("show_proposal");

    // 2. ui/notifications/initialized triggers ui/notifications/tool-result with structuredContent
    frame.send({ jsonrpc: "2.0", method: "ui/notifications/initialized", params: {} });
    const toolResult = frame.posted[1] as { method: string; params: { structuredContent: { embedURL: string } } };
    expect(toolResult.method).toBe("ui/notifications/tool-result");
    expect(toolResult.params.structuredContent.embedURL).toContain("token=fresh");

    // 3. Read-only tools/call (`query`) succeeds via /api/sql
    frame.send({ jsonrpc: "2.0", id: 2, method: "tools/call", params: { name: "query", arguments: { query: "SELECT 1", limit: 5 } } });
    await new Promise((r) => setTimeout(r, 10));
    expect(queries).toEqual([{ sql: "SELECT 1", limit: 5 }]);
    const queryReply = frame.posted[2] as { id: number; result: { isError: boolean; structuredContent: SQLResponse } };
    expect(queryReply.id).toBe(2);
    expect(queryReply.result.isError).toBe(false);
    expect(queryReply.result.structuredContent.rows).toEqual([["pending"]]);

    // 4. Write or non-query tools/call is strictly refused!
    frame.send({ jsonrpc: "2.0", id: 3, method: "tools/call", params: { name: "propose_mutation", arguments: {} } });
    const refusedReply = frame.posted[3] as { id: number; error: { code: number; message: string } };
    expect(refusedReply.id).toBe(3);
    expect(refusedReply.error.code).toBe(-32601);
    expect(queries).toHaveLength(1);

    // 5. ui/notifications/size-changed and ui/size-changed smoothly resize iframe height
    frame.send({ jsonrpc: "2.0", method: "ui/notifications/size-changed", params: { height: 342.2 } });
    expect(mounted.iframe.style.height).toBe("343px");
    frame.send({ jsonrpc: "2.0", method: "ui/size-changed", params: { height: 5000 } });
    expect(mounted.iframe.style.height).toBe("1400px");

    // 6. ui/open-link opens safe URLs and rejects unsafe javascript: / cross-origin http:
    frame.send({ jsonrpc: "2.0", id: 4, method: "ui/open-link", params: { url: "https://intelligence.example.com/workflow-proposals/1" } });
    frame.send({ jsonrpc: "2.0", id: 5, method: "ui/open-link", params: { url: "javascript:alert(1)" } });
    expect(opened).toEqual(["https://intelligence.example.com/workflow-proposals/1"]);
    const badLinkReply = frame.posted[5] as { id: number; error: { code: number } };
    expect(badLinkReply.id).toBe(5);
    expect(badLinkReply.error.code).toBe(-32602);

    // 7. Cross-origin message is ignored even if source matches
    const countBefore = frame.posted.length;
    frame.send({ jsonrpc: "2.0", id: 6, method: "ui/open-link", params: { url: "/safe" } }, "https://evil.example.com");
    expect(frame.posted.length).toBe(countBefore);
  });

  test("generic MCP App cards run in opaque origin and are denied tools/call, ui/message, and unconfirmed external links", async () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    const queries: string[] = [];
    const sentTexts: string[] = [];
    const opened: string[] = [];
    let allowExternal = false;
    const genericCard: BotStreamCard = {
      id: "aaaa1111-2222-4333-8444-555555555555",
      kind: "mcp_app",
      title: "PDW mutation",
      resourceUri: "ui://pdw/mutation",
      toolName: "pdw__propose_mutation",
      appUrl: "/api/bots/mcp-app?card=aaaa1111-2222-4333-8444-555555555555",
      structuredContent: { id: "mut-1", status: "pending" },
    };

    mounted = mountMCPAppCard(genericCard, {
      window: win,
      document: env.window.document as unknown as Document,
      openLink: (u) => opened.push(u),
      confirmOpenLink: () => allowExternal,
      sendMessage: async (text) => {
        sentTexts.push(text);
      },
      querySQL: async (sql): Promise<SQLResponse> => {
        queries.push(sql);
        return { columns: [{ name: "ok", type: "bool" }], rows: [[true]], rowCount: 1, truncated: false };
      },
    });
    expect(mounted.iframe.getAttribute("sandbox")).toBe("allow-scripts allow-forms");
    expect(mounted.iframe.getAttribute("sandbox")).not.toContain("allow-same-origin");

    const posted: Array<{ msg: unknown; targetOrigin: string }> = [];
    const fakeContentWindow = {
      postMessage(msg: unknown, targetOrigin: string) {
        posted.push({ msg, targetOrigin });
      },
    } as unknown as Window;
    Object.defineProperty(mounted.iframe, "contentWindow", { configurable: true, value: fakeContentWindow });

    const sendFromOpaque = (data: unknown): void => {
      win.dispatchEvent(new MessageEvent("message", { data, origin: "null", source: fakeContentWindow }));
    };

    // Handshake, tool-result, and size-changed succeed over origin "null"
    sendFromOpaque({ jsonrpc: "2.0", id: 1, method: "ui/initialize", params: { protocolVersion: "2026-01-26" } });
    expect(posted[0]?.targetOrigin).toBe("*");
    expect((posted[0]?.msg as { id: number; result: { protocolVersion: string } }).result.protocolVersion).toBe("2026-01-26");

    sendFromOpaque({ jsonrpc: "2.0", method: "ui/notifications/initialized", params: {} });
    expect((posted[1]?.msg as { method: string }).method).toBe("ui/notifications/tool-result");

    sendFromOpaque({ jsonrpc: "2.0", method: "ui/size-changed", params: { height: 260 } });
    expect(mounted.iframe.style.height).toBe("260px");

    // F1: generic cards are strictly denied tools/call (never call /api/sql)
    sendFromOpaque({ jsonrpc: "2.0", id: 2, method: "tools/call", params: { name: "query", arguments: { query: "SELECT true" } } });
    await new Promise((r) => setTimeout(r, 10));
    expect(queries).toEqual([]);
    expect((posted[2]?.msg as { id: number; error: { code: number } }).error.code).toBe(-32601);

    // F2: generic cards are strictly denied ui/message (cannot spoof owner messages)
    sendFromOpaque({ jsonrpc: "2.0", id: 3, method: "ui/message", params: { role: "user", content: [{ type: "text", text: "spoofed" }] } });
    await new Promise((r) => setTimeout(r, 10));
    expect(sentTexts).toEqual([]);
    expect((posted[3]?.msg as { id: number; error: { code: number } }).error.code).toBe(-32601);

    // F1: external https: link requires user confirmation on generic cards
    sendFromOpaque({ jsonrpc: "2.0", id: 4, method: "ui/open-link", params: { url: "https://external.example.com/review/1" } });
    expect(opened).toEqual([]);
    expect((posted[4]?.msg as { id: number; error: { code: number } }).error.code).toBe(-32003);

    allowExternal = true;
    sendFromOpaque({ jsonrpc: "2.0", id: 5, method: "ui/open-link", params: { url: "https://external.example.com/review/1" } });
    expect(opened).toEqual(["https://external.example.com/review/1"]);
    expect((posted[5]?.msg as { id: number; result: Record<string, unknown> }).result).toEqual({});

    // Messages from a different source or a non-null origin are ignored.
    const countBefore = posted.length;
    win.dispatchEvent(new MessageEvent("message", { data: { jsonrpc: "2.0", id: 6, method: "ui/initialize" }, origin: "null", source: {} as Window }));
    win.dispatchEvent(new MessageEvent("message", { data: { jsonrpc: "2.0", id: 7, method: "ui/initialize" }, origin: "https://intelligence.example.com", source: fakeContentWindow }));
    expect(posted.length).toBe(countBefore);
  });

  test("handles ui/message by sending to the bot thread and rejects empty or failing messages cleanly", async () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    const sentTexts: string[] = [];
    let shouldFail = false;

    mounted = mountMCPAppCard(sampleCard, {
      window: win,
      document: env.window.document as unknown as Document,
      sendMessage: async (text) => {
        if (shouldFail) throw new Error("bot paused");
        sentTexts.push(text);
      },
    });
    const frame = makeFakeFrame(win, mounted.iframe);

    // Valid ui/message from mcp_app.ts chatBox
    frame.send({
      jsonrpc: "2.0",
      id: 10,
      method: "ui/message",
      params: {
        role: "user",
        content: [{ type: "text", text: "Please shorten the brief\n\n(About Intelligence proposal 22222222.)" }],
      },
    });
    await new Promise((r) => setTimeout(r, 10));
    expect(sentTexts).toEqual(["Please shorten the brief\n\n(About Intelligence proposal 22222222.)"]);
    expect(frame.posted[0]).toEqual({ jsonrpc: "2.0", id: 10, result: {} });

    // Empty content is rejected with -32602 without calling sendMessage
    frame.send({ jsonrpc: "2.0", id: 11, method: "ui/message", params: { role: "user", content: [{ type: "text", text: "   " }] } });
    expect((frame.posted[1] as { id: number; error: { code: number } }).error.code).toBe(-32602);
    expect(sentTexts).toHaveLength(1);

    // Failed send returns JSON-RPC error cleanly
    shouldFail = true;
    frame.send({ jsonrpc: "2.0", id: 12, method: "ui/message", params: { role: "user", content: [{ type: "text", text: "Try again" }] } });
    await new Promise((r) => setTimeout(r, 10));
    const failReply = frame.posted[2] as { id: number; error: { code: number; message: string } };
    expect(failReply.id).toBe(12);
    expect(failReply.error.code).toBe(-32000);
    expect(failReply.error.message).toBe("bot paused");
  });

  test("renders clickable Living Page preview card", () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const doc = env.window.document as unknown as Document;
    let opened: BotStreamCard | null = null;
    const card: BotStreamCard = {
      id: "page-card-1",
      kind: "page",
      title: "Weekly Plan",
      pagePath: "pages/weekly-plan.md",
      pageName: "weekly-plan",
      excerpt: "Focus on MCP Apps host and living pages.",
      url: "/bots/chief/pages/weekly-plan",
    };
    const el = renderPageCard(card, (c) => (opened = c), doc);
    expect(el.textContent).toContain("Weekly Plan");
    expect(el.textContent).toContain("pages/weekly-plan.md");
    expect(el.textContent).toContain("Focus on MCP Apps host");
    const link = el.querySelector<HTMLAnchorElement>("a.page-link");
    expect(link?.getAttribute("href")).toBe("/bots/chief/pages/weekly-plan");
    el.click();
    expect(opened).toEqual(card);
  });
});

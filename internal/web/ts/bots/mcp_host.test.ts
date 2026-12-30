import { afterEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "../testutil/dom.ts";
import type { BotStreamCard } from "../api/types.gen.ts";
import { currentHostTheme, isSafeAppFrameURL, isSafeOpenLinkURL, mountMCPAppCard, type MountedMCPApp } from "./mcp_host.ts";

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
    send(data: unknown, origin = "null") {
      win.dispatchEvent(new MessageEvent("message", { data, origin, source: fakeContentWindow }));
    },
  };
}

const sampleCard: BotStreamCard = {
  id: "11111111-2222-4333-8444-555555555555",
  server: "intelligence",
  resourceUri: "ui://intelligence/review",
  toolName: "show_proposal",
  appUrl: "/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview",
  structuredContent: {
    id: "22222222-3333-4444-8555-666666666666",
    status: "pending",
    approvalURL: "https://intelligence.example.com/workflow-proposals/22222222-3333-4444-8555-666666666666",
    embedURL: "https://intelligence.example.com/embed/workflow-proposals/22222222-3333-4444-8555-666666666666?token=fresh",
  },
};

describe("a question's place on the screen", () => {
  const show = (card = sampleCard) => {
    env = installDom({ html: `<html><body><main></main></body></html>`, url: "https://intelligence.example.com/bots" });
    const win = env.window as unknown as Window;
    mounted = mountMCPAppCard(card, { window: win, document: env.window.document as unknown as Document });
    env.window.document.querySelector("main")!.append(mounted.element as never);
    const { posted, send } = makeFakeFrame(win, mounted.iframe);
    let top = 0;
    let reads = 0;
    mounted.iframe.getBoundingClientRect = () => { reads++; return { left: 0, top, width: 300, height: 200 } as DOMRect; };
    const say = (method: string, params: Record<string, unknown>): void => send({ jsonrpc: "2.0", method, params });
    say("ui/notifications/initialized", {});
    return {
      posted, say, reads: () => reads, iframe: mounted.iframe,
      watch: (on = true) => say("intelligence/watch-place", { on }),
      set: (next: number) => { top = next; },
      at: async (next: number) => { top = next; await frames(); },
    };
  };
  const frames = (ms = 60): Promise<void> => new Promise((resolve) => setTimeout(resolve, ms));
  const about = (posted: unknown[]): unknown[] => posted.filter((m) => /moved|checked/.test((m as { method?: string }).method ?? ""))
    .map((m) => { const { method, params } = m as { method: string; params: unknown }; return [method.replace("intelligence/", ""), params]; });
  const moved = (hidden = false): unknown => ["moved", { hidden }];

  test("the card hears of each move, whatever caused it, while it asks to and is in view", async () => {
    const { posted, watch, at, reads } = show();
    await at(-10);
    expect(about(posted)).toEqual([]); // no card asked yet
    let seen: (on: boolean) => void = () => {};
    let ended = 0;
    globalThis.IntersectionObserver = class { // cleanup puts the real one back
      constructor(cb: IntersectionObserverCallback) {
        seen = (on) => cb([{ isIntersecting: on } as IntersectionObserverEntry], this as unknown as IntersectionObserver);
      }
      observe(): void {}
      disconnect(): void { ended++; }
    } as unknown as typeof IntersectionObserver;
    watch();
    await at(-10);
    expect(about(posted)).toEqual([]);
    await at(-50); // no scroll, no resize: a picture above it came
    await at(0);
    expect(about(posted)).toEqual([moved(), moved()]);
    seen(false);
    await at(-500);
    expect(about(posted)).toHaveLength(2);
    seen(true);
    await frames();
    expect(about(posted)).toHaveLength(3); // it came back elsewhere
    expect(ended).toBe(0);
    watch(false); // its panel is gone
    expect(ended).toBe(1);
    await frames();
    const before = reads();
    await at(-90);
    expect(reads()).toBe(before);
    expect(about(posted)).toHaveLength(3);
  });

  test("a hidden pane or page is not read, and coming back counts as a move", async () => {
    const { posted, watch, at, iframe, reads } = show();
    watch();
    await at(0);
    const main = document.querySelector("main")!;
    const styled = window.getComputedStyle.bind(window);
    window.getComputedStyle = ((el: Element) => (main.dataset.hidden && el === iframe ? { visibility: "hidden" } : styled(el))) as typeof window.getComputedStyle;
    const hide: ((on: boolean) => void)[] = [
      (on) => { if (on) main.dataset.hidden = "1"; else delete main.dataset.hidden; },
      (on) => Object.defineProperty(document, "hidden", { configurable: true, get: () => on }),
    ];
    for (const set of hide) {
      const told = about(posted).length;
      set(true);
      await frames();
      expect(about(posted).slice(told)).toEqual([moved(true)]);
      const before = reads();
      await at(-40);
      expect(reads()).toBe(before);
      set(false);
      await frames(320);
      expect(about(posted).slice(told)).toEqual([moved(true), moved()]);
    }
  });

  test("asked about a press, it reads the place at once and tells a move first", async () => {
    const { posted, watch, set, say } = show();
    const check = (press: string): void => say("intelligence/check-place", { press });
    check("before"); // it watches nothing, so it cannot say
    expect(about(posted)).toEqual([]);
    watch();
    check("one");
    set(-50); // and no frame was drawn since
    check("two");
    expect(about(posted)).toEqual([["place-checked", { press: "one" }], moved(), ["place-checked", { press: "two" }]]);
  });

  test("another app's card is not watched", async () => {
    const { posted, watch, at } = show({ ...sampleCard, server: "example" });
    watch();
    await at(-50);
    expect(about(posted)).toEqual([]);
  });
});

describe("mcp_host", () => {
  test("validates frame and open-link URLs strictly", () => {
    expect(isSafeAppFrameURL("/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview")).toBe(true);
    expect(isSafeAppFrameURL("/api/bots/mcp-app?uri=ui%3A%2F%2Fintelligence%2Freview")).toBe(false);
    expect(isSafeAppFrameURL("https://evil.example.com/api/bots/mcp/resource?server=x&uri=y")).toBe(false);
    expect(isSafeAppFrameURL("//evil.example.com/api/bots/mcp/resource?server=x&uri=y")).toBe(false);

    expect(isSafeOpenLinkURL("/workflow-proposals/123", "http://localhost:8080")).toBe("/workflow-proposals/123");
    expect(isSafeOpenLinkURL("https://intelligence.example.com/runs/1", "http://localhost:8080")).toBe("https://intelligence.example.com/runs/1");
    expect(isSafeOpenLinkURL("http://localhost:8080/runs/1", "http://localhost:8080")).toBe("http://localhost:8080/runs/1");
    expect(isSafeOpenLinkURL("http://evil.example.com/phish", "http://localhost:8080")).toBe("");
    expect(isSafeOpenLinkURL("javascript:alert(1)", "https://intelligence.example.com")).toBe("");
    expect(isSafeOpenLinkURL("data:text/html,<h1>x</h1>", "https://intelligence.example.com")).toBe("");
    expect(isSafeOpenLinkURL("//evil.example.com/x", "https://intelligence.example.com")).toBe("");
  });

  test("a path stays on its origin, and no link holds a control character", () => {
    for (const base of ["", "https://intelligence.example.com"]) {
      for (const path of ["/workflow-runs/1?view=diff&x=a%09b#review", "/", "/bots/chief/pages/a b"]) {
        expect(isSafeOpenLinkURL(path, base)).toBe(path);
      }
      for (const url of ["/\t/other.example.com/x", "/\t\\other.example.com/x", "/a\tb", "/a\u0001b", "/a\u007fb", "/\\other.example.com/x",
        "//other.example.com/x", "/\n/other.example.com/x", "https://other.exam\tple.com/x"]) {
        expect(isSafeOpenLinkURL(url, base)).toBe("");
      }
      // at either end too, where spaces alone are trimmed
      for (const link of ["/workflow-runs/1", "https://intelligence.example.com/runs/1"]) {
        expect(isSafeOpenLinkURL(` ${link} `, base)).toBe(link);
        for (const code of [...Array(0x20).keys(), 0x7f]) {
          const c = String.fromCharCode(code);
          for (const url of [c + link, link + c, ` ${c}${link}`, `${link}${c} `]) {
            expect([code, isSafeOpenLinkURL(url, base)]).toEqual([code, ""]);
          }
        }
      }
    }
  });

  test("handles ui/initialize, tool-result delivery, read-only tools/call, size-changed and safe ui/open-link", async () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    const opened: string[] = [];
    const calls: unknown[] = [];

    mounted = mountMCPAppCard(sampleCard, {
      window: win,
      document: env.window.document as unknown as Document,
      openLink: (u) => opened.push(u),
      callServerTool: async (...call) => {
        calls.push(call);
        if (call[2].query === "SELECT 2") throw new Error("only the review card's own reads are allowed");
        return { isError: false, structuredContent: { rows: [["pending"]] } };
      },
    });
    expect(mounted.iframe.getAttribute("sandbox")).toBe("allow-scripts allow-forms");
    expect(mounted.iframe.src).toContain("/api/bots/mcp/resource?server=intelligence&uri=ui%3A%2F%2Fintelligence%2Freview");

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

    // 3. A query goes to the server, which runs the card's own reads and refuses any other
    frame.send({ jsonrpc: "2.0", id: 2, method: "tools/call", params: { name: "query", arguments: { query: "SELECT 1", limit: 5 } } });
    await new Promise((r) => setTimeout(r, 10));
    expect(calls).toEqual([["intelligence", "query", { query: "SELECT 1" }]]);
    const queryReply = frame.posted[2] as { id: number; result: { isError: boolean; structuredContent: { rows: unknown[][] } } };
    expect(queryReply.id).toBe(2);
    expect(queryReply.result.isError).toBe(false);
    expect(queryReply.result.structuredContent.rows).toEqual([["pending"]]);

    // 4. Write or non-query tools/call is strictly refused!
    frame.send({ jsonrpc: "2.0", id: 3, method: "tools/call", params: { name: "propose_mutation", arguments: {} } });
    const refusedReply = frame.posted[3] as { id: number; error: { code: number; message: string } };
    expect(refusedReply.id).toBe(3);
    expect(refusedReply.error.code).toBe(-32601);
    expect(calls).toHaveLength(1);

    // 5. ui/notifications/size-changed and ui/size-changed smoothly resize iframe height
    frame.send({ jsonrpc: "2.0", method: "ui/notifications/size-changed", params: { height: 342.2 } });
    expect(mounted.iframe.style.height).toBe("343px");
    frame.send({ jsonrpc: "2.0", method: "ui/size-changed", params: { height: 5000 } });
    expect(mounted.iframe.style.height).toBe("1400px");

    // 6. ui/open-link opens safe URLs and rejects unsafe javascript: / cross-origin http:
    frame.send({ jsonrpc: "2.0", id: 4, method: "ui/open-link", params: { url: "https://intelligence.example.com/workflow-proposals/22222222-3333-4444-8555-666666666666" } });
    frame.send({ jsonrpc: "2.0", id: 5, method: "ui/open-link", params: { url: "javascript:alert(1)" } });
    expect(opened).toEqual(["https://intelligence.example.com/workflow-proposals/22222222-3333-4444-8555-666666666666"]);
    const unsafeReply = frame.posted[5] as { id: number; error: { code: number } };
    expect(unsafeReply.id).toBe(5);
    expect(unsafeReply.error.code).toBe(-32602);

    // 7. The server's refusal of another statement is the card's answer
    frame.send({ jsonrpc: "2.0", id: 6, method: "tools/call", params: { name: "query", arguments: { query: "SELECT 2" } } });
    await new Promise((r) => setTimeout(r, 10));
    expect(frame.posted.at(-1)).toEqual({ jsonrpc: "2.0", id: 6, result: { isError: true, content: [{ type: "text", text: "only the review card's own reads are allowed" }] } });
  });

  test("a query is posted to the card tools route, never to /api/sql", async () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    const posts: string[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      posts.push(`${init?.method} ${url} ${init?.body}`);
      return new Response(JSON.stringify({ isError: false }), { status: 200, headers: { "Content-Type": "application/json" } });
    }) as typeof fetch;
    mounted = mountMCPAppCard(sampleCard, { window: win, document: env.window.document as unknown as Document });
    const frame = makeFakeFrame(win, mounted.iframe);
    frame.send({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name: "query", arguments: { query: "SELECT 1", sql: "SELECT 3" } } });
    await new Promise((r) => setTimeout(r, 10));
    expect(posts).toEqual([`POST /api/bots/mcp/tools/call {"server":"intelligence","name":"query","arguments":{"query":"SELECT 1"}}`]);
  });

  test("another MCP App runs in an opaque-origin sandbox, has its tools/call answered by the page alone, blocks ui/message, and confirms external links", async () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    const opened: string[] = [];
    const toolCalls: Array<{ server: string; name: string; args: Record<string, unknown> }> = [];
    let allowExternal = false;
    let asked = 0;

    const pdwCard: BotStreamCard = {
      id: "33333333-4444-4555-8666-777777777777",
      server: "pdw",
      resourceUri: "ui://pdw/mutation",
      toolName: "propose_mutation",
      appUrl: "/api/bots/mcp/resource?server=pdw&uri=ui%3A%2F%2Fpdw%2Fmutation",
      structuredContent: { mutationId: "mut-1" },
    };

    mounted = mountMCPAppCard(pdwCard, {
      window: win,
      document: env.window.document as unknown as Document,
      openLink: (u) => opened.push(u),
      confirmOpenLink: () => {
        asked++;
        return allowExternal;
      },
      callServerTool: async (server, name, args) => {
        toolCalls.push({ server, name, args });
        return { isError: false, structuredContent: { status: "pending" } };
      },
    });
    expect(mounted.iframe.getAttribute("sandbox")).toBe("allow-scripts allow-forms");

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

    sendFromOpaque({ jsonrpc: "2.0", id: 1, method: "ui/initialize", params: { protocolVersion: "2026-01-26" } });
    expect(posted[0]?.targetOrigin).toBe("*");

    // tools/call goes to the page that mounted it
    sendFromOpaque({ jsonrpc: "2.0", id: 2, method: "tools/call", params: { name: "mutation_review_status", arguments: { id: "mut-1" } } });
    await new Promise((r) => setTimeout(r, 10));
    expect(toolCalls).toEqual([{ server: "pdw", name: "mutation_review_status", args: { id: "mut-1" } }]);
    expect((posted[1]?.msg as { id: number; result: { isError: boolean } }).result.isError).toBe(false);

    // ui/message is strictly refused for external apps
    sendFromOpaque({ jsonrpc: "2.0", id: 3, method: "ui/message", params: { content: [{ type: "text", text: "hi" }] } });
    expect((posted[2]?.msg as { id: number; error: { code: number } }).error.code).toBe(-32601);

    // External link requires confirmation
    sendFromOpaque({ jsonrpc: "2.0", id: 4, method: "ui/open-link", params: { url: "https://external.example.com/review/1" } });
    expect(opened).toEqual([]);
    expect(asked).toBe(1);
    expect((posted[3]?.msg as { id: number; error: { code: number } }).error.code).toBe(-32003);

    allowExternal = true;
    sendFromOpaque({ jsonrpc: "2.0", id: 5, method: "ui/open-link", params: { url: "https://external.example.com/review/1" } });
    expect(opened).toEqual(["https://external.example.com/review/1"]);
    expect((posted[4]?.msg as { id: number; result: Record<string, unknown> }).result).toEqual({});

    // A link that is not a plain path or address is refused before anyone is asked, and opens nothing.
    asked = 0;
    for (const [i, url] of ["/\t/other.example.com/x", "/\t\\other.example.com/x"].entries()) {
      sendFromOpaque({ jsonrpc: "2.0", id: 50 + i, method: "ui/open-link", params: { url } });
      const reply = posted.at(-1)?.msg as { id: number; error?: { message: string } };
      expect([reply.id, reply.error?.message]).toEqual([50 + i, "unsafe url"]);
    }
    expect(asked).toBe(0);
    expect(opened).toHaveLength(1);

    // Messages from a different source or a non-null origin are ignored.
    const countBefore = posted.length;
    win.dispatchEvent(new MessageEvent("message", { data: { jsonrpc: "2.0", id: 6, method: "ui/initialize" }, origin: "null", source: {} as Window }));
    win.dispatchEvent(new MessageEvent("message", { data: { jsonrpc: "2.0", id: 7, method: "ui/initialize" }, origin: "https://intelligence.example.com", source: fakeContentWindow }));
    expect(posted.length).toBe(countBefore);
  });

  test("another MCP App whose page answers no tools has them refused, and the server is not asked", async () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    let sent = 0;
    globalThis.fetch = (async () => {
      sent++;
      return new Response("{}");
    }) as unknown as typeof fetch;
    mounted = mountMCPAppCard({ ...sampleCard, server: "pdw", resourceUri: "ui://pdw/x", appUrl: "/api/bots/mcp/resource?server=pdw&uri=ui%3A%2F%2Fpdw%2Fx" }, { window: win, document: env.window.document as unknown as Document });
    const { posted, send } = makeFakeFrame(win, mounted.iframe);
    send({ jsonrpc: "2.0", id: 1, method: "tools/call", params: { name: "mutation_review_status", arguments: {} } });
    await new Promise((r) => setTimeout(r, 1));
    expect(posted).toEqual([{ jsonrpc: "2.0", id: 1, error: { code: -32602, message: "tool call refused" } }]);
    expect(sent).toBe(0);
  });

  test("a review card cannot send a message to the chat", async () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    let sent = 0;
    globalThis.fetch = (async () => {
      sent++;
      return new Response("{}");
    }) as unknown as typeof fetch;
    mounted = mountMCPAppCard(sampleCard, { window: win, document: env.window.document as unknown as Document });
    const frame = makeFakeFrame(win, mounted.iframe);
    frame.send({ jsonrpc: "2.0", id: 10, method: "ui/message", params: { role: "user", content: [{ type: "text", text: "Approve it" }] } });
    await new Promise((r) => setTimeout(r, 10));
    expect(frame.posted).toEqual([{ jsonrpc: "2.0", id: 10, error: { code: -32601, message: "cards cannot send chat messages" } }]);
    expect(sent).toBe(0);
  });

  for (const location of ["metadata", "structured content"]) {
    test("ui/message stays unavailable after a session panel in " + location, () => {
      env = installDom({ url: "https://intelligence.example.com/bots/demo" });
      const win = env.window as unknown as Window;

      const embedURL = "/embed/example?token=b1.example";
      const panel = location === "metadata"
        ? { _meta: { "intelligence/review": { embedURL } } }
        : { structuredContent: { embedURL } };
      const sessionCard = { ...sampleCard, ...panel };
      mounted = mountMCPAppCard(location === "metadata" ? sessionCard : sampleCard, {
        window: win, document: win.document,
      });
      const frame = makeFakeFrame(win, mounted.iframe);
      frame.send({ jsonrpc: "2.0", method: "ui/notifications/initialized" });
      if (location !== "metadata") mounted.update(sessionCard);
      expect(JSON.stringify(frame.posted.at(-1))).toContain(embedURL);
      for (const text of ["Please review the dates.", embedURL]) {
        frame.send({ jsonrpc: "2.0", id: 1, method: "ui/message", params: { text } });
        expect(frame.posted.at(-1)).toEqual({ jsonrpc: "2.0", id: 1, error: { code: -32601, message: "cards cannot send chat messages" } });
      }
      mounted.update(sampleCard);
      frame.send({ jsonrpc: "2.0", id: 2, method: "ui/message", params: { text: "Check the dates." } });
      expect(frame.posted.at(-1)).toEqual({ jsonrpc: "2.0", id: 2, error: { code: -32601, message: "cards cannot send chat messages" } });
    });
  }

  test("cards cannot send panel references or release notes to chat", () => {
    env = installDom({ url: "https://intelligence.example.com/bots/demo" });
    const win = env.window as unknown as Window;

    mounted = mountMCPAppCard(sampleCard, {
      window: win, document: win.document,
    });
    const frame = makeFakeFrame(win, mounted.iframe);
    frame.send({ jsonrpc: "2.0", method: "ui/notifications/initialized" });
    const references = ["/embed/example", "%2Fembed%2fexample", "%252Fembed%252Fexample",
      "b1.example", "m1.example", "v1.example", "%62%31%2Eexample", "m1%2eexample", "%76%31%2eexample"];
    for (const kind of ["b1", "m1", "v1"]) {
      const issued = kind === "v1" ? "1700000000000" : "1700000000000000";
      const caller = kind === "v1" ? "" : sampleCard.id + ".";
      const token = `${kind}.2.${issued}.1700086400.${caller}example`;
      references.push(token, token.replaceAll(".", "%2E"), token.slice(0, 9), kind + ".Example_1");
    }
    for (const value of references) {
      const content = [{ type: "text", text: "Check 50% of the list." }, { type: "text", text: "See " + value }];
      frame.send({ jsonrpc: "2.0", id: 3, method: "ui/message", params: { content } });
      expect(frame.posted.at(-1)).toEqual({ jsonrpc: "2.0", id: 3, error: { code: -32601, message: "cards cannot send chat messages" } });
    }
    const releases = ["release v1.2", "release v1.2.3", "release v1%2E2"];
    for (const text of releases) {
      frame.send({ jsonrpc: "2.0", id: 4, method: "ui/message", params: { text } });
      expect(frame.posted.at(-1)).toEqual({ jsonrpc: "2.0", id: 4, error: { code: -32601, message: "cards cannot send chat messages" } });
    }
  });

  test("review frames cannot issue decisions or open external or signed addresses", () => {
    env = installDom({ url: "https://intelligence.example.com/bots/demo" });
    const win = env.window as unknown as Window;
    const opened: string[] = [];
    mounted = mountMCPAppCard(sampleCard, { window: win, document: env.window.document as unknown as Document, openLink: (url) => opened.push(url) });
    const frame = makeFakeFrame(win, mounted.iframe);
    for (const method of ["undo-proposal", "revoke-agent-token", "decide-proposal-group"]) {
      frame.send({ jsonrpc: "2.0", id: 1, method: "intelligence/" + method, params: { id: sampleCard.id } });
      expect((frame.posted.at(-1) as { error: { code: number } }).error.code).toBe(-32601);
    }
    for (const url of ["https://example.org/schedules", "/agent-tokens?token=secret", "/embed/agent-tokens/" + sampleCard.id, "/agent-tokens#token=secret"]) {
      frame.send({ jsonrpc: "2.0", id: 2, method: "ui/open-link", params: { url } });
    }
    expect(opened).toEqual([]);
  });

  test("focus renews expired Bots metadata, and the app hears of it while the reader is in the panel", () => {
    env = installDom({ url: "https://intelligence.example.com/bots/demo" });
    const win = env.window as unknown as Window;
    const card = (exp: number): BotStreamCard => ({
      ...sampleCard, structuredContent: { id: sampleCard.id },
      _meta: { "intelligence/review": { embedURL: "/embed/example?token=b1.1.1000." + exp + "." + sampleCard.id + ".sig" } },
    });
    let calls = 0;
    mounted = mountMCPAppCard(card(1), { window: win, document: env.window.document as unknown as Document, renew: () => calls++ });
    const frame = makeFakeFrame(win, mounted.iframe);
    frame.send({ jsonrpc: "2.0", method: "ui/notifications/initialized" });
    win.dispatchEvent(new Event("focus"));
    expect(calls).toBe(1);
    frame.send({ jsonrpc: "2.0", method: "intelligence/panel-activity", params: { busy: true } });
    mounted.update(card(Math.ceil(Date.now() / 1000) + 86400));
    expect(frame.posted).toHaveLength(2); // the app keeps its panel until the reader is done (lib/panel_gate.ts)
    win.dispatchEvent(new Event("focus"));
    frame.send({ jsonrpc: "2.0", method: "intelligence/panel-activity", params: { busy: false } });
    expect(frame.posted).toHaveLength(2);
    const delivered = frame.posted[1] as { params: { content: unknown; _meta: unknown } };
    expect(JSON.stringify(delivered.params.content)).not.toContain("token=");
    expect(JSON.stringify(delivered.params._meta)).toContain("token=b1.");
  });

  test("gives apps the page's own colours, field borders and text colours included", () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const root = env.window.document.documentElement as unknown as HTMLElement;
    const page = { "--bg": "#070809", "--panel": "#15181b", "--line-strong": "#757c85", "--accent": "#fafbfc", "--link": "#9db7f5", "--red": "#ff9089" };
    for (const [name, value] of Object.entries(page)) root.style.setProperty(name, value);
    const { variables } = currentHostTheme(env.window.document as unknown as Document, env.window as unknown as Window);
    const want: Record<string, string> = {
      "--card": "#15181b", "--input": "#070809", "--color-border-secondary": "#757c85", "--ring": "#fafbfc",
      "--primary": "#fafbfc", "--primary-foreground": "#15181b", "--info": "#9db7f5", "--color-text-danger": "#ff9089",
    };
    for (const [name, value] of Object.entries(want)) expect(`${name}: ${variables[name]}`).toBe(`${name}: ${value}`);
  });

  test("a card sent again reaches its app only when it says something new or the app's link has expired", () => {
    env = installDom({ url: "https://intelligence.example.com/bots/chief" });
    const win = env.window as unknown as Window;
    const at = (secs: number): number => Math.floor(Date.now() / 1000) + secs;
    const card = (ask: number, exp: number, sig: string): BotStreamCard => ({ ...sampleCard, toolName: "show_signoff", structuredContent: {
      id: "22222222-3333-4444-8555-666666666666", askEventId: ask, secretsPending: ["Deploy token"],
      embedURL: `https://intelligence.example.com/embed/signoffs/22222222-3333-4444-8555-666666666666?ask=${ask}&token=v1.1.1000.${exp}.${sig}`,
    } });
    mounted = mountMCPAppCard(card(1, at(-60), "cached"), { window: win, document: env.window.document as unknown as Document });
    const frame = makeFakeFrame(win, mounted.iframe);
    const links = (): string[] => frame.posted.map((m) => (m as { params: { structuredContent: { embedURL: string } } }).params.structuredContent.embedURL.replace(/.*\.(\w+)$/, "$1"));

    // The server's fresh copy arrives before the app is ready: the app gets that one.
    mounted.update(card(1, at(-30), "early"));
    expect(frame.posted).toHaveLength(0);
    frame.send({ jsonrpc: "2.0", method: "ui/notifications/initialized", params: {} });
    expect(links()).toEqual(["early"]);

    mounted.update(card(1, at(3600), "renewed")); // the app's link had expired
    expect(links()).toEqual(["early", "renewed"]);
    mounted.update(card(1, at(7200), "again")); // same ask, link still good: the panel is left alone
    expect(links()).toEqual(["early", "renewed"]);
    mounted.update(card(2, at(7200), "asked")); // it asked again
    expect(links()).toEqual(["early", "renewed", "asked"]);
  });
});

test("requested group renewal delivers a new token even with identical membership", async () => {
  env = installDom({ url: "https://intel.example.test/bots/team" });
  const win = env.window as unknown as Window;
  const group = (token: string): BotStreamCard => ({
    ...sampleCard, structuredContent: { id: sampleCard.id },
    _meta: { "intelligence/review": { embedURL: `https://intel.example.test/embed/bot-groups/${sampleCard.id}?token=${token}&version=same` } },
  });
  let renewals = 0;
  mounted = mountMCPAppCard(group("start"), { window: win, document: win.document, renew: () => { renewals++; } });
  const frame = makeFakeFrame(win, mounted.iframe);
  frame.send({ jsonrpc: "2.0", method: "ui/notifications/initialized" });
  mounted.update(group("background"));
  expect(frame.posted).toHaveLength(1);
  frame.send({ jsonrpc: "2.0", method: "intelligence/panel-activity", params: { renew: true } });
  mounted.update(group("renewed"));
  expect(renewals).toBe(1);
  expect(frame.posted).toHaveLength(2);
  expect(JSON.stringify(frame.posted[1])).toContain("token=renewed");
});

import { afterEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick, type DomEnv } from "./testutil/dom.ts";

let dom: DomEnv | undefined;
let origSetInterval: typeof setInterval;

afterEach(async () => {
  if (dom) {
    await dom.cleanup();
    dom = undefined;
  }
  // After cleanup: installDom saved the stub (set before it) and cleanup puts that back.
  if (origSetInterval) globalThis.setInterval = origSetInterval;
});

describe("workflows_run.ts", () => {
  test("run page Resume button is wired initially and after live refresh", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;

    dom = installDom({
      url: "https://intelligence.test/workflow-runs/run-1",
      html: `<body>
        <main data-run-id="run-1">
          <div id="live"><button id="resume" type="button">Resume</button></div>
          <p id="error" hidden></p>
          <div id="ask"></div>
          <div id="steps"></div>
          <div id="run-secrets"></div>
        </main>
      </body>`,
    });

    const calls: { url: string; method?: string; headers?: HeadersInit; body?: string }[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url, method: init?.method, headers: init?.headers, body: init?.body ? String(init.body) : undefined });
      if (init?.method === "POST") {
        return new Response(null, { status: 204 });
      }
      return new Response(
        `<html><head><title>Sample</title></head><body><div id="live"><button id="resume" type="button">Resume again</button></div></body></html>`,
        { status: 200 },
      );
    }) as typeof fetch;

    loadTSModule("workflows_run.ts");

    const first = dom.document.getElementById("resume") as unknown as HTMLButtonElement;
    expect(typeof first.onclick).toBe("function");

    first.click();
    expect(first.disabled).toBe(true);
    await tick();

    const posts = calls.filter((c) => c.method === "POST");
    expect(posts.length).toBe(1);
    expect(posts[0]?.url).toBe("/api/workflow-runs/run-1/resume");
    expect((posts[0]?.headers as Record<string, string>)["Content-Type"]).toBe("application/json");
    expect(posts[0]?.body).toBe("{}");

    const replacement = dom.document.getElementById("resume") as unknown as HTMLButtonElement;
    expect(replacement).not.toBe(first);
    expect(replacement.textContent).toBe("Resume again");
    expect(typeof replacement.onclick).toBe("function");
  });
  test("prefill: dismissing a drafted reply clears an untouched draft and keeps an edited one", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;
    const askHTML = (draft: string): string => `<div id="ask"><section class="card note"><div class="card-head"><h2>The orchestrator is asking you</h2></div>
      <div class="card-body"><div class="md" id="note"><p>Which region?</p></div>
      <div id="ask-prefill" data-prefill-id="pf-1" data-prefill-text="us-east-1"><span class="badge">Recommends answer</span>
        <button type="button" data-dismiss-prefill="pf-1">Dismiss</button></div>
      <div class="reply-host"><textarea id="reply">${draft}</textarea><div class="side"><button id="send" data-run-action="reply">Send</button></div></div>
      </div></section></div>`;
    for (const [edited, want] of [
      [false, ""],
      [true, "us-east-1, then eu-west-1"],
    ] as const) {
      dom = installDom({
        url: "https://intelligence.test/workflow-runs/run-1",
        html: `<body><main data-run-id="run-1"><div id="live"></div><p id="error" hidden></p>${askHTML("us-east-1")}<div id="steps"></div><div id="run-secrets"></div></main></body>`,
      });
      const posts: { url: string; body?: string }[] = [];
      globalThis.fetch = (async (url: string, init?: RequestInit) => {
        if (init?.method === "POST") {
          posts.push({ url, body: init?.body ? String(init.body) : undefined });
          return new Response(null, { status: 204 });
        }
        // The server no longer renders the prefill, and has no draft of its own.
        return new Response(`<html><head><title>Run</title></head><body>${askHTML("").replace(/<div id="ask-prefill"[\s\S]*?<\/div>\n/, "")}</body></html>`, { status: 200 });
      }) as typeof fetch;
      loadTSModule("workflows_run.ts");
      const reply = dom.document.getElementById("reply") as unknown as HTMLTextAreaElement;
      expect(reply.value).toBe("us-east-1");
      if (edited) reply.value = "us-east-1, then eu-west-1";
      (dom.document.querySelector("[data-dismiss-prefill]") as unknown as HTMLButtonElement).click();
      await tick();
      await tick();
      expect(posts).toEqual([{ url: "/api/workflow-prefills/pf-1/dismiss", body: "{}" }]);
      expect(dom.document.getElementById("ask-prefill")).toBeNull();
      expect((dom.document.getElementById("reply") as unknown as HTMLTextAreaElement).value).toBe(want);
      await dom.cleanup();
      dom = undefined;
    }
  });
  test("follow-up composer posts chosen provider and model to /follow-up", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;

    dom = installDom({
      url: "https://intelligence.test/workflow-runs/run-1",
      html: `<body>
        <main data-run-id="run-1">
          <div id="live"></div>
          <p id="error" hidden></p>
          <div id="ask">
            <section class="card composer-card">
              <div class="card-body">
                <select id="follow-up-model">
                  <option value="">Default (resume orchestrator)</option>
                  <option value="claude/claude-opus-5-5">claude · Opus 5.5 (claude-opus-5-5)</option>
                </select>
                <div class="reply-host">
                  <textarea id="follow-up-input"></textarea>
                  <div class="side"><button id="send" data-run-action="follow-up">Send</button></div>
                </div>
              </div>
            </section>
          </div>
          <div id="steps"></div>
          <div id="run-secrets"></div>
        </main>
      </body>`,
    });

    const posts: { url: string; body?: string }[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      posts.push({ url, body: init?.body ? String(init.body) : undefined });
      return new Response(JSON.stringify({ id: "run-2" }), { status: 201 });
    }) as typeof fetch;

    loadTSModule("workflows_run.ts");

    const sel = dom.document.getElementById("follow-up-model") as unknown as HTMLSelectElement;
    const input = dom.document.getElementById("follow-up-input") as unknown as HTMLTextAreaElement;
    const send = dom.document.getElementById("send") as unknown as HTMLButtonElement;
    sel.value = "claude/claude-opus-5-5";
    input.value = "Try another angle";
    send.click();
    await tick();
    await tick();

    expect(posts).toEqual([
      {
        url: "/api/workflow-runs/run-1/follow-up",
        body: JSON.stringify({ text: "Try another angle", provider: "claude", model: "claude-opus-5-5" }),
      },
    ]);
  });
});

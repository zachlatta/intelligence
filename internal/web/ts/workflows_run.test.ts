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
});

import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick } from "./testutil/dom.ts";

interface Posted {
  url: string;
  method: string;
  keepalive: boolean;
  type: string;
  body: Record<string, unknown>;
}

async function runMode(mode: "load" | "complete" | "complete-then-load" | "loading" | "signedout"): Promise<Posted[]> {
  const dom = installDom({
    url: "https://intelligence.test/workflow-runs/42?q=secret",
    html: mode === "signedout" ? "<body></body>" : '<body><nav class="topnav"></nav></body>',
  });
  try {
    await dom.window.happyDOM.waitUntilComplete();
    Object.defineProperty(dom.document, "readyState", {
      configurable: true,
      value: mode === "loading" || mode === "load" ? "loading" : "complete",
    });

    const g = globalThis as Record<string, unknown>;
    g.performance = {
      now: () => 0,
      getEntriesByType: (k: string) =>
        k === "navigation"
          ? [
              {
                type: "navigate",
                startTime: 0,
                requestStart: 3,
                responseStart: 12.5,
                domContentLoadedEventEnd: 80.4,
                loadEventEnd: 120,
                duration: 121,
              },
            ]
          : [],
    };

    const posts: Posted[] = [];
    g.fetch = (url: string, opts: { method: string; keepalive: boolean; headers: Record<string, string>; body: string }) => {
      posts.push({
        url,
        method: opts.method,
        keepalive: opts.keepalive,
        type: opts.headers["Content-Type"] ?? "",
        body: JSON.parse(opts.body) as Record<string, unknown>,
      });
      return Promise.resolve({ ok: true });
    };

    loadTSModule("pageload.ts");
    if (mode === "load" || mode === "complete-then-load") {
      dom.window.dispatchEvent(new dom.window.Event("load"));
    }
    await tick(5);
    return posts;
  } finally {
    await dom.cleanup();
  }
}

describe("pageload.ts", () => {
  const expected: Posted[] = [
    {
      url: "/api/page-loads",
      method: "POST",
      keepalive: true,
      type: "application/json",
      body: {
        path: "/workflow-runs/42",
        navigationType: "navigate",
        ttfbMs: 12.5,
        domContentLoadedMs: 80.4,
        loadMs: 120,
        durationMs: 121,
      },
    },
  ];

  test("posts navigation timing after load event without query string", async () => {
    expect(await runMode("load")).toEqual(expected);
  });

  test("posts navigation timing immediately when document is already complete", async () => {
    expect(await runMode("complete")).toEqual(expected);
  });

  test("posts only once when document is already complete and load fires anyway", async () => {
    expect(await runMode("complete-then-load")).toEqual(expected);
  });

  test("posts nothing while page is still loading", async () => {
    expect(await runMode("loading")).toEqual([]);
  });

  test("posts nothing on signed-out pages without nav.topnav", async () => {
    expect(await runMode("signedout")).toEqual([]);
  });
});

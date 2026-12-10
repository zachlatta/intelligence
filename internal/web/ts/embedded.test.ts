import { afterEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, type DomEnv } from "./testutil/dom.ts";

let env: DomEnv | null = null;
afterEach(async () => { await env?.cleanup(); env = null; });

function framedPage(html: string): { posts: unknown[] } {
  env = installDom({ url: "https://intelligence.test/workflow-runs/r1?embed=1", html });
  const posts: unknown[] = [];
  // a frame: its parent is another window
  Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (m: unknown) => posts.push(m) } });
  loadTSModule("embedded.ts");
  return { posts };
}

const click = (el: Element | null): MouseEvent => {
  const ev = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
  el?.dispatchEvent(ev);
  return ev;
};

describe("embedded", () => {
  test("a link to another run or proposal asks the map to open it there", () => {
    const { posts } = framedPage(`<body class="embedded"><a id="dep" href="/workflow-runs/r2">dep</a><a id="prop" href="/workflow-proposals/p1">p</a><a id="host" href="/hosts/host-1/agents/a1">agent</a></body>`);
    expect(click(document.getElementById("dep")).defaultPrevented).toBe(true);
    expect(click(document.getElementById("prop")).defaultPrevented).toBe(true);
    expect(posts).toEqual([
      { type: "intelligence:open", href: "/workflow-runs/r2" },
      { type: "intelligence:open", href: "/workflow-proposals/p1" },
    ]);
    // any other page opens in the window around the frame (base target _top), untouched
    expect(click(document.getElementById("host")).defaultPrevented).toBe(false);
    expect(posts.length).toBe(2);
  });

  test("a link within the page stays in the frame", () => {
    const { posts } = framedPage(`<body class="embedded"><a id="go" href="#run-history">history</a><details id="run-history"><summary>x</summary></details></body>`);
    expect(click(document.getElementById("go")).defaultPrevented).toBe(true);
    expect((document.getElementById("run-history") as HTMLDetailsElement).open).toBe(true);
    expect(posts).toEqual([]);
  });

  test("Escape outside a text box asks the map to close the panel", () => {
    const { posts } = framedPage(`<body class="embedded"><textarea id="reply"></textarea><p id="p">x</p></body>`);
    document.getElementById("reply")?.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(posts).toEqual([]);
    document.getElementById("p")?.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    expect(posts).toEqual([{ type: "intelligence:close" }]);
  });
});

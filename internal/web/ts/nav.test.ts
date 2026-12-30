import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule } from "./testutil/dom.ts";

async function runForPlatform(platform: "MacIntel" | "Linux x86_64"): Promise<void> {
  const dom = installDom({
    url: "https://intelligence.test/",
    html: `<body>
      <div id="nav-sw">
        <button id="nav-sw-btn" aria-expanded="false">Menu</button>
        <div id="nav-menu" hidden>
          <a href="/usage" data-shortcut="5" data-kbd="⌘5">Plans</a>
          <a href="/hosts" data-shortcut="2" data-kbd="⌘2">Hosts</a>
          <a href="/workflows" data-shortcut="3" data-kbd="⌘3">Workflows</a>
        </div>
      </div>
      <input id="t-input" />
      <textarea id="t-area"></textarea>
      <select id="t-select"></select>
      <div id="t-editable" contenteditable="true"></div>
    </body>`,
  });

  try {
    Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
    Object.defineProperty(globalThis, "navigator", {
      configurable: true,
      value: { platform, userAgent: platform },
    });

    let navTo = "";
    Object.defineProperty(globalThis, "location", {
      configurable: true,
      value: {
        get href() {
          return navTo;
        },
        set href(v: string) {
          navTo = v;
        },
      },
    });

    loadTSModule("nav.ts");

    const isMac = /Mac/i.test(platform);
    const fireKey = (target: EventTarget, opts: KeyboardEventInit): boolean => {
      const ev = new KeyboardEvent("keydown", {
        key: "2",
        bubbles: true,
        cancelable: true,
        ...opts,
      });
      target.dispatchEvent(ev);
      return ev.defaultPrevented;
    };

    // Typing inside an input, textarea, select, or contenteditable must NOT navigate.
    for (const id of ["t-input", "t-area", "t-select", "t-editable"]) {
      navTo = "";
      const el = dom.document.getElementById(id) as unknown as Element;
      const prevented = fireKey(el, { metaKey: isMac, ctrlKey: !isMac });
      expect(prevented).toBe(false);
      expect(navTo).toBe("");
    }

    // Pressing Cmd+2 (Mac) or Ctrl+2 (non-Mac) outside an input navigates to /hosts.
    navTo = "";
    const prevented = fireKey(dom.document.body as unknown as Element, { metaKey: isMac, ctrlKey: !isMac });
    expect(prevented).toBe(true);
    expect(navTo).toBe("/hosts");

    expect(fireKey(dom.document.body as unknown as Element, { key: "5", metaKey: isMac, ctrlKey: !isMac })).toBe(true);
    expect(navTo).toBe("/usage");

    // Non-Mac updates kbd labels to Ctrl+N.
    if (!isMac) {
      const hostsLink = dom.document.querySelector('a[data-shortcut="2"]') as unknown as HTMLElement;
      expect(hostsLink.dataset.kbd).toBe("Ctrl+2");
    }
  } finally {
    await dom.cleanup();
  }
}

describe("nav.ts", () => {
  test("Mac shortcuts use Cmd+N and ignore typing targets", async () => {
    await runForPlatform("MacIntel");
  });

  test("Linux shortcuts use Ctrl+N, update kbd labels, and ignore typing targets", async () => {
    await runForPlatform("Linux x86_64");
  });
});

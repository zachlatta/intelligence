// Layout tests: the page's real stylesheets (grimm.css, grimm_runs.css) applied by happy-dom's
// cascade and media queries at desktop, tablet and phone widths. They check which columns show:
// Fleet only on the phone's Fleet tab, the three columns as before on wider screens.

import { afterEach, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { Window } from "happy-dom";

const css = (name: string): string => readFileSync(fileURLToPath(new URL(`../../${name}`, import.meta.url)), "utf8");
const STYLES = css("grimm.css") + "\n" + css("grimm_runs.css");

const BODY = `<body class="grimm-body"><div id="grimm" class="grimm" data-tab="chat">
  <nav class="g-tabs" id="g-tabs"></nav>
  <aside class="g-col g-left" id="g-left"></aside>
  <main class="g-col g-center" id="g-center"><div class="g-thread" id="g-thread"></div>
    <section class="gw-tray" id="g-needs-tray"></section><p class="g-needs-empty" id="g-needs-empty"></p>
    <form class="g-composer" id="g-composer"></form></main>
  <section class="g-col g-fleet" id="g-fleet"></section>
  <aside class="g-col g-right" id="g-right"></aside>
</div></body>`;

const windows: Window[] = [];
afterEach(async () => { for (const w of windows.splice(0)) await w.happyDOM.close(); });

// show renders a fresh page at width with the given tab (and an open worker), and returns each
// element's computed display. A fresh page per state, since happy-dom keeps computed styles
// cached across an ancestor's attribute change.
function show(width: number, tab: string, focus = ""): (id: string) => string {
  const win = new Window({ width, height: 900 });
  windows.push(win);
  const d = win.document;
  const body = BODY.replace('data-tab="chat"', `data-tab="${tab}"${focus ? ` data-focus="${focus}"` : ""}`);
  d.documentElement.innerHTML = `<head><style>${STYLES}</style></head>${body}`;
  return (id: string) => win.getComputedStyle(d.getElementById(id)!).display;
}

describe("Grimm layout", () => {
  for (const [label, width] of [["desktop", 1440], ["tablet", 1100]] as const) {
    test(`${label} (${width}px) keeps its columns and never shows Fleet`, () => {
      for (const tab of ["chat", "needs", "fleet"]) {
        const d = show(width, tab);
        expect([tab, d("g-fleet")]).toEqual([tab, "none"]);
        expect([tab, d("g-center"), d("g-right"), d("g-tabs")]).toEqual([tab, "flex", "flex", "none"]);
        expect([tab, d("g-thread"), d("g-composer"), d("g-needs-tray")]).not.toContain("none");
        expect([tab, d("g-left")]).toEqual([tab, width === 1440 ? "flex" : "none"]);
      }
    });
  }

  test("phone (390px) shows exactly one tab's panel", () => {
    const panels = (d: (id: string) => string): Record<string, string> => ({ center: d("g-center"), fleet: d("g-fleet"), right: d("g-right"), left: d("g-left") });

    const chat = show(390, "chat");
    expect(chat("g-tabs")).toBe("flex");
    expect(panels(chat)).toEqual({ center: "flex", fleet: "none", right: "none", left: "none" });
    expect(chat("g-thread")).not.toBe("none");
    expect(chat("g-needs-tray")).toBe("none");

    const needs = show(390, "needs");
    expect(panels(needs)).toEqual({ center: "flex", fleet: "none", right: "none", left: "none" });
    expect([needs("g-thread"), needs("g-composer"), needs("g-needs-tray")]).toEqual(["none", "none", "flex"]);

    const fleet = show(390, "fleet");
    expect(panels(fleet)).toEqual({ center: "none", fleet: "flex", right: "none", left: "none" });

    // A worker opened from Fleet shows over it.
    expect(panels(show(390, "fleet", "nova"))).toEqual({ center: "none", fleet: "none", right: "flex", left: "none" });
  });
});

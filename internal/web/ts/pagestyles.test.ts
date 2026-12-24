import { afterEach, describe, expect, test } from "bun:test";
import { restoreStyles } from "./lib/pagestyles.ts";
import { installDom, tick, type DomEnv } from "./testutil/dom.ts";

// lib/pagestyles.ts: a style sheet that a page lost as it loaded is asked for again.

describe("a page's style sheets", () => {
  let dom: DomEnv | undefined;
  afterEach(async () => {
    await dom?.cleanup();
    dom = undefined;
  });

  /** page has two style sheets, of which those in lost did not come. */
  const page = (...lost: string[]): void => {
    dom = installDom({ html: '<head><link rel="stylesheet" href="/ui.css"><link rel="stylesheet" href="/bots_next.css"><link rel="icon" href="/x.png"></head>' });
    dom.window.happyDOM.settings.handleDisabledFileLoadingAsSuccess = true; // no error events but this test's
    for (const l of links()) came(l, !lost.includes(l.getAttribute("href")!));
  };
  const links = (): HTMLLinkElement[] => [...document.querySelectorAll<HTMLLinkElement>("link[rel=stylesheet]")];
  /** came gives l the sheet a browser has for it: Chromium's for one that was lost refuses to be read. */
  const came = (l: HTMLLinkElement, yes: boolean): void => {
    const sheet = { get cssRules(): unknown[] { if (!yes) throw new DOMException("Cannot access rules", "SecurityError"); return []; } };
    Object.defineProperty(l, "sheet", { configurable: true, value: sheet });
  };
  const hrefs = (): (string | null)[] => links().map((l) => l.getAttribute("href"));

  test("one that was lost is asked for again in its place, and the others are left alone", async () => {
    page("/ui.css");
    const [lost, there] = links();
    restoreStyles([1, 1]);
    await tick();
    expect(hrefs()).toEqual(["/ui.css", "/bots_next.css"]); // the order decides which rule wins
    expect(links()[0] === lost).toBe(false);
    expect(links()[1] === there).toBe(true);
    const again = links()[0];
    came(again!, true);
    again!.dispatchEvent(new Event("load"));
    await tick();
    expect(links()[0] === again).toBe(true);
  });

  test("a browser that has no sheet for one that was lost says the same", async () => {
    page();
    const lost = links()[1]!;
    Object.defineProperty(lost, "sheet", { configurable: true, value: null });
    restoreStyles([1]);
    await tick();
    expect(links()[1] === lost).toBe(false);
  });

  test("it is asked for a few times, and then not any more", async () => {
    page("/bots_next.css");
    const seen = new Set([links()[1]]);
    restoreStyles([1, 1]);
    for (let i = 0; i < 4; i++) {
      await tick();
      const now = links()[1]!;
      if (!seen.has(now)) {
        seen.add(now);
        came(now, false);
        now.dispatchEvent(new Event("error"));
      }
    }
    expect(seen.size).toBe(3); // the page's own, and one after each wait
    expect(hrefs()).toEqual(["/ui.css", "/bots_next.css"]);
  });
});

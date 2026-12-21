import { afterEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { BOTS_UNREAD_QUERY, PROPOSALS_QUERY, showNavBadges } from "./lib/navbadges.ts";

// lib/navbadges.ts: every signed-in page's menu shows the pending proposals and the bots with
// unread messages, each read through the account's /api/sql.

const NAV = `<button id="nav-sw-btn"><span class="nav-sw-badge" id="nav-sw-proposals" hidden></span>
  <span class="nav-sw-badge" id="nav-sw-bots" hidden></span></button>
  <nav><a href="/bots" id="bots-nav">Bots<span id="bots-unread"></span></a>
  <a href="/workflow-proposals" id="proposals-nav">Proposals<span id="proposals-count"></span></a></nav>`;

describe("nav badges", () => {
  let dom: DomEnv | undefined;
  afterEach(async () => {
    await dom?.cleanup();
    dom = undefined;
  });

  const answer = (counts: Record<string, number>) => async (url: string): Promise<Response> => {
    const q = new URL(url, "https://intelligence.test").searchParams.get("q") ?? "";
    return new Response(JSON.stringify({ rows: [[counts[q] ?? 0]] }), { status: 200 });
  };

  test("it shows the bots with unread messages beside the pending proposals", async () => {
    dom = installDom({ html: NAV, url: "https://intelligence.test/hosts" });
    await showNavBadges(answer({ [PROPOSALS_QUERY]: 3, [BOTS_UNREAD_QUERY]: 2 }) as typeof fetch);
    expect(document.getElementById("proposals-count")?.textContent).toBe(" (3)");
    expect(document.getElementById("bots-unread")?.textContent).toBe(" (2)");
    expect(document.getElementById("bots-nav")?.getAttribute("aria-label")).toBe("Bots, 2 with unread messages");
    const sw = document.getElementById("nav-sw-bots") as HTMLElement;
    expect(sw.hidden).toBe(false);
    expect(sw.textContent).toBe("2");
    expect(sw.title).toBe("2 bots with unread messages");
    expect(BOTS_UNREAD_QUERY).toContain("unread_count > 0");
    expect(BOTS_UNREAD_QUERY).toContain("deleted_at IS NULL");
  });

  test("nothing unread shows nothing, and a failed read changes nothing", async () => {
    dom = installDom({ html: NAV, url: "https://intelligence.test/hosts" });
    await showNavBadges(answer({}) as typeof fetch);
    expect(document.getElementById("bots-unread")?.textContent).toBe("");
    expect((document.getElementById("nav-sw-bots") as HTMLElement).hidden).toBe(true);
    await showNavBadges((async () => new Response("no", { status: 401 })) as unknown as typeof fetch);
    expect((document.getElementById("nav-sw-bots") as HTMLElement).hidden).toBe(true);
  });
});

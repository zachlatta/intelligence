import { afterEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { BOTS_UNREAD_QUERY, followBotsBadge, NEEDS_YOU_QUERY, PROPOSALS_QUERY, showNavBadges } from "./lib/navbadges.ts";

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

  test("what needs the owner comes before what is unread", async () => {
    dom = installDom({ html: NAV, url: "https://intelligence.test/hosts" });
    await showNavBadges(answer({ [NEEDS_YOU_QUERY]: 1, [BOTS_UNREAD_QUERY]: 4 }) as typeof fetch);
    expect(document.getElementById("bots-unread")?.textContent).toBe(" (1)");
    expect(document.getElementById("bots-nav")?.getAttribute("aria-label")).toBe("Bots, 1 needs you");
    expect((document.getElementById("nav-sw-bots") as HTMLElement).title).toBe("1 thing needs you");
    await showNavBadges(answer({ [NEEDS_YOU_QUERY]: 3 }) as typeof fetch);
    expect((document.getElementById("nav-sw-bots") as HTMLElement).title).toBe("3 things need you");
  });

  test("on a live page the bots' badge follows the page, not a slower read", async () => {
    dom = installDom({ html: NAV, url: "https://intelligence.test/bots" });
    const sw = document.getElementById("nav-sw-bots") as HTMLElement;
    followBotsBadge(2, 1);
    await showNavBadges(answer({ [PROPOSALS_QUERY]: 3, [NEEDS_YOU_QUERY]: 9 }) as typeof fetch);
    expect([sw.textContent, sw.title, document.getElementById("proposals-count")?.textContent]).toEqual(["2", "2 things need you", " (3)"]);
    followBotsBadge(0, 1);
    expect([sw.textContent, sw.title]).toEqual(["1", "1 bot with unread messages"]);
    followBotsBadge(0, 0);
    expect([sw.hidden, sw.title, document.getElementById("bots-unread")?.textContent]).toEqual([true, "", ""]);
  });

  test("a read cut off by a change of network is asked for again, a few times", async () => {
    dom = installDom({ html: NAV, url: "https://intelligence.test/hosts" });
    const counts = answer({ [PROPOSALS_QUERY]: 1, [NEEDS_YOU_QUERY]: 3 });
    let asked: string[] = [];
    /** cut loses each query's first n answers. */
    const cut = (n: number) => (async (url: string) => {
      asked.push(url);
      if (asked.filter((u) => u === url).length <= n) throw new TypeError("Failed to fetch");
      return counts(url);
    }) as unknown as typeof fetch;
    const titles = (): (string | undefined)[] => ["nav-sw-proposals", "nav-sw-bots"].map((id) => document.getElementById(id)?.title);
    await showNavBadges(cut(9), [1, 1]);
    expect([titles(), asked.length]).toEqual([["", ""], 9]); // three reads, each asked for three times
    asked = [];
    await showNavBadges(cut(2), [1, 1]);
    expect([titles(), asked.length]).toEqual([["1 pending proposal", "3 things need you"], 9]);
  });

  test("a read that the server refuses is not", async () => {
    dom = installDom({ html: NAV, url: "https://intelligence.test/hosts" });
    let asked = 0;
    await showNavBadges((async () => (asked++, new Response("no", { status: 401 }))) as unknown as typeof fetch, [1, 1]);
    expect(asked).toBe(3);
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

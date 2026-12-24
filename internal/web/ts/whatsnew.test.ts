import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick } from "./testutil/dom.ts";

interface WhatsNewState {
  label: string | null;
  count: string;
  posts: string[][];
  note: boolean;
  after?: {
    label: string | null;
    count: string;
    posts: string[][];
    note: boolean;
  };
}

async function runWhatsNew(
  path: string,
  unseenRows: [string, string][],
  act: "" | "dismiss" = "",
  bodyAttrs = "",
): Promise<WhatsNewState> {
  const cardsHTML =
    path === "/whats-new"
      ? unseenRows.map(([id]) => `<article data-unseen="${id}"></article>`).join("")
      : "";

  const dom = installDom({
    url: `https://intelligence.test${path}`,
    html: `<body ${bodyAttrs}>
      <header class="topbar">
        <a id="nav-whats-new" href="/whats-new">What's New<span class="unseen-count" aria-hidden="true" hidden></span></a>
      </header>
      ${cardsHTML}
    </body>`,
  });

  try {
    Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });

    let unseen = unseenRows.slice();
    const posts: string[][] = [];
    const g = globalThis as Record<string, unknown>;
    g.fetch = async (url: string, opts: { body: string }) => {
      const body = JSON.parse(opts.body) as { ids?: string[] };
      if (url === "/api/whats-new/seen") {
        const ids = body.ids ?? [];
        posts.push(ids);
        unseen = unseen.filter((u) => !ids.includes(u[0]));
        return { ok: true, status: 204 };
      }
      return { ok: true, status: 200, json: async () => ({ rows: unseen }) };
    };

    loadTSModule("whatsnew.ts");
    await tick(5);

    const link = dom.document.getElementById("nav-whats-new") as unknown as HTMLElement;
    const count = link.querySelector(".unseen-count") as unknown as HTMLElement;
    const note = dom.document.querySelector(".whatsnew-note");

    const out: WhatsNewState = {
      label: link.getAttribute("aria-label"),
      count: count.hidden ? "" : count.textContent ?? "",
      posts: posts.slice(),
      note: !!note,
    };

    if (act === "dismiss" && note) {
      const dismissBtn = [...note.querySelectorAll("button")].find((b) => b.textContent === "Dismiss");
      if (dismissBtn) {
        dismissBtn.click();
        await tick(20);
      }
      out.after = {
        label: link.getAttribute("aria-label"),
        count: count.hidden ? "" : count.textContent ?? "",
        posts: posts.slice(),
        note: !!dom.document.querySelector(".whatsnew-note"),
      };
    }

    return out;
  } finally {
    await dom.cleanup();
  }
}

describe("whatsnew.ts", () => {
  test("a lost connection shows nothing, and is no error of the page", async () => {
    const dom = installDom({ url: "https://intelligence.test/bots", html: "<body></body>" });
    const errors: unknown[] = [];
    const note = (err: unknown): void => void errors.push(err);
    process.on("unhandledRejection", note);
    try {
      Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
      (globalThis as Record<string, unknown>).fetch = async () => { throw new TypeError("Failed to fetch"); };
      loadTSModule("whatsnew.ts");
      await tick(20);
      expect(errors).toEqual([]);
    } finally {
      process.off("unhandledRejection", note);
      await dom.cleanup();
    }
  });

  const three: [string, string][] = [
    ["c", "Third"],
    ["b", "Second"],
    ["a", "First"],
  ];

  test("elsewhere, three unseen", async () => {
    expect(await runWhatsNew("/", three)).toEqual({
      label: "What's New, 3 unseen",
      count: "3",
      posts: [],
      note: true,
    });
  });

  test("elsewhere, one unseen", async () => {
    expect(await runWhatsNew("/", [["a", "First"]])).toEqual({
      label: "What's New, 1 unseen",
      count: "1",
      posts: [],
      note: true,
    });
  });

  test("a quiet page (the Bots chat app) keeps the count and dot but shows no note", async () => {
    expect(await runWhatsNew("/bots", three, "", "data-quiet-whatsnew")).toEqual({
      label: "What's New, 3 unseen",
      count: "3",
      posts: [],
      note: false,
    });
  });

  test("nothing unseen", async () => {
    expect(await runWhatsNew("/", [])).toEqual({
      label: null,
      count: "",
      posts: [],
      note: false,
    });
  });

  test("the What's New page marks what it shows", async () => {
    expect(await runWhatsNew("/whats-new", three)).toEqual({
      label: null,
      count: "",
      posts: [["c", "b", "a"]],
      note: false,
    });
  });

  test("dismissing the note marks entries seen and clears badge", async () => {
    expect(await runWhatsNew("/", three, "dismiss")).toEqual({
      label: "What's New, 3 unseen",
      count: "3",
      posts: [],
      note: true,
      after: {
        label: null,
        count: "",
        posts: [["c", "b", "a"]],
        note: false,
      },
    });
  });
});

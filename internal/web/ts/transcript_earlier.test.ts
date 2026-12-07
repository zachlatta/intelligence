import { expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { installDom, runScript, tick } from "./testutil/dom.ts";

// The page renders its latest blocks with a button above them for the earlier ones; each press
// loads the page before (GET <base>/blocks?before=<seq>), which brings its own button while more
// remain. A search loads them all first, so it finds what is in the earlier pages.
test("Show earlier entries loads the page before, and a search loads them all", async () => {
  const dom = installDom({
    html: `<body><input id="search"><span id="hits"></span>
<main id="transcript" data-base="/hosts/h/agents/a" data-epoch="ep1" data-live="">
<button type="button" class="btn ghost sm earlier" data-before="401">Show earlier entries</button>
<section class="blk" data-seq="401">latest</section></main></body>`,
  });
  try {
    const pages: Record<string, string> = {
      "/hosts/h/agents/a/blocks?before=401":
        `<button type="button" class="btn ghost sm earlier" data-before="201">Show earlier entries</button><section class="blk" data-seq="201">middle</section>`,
      "/hosts/h/agents/a/blocks?before=201": `<section class="blk" data-seq="1">oldest needle</section>`,
    };
    const asked: string[] = [];
    const fetch = async (url: string) => {
      asked.push(url);
      return { ok: true, status: 200, headers: new Headers({ "X-Epoch": "ep1" }), text: async () => pages[url] ?? "" };
    };
    runScript(readFileSync(fileURLToPath(new URL("../dist/transcript.js", import.meta.url)), "utf8"), { fetch, NodeFilter: dom.window.NodeFilter });
    const seqs = (): string[] => [...document.querySelectorAll<HTMLElement>("#transcript > .blk")].map((b) => b.dataset.seq ?? "");

    document.querySelector<HTMLButtonElement>("button.earlier")?.click();
    await tick(5);
    expect(asked).toEqual(["/hosts/h/agents/a/blocks?before=401"]);
    expect(seqs()).toEqual(["201", "401"]);
    expect(document.querySelector<HTMLButtonElement>("button.earlier")?.dataset.before).toBe("201");

    const search = document.querySelector<HTMLInputElement>("#search");
    if (!search) throw new Error("no search box");
    search.value = "needle";
    search.dispatchEvent(new Event("input"));
    await new Promise((r) => setTimeout(r, 200));
    await tick(10);
    expect(asked).toEqual(["/hosts/h/agents/a/blocks?before=401", "/hosts/h/agents/a/blocks?before=201"]);
    expect(seqs()).toEqual(["1", "201", "401"]);
    expect(document.querySelector("button.earlier")).toBeNull();
    expect(document.getElementById("hits")?.textContent).toBe("1 match");
  } finally {
    await dom.cleanup();
  }
});

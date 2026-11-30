import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick } from "./testutil/dom.ts";

// grimm_runs.ts mounts the workflow map (window.workflowDag) into Grimm's overlay: the header,
// panel and ⋯ menu buttons open it, Escape closes it, and a node this session tracks jumps to
// its card in the thread.
describe("Grimm workflow map", () => {
  test("opens, scopes, jumps to this session's card and closes", async () => {
    const dom = installDom({
      html: `<body><header class="g-bar"><button id="g-bar-toggle" aria-expanded="true"></button><div id="g-more-pop"><button id="g-more-map"></button></div>
        <button id="g-map-btn" aria-expanded="false"></button><span id="g-map-count" hidden></span></header>
        <div id="grimm" data-session="S1"><div id="g-items"><div class="gw-card" data-proposal-id="P1"><textarea class="gw-reply-area"></textarea></div></div>
        <section id="g-workflows-panel"><button id="g-workflows-map"></button><div id="g-workflows-active"></div></section></div>
        <div id="g-map" hidden><button data-map-scope="all" aria-pressed="true"></button><button data-map-scope="session" aria-pressed="false"></button>
        <span id="g-map-n-all"></span><span id="g-map-n-session"></span><button id="g-map-close"></button><div id="g-map-dag"></div></div></body>`,
    });
    try {
      Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
      const w = globalThis as unknown as Record<string, unknown>;
      (dom.window as unknown as { HTMLElement: { prototype: { scrollIntoView: () => void } } }).HTMLElement.prototype.scrollIntoView = () => {};
      type Opts = { currentSession: string; scope: string; actions: (n: unknown) => { label: string; run?: () => void }[]; onUpdate: (u: unknown) => void; pollMs: () => number };
      let opts: Opts | null = null;
      const calls: string[] = [];
      (w.window as Record<string, unknown>).workflowDag = {
        mount: (_el: HTMLElement, o: Opts) => {
          opts = o;
          return {
            refresh: async () => { calls.push("refresh"); },
            fit: () => calls.push("fit"),
            setScope: (s: string) => calls.push("scope:" + s),
            selected: () => null,
            select: () => {},
          };
        },
      };
      w.CSS = { escape: (v: string) => v };
      loadTSModule("grimm_runs.ts");
      expect(opts).not.toBe(null);
      const o = opts as unknown as Opts;
      expect(o.currentSession).toBe("S1");
      expect(o.pollMs()).toBe(30000);

      o.onUpdate({ count: 4, needsYou: 1, sessionCount: 2 });
      const count = document.getElementById("g-map-count")!;
      expect(count.hidden).toBe(false);
      expect(count.textContent).toBe("4");
      expect(count.classList.contains("is-waiting")).toBe(true);
      expect(document.getElementById("g-map-n-session")?.textContent).toBe("2");

      document.getElementById("g-map-btn")!.click();
      expect(document.getElementById("g-map")!.hidden).toBe(false);
      expect(document.getElementById("g-map-btn")!.getAttribute("aria-expanded")).toBe("true");
      expect(o.pollMs()).toBe(5000);

      (document.querySelector('[data-map-scope="session"]') as HTMLElement).click();
      expect(calls).toContain("scope:session");
      expect(document.querySelector('[data-map-scope="session"]')?.getAttribute("aria-pressed")).toBe("true");

      // A node of this session's run offers to jump to its card here.
      window.grimmRuns!.update([{ proposal_id: "P1", run_id: "R1", run_status: "waiting", proposal_status: "applied", session_id: "S1" } as never]);
      const acts = o.actions({ kind: "run", id: "R1", state: "ask", sessions: [] });
      expect(acts.map((a) => a.label)).toEqual(["Answer in this chat"]);
      expect(o.actions({ kind: "run", id: "OTHER", state: "running", sessions: [] })).toEqual([]);
      acts[0]!.run!();
      expect(document.getElementById("g-map")!.hidden).toBe(true);
      expect(document.querySelector(".gw-card")?.classList.contains("g-jump-highlight")).toBe(true);

      // The ⋯ menu opens it too and folds the menu; Escape closes it.
      document.getElementById("g-more-map")!.click();
      expect(document.getElementById("g-more-pop")!.hidden).toBe(true);
      expect(document.getElementById("g-map")!.hidden).toBe(false);
      document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
      expect(document.getElementById("g-map")!.hidden).toBe(true);
      await tick(5);
    } finally {
      delete (globalThis as Record<string, unknown>).CSS;
      await dom.cleanup();
    }
  });
});

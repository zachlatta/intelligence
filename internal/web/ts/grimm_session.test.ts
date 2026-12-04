import { describe, expect, test } from "bun:test";
import { tick } from "./testutil/dom.ts";
import { grimmPageHTML, loadGrimm, sessionStream } from "./testutil/grimm.ts";

// grimm.js's new-session form and session controls.

describe("grimm.js session controls", () => {
  test("the End session dialog counts only live workers", async () => {
    const { dom } = loadGrimm(
      grimmPageHTML({ dataset: { session: "sess-1", status: "active", capLimit: "100" } }),
      { url: "https://intelligence.test/grimm/sess-1" },
    );
    try {
      const es = sessionStream();
      const emitState = (workers: { name: string; status: string; provider: string; model: string; login: string }[], live: number) =>
        es.emit("state", {
          session: { id: "sess-1", status: "active", title: "Demo", host: "host-1", repo: "/w/app", branch: "grimm/12345678", max_workers: 10, live_workers: live },
          workers,
          directives: [],
          quota: [],
        });
      const end = dom.document.getElementById("g-end-session") as unknown as HTMLElement;
      const lead = () => dom.document.getElementById("g-end-lead")?.textContent ?? "";

      // starting, running and idle are live; failed and archived are not.
      emitState([
        { name: "athena", status: "running", provider: "claude", model: "opus", login: "a" },
        { name: "hermes", status: "idle", provider: "codex", model: "gpt", login: "a" },
        { name: "iris", status: "starting", provider: "codex", model: "gpt", login: "a" },
        { name: "atlas", status: "failed", provider: "claude", model: "opus", login: "a" },
        { name: "apollo", status: "archived", provider: "claude", model: "opus", login: "a" },
      ], 3);
      end.click();
      expect(lead()).toContain("3 live workers");

      emitState([
        { name: "atlas", status: "failed", provider: "claude", model: "opus", login: "a" },
        { name: "apollo", status: "archived", provider: "claude", model: "opus", login: "a" },
      ], 0);
      end.click();
      expect(lead()).toContain("0 live workers");
    } finally {
      await dom.cleanup();
    }
  });

  test("the new-session form offers each model's thinking levels and submits the pick", async () => {
    const attr = (v: string) => v.replaceAll("&", "&amp;").replaceAll('"', "&quot;").replaceAll("\n", "&#10;");
    const models = JSON.stringify([
      { provider: "claude", model: "claude-opus-5-5", label: "Claude Opus 5.5", thinking: ["low", "medium", "high"], defaultThinking: "medium" },
      { provider: "codex", model: "gpt-6.2-sol", label: "GPT-6.2 Sol", thinking: ["medium", "high", "xhigh"], defaultThinking: "high" },
      { provider: "antigravity", model: "gemini-4-neon-medium", label: "Gemini 4 Neon Medium" },
    ]);
    const posted: Record<string, unknown>[] = [];
    const { dom } = loadGrimm(
      `<body><form id="g-new">
        <select id="g-new-host">
          <option value="host-1" selected data-desk="/w/desk" data-repos="${attr("/w/desk\n/w/app")}" data-models="${attr(models)}"
            data-sandbox="1" data-sandbox-image="intelligence-sandbox:latest">host-1</option>
          <option value="host-2" data-desk="" data-repos="" data-models="[]">host-2</option>
        </select>
        <datalist id="g-new-repos"></datalist><input id="g-new-repo">
        <select id="g-new-model"></select>
        <label id="g-new-thinking-wrap" hidden><select id="g-new-thinking"></select></label>
        <input id="g-new-sandbox" type="checkbox"><p id="g-new-sandbox-hint"></p>
        <label id="g-new-sandbox-image-wrap"><input id="g-new-sandbox-image"></label>
        <input id="g-new-title"><input id="g-new-base"><input id="g-new-cap" value="20">
        <p id="g-new-error"></p><button id="g-new-start">Start</button>
      </form></body>`,
      {
        fetch: async (_url: string, opts: { body: string }) => {
          posted.push(JSON.parse(opts.body) as Record<string, unknown>);
          return { ok: true, status: 201, text: async () => JSON.stringify({ id: "s1", url: "/grimm/s1" }) };
        },
      },
    );
    try {
      const $ = <T extends HTMLElement>(id: string) => dom.document.getElementById(id) as unknown as T;
      const form = $<HTMLFormElement>("g-new"), host = $<HTMLSelectElement>("g-new-host");
      const modelSel = $<HTMLSelectElement>("g-new-model"), thinkWrap = $("g-new-thinking-wrap"), thinkSel = $<HTMLSelectElement>("g-new-thinking");
      const levels = () => Array.from(thinkSel.options).map((o) => o.value);
      const fire = async (n: HTMLElement, type: string) => {
        n.dispatchEvent(new dom.window.Event(type, { cancelable: true }) as unknown as Event);
        await tick(0);
      };

      // 1. The default model (Claude Opus 5.5) offers its catalog's thinking levels.
      expect(modelSel.value).toBe("");
      expect(thinkWrap.hidden).toBe(false);
      expect(levels()).toEqual(["", "low", "medium", "high"]);

      // 2. Picking "high" on the default model submits managerThinking "high".
      thinkSel.value = "high";
      await fire(form, "submit");
      expect(posted.length).toBe(1);
      expect([posted[0]?.managerProvider, posted[0]?.managerModel, posted[0]?.managerThinking]).toEqual(["", "", "high"]);

      // 3. Switching to codex/gpt-6.2-sol changes the levels and keeps "high"; "xhigh" submits.
      modelSel.value = "codex/gpt-6.2-sol";
      await fire(modelSel, "change");
      expect(thinkWrap.hidden).toBe(false);
      expect(levels()).toEqual(["", "medium", "high", "xhigh"]);
      expect(thinkSel.value).toBe("high"); // a compatible level is kept
      thinkSel.value = "xhigh";
      await fire(form, "submit");
      expect([posted[1]?.managerProvider, posted[1]?.managerModel, posted[1]?.managerThinking]).toEqual(["codex", "gpt-6.2-sol", "xhigh"]);

      // 4. Antigravity hides thinking and submits an empty managerThinking.
      modelSel.value = "antigravity/gemini-4-neon-medium";
      await fire(modelSel, "change");
      expect(thinkWrap.hidden).toBe(true);
      await fire(form, "submit");
      expect([posted[2]?.managerProvider, posted[2]?.managerModel, posted[2]?.managerThinking]).toEqual(["antigravity", "gemini-4-neon-medium", ""]);

      // 4b. Speed is codex-only: hidden here, so no managerServiceTier is sent.
      expect(posted[2]?.managerServiceTier).toBe("");

      // 5. A host with an empty catalog still offers fallback levels for the default model.
      host.value = "host-2";
      await fire(host, "change");
      expect(thinkWrap.hidden).toBe(false);
      expect(levels()).toContain("high");
    } finally {
      await dom.cleanup();
    }
  });

  test("the new-session form offers a Codex manager a speed, ultrafast included", async () => {
    const attr = (v: string) => v.replaceAll("&", "&amp;").replaceAll('"', "&quot;").replaceAll("\n", "&#10;");
    const models = JSON.stringify([
      { provider: "claude", model: "claude-opus-5-5", label: "Claude Opus 5.5", thinking: ["low", "medium", "high"], defaultThinking: "medium" },
      { provider: "codex", model: "gpt-6.2-sol", label: "GPT-6.2 Sol", thinking: ["medium", "high", "xhigh"], defaultThinking: "high" },
    ]);
    const posted: Record<string, unknown>[] = [];
    const { dom } = loadGrimm(
      `<body><form id="g-new">
        <select id="g-new-host">
          <option value="host-1" selected data-desk="/w/desk" data-repos="/w/desk" data-models="${attr(models)}">host-1</option>
        </select>
        <datalist id="g-new-repos"></datalist><input id="g-new-repo">
        <select id="g-new-model"></select>
        <label id="g-new-thinking-wrap" hidden><select id="g-new-thinking"></select></label>
        <label id="g-new-speed-wrap" hidden><select id="g-new-speed">
          <option value="">Default</option><option value="priority">Fast</option><option value="ultrafast">Ultrafast</option>
        </select></label>
        <input id="g-new-title"><input id="g-new-base"><input id="g-new-cap" value="20">
        <p id="g-new-error"></p><button id="g-new-start">Start</button>
      </form></body>`,
      {
        fetch: async (_url: string, opts: { body: string }) => {
          posted.push(JSON.parse(opts.body) as Record<string, unknown>);
          return { ok: true, status: 201, text: async () => JSON.stringify({ id: "s1", url: "/grimm/s1" }) };
        },
      },
    );
    try {
      const $ = <T extends HTMLElement>(id: string) => dom.document.getElementById(id) as unknown as T;
      const form = $<HTMLFormElement>("g-new");
      const modelSel = $<HTMLSelectElement>("g-new-model"), speedWrap = $("g-new-speed-wrap"), speedSel = $<HTMLSelectElement>("g-new-speed");
      const fire = async (n: HTMLElement, type: string) => {
        n.dispatchEvent(new dom.window.Event(type, { cancelable: true }) as unknown as Event);
        await tick(0);
      };

      // The default (Claude) manager takes no speed.
      expect(speedWrap.hidden).toBe(true);

      // A Codex manager shows Speed; Ultrafast submits managerServiceTier "ultrafast".
      modelSel.value = "codex/gpt-6.2-sol";
      await fire(modelSel, "change");
      expect(speedWrap.hidden).toBe(false);
      expect(Array.from(speedSel.options).map((o) => o.value)).toEqual(["", "priority", "ultrafast"]);
      speedSel.value = "ultrafast";
      await fire(form, "submit");
      expect([posted[0]?.managerProvider, posted[0]?.managerServiceTier]).toEqual(["codex", "ultrafast"]);

      // Back to Claude: Speed hides and resets, and nothing is sent.
      modelSel.value = "claude/claude-opus-5-5";
      await fire(modelSel, "change");
      expect(speedWrap.hidden).toBe(true);
      expect(speedSel.value).toBe("");
      await fire(form, "submit");
      expect(posted[1]?.managerServiceTier).toBe("");
    } finally {
      await dom.cleanup();
    }
  });
});

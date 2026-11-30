import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import { describe, expect, test } from "bun:test";
import { installDom, loadWebScript, tick } from "./testutil/dom.ts";

const modelGroupsPath = fileURLToPath(new URL("../model-groups.js", import.meta.url));
const modelGroupsSrc = readFileSync(modelGroupsPath, "utf8");

describe("model-groups.js", () => {
  test("initial load gate keeps create disabled until all 4 SQL queries succeed", async () => {
    async function scenario(sheet: boolean, fail: boolean): Promise<void> {
      const dom = installDom({
        html: `<body>
          ${sheet ? '<dialog id="model-group-manager"></dialog>' : ""}
          <section id="model-groups">
            <button data-new type="button">New</button>
            <select data-host></select>
            <div data-group-cards></div>
          </section>
        </body>`,
      });
      try {
        const manager = dom.document.querySelector("#model-group-manager") as
          | (HTMLElement & { open: boolean; showModal: () => void })
          | null;
        if (manager) {
          manager.open = false;
          manager.showModal = () => {
            manager.open = true;
          };
        }

        const pending: Array<(res: { ok: boolean; json: () => Promise<unknown> }) => void> = [];
        const g = globalThis as Record<string, unknown>;
        g.fetch = () =>
          new Promise((resolve) => {
            pending.push(resolve as (res: { ok: boolean; json: () => Promise<unknown> }) => void);
          });

        loadWebScript("model-groups.js");

        const create = dom.document.querySelector("[data-new]") as unknown as HTMLButtonElement;
        expect(create.disabled).toBe(true);

        const modelGroups = (window as unknown as { modelGroups: { open: () => Promise<void> } }).modelGroups;
        const opened = modelGroups.open();
        expect(pending).toHaveLength(4);
        if (manager) expect(manager.open).toBe(false);

        for (const resolve of pending) {
          resolve({
            ok: !fail,
            json: async () => (fail ? { error: "unavailable" } : { columns: [], rows: [] }),
          });
        }
        await opened;
        await tick(5);

        expect(create.disabled).toBe(fail);
        if (manager) expect(manager.open).toBe(!fail);
      } finally {
        await dom.cleanup();
      }
    }

    await scenario(false, false);
    await scenario(true, false);
    await scenario(false, true);
    await scenario(true, true);
  });

  test("modelGroupPools selects longest-window pool per prefix for provider/account", () => {
    const ctx = vm.createContext({
      document: { querySelector: () => null },
      window: {},
    });
    vm.runInContext(modelGroupsSrc, ctx);
    const modelGroupPools = ctx.modelGroupPools as (
      windows: Array<{ provider: string; account: string; window_id: string; window_seconds: number | null }>,
      provider: string,
      account: string,
    ) => string[];

    const windows = [
      { provider: "p", account: "one", window_id: "capacity/cycle", window_seconds: 1000 },
      { provider: "p", account: "one", window_id: "capacity/burst", window_seconds: 50 },
      { provider: "p", account: "one", window_id: "other/cycle", window_seconds: 800 },
      { provider: "p", account: "two", window_id: "private/cycle", window_seconds: 9000 },
    ];
    expect(Array.from(modelGroupPools(windows, "p", "one"))).toEqual(["capacity/cycle", "other/cycle"]);
    expect(Array.from(modelGroupPools([], "p", "one"))).toEqual([]);
    expect(
      Array.from(modelGroupPools([{ provider: "p", account: "one", window_id: "unknown", window_seconds: null }], "p", "one")),
    ).toEqual([]);
  });
});

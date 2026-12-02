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

  test("modelGroupHost defaults to the host with the most eligible candidates, not the first name", () => {
    const ctx = vm.createContext({
      document: { querySelector: () => null },
      window: {},
    });
    vm.runInContext(modelGroupsSrc, ctx);
    const modelGroupHost = ctx.modelGroupHost as (
      hosts: string[],
      candidates: Array<{ host: string; eligible: boolean; reason: string }>,
    ) => string;

    const down = (host: string) => ({ host, eligible: false, reason: "Host not connected to Paseo" });
    const up = (host: string) => ({ host, eligible: true, reason: "" });
    const blocked = (host: string) => ({ host, eligible: false, reason: "Inactive login" });

    // host-a sorts first but its Paseo daemon is down; host-c can serve.
    expect(modelGroupHost(["host-a", "host-b", "host-c", "host-d"], [down("host-a"), down("host-a"), blocked("host-b"), up("host-c"), up("host-c"), up("host-d")])).toBe("host-c");
    // Ties keep catalog order.
    expect(modelGroupHost(["host-a", "host-c", "host-d"], [up("host-d"), up("host-c")])).toBe("host-c");
    // Nothing eligible anywhere: still prefer a connected host over a disconnected one.
    expect(modelGroupHost(["host-a", "host-b"], [down("host-a"), blocked("host-b")])).toBe("host-b");
    // No candidates at all (no groups yet): the first host.
    expect(modelGroupHost(["host-a", "host-c"], [])).toBe("host-a");
    expect(modelGroupHost([], [])).toBe("");
  });

  test("host picker defaults past a disconnected host, marks it, and keeps a reader's pick", async () => {
    const dom = installDom({
      html: `<body>
        <section id="model-groups">
          <button data-new type="button">New</button>
          <select data-host></select>
          <div data-group-cards></div>
        </section>
      </body>`,
    });
    try {
      const rows: Record<string, { columns: Array<{ name: string }>; rows: unknown[][] }> = {
        catalog: {
          columns: ["host", "provider", "id", "label", "thinking", "default_thinking"].map((name) => ({ name })),
          rows: [
            ["host-a", "claude", "claude-opus-5-5", "Opus", [], ""],
            ["host-c", "claude", "claude-opus-5-5", "Opus", [], ""],
            ["host-d", "claude", "claude-opus-5-5", "Opus", [], ""],
          ],
        },
        candidates: {
          columns: ["group_id", "host", "eligible", "reason"].map((name) => ({ name })),
          rows: [
            ["g1", "host-d", true, ""],
            ["g1", "host-c", true, ""],
            ["g2", "host-c", true, ""],
            ["g1", "host-a", false, "Host not connected to Paseo"],
            ["g2", "host-a", false, "Host not connected to Paseo"],
          ],
        },
        empty: { columns: [], rows: [] },
      };
      const g = globalThis as Record<string, unknown>;
      g.fetch = async (_url: string, init: { body: string }) => {
        const query = JSON.parse(init.body).query as string;
        const body = query.includes("FROM provider_models")
          ? rows.catalog
          : query.includes("FROM model_group_candidates")
            ? rows.candidates
            : rows.empty;
        return { ok: true, json: async () => body };
      };
      loadWebScript("model-groups.js");
      await tick(5);

      const select = dom.document.querySelector("[data-host]") as unknown as HTMLSelectElement;
      expect(select.value).toBe("host-c");
      const labels = Array.from(select.options).map((o) => o.textContent);
      expect(labels).toEqual(["host-a (not connected to Paseo)", "host-c", "host-d"]);

      // A reader's own pick survives a reload, even of a disconnected host.
      select.value = "host-a";
      select.dispatchEvent(new dom.window.Event("change") as unknown as Event);
      const modelGroups = (window as unknown as { modelGroups: { open: () => Promise<void> } }).modelGroups;
      await modelGroups.open();
      await tick(5);
      expect(select.value).toBe("host-a");
    } finally {
      await dom.cleanup();
    }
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

import { describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { installDom, runScript, tick } from "./testutil/dom.ts";

const source = new Bun.Transpiler({ loader: "ts" }).transformSync(
  readFileSync(fileURLToPath(new URL("./workflow_schedules.ts", import.meta.url)), "utf8"),
);

const change = (id: string, version: string): string =>
  `<tr id="row-${id}"><td><button data-ws-action="approve" data-schedule="${id}" data-version="${version}">Approve</button></td></tr>`;

describe("workflow_schedules.ts", () => {
  test("Approve all names each version shown, and keeps what it could not approve", async () => {
    const dom = installDom({
      html: `<body><p id="progress"></p><section id="model-changes"><button data-ws-all="approve">Approve all 2</button>
        <table><tbody>${change("one", "11")}${change("two", "22")}</tbody></table></section></body>`,
    });
    try {
      const calls: string[] = [];
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
        calls.push(`${opts.method} ${url} ${opts.body}`);
        const ok = url.includes("/one/");
        return { ok, status: ok ? 204 : 412, statusText: "", text: async () => "schedule two changed since you read it" };
      };
      runScript(source, {}, []);
      const doc = dom.document as unknown as Document;
      doc.querySelector<HTMLButtonElement>('[data-ws-all="approve"]')!.click();
      await tick(20);
      expect(calls).toEqual([
        'POST /api/workflow-schedules/one/approve {"version":"11"}',
        'POST /api/workflow-schedules/two/approve {"version":"22"}',
      ]);
      expect(doc.querySelector("#row-one")).toBeNull();
      expect(doc.querySelector("#row-two")).not.toBeNull();
      expect(doc.querySelector("#progress")?.textContent).toContain("1 of 2 not done: schedule two changed since you read it");
    } finally {
      await dom.cleanup();
    }
  });

  for (const [action, all] of [["approve-host", "Approve all 2"], ["keep-host", "Turn down all 2"]] as const) {
    test(`${all} machine changes names each version shown, and one refused leaves the rest`, async () => {
      const row = (id: string, version: string): string =>
        `<tr id="row-${id}"><td>${["approve-host", "keep-host"].map((a) => `<button data-ws-action="${a}" data-schedule="${id}" data-version="${version}"></button>`).join("")}</td></tr>`;
      const dom = installDom({
        html: `<body><p id="progress"></p><section id="model-changes"><table><tbody>${change("other", "9")}</tbody></table></section>
          <section id="machine-changes"><button data-ws-all="approve-host"></button><button data-ws-all="keep-host"></button>
          <table><tbody>${row("one", "11.1")}${row("two", "22.4")}</tbody></table></section></body>`,
      });
      try {
        const calls: string[] = [];
        (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
          calls.push(`${opts.method} ${url} ${opts.body}`);
          const ok = url.includes("/two/");
          return { ok, status: ok ? 204 : 412, statusText: "", text: async () => "schedule one changed since you read it" };
        };
        runScript(source, {}, []);
        const doc = dom.document as unknown as Document;
        doc.querySelector<HTMLButtonElement>(`[data-ws-all="${action}"]`)!.click();
        await tick(20);
        expect(calls).toEqual([
          `POST /api/workflow-schedules/one/${action} {"version":"11.1"}`,
          `POST /api/workflow-schedules/two/${action} {"version":"22.4"}`,
        ]);
        expect(doc.querySelector("#row-one")).not.toBeNull();
        expect(doc.querySelector("#row-two")).toBeNull();
        expect(doc.querySelector("#row-other")).not.toBeNull();
        expect(doc.querySelector("#progress")?.textContent).toContain("1 of 2 not done: schedule one changed since you read it");
      } finally {
        await dom.cleanup();
      }
    });
  }
});

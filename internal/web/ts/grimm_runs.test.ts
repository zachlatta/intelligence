import { describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick } from "./testutil/dom.ts";

describe("grimm_runs.ts", () => {
  test("redirects to /login on 401 from /api/sql when loading the host catalog", async () => {
    const dom = installDom({
      url: "https://intelligence.test/grimm/S1",
      html: `<body><div id="grimm" data-session="S1"><div id="g-items"></div></div></body>`,
    });
    try {
      Object.defineProperty(dom.document, "readyState", { configurable: true, value: "complete" });
      const g = globalThis as unknown as Record<string, unknown>;
      g.CSS = { escape: (v: string) => v };

      const sqlCalls: string[] = [];
      g.fetch = async (url: string, init?: RequestInit) => {
        if (url === "/api/sql") {
          const body = JSON.parse(String(init?.body ?? "{}")) as { query?: string };
          sqlCalls.push(body.query ?? "");
        }
        return {
          ok: false,
          status: 401,
          statusText: "Unauthorized",
          text: async () => "",
        };
      };

      loadTSModule("grimm_runs.ts");

      const item = {
        item_key: "P1",
        proposal_id: "P1",
        proposal_status: "pending",
        proposal_operation: "run",
        workflow_name: "Factory Task",
        host: "h1",
        repo: "/w/app",
        summary: "Test proposal",
        input: "Do the work",
      };
      window.grimmRuns!.update([item]);

      const card = window.grimmRuns!.renderCard({
        item_id: "card-1",
        kind: "workflow_request",
        data: { proposalId: "P1", itemKey: "P1" },
      });
      document.getElementById("g-items")!.append(card);

      const editBtn = card.querySelector<HTMLButtonElement>(".gw-edit-btn");
      expect(editBtn).not.toBeNull();
      editBtn!.click();
      await tick(20);

      expect(sqlCalls.length).toBeGreaterThan(0);
      expect(location.href).toContain("/login?next=%2Fgrimm%2FS1");
    } finally {
      await dom.cleanup();
    }
  });
});

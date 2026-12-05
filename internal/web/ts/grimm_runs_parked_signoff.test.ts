import { describe, expect, test } from "bun:test";
import type { GrimmWorkflowItem } from "./grimm/types.ts";
import { loadGrimmRuns } from "./testutil/grimm.ts";

// A V2 run parked for Zach's sign-off (run_status parked_signoff) is a sign-off ask in Grimm: it
// is labelled as one, counts in Needs you, and its card offers Approve sign-off, as a waiting
// sign-off run's does.
describe("grimm_runs.js parked_signoff runs", () => {
  test("a parked run reads as a sign-off ask with an active Approve sign-off", async () => {
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-b" data-status="active"></div><section id="g-needs-tray"></section>
        <div class="g-msg grimm" data-id="t1.1"><div class="gw-msg-actions" hidden></div></div></body>`,
      { grimmMd: (s) => "<p>" + s + "</p>" },
    );
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const msgNode = dom.document.querySelector(".g-msg") as unknown as HTMLElement;
      const slot = msgNode.querySelector(".gw-msg-actions") as unknown as HTMLElement;
      const parked = {
        item_key: "88888888-3333-4333-8333-333333333333", source: "attached", proposal_operation: "",
        proposal_id: null, workflow_name: "Factory Task (V2)", host: "host-1", summary: "Add a widgets table",
        proposal_status: "", run_id: "88888888-3333-4333-8333-333333333333", run_status: "parked_signoff",
        step_title: "Zach's sign-off", step_kind: "signoff", require_human_signoff: false, ask_kind: "signoff",
        ask_event_id: 7, run_note: "The change adds a migration: sign off?",
      };
      const rows = (...items: object[]) => items as unknown as GrimmWorkflowItem[];
      api.update(rows(parked));
      api.setMessageAttachments("t1.1", [{ itemKey: parked.item_key, runId: parked.run_id, note: "Sign-off" }]);
      api.syncMessageActions(msgNode, "This run needs your sign-off.", "t1.1");

      expect(slot.hidden).toBe(false);
      expect(slot.innerHTML).toContain("Approve sign-off");
      expect(slot.innerHTML).toContain("Zach only");
      expect(tray.innerHTML).toContain("Needs you (1)");

      const card = api.renderAttachCard({
        item_id: "m600",
        kind: "workflow_attach",
        body: "Parked sign-off",
        data: { itemKey: parked.run_id, runId: parked.run_id, workflowName: "Factory Task (V2)", targetKind: "ask", askKind: "signoff" },
      });
      document.body.append(card);
      expect(card.innerHTML).toContain("Approve sign-off");
      expect(card.className).not.toContain("gw-st-muted");

      // Once approved it runs again: no ask is left.
      api.update(rows({ ...parked, run_status: "running" }));
      expect(slot.innerHTML).not.toContain("Approve sign-off");
      expect(card.innerHTML).not.toContain("Approve sign-off");
    } finally {
      await dom.cleanup();
    }
  });

  test("the workflows panel labels a parked run Waiting on Zach · sign-off and counts it waiting", async () => {
    const { dom, api } = loadGrimmRuns(`<body><div id="grimm"></div><div id="g-right">
      <span id="g-wf-count" hidden></span>
      <section id="g-workflows-panel" hidden>
        <div id="g-workflows-summary"></div>
        <div id="g-workflows-active"></div>
        <details id="g-workflows-finished" hidden><summary>Finished <span id="g-workflows-finished-count"></span></summary>
          <div id="g-workflows-finished-list"></div></details>
      </section></div></body>`);
    try {
      api.update([{
        proposal_id: "p-park", run_id: "r-park", workflow_name: "Factory Task (V2)", host: "build-1", run_title: "Add a widgets table",
        proposal_status: "applied", run_status: "parked_signoff", ask_kind: "signoff", run_step: 1, step_count: 3, step_title: "Zach's sign-off",
        run_updated_at: "2026-12-05T06:00:00Z",
      }] as unknown as GrimmWorkflowItem[]);
      const el = (id: string) => dom.document.getElementById(id) as unknown as HTMLElement;
      expect(el("g-workflows-summary").textContent ?? "").toContain("1 waiting");
      expect(el("g-wf-count").classList.contains("is-waiting")).toBe(true);
      const active = el("g-workflows-active").innerHTML;
      expect(active).toContain("Waiting on Zach · sign-off");
      expect(active).not.toContain("parked_signoff");
    } finally {
      await dom.cleanup();
    }
  });
});

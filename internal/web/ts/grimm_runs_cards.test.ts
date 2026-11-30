import { describe, expect, test } from "bun:test";
import type { GrimmWorkflowItem } from "./grimm/types.ts";
import { loadGrimmRuns } from "./testutil/grimm.ts";

// grimm_runs.js's in-thread workflow cards.

const rows = (...items: object[]) => items as unknown as GrimmWorkflowItem[];

describe("grimm_runs.js cards", () => {
  test("the inline editor falls back to the brief's Repo: line, and a cleared repo stays cleared", async () => {
    const { dom, api } = loadGrimmRuns("<body></body>", { fetch: async () => ({ ok: true, status: 200, text: async () => JSON.stringify({ rows: [] }) }) });
    try {
      // 1. A legacy proposal: repo is "" while the input starts with "Repo: /w/legacy".
      api.update(rows({ proposal_id: "p-legacy", workflow_name: "Factory Task", host: "host-1", repo: "", summary: "Legacy task", input: "Repo: /w/legacy\n\nFix bug", proposal_status: "pending" }));
      const node1 = api.renderCard({ item_id: "m1", data: { proposalId: "p-legacy", workflowName: "Factory Task", host: "host-1" }, body: "Legacy task" });
      document.body.append(node1); // the global document is the happy-dom page
      expect(node1.innerHTML).toContain("/w/legacy");
      const edit = node1.querySelector(".gw-edit-btn") as HTMLElement | null;
      if (!edit) throw new Error("no Edit button: " + node1.innerHTML);
      edit.click();
      expect(node1.innerHTML).toContain('value="/w/legacy"');
      expect(node1.innerHTML).not.toContain("Repo: /w/legacy"); // the brief loses the prefix the repo field took

      // 2. A cleared proposal: repo is "" and the input has no Repo: line, though stale data.repo has "/w/old".
      api.update(rows({ proposal_id: "p-clear", workflow_name: "Factory Task", host: "host-1", repo: "", summary: "Cleared", input: "Fix bug", proposal_status: "pending" }));
      const node2 = api.renderCard({ item_id: "m2", data: { proposalId: "p-clear", workflowName: "Factory Task", host: "host-1", repo: "/w/old" }, body: "Cleared" });
      expect(node2.innerHTML).not.toContain("/w/old");
      expect(node2.innerHTML).not.toContain("gw-repo");
    } finally {
      await dom.cleanup();
    }
  });

  test("steer cards offer Approve and Deny for a pending link, join Needs you and show the outcome", async () => {
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-1"></div><section id="g-needs-tray" hidden></section>
        <div id="g-right"><span id="g-wf-count"></span><div id="g-workflows-panel"><div id="g-workflows-summary"></div>
        <div id="g-workflows-active"></div><details id="g-workflows-finished"><summary><span id="g-workflows-finished-count"></span></summary>
        <div id="g-workflows-finished-list"></div></details></div></div></body>`,
      { grimmMd: (t) => t, fetch: async () => ({ ok: true, status: 204, text: async () => "" }) },
    );
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const active = dom.document.getElementById("g-workflows-active") as unknown as HTMLElement;
      const pending = {
        proposal_id: null, link_id: 42, mode: "steer", link_status: "pending", link_reason: "Own the follow-up",
        run_id: "c0ffee12-3333-4333-8333-333333333333", run_status: "running", proposal_status: "applied",
        workflow_name: "Factory Task", steer_holder_session_id: "aaaa1111-2222-4222-8222-222222222222",
        steer_holder_title: "Login work", created_at: "2026-11-29T01:00:00Z",
      };
      api.update(rows(pending));
      const card = api.renderSteerCard({ item_id: "m9", kind: "workflow_steer", body: "Own the follow-up",
        data: { linkId: 42, runId: pending.run_id, workflowName: "Factory Task", reason: "Own the follow-up" } });
      for (const want of ["gw-steer-approve", "gw-steer-deny", "Login work", "Own the follow-up", "c0ffee12"]) expect(card.innerHTML).toContain(want);
      expect(card.dataset.linkId).toBe("42");
      expect(tray.hidden).toBe(false);
      expect(tray.innerHTML).toContain("Steer");
      expect(tray.innerHTML).toContain("gw-steer-approve");

      // Once approved the card shows the outcome and leaves Needs you.
      api.update(rows({ ...pending, link_status: "active", steer_holder_session_id: null, steer_holder_title: "" }));
      const card2 = api.renderSteerCard({ item_id: "m9", kind: "workflow_steer", body: "", data: { linkId: 42, runId: pending.run_id } });
      expect(card2.innerHTML).not.toContain("gw-steer-approve");
      expect(card2.innerHTML).toContain("Approved");
      expect(tray.hidden).toBe(true);
      api.update(rows({ ...pending, mode: "watch", link_status: "denied" }));
      expect(api.renderSteerCard({ item_id: "m9", kind: "workflow_steer", body: "", data: { linkId: 42, runId: pending.run_id } }).innerHTML).toContain("Denied");

      // A tracked run waiting at an ask is in Needs you and tagged tracked; once released it is neither.
      const tracked = { proposal_id: null, link_id: 7, mode: "watch", link_status: "active", run_id: "d00dfeed-1111-4111-8111-111111111111",
        run_status: "waiting", ask_kind: "clarification", ask_event_id: 5, run_note: "Which provider?", proposal_status: "applied",
        workflow_name: "Factory Task", created_at: "2026-11-29T02:00:00Z" };
      api.update(rows(tracked));
      expect(tray.hidden).toBe(false);
      expect(tray.innerHTML).toContain("d00dfeed");
      expect(active.innerHTML).toContain(">tracked<");
      const ask = api.renderAskCard({ item_id: "m11", kind: "workflow_ask", body: "Which provider?",
        data: { linkId: 7, runId: tracked.run_id, askEventId: 5, workflowName: "Factory Task" } });
      expect(ask.innerHTML).toContain("Waiting on");
      // The session untracked a run it requested itself: its row stays, but nothing asks the human here.
      const releasedOwn = { ...tracked, proposal_id: "eeee1111-2222-4222-8222-222222222222", mode: "requested", link_status: "released" };
      api.update(rows(releasedOwn));
      expect(tray.hidden).toBe(true);
      expect(active.innerHTML).not.toContain(">tracked<");
      expect(active.innerHTML).toContain(">untracked<");
      const ask2 = api.renderAskCard({ item_id: "m12", kind: "workflow_ask", body: "Which provider?",
        data: { proposalId: releasedOwn.proposal_id, runId: tracked.run_id, askEventId: 5, workflowName: "Factory Task" } });
      expect(ask2.innerHTML).not.toContain("Waiting on");
      expect(ask2.innerHTML).not.toContain("gw-reply");
      api.update(rows({ ...tracked, link_status: "released" }));
      expect(tray.hidden).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });
});

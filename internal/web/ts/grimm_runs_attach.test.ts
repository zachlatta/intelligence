import { describe, expect, test } from "bun:test";
import type { GrimmWorkflowItem } from "./grimm/types.ts";
import { loadGrimmRuns } from "./testutil/grimm.ts";

// grimm_runs.js with items attached from other sessions: external proposals (including non-run
// workflow edits) and direct waiting runs with no proposal, kept current in every inline copy and
// the pinned "Needs you" tray when they are decided elsewhere.

describe("grimm_runs.js cross-session items", () => {
  test("renders attached proposals and direct runs, and updates every copy when decided", async () => {
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-b" data-status="active"></div><section id="g-needs-tray"></section>
        <div class="g-msg grimm" data-id="t1.1"><div class="gw-msg-actions" hidden></div></div></body>`,
      { grimmMd: (s) => "<p>" + s + "</p>" },
    );
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const msgNode = dom.document.querySelector(".g-msg") as unknown as HTMLElement;
      const slot = msgNode.querySelector(".gw-msg-actions") as unknown as HTMLElement;

      const extProp = {
        item_key: "4e01431f-1111-4111-8111-111111111111", source: "attached", proposal_operation: "run",
        proposal_id: "4e01431f-1111-4111-8111-111111111111", workflow_name: "Factory Task", host: "host-1",
        summary: "Proposal from Session A", input: "Ship cross-session feature", proposal_status: "pending",
        run_id: null, run_status: "",
      };
      const defProp = {
        item_key: "a0246d0f-2222-4222-8222-222222222222", source: "attached", proposal_operation: "update",
        proposal_id: "a0246d0f-2222-4222-8222-222222222222", workflow_name: "Factory Task", host: "host-1",
        summary: "Update workflow instructions", input: "", proposal_status: "pending", run_id: null, run_status: "",
      };
      const directRun = {
        item_key: "77777777-3333-4333-8333-333333333333", source: "attached", proposal_operation: "",
        proposal_id: null, workflow_name: "OpenWhoop Track", host: "host-1", summary: "Direct run without proposal",
        proposal_status: "", run_id: "77777777-3333-4333-8333-333333333333", run_status: "waiting",
        step_title: "Zach sign-off", step_kind: "signoff", require_human_signoff: true, ask_kind: "signoff",
        run_note: "Approve OpenWhoop release?",
        ask_prefill: { id: "pf-1", ask_event_id: 9, reply_text: "Ship it", recommendation: "approve", note: "Tests green" },
      };
      // Rows as the grimm_workflow_runs view returns them, nulls included.
      const rows = (...items: object[]) => items as unknown as GrimmWorkflowItem[];

      api.update(rows(extProp, defProp, directRun));
      api.setMessageAttachments("t1.1", [
        { itemKey: extProp.item_key, proposalId: extProp.proposal_id, note: "From Session A" },
        { itemKey: defProp.item_key, proposalId: defProp.proposal_id, note: "Workflow update" },
        { itemKey: directRun.item_key, runId: directRun.run_id, note: "OpenWhoop sign-off" },
      ]);
      api.syncMessageActions(msgNode, "Attached three external items for you.", "t1.1");

      expect(slot.hidden).toBe(false);
      // Pending proposals show once, in the Needs you tray; the inline slot defers to it.
      expect(slot.innerHTML).not.toContain(extProp.proposal_id);
      expect(slot.innerHTML).not.toContain(defProp.proposal_id);
      expect(tray.innerHTML).toContain("Approve &amp; start");
      expect(slot.innerHTML).toContain("Approve sign-off"); // a direct run without proposal_id
      expect(slot.innerHTML).toContain("Ship it"); // its ask_prefill

      // A non-run workflow definition proposal shows Approve and Deny, without Edit.
      const defCardStart = tray.innerHTML.indexOf(defProp.proposal_id);
      expect(defCardStart).toBeGreaterThanOrEqual(0);
      const defRest = tray.innerHTML.slice(defCardStart);
      const nextCard = [extProp.proposal_id, directRun.run_id].map((id) => defRest.indexOf(id, 1)).filter((i) => i > 0);
      const defChunk = nextCard.length ? defRest.slice(0, Math.min(...nextCard)) : defRest;
      expect(defChunk).toContain(">Approve<");
      expect(defChunk).not.toContain("gw-edit-btn");

      // A standalone attach card for the direct run (no proposal_id), placed in the page.
      const attDirect = api.renderAttachCard({
        item_id: "m500",
        kind: "workflow_attach",
        body: "Direct sign-off",
        data: { itemKey: directRun.run_id, runId: directRun.run_id, workflowName: "OpenWhoop Track", targetKind: "ask", askKind: "signoff" },
      });
      document.body.append(attDirect); // the global document is the happy-dom page
      expect(attDirect.innerHTML).toContain("Approve sign-off");
      expect(tray.innerHTML).toContain("Needs you (3)");

      // Deciding extProp and directRun updates the tray, the message slot and the attach card.
      api.update(rows(
        { ...extProp, proposal_status: "applied", run_id: "99999999-4444-4444-8444-444444444444", run_status: "queued" },
        defProp,
        { ...directRun, run_status: "running" },
      ));
      expect(tray.innerHTML).toContain("Needs you (1)");
      expect(slot.innerHTML).not.toContain("Approve &amp; start");
      expect(slot.innerHTML).not.toContain("Approve sign-off");
      expect(attDirect.className).toContain("gw-st-muted");
      expect(attDirect.innerHTML).not.toContain("Approve sign-off");
    } finally {
      await dom.cleanup();
    }
  });

  test("inline message actions and the Needs you tray", async () => {
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-1" data-secrets-configured="true"></div><section id="g-needs-tray" class="gw-tray" hidden></section>
        <div class="g-msg grimm" data-id="t1.5"><div class="gw-msg-actions" hidden></div></div></body>`,
      { grimmMd: (t) => "<p>" + t + "</p>" },
    );
    try {
      let phoneViewport = false;
      const matchMedia = (q: string) => ({ matches: q.includes("720px") ? phoneViewport : false });
      (globalThis as Record<string, unknown>).matchMedia = matchMedia;
      (dom.window as unknown as Record<string, unknown>).matchMedia = matchMedia;
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const msgNode = dom.document.querySelector(".g-msg") as unknown as HTMLElement;
      const actionsSlot = msgNode.querySelector(".gw-msg-actions") as unknown as HTMLElement;
      const trayParent = tray.parentNode as unknown as Node;

      const propPending = {
        proposal_id: "f115fabe-1111-4111-8111-111111111111", workflow_name: "Factory Task", host: "host-1", repo: "/w/app",
        summary: "Add OAuth state validation", input: "Validate OAuth state parameter.", proposal_status: "pending",
        run_id: "", run_status: "", created_at: "2026-11-29T01:00:00Z",
      };
      const askWaiting = {
        proposal_id: "aaaa1111-2222-4222-8222-222222222222", workflow_name: "Factory Task", host: "host-1", summary: "Deploy worker",
        proposal_status: "applied", run_id: "c0ffee12-3333-4333-8333-333333333333", run_status: "waiting", ask_kind: "clarification",
        ask_event_id: 11, step_title: "Implement", run_note: "Which region should we target?",
        ask_prefill: { id: "pf-ask-1", ask_event_id: 11, reply_text: "us-east-1", recommendation: "answer", note: "Matches prod" },
        created_at: "2026-11-29T01:01:00Z",
      };
      const signoffWaiting = {
        proposal_id: "bbbb2222-4444-4444-8444-444444444444", workflow_name: "Factory Task", host: "host-1", summary: "Billing retry fix",
        proposal_status: "applied", run_id: "27b3ef20-5555-4555-8555-555555555555", run_status: "waiting", ask_kind: "signoff",
        require_human_signoff: true, step_kind: "signoff", ask_event_id: 22, step_title: "Zach sign-off",
        run_note: "All 42 tests pass. Ready for sign-off.", created_at: "2026-11-29T01:02:00Z",
      };
      const runningItem = {
        proposal_id: "cccc3333-6666-4666-8666-666666666666", workflow_name: "Factory Task", proposal_status: "applied",
        run_id: "99998888-7777-4777-8777-777777777777", run_status: "running", created_at: "2026-11-29T01:03:00Z",
      };
      const rows = (...items: object[]) => items as unknown as GrimmWorkflowItem[];
      api.update(rows(propPending, askWaiting, signoffWaiting, runningItem));

      // 1. Only explicit IDs count as references: no loose text, unknown or non-pending IDs, or substrings.
      expect(api.findMentionedPending("Please approve the pending proposal and sign off the run.")).toEqual([]);
      expect(api.findMentionedPending("Proposal deadbeef and run 99998888 are done.")).toEqual([]);
      expect(api.findMentionedPending("Commit af115fabe1 touched auth.")).toEqual([]);
      const explicit = api.findMentionedPending("Proposal f115fabe needs your Approve, run c0ffee12 has a question, and run 27b3ef20 is at your sign-off. Also [attach:f115fabe].");
      expect(explicit.map((x) => x.proposal_id)).toEqual([propPending.proposal_id, askWaiting.proposal_id, signoffWaiting.proposal_id]);

      // 2. Inline actions under a manager message defer to #g-needs-tray when it is there.
      const text = "Proposal f115fabe needs Approve, and run c0ffee12 asks a question.";
      api.setMessageAttachments("t1.5", [
        { proposalId: propPending.proposal_id, note: "Ready for your approval" },
        { proposalId: signoffWaiting.proposal_id, note: "" },
      ]);
      api.syncMessageActions(msgNode, text, "t1.5");
      expect(actionsSlot.hidden).toBe(true);

      // 2a. Without the tray the message shows the three deduped cards itself.
      tray.remove();
      api.syncMessageActions(msgNode, text, "t1.5");
      expect(actionsSlot.hidden).toBe(false);
      for (const want of ["Approve &amp; start", "Edit", "Deny", "Ready for your approval", "Send answer", "us-east-1", "Approve sign-off", "Zach only"]) {
        expect(actionsSlot.innerHTML).toContain(want);
      }
      // the proposal shows once although it is both attached and mentioned
      expect(actionsSlot.innerHTML.match(/data-scope-key="msg:t1\.5:/g)?.length).toBe(3);
      trayParent.appendChild(tray as unknown as Node);
      api.syncMessageActions(msgNode, text, "t1.5");

      // 2b. Standalone workflow_attach cards, for a turn with no manager message, placed in the page.
      const attPropNode = api.renderAttachCard({
        item_id: "m901", kind: "workflow_attach", body: "Standalone proposal attach",
        data: { proposalId: propPending.proposal_id, workflowName: "Factory Task", targetKind: "proposal" },
      });
      const attSignNode = api.renderAttachCard({
        item_id: "m902", kind: "workflow_attach", body: "Standalone sign-off attach",
        data: { proposalId: signoffWaiting.proposal_id, runId: signoffWaiting.run_id, workflowName: "Factory Task", targetKind: "ask", askKind: "signoff" },
      });
      document.body.append(attPropNode, attSignNode); // the global document is the happy-dom page
      expect(attPropNode.innerHTML).toContain("Approve &amp; start");
      expect(attPropNode.innerHTML).toContain("Standalone proposal attach");
      expect(attSignNode.innerHTML).toContain("Approve sign-off");
      expect(attSignNode.innerHTML).toContain("Zach only");

      // 3. The pinned tray lists all three with their buttons, expanded on desktop.
      expect(tray.hidden).toBe(false);
      expect(tray.classList.contains("is-collapsed")).toBe(false);
      for (const want of ["Needs you (3)", "Approve &amp; start", "Send answer", "Approve sign-off"]) expect(tray.innerHTML).toContain(want);

      // 3b. On a phone (<=720px) it starts as a collapsed bar.
      phoneViewport = true;
      api.renderTray();
      expect(tray.classList.contains("is-collapsed")).toBe(true);
      expect(tray.innerHTML).toContain('aria-expanded="false"');
      expect(tray.innerHTML).toContain("Needs you (3)");
      phoneViewport = false;
      api.renderTray();

      // 4. Resolving items updates the count, clears message actions and mutes attach cards.
      api.update(rows(
        { ...propPending, proposal_status: "applied", run_id: "newrun11-1111-4111-8111-111111111111", run_status: "queued" },
        askWaiting,
        signoffWaiting,
      ));
      expect(tray.innerHTML).toContain("Needs you (2)");
      expect(actionsSlot.innerHTML).not.toContain("Approve &amp; start");
      expect(attPropNode.className).toContain("gw-st-muted");
      expect(attPropNode.innerHTML).not.toContain("Approve &amp; start");

      api.update(rows(
        { ...propPending, proposal_status: "applied", run_id: "newrun11-1111-4111-8111-111111111111", run_status: "running" },
        { ...askWaiting, run_status: "running" },
        { ...signoffWaiting, run_status: "running" },
      ));
      expect(tray.hidden).toBe(true);
      expect(actionsSlot.hidden).toBe(true);
      expect(attSignNode.className).toContain("gw-st-muted");
      expect(attSignNode.innerHTML).not.toContain("Approve sign-off");
    } finally {
      await dom.cleanup();
    }
  });
});

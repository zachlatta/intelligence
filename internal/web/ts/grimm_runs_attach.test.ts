import { describe, expect, test } from "bun:test";
import type { GrimmWorkflowItem } from "./grimm/types.ts";
import { grimmPageHTML, loadGrimm, loadGrimmRuns, sessionStream } from "./testutil/grimm.ts";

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
      // Pending proposals' cards show once, in the Needs you tray; the inline slot defers to it
      // and offers only the group's Approve all.
      expect(slot.innerHTML).not.toContain(`data-scope-key="msg:t1.1:${extProp.proposal_id}"`);
      expect(slot.innerHTML).not.toContain(`data-scope-key="msg:t1.1:${defProp.proposal_id}"`);
      expect(slot.querySelector(".gw-batch-approve")?.textContent).toBe("Approve all (2)");
      expect(tray.innerHTML).toContain("Approve &amp; start");
      expect(slot.innerHTML).toContain("Approve sign-off"); // a direct run without proposal_id
      expect(slot.innerHTML).toContain("Ship it"); // its ask_prefill

      // A non-run workflow definition proposal shows Approve and Deny, without Edit.
      const defCardStart = tray.innerHTML.indexOf(`data-scope-key="tray:${defProp.proposal_id}"`);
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

  test("batch approve: one click approves a message's group of plain pending proposals", async () => {
    type Fetched = { url: string; method: string; body: unknown };
    const calls: Fetched[] = [];
    let answer: (v: unknown) => void = () => {};
    const fetch = async (url: string, init?: RequestInit) => {
      calls.push({ url, method: String(init?.method ?? "GET"), body: init?.body ? JSON.parse(String(init.body)) : undefined });
      if (url !== "/api/workflow-proposals/approve-batch") {
        return { ok: true, status: 200, json: async () => ({ rows: [] }), text: async () => JSON.stringify({ rows: [] }) };
      }
      const results = await new Promise((resolve) => { answer = resolve; });
      return { ok: true, status: 200, text: async () => JSON.stringify({ results }) };
    };
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-1"></div><section id="g-needs-tray" class="gw-tray" hidden></section>
        <div class="g-msg grimm" data-id="t2.1"><div class="gw-msg-actions" hidden></div></div></body>`,
      { grimmMd: (t) => "<p>" + t + "</p>", fetch },
    );
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const msgNode = dom.document.querySelector(".g-msg") as unknown as HTMLElement;
      const slot = msgNode.querySelector(".gw-msg-actions") as unknown as HTMLElement;
      const prop = (n: number, extra: object = {}) => ({
        item_key: `${n}${n}${n}${n}aaaa-1111-4111-8111-11111111111${n}`, proposal_id: `${n}${n}${n}${n}aaaa-1111-4111-8111-11111111111${n}`,
        proposal_operation: "run", workflow_name: "Factory Task", host: "host-1", summary: `Task ${n}`, input: `Do task ${n}`,
        proposal_status: "pending", run_id: null, run_status: "", secret_slot_count: 0, created_at: `2026-11-29T01:0${n}:00Z`, ...extra,
      });
      const p1 = prop(1), p2 = prop(2), p3 = prop(3);
      const withPrefill = prop(4, { proposal_prefill: { id: "pf-4", summary: "Better title", recommendation: "edit", note: "Tighten it" } });
      const withSecrets = prop(5, { secret_slot_count: 1 });
      const signoff = {
        item_key: "66666666-aaaa-4aaa-8aaa-aaaaaaaaaaaa", proposal_id: "66666666-aaaa-4aaa-8aaa-aaaaaaaaaaaa", proposal_status: "applied",
        workflow_name: "Factory Task", run_id: "66666666-3333-4333-8333-333333333333", run_status: "waiting", ask_kind: "signoff",
        require_human_signoff: true, step_kind: "signoff", run_note: "Ready to ship?", created_at: "2026-11-29T01:09:00Z",
      };
      const rows = (...items: object[]) => items as unknown as GrimmWorkflowItem[];
      const all = [p1, p2, p3, withPrefill, withSecrets, signoff];
      api.update(rows(...all));
      api.setMessageAttachments("t2.1", all.map((r) => ({ itemKey: r.item_key, proposalId: r.proposal_id, note: "" })));
      api.syncMessageActions(msgNode, "Six things for you.", "t2.1");

      // The message shows the group bar; the cards themselves stay in the tray only.
      expect(slot.hidden).toBe(false);
      const bar = () => slot.querySelector(".gw-batch") as unknown as HTMLElement;
      expect(bar()).toBeTruthy();
      expect(bar().textContent).toContain("Approve all (3)");
      expect(bar().textContent).toContain("2 need individual review");
      expect(bar().textContent).toContain("1 asks for secrets: approve on its own card");
      for (const r of [p1, p2, p3]) expect(bar().innerHTML).toContain(r.summary);
      expect(bar().innerHTML).not.toContain(withPrefill.summary);
      expect(bar().textContent).toContain("Review in Needs you");
      expect(slot.innerHTML).not.toContain('data-scope-key="msg:');
      const btn = bar().querySelector(".gw-batch-approve") as unknown as HTMLButtonElement;
      expect(btn.className).toContain("gw-batch-btn");
      // The expanded tray offers the same group approval.
      expect(tray.querySelector(".gw-tray-head .gw-batch")?.textContent).toContain("Approve all (3)");

      // An open deny form takes its proposal out of the group.
      (tray.querySelector(`.gw-tray-item[data-item-key="${p3.item_key}"] .gw-reject`) as unknown as HTMLButtonElement).click();
      api.syncMessageActions(msgNode, "Six things for you.", "t2.1");
      expect(bar().textContent).toContain("Approve all (2)");
      expect(bar().textContent).toContain("3 need individual review");
      (tray.querySelector(`.gw-tray-item[data-item-key="${p3.item_key}"] .gw-cancel-deny`) as unknown as HTMLButtonElement).click();
      api.syncMessageActions(msgNode, "Six things for you.", "t2.1");
      expect(bar().textContent).toContain("Approve all (3)");

      // Two steps, inline: the first click asks to confirm, Cancel goes back, nothing is sent.
      (bar().querySelector(".gw-batch-approve") as unknown as HTMLButtonElement).click();
      expect(bar().querySelector(".gw-batch-confirm")?.textContent).toContain("Confirm: approve 3");
      (bar().querySelector(".gw-batch-cancel") as unknown as HTMLButtonElement).click();
      expect(bar().querySelector(".gw-batch-confirm")).toBeNull();
      expect(calls.filter((c) => c.url.includes("approve-batch"))).toEqual([]);

      (bar().querySelector(".gw-batch-approve") as unknown as HTMLButtonElement).click();
      (bar().querySelector(".gw-batch-confirm") as unknown as HTMLButtonElement).click();
      await new Promise((r) => setTimeout(r, 0));
      expect(calls.filter((c) => c.url.includes("approve-batch"))).toEqual([
        { url: "/api/workflow-proposals/approve-batch", method: "POST", body: { ids: [p1.proposal_id, p2.proposal_id, p3.proposal_id] } },
      ]);
      // While it runs, the included proposals are busy everywhere.
      expect(bar().textContent).toContain("Approving 3…");
      expect((tray.querySelector(`.gw-tray-item[data-item-key="${p1.item_key}"] .gw-approve`) as unknown as HTMLButtonElement).disabled).toBe(true);
      expect((tray.querySelector(`.gw-tray-item[data-item-key="${withPrefill.item_key}"] .gw-approve`) as unknown as HTMLButtonElement).disabled).toBe(false);

      answer([
        { id: p1.proposal_id, status: "approved" },
        { id: p2.proposal_id, status: "conflict", message: "proposal is applied" },
        { id: p3.proposal_id, status: "error", message: "host-1 is not connected" },
      ]);
      await new Promise((r) => setTimeout(r, 0));
      await new Promise((r) => setTimeout(r, 0));
      expect(bar().textContent).toContain("2 approved · 1 failed: Task 3: host-1 is not connected");
      expect((tray.querySelector(`.gw-tray-item[data-item-key="${p1.item_key}"] .gw-approve`) as unknown as HTMLButtonElement).disabled).toBe(false);

      // The stream's update recomputes the group: one plain proposal left is no group.
      api.update(rows({ ...p1, proposal_status: "applied", run_id: "r1", run_status: "queued" }, { ...p2, proposal_status: "applied" }, p3, withPrefill, withSecrets, signoff));
      expect(bar().textContent).toContain("2 approved · 1 failed");
      expect(bar().querySelector(".gw-batch-approve")).toBeNull();
      expect(tray.querySelector(".gw-tray-head .gw-batch")).toBeNull();

      // All approved reads as one count.
      const q1 = prop(7), q2 = prop(8);
      api.update(rows(q1, q2));
      api.setMessageAttachments("t2.1", [q1, q2].map((r) => ({ itemKey: r.item_key, proposalId: r.proposal_id, note: "" })));
      api.syncMessageActions(msgNode, "Two more.", "t2.1");
      expect(bar().textContent).toContain("Approve all (2)");
      expect(bar().textContent).not.toContain("individual review");
      (bar().querySelector(".gw-batch-approve") as unknown as HTMLButtonElement).click();
      (bar().querySelector(".gw-batch-confirm") as unknown as HTMLButtonElement).click();
      await new Promise((r) => setTimeout(r, 0));
      answer([{ id: q1.proposal_id, status: "approved" }, { id: q2.proposal_id, status: "approved" }]);
      await new Promise((r) => setTimeout(r, 0));
      await new Promise((r) => setTimeout(r, 0));
      expect(bar().textContent).toContain("2 approved");
      expect(bar().textContent).not.toContain("failed");
    } finally {
      await dom.cleanup();
    }
  });

  test("batch approve caps a group at 10, the most one batch takes", async () => {
    const calls: { url: string; body: unknown }[] = [];
    const fetch = async (url: string, init?: RequestInit) => {
      calls.push({ url, body: init?.body ? JSON.parse(String(init.body)) : undefined });
      const ids = url.includes("approve-batch") ? (JSON.parse(String(init?.body)).ids as string[]) : [];
      return { ok: true, status: 200, json: async () => ({ rows: [] }), text: async () => JSON.stringify({ rows: [], results: ids.map((id) => ({ id, status: "approved" })) }) };
    };
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-1"></div><section id="g-needs-tray" class="gw-tray" hidden></section>
        <div class="g-msg grimm" data-id="t3.1"><div class="gw-msg-actions" hidden></div></div></body>`,
      { grimmMd: (t) => "<p>" + t + "</p>", fetch },
    );
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const msgNode = dom.document.querySelector(".g-msg") as unknown as HTMLElement;
      const slot = msgNode.querySelector(".gw-msg-actions") as unknown as HTMLElement;
      const props = Array.from({ length: 12 }, (_, i) => {
        const id = `${String(i).padStart(2, "0")}00aaaa-1111-4111-8111-111111111111`;
        return {
          item_key: id, proposal_id: id, proposal_operation: "run", workflow_name: "Factory Task", host: "host-1",
          summary: `Task ${i}`, input: `Do task ${i}`, proposal_status: "pending", run_id: null, run_status: "",
          secret_slot_count: 0, created_at: `2026-11-29T01:${String(i).padStart(2, "0")}:00Z`,
        };
      });
      api.update(props as unknown as GrimmWorkflowItem[]);
      api.setMessageAttachments("t3.1", props.map((r) => ({ itemKey: r.item_key, proposalId: r.proposal_id, note: "" })));
      api.syncMessageActions(msgNode, "Twelve tasks.", "t3.1");

      for (const bar of [slot.querySelector(".gw-batch"), tray.querySelector(".gw-tray-head .gw-batch")] as unknown as HTMLElement[]) {
        expect(bar.textContent).toContain("Approve all (10)");
        expect(bar.textContent).toContain("2 more after these");
        expect(bar.querySelectorAll(".gw-batch-list [data-batch-id]").length).toBe(10);
      }
      const bar = () => slot.querySelector(".gw-batch") as unknown as HTMLElement;
      (bar().querySelector(".gw-batch-approve") as unknown as HTMLButtonElement).click();
      expect(bar().querySelector(".gw-batch-confirm")?.textContent).toContain("Confirm: approve 10");
      (bar().querySelector(".gw-batch-confirm") as unknown as HTMLButtonElement).click();
      await new Promise((r) => setTimeout(r, 0));
      await new Promise((r) => setTimeout(r, 0));
      const sent = calls.filter((c) => c.url.includes("approve-batch"));
      expect(sent.length).toBe(1);
      expect((sent[0]!.body as { ids: string[] }).ids).toEqual(props.slice(0, 10).map((r) => r.proposal_id));
      expect(bar().textContent).toContain("10 approved");
    } finally {
      await dom.cleanup();
    }
  });
});

// grimm.js merges a manager turn's workflow cards (workflow_request and workflow_attach rows) into
// the turn's reply, once per item, so the reply carries the cards and their Approve all.
describe("grimm.js turn merging of workflow cards", () => {
  const prop = (n: number) => {
    const id = `${n}${n}${n}${n}aaaa-1111-4111-8111-111111111111`;
    return {
      item_key: id, proposal_id: id, proposal_operation: "run", workflow_name: "Factory Task", host: "host-1",
      summary: `Task ${n}`, input: `Do task ${n}`, proposal_status: "pending", run_id: null, run_status: "",
      secret_slot_count: 0, created_at: `2026-11-29T01:0${n}:00Z`,
    };
  };
  const at = (s: number) => `2026-11-29T02:00:${String(s).padStart(2, "0")}Z`;
  const load = () => loadGrimm(grimmPageHTML({ dataset: { session: "sess-1", capLimit: "100" } }), { withRuns: true });

  test("two workflow requests in one turn merge into the reply with Approve all (2)", async () => {
    const { dom, runs } = load();
    try {
      if (!runs) throw new Error("grimm_runs.js did not load");
      const p1 = prop(1), p2 = prop(2);
      runs.update([p1, p2] as unknown as GrimmWorkflowItem[]);
      sessionStream().emit("thread", {
        reset: true, more: false, items: [
          { item_id: "m1", at: at(0), kind: "human", body: "Queue both tasks" },
          { item_id: "m2", at: at(1), kind: "workflow_request", body: "Task 1", data: { proposalId: p1.proposal_id, workflowName: "Factory Task" } },
          { item_id: "m3", at: at(2), kind: "workflow_request", body: "Task 2", data: { proposalId: p2.proposal_id, workflowName: "Factory Task" } },
          { item_id: "t1.1", at: at(3), kind: "assistant_message", body: "Requested both." },
        ],
      });
      const box = dom.document.getElementById("g-items") as unknown as HTMLElement;
      const msg = box.querySelector('[data-id="t1.1"]') as unknown as HTMLElement;
      expect(msg).not.toBeNull();
      expect(msg.querySelector(".gw-batch-approve")?.textContent).toBe("Approve all (2)");
      // The request rows render only through the reply, not as cards of their own.
      expect(box.querySelector('[data-id="m2"]')).toBeNull();
      expect(box.querySelector('[data-id="m3"]')).toBeNull();
    } finally {
      await dom.cleanup();
    }
  });

  const runsEvent = (...items: object[]) => sessionStream().emit("workflow_runs", { items });
  const turn = (p: { proposal_id: string }, withAttach = false) => sessionStream().emit("thread", {
    reset: true, more: false, items: [
      { item_id: "m1", at: at(0), kind: "human", body: "Queue it" },
      { item_id: "m2", at: at(1), kind: "workflow_request", body: "Task", data: { proposalId: p.proposal_id, workflowName: "Factory Task" } },
      ...(withAttach ? [{ item_id: "m3", at: at(2), kind: "workflow_attach", body: "Approve this", data: { itemKey: p.proposal_id, proposalId: p.proposal_id, targetKind: "proposal" } }] : []),
      { item_id: "t1.1", at: at(3), kind: "assistant_message", body: "Requested it." },
    ],
  });

  test("a request that no longer needs the human keeps its status card in the turn", async () => {
    const { dom } = load();
    try {
      const box = dom.document.getElementById("g-items") as unknown as HTMLElement;
      // Approved into a running run.
      const running = { ...prop(4), proposal_status: "applied", run_id: "44440000-1111-4111-8111-111111111111", run_status: "running" };
      runsEvent(running);
      turn(running, true);
      const card = box.querySelector('[data-id="m2"]') as unknown as HTMLElement;
      expect(card).not.toBeNull();
      expect(card.textContent).not.toContain("Approve & start");
      expect(card.textContent?.toLowerCase()).toContain("running");
      expect(box.querySelectorAll(".gw-card").length).toBe(1); // the attach stays merged: one card
      expect(box.querySelector('[data-id="m3"]')).toBeNull();
      expect(box.querySelector('[data-id="t1.1"] .gw-batch-approve')).toBeNull();

      // Denied.
      const denied = { ...prop(5), proposal_status: "denied" };
      runsEvent(denied);
      turn(denied);
      const deniedCard = box.querySelector('[data-id="m2"]') as unknown as HTMLElement;
      expect(deniedCard).not.toBeNull();
      expect(deniedCard.textContent?.toLowerCase()).toContain("denied");
    } finally {
      await dom.cleanup();
    }
  });

  test("a merged request comes back as its status card once it is approved", async () => {
    const { dom } = load();
    try {
      const box = dom.document.getElementById("g-items") as unknown as HTMLElement;
      const p1 = prop(6), p2 = prop(7);
      runsEvent(p1, p2);
      sessionStream().emit("thread", {
        reset: true, more: false, items: [
          { item_id: "m1", at: at(0), kind: "human", body: "Queue both" },
          { item_id: "m2", at: at(1), kind: "workflow_request", body: "Task 6", data: { proposalId: p1.proposal_id, workflowName: "Factory Task" } },
          { item_id: "m3", at: at(2), kind: "workflow_request", body: "Task 7", data: { proposalId: p2.proposal_id, workflowName: "Factory Task" } },
          { item_id: "t1.1", at: at(3), kind: "assistant_message", body: "Requested both." },
        ],
      });
      expect(box.querySelector('[data-id="m2"]')).toBeNull();
      expect(box.querySelector('[data-id="t1.1"] .gw-batch-approve')?.textContent).toBe("Approve all (2)");

      runsEvent({ ...p1, proposal_status: "applied", run_id: "66660000-1111-4111-8111-111111111111", run_status: "running" }, p2);
      const card = box.querySelector('[data-id="m2"]') as unknown as HTMLElement;
      expect(card).not.toBeNull();
      expect(card.textContent).not.toContain("Approve & start");
      expect(card.textContent?.toLowerCase()).toContain("running");
      expect(box.querySelector('[data-id="m3"]')).toBeNull(); // still pending: still in the reply
      expect(box.querySelector('[data-id="t1.1"] .gw-batch-approve')).toBeNull(); // one pending left is no group
      // The status card sits in the turn, before the reply.
      const order = [...box.querySelectorAll("[data-id]")].map((n) => (n as unknown as HTMLElement).dataset.id);
      expect(order.indexOf("m2") < order.indexOf("t1.1")).toBe(true);
      expect(order.indexOf("m1") < order.indexOf("m2")).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });

  test("a workflow request and an attach of the same proposal in one turn show one card", async () => {
    const { dom, runs } = load();
    try {
      if (!runs) throw new Error("grimm_runs.js did not load");
      const p1 = prop(3);
      runs.update([p1] as unknown as GrimmWorkflowItem[]);
      const attached: { id: string; list: { itemKey?: string; note?: string }[] }[] = [];
      const orig = runs.setMessageAttachments.bind(runs);
      runs.setMessageAttachments = (id, list) => { attached.push({ id, list: [...list] }); orig(id, list); };
      sessionStream().emit("thread", {
        reset: true, more: false, items: [
          { item_id: "m1", at: at(0), kind: "human", body: "Queue it" },
          { item_id: "m2", at: at(1), kind: "workflow_request", body: "Task 3", data: { proposalId: p1.proposal_id, workflowName: "Factory Task" } },
          { item_id: "m3", at: at(2), kind: "workflow_attach", body: "Needs your Approve & start", data: { itemKey: p1.proposal_id, proposalId: p1.proposal_id, targetKind: "proposal" } },
          { item_id: "t1.1", at: at(3), kind: "assistant_message", body: "Requested it." },
        ],
      });
      const box = dom.document.getElementById("g-items") as unknown as HTMLElement;
      expect(box.querySelector('[data-id="m2"]')).toBeNull();
      expect(box.querySelector('[data-id="m3"]')).toBeNull();
      const last = attached.filter((a) => a.id === "t1.1").at(-1);
      expect(last?.list.length).toBe(1);
      expect(last?.list[0]?.itemKey).toBe(p1.proposal_id);
      expect(last?.list[0]?.note).toBe("Needs your Approve & start");
    } finally {
      await dom.cleanup();
    }
  });
});

import { describe, expect, test } from "bun:test";
import type { GrimmWorkflowItem } from "./grimm/types.ts";
import { installDom, loadWebScript, tick } from "./testutil/dom.ts";
import type { DomEnv } from "./testutil/dom.ts";
import { loadGrimmRuns } from "./testutil/grimm.ts";

// The bundled grimm_runs.js in a fresh happy-dom page; window.grimmRuns is what grimm.js drives.

const loadRuns = (html: string, grimmMd?: (t: string) => string) => loadGrimmRuns(html, { grimmMd });

const byId = (dom: DomEnv, id: string): HTMLElement => {
  const n = dom.document.getElementById(id);
  if (!n) throw new Error(`missing #${id}`);
  return n as unknown as HTMLElement;
};

describe("grimm_runs.js", () => {
  test("renders summaries and guidance as markdown, and skips actions already in the tray", async () => {
    const { dom, api } = loadRuns(
      `<body><div id="grimm" data-session="sess-1" data-secrets-configured="true"></div>` +
        `<section id="g-needs-tray" class="gw-tray"></section></body>`,
      (t) => "<p>MD:" + t + "</p>",
    );
    try {
      const doneRun = {
        proposal_id: "11111111-1111-4111-8111-111111111111",
        workflow_name: "Factory Task",
        proposal_status: "applied",
        run_id: "22222222-2222-4222-8222-222222222222",
        run_status: "succeeded",
        done_summary: "**All green** — see audit.md",
        grimm_events: [{ kind: "input", text: "Use **markdown** here", at: "2026-11-29T01:00:00Z" }],
      };
      api.update([doneRun]);
      const card = api.renderCard({ item_id: "m1", kind: "workflow_request", data: { proposalId: doneRun.proposal_id } });
      expect(card.innerHTML).toContain("<p>MD:**All green** — see audit.md</p>");
      expect(card.innerHTML).toContain("<p>MD:Use **markdown** here</p>");

      api.update([{
        proposal_id: "f115fabe-1111-4111-8111-111111111111",
        workflow_name: "Factory Task",
        proposal_status: "pending",
        summary: "Pending proposal",
        created_at: "2026-11-29T01:00:00Z",
      }]);
      expect(byId(dom, "g-needs-tray").hidden).toBe(false);
      const msg = dom.document.createElement("div");
      msg.className = "g-msg grimm";
      msg.dataset.id = "t1.5";
      msg.innerHTML = `<div class="gw-msg-actions" hidden></div>`;
      dom.document.body.append(msg);
      api.syncMessageActions(msg as unknown as HTMLElement, "Proposal f115fabe needs approval.", "t1.5");
      const slot = msg.querySelector(".gw-msg-actions") as unknown as HTMLElement;
      expect(slot.hidden).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });

  test("the workflows panel lists active runs and folds finished ones", async () => {
    const { dom, api } = loadRuns(`<body><div id="grimm"></div><div id="g-right">
      <span id="g-wf-count" hidden></span>
      <section id="g-workflows-panel" hidden>
        <div id="g-workflows-summary"></div>
        <div id="g-workflows-active"></div>
        <details id="g-workflows-finished" hidden><summary>Finished <span id="g-workflows-finished-count"></span></summary>
          <div id="g-workflows-finished-list"></div></details>
      </section></div></body>`);
    try {
      const panel = byId(dom, "g-workflows-panel"), right = byId(dom, "g-right"), tab = byId(dom, "g-wf-count");

      // An empty list keeps the panel hidden.
      api.update([]);
      expect(panel.hidden).toBe(true);
      expect(right.classList.contains("has-workflows")).toBe(false);
      expect(tab.hidden).toBe(true);

      api.update(PANEL_ITEMS);
      expect(panel.hidden).toBe(false);
      expect(right.classList.contains("has-workflows")).toBe(true);
      expect(tab.textContent).toBe("⚡5");
      expect(tab.hidden).toBe(false);
      expect(tab.classList.contains("is-waiting")).toBe(true);
      const summary = byId(dom, "g-workflows-summary").textContent ?? "";
      for (const want of ["1 waiting", "2 running", "1 queued", "1 pending"]) expect(summary).toContain(want);

      const active = byId(dom, "g-workflows-active").innerHTML;
      for (const want of [
        "Ship mobile navbar", "Waiting on Zach · sign-off", "6/7 · Sign off", "/workflow-runs/r-wait",
        "Fix race in queue", "Sent back", "Add regression test", "1/7 · Do the work", "/workflow-runs/r-back",
        "Migrate billing webhooks", "spare-2", "3/7 · Verify", "/workflow-runs/r-run",
        "Refactor parser", "Queued", "Waiting for RAM headroom on build-1", "/workflow-runs/r-queued",
        "Add CSV export", "Pending approval", "/workflow-proposals/p-pending",
      ]) expect(active).toContain(want);
      expect(active).not.toContain("interacted");

      expect(byId(dom, "g-workflows-finished").hidden).toBe(false);
      expect(byId(dom, "g-workflows-finished-count").textContent).toBe("(3)");
      const finished = byId(dom, "g-workflows-finished-list").innerHTML;
      for (const want of ["Completed cleanup", "Succeeded", "/workflow-runs/r-done", "Broken deploy script", "Failed", "exit status 1", "Outdated task", "Stale"]) {
        expect(finished).toContain(want);
      }

      // The in-thread card keeps the full stale status text.
      const stale = api.renderCard({ item_id: "m-stale", data: { proposalId: "p-stale" }, body: "Outdated task" });
      expect(stale.innerHTML).toContain("Stale (workflow changed)");
    } finally {
      await dom.cleanup();
    }
  });

  test("redirects to /login on 401 from /api/sql when loading the host catalog", async () => {
    const dom = installDom({
      url: "https://intelligence.test/grimm/S1",
      html: `<body><div id="grimm" data-session="S1"><div id="g-items"></div></div></body>`,
    });
    try {
      const g = globalThis as unknown as Record<string, unknown>;
      g.CSS = { escape: (v: string) => v };
      const sqlCalls: string[] = [];
      g.fetch = async (url: string, init?: RequestInit) => {
        if (url === "/api/sql") {
          const body = JSON.parse(String(init?.body ?? "{}")) as { query?: string };
          sqlCalls.push(body.query ?? "");
        }
        return { ok: false, status: 401, statusText: "Unauthorized", text: async () => "" };
      };
      loadWebScript("dist/grimm_runs.js");
      const runs = window.grimmRuns!;
      runs.update([{
        item_key: "P1",
        proposal_id: "P1",
        proposal_status: "pending",
        proposal_operation: "run",
        workflow_name: "Factory Task",
        host: "h1",
        repo: "/w/app",
        summary: "Test proposal",
        input: "Do the work",
      } as unknown as GrimmWorkflowItem]);
      const card = runs.renderCard({ item_id: "card-1", kind: "workflow_request", data: { proposalId: "P1", itemKey: "P1" } });
      byId(dom, "g-items").append(card);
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

  test("displayTitle prefers readable summary over raw run_title when a proposal has started a run", async () => {
    const { dom, api } = loadRuns(`<body><div id="grimm"></div><div id="g-right">
      <span id="g-wf-count" hidden></span>
      <section id="g-workflows-panel" hidden>
        <div id="g-workflows-summary"></div>
        <div id="g-workflows-active"></div>
        <details id="g-workflows-finished" hidden><summary>Finished <span id="g-workflows-finished-count"></span></summary>
          <div id="g-workflows-finished-list"></div></details>
      </section></div></body>`);
    try {
      api.update([
        {
          proposal_id: "p-sum",
          run_id: "r-sum",
          workflow_name: "Factory Task",
          host: "build-1",
          summary: "Add readable summaries to workflow DAG cards",
          run_title: "Repo: /w/acme/intelligence Make workflow runs...",
          proposal_status: "applied",
          run_status: "running",
          run_step: 1,
          step_count: 7,
          step_title: "Do the work",
          run_updated_at: "2026-12-01T20:00:00Z",
        } as unknown as GrimmWorkflowItem,
        {
          proposal_id: "p-fallback",
          run_id: "r-fallback",
          workflow_name: "Factory Task",
          host: "build-1",
          summary: "",
          run_title: "Fallback title when summary is empty",
          proposal_status: "applied",
          run_status: "queued",
          run_step: 0,
          step_count: 7,
          step_title: "Do the work",
          run_updated_at: "2026-12-01T20:01:00Z",
        } as unknown as GrimmWorkflowItem,
      ]);
      const active = byId(dom, "g-workflows-active").innerHTML;
      expect(active).toContain("Add readable summaries to workflow DAG cards");
      expect(active).not.toContain("Repo: /w/acme/intelligence");
      expect(active).toContain("Fallback title when summary is empty");
    } finally {
      await dom.cleanup();
    }
  });
});

// Rows as the grimm_workflow_runs view returns them, nulls included.
const PANEL_ITEMS = [
  {
    proposal_id: "p-wait", run_id: "r-wait", workflow_name: "Factory Task", host: "build-1", run_title: "Ship mobile navbar",
    proposal_status: "applied", run_status: "waiting", ask_kind: "signoff", run_step: 5, step_count: 7, step_title: "Sign off",
    waiting_on: "Ready for Zach sign-off", run_updated_at: "2026-11-28T20:00:00Z",
  },
  {
    proposal_id: "p-back", run_id: "r-back", workflow_name: "Factory Task", host: "build-1", run_title: "Fix race in queue",
    proposal_status: "applied", run_status: "running", sent_back: true, last_back_reason: "Add regression test",
    run_step: 0, step_count: 7, step_title: "Do the work", run_updated_at: "2026-11-28T20:01:00Z",
  },
  {
    proposal_id: "p-run", run_id: "r-run", workflow_name: "Factory Task", host: "spare-2", run_title: "Migrate billing webhooks",
    proposal_status: "applied", run_status: "running", sent_back: false, run_step: 2, step_count: 7, step_title: "Verify",
    run_updated_at: "2026-11-28T20:02:00Z",
  },
  {
    proposal_id: "p-queued", run_id: "r-queued", workflow_name: "Factory Task", host: "build-1", run_title: "Refactor parser",
    proposal_status: "applied", run_status: "queued", queue_reason: "Waiting for RAM headroom on build-1",
    run_step: 0, step_count: 7, step_title: "Do the work", run_updated_at: "2026-11-28T20:03:00Z",
  },
  {
    proposal_id: "p-pending", run_id: null, workflow_name: "Factory Task", host: "build-1", summary: "Add CSV export",
    proposal_status: "pending", created_at: "2026-11-28T20:04:00Z",
  },
  {
    proposal_id: "p-done", run_id: "r-done", workflow_name: "Factory Task", host: "build-1", run_title: "Completed cleanup",
    proposal_status: "applied", run_status: "succeeded", run_step: 6, step_count: 7, step_title: "Land",
    run_finished_at: "2026-11-28T19:30:00Z",
  },
  {
    proposal_id: "p-fail", run_id: "r-fail", workflow_name: "Factory Task", host: "build-1", run_title: "Broken deploy script",
    proposal_status: "applied", run_status: "failed", run_error: "exit status 1", run_step: 1, step_count: 7, step_title: "Review",
    run_finished_at: "2026-11-28T19:20:00Z",
  },
  {
    proposal_id: "p-stale", run_id: null, workflow_name: "Factory Task", host: "build-1", summary: "Outdated task",
    proposal_status: "stale", created_at: "2026-11-28T19:10:00Z",
  },
] as unknown as GrimmWorkflowItem[];

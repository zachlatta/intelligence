import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import { afterText, loadPDWAccess, mountPDWAccess, pdwAccessHTML, relative, type PDWAccess } from "./lib/pdwaccess";

const WF = "00000000-0000-4000-8000-00000000000a";
const now = new Date("2026-12-20T12:00:00Z");

function access(over: Partial<PDWAccess>): PDWAccess {
  return {
    workflow_id: WF,
    v2: true,
    declared_access: "read",
    fixed_repo: "https://github.com/example/app",
    catalog_name: "pdw",
    catalog_approval: "per_run",
    catalog_delivery: "proxy",
    grant_id: null,
    grant_access: null,
    grant_approval: null,
    grant_delivery: null,
    grant_expires_at: null,
    grant_granted_by: null,
    grant_granted_at: null,
    state: "none",
    covered_by: "none",
    broader_grants: [],
    runs_get_pdw: false,
    coverage_ambiguous: false,
    effective_access: "none",
    effective_approval: "per_run",
    effective_delivery: null,
    pending_approvals: 0,
    ...over,
  };
}

const panel = (a: PDWAccess | null, pending: { id: string; runID: string; title: string; requestedAt: string }[] = []): string =>
  pdwAccessHTML(
    { access: a, pending, notice: "", error: "", loaded: true, loading: false, root: null, until: "2026-12-27T12:00", approval: "per_run", setUp: false },
    now,
  );

describe("PDW access panel", () => {
  test("first-time setup says what it sets up and asks for the setup box", () => {
    const html = panel(access({ state: "setup_needed", catalog_name: "", catalog_approval: null }));
    expect(html).toContain("PDW is not set up for this account yet");
    expect(html).toContain('id="pdw-setup"');
    expect(html).toContain("Set up PDW and grant read-only");
    // which choice becomes account policy, and which stays with this workflow
    expect(html).toContain("becomes the account's PDW approval policy");
    expect(html).toContain("Before each run (becomes the account's PDW policy)");
    expect(html).toContain("<b>This workflow only:</b> read-only access and the end date");
    expect(html).not.toContain('id="pdw-revoke"');
  });

  test("a live read grant shows its scope, expiry and the approval each run needs", () => {
    const html = panel(
      access({
        state: "granted",
        grant_id: "g1",
        grant_access: "read",
        grant_expires_at: "2026-12-22T12:00:00Z",
        grant_granted_by: "owner",
        covered_by: "workflow",
        runs_get_pdw: true,
        effective_access: "read",
        effective_delivery: "proxy",
        broader_grants: [{ id: "b1", principal_kind: "account_default", principal: "", access: "write", approval: null, delivery: null, expires_at: null }],
      }),
      [{ id: "00000000-0000-4000-8000-0000000000a1", runID: "00000000-0000-4000-8000-0000000000b1", title: "Pilot <run>", requestedAt: "2026-12-20T11:00:00Z" }],
    );
    expect(html).toContain("read-only");
    expect(html).toContain("in 2 days");
    expect(html).toContain("read tools (sql, search");
    expect(html).toContain("through this workflow&#39;s own grant");
    expect(html).toContain("Delivery: proxy, only through the gateway&#39;s /pdw/ route (the account&#39;s PDW policy)");
    expect(html).toContain("its runs fall back to the account-wide grant (read-only, PDW approved by you for each run)");
    expect(html).toContain("the run starts, but its PDW requests are refused until you approve PDW for it here; its agent may need to retry them after");
    expect(html).not.toContain("waits until you approve");
    expect(html).toContain("These runs are already running");
    expect(html).toContain('id="pdw-refresh"');
    expect(html).toContain("press Refresh to see runs that asked since the page loaded");
    expect(html).toContain("Every workflow of the account: read and write, no expiry");
    expect(html).toContain("never changes them");
    expect(html).toContain("Renew until");
    expect(html).toContain('id="pdw-revoke"');
    expect(html).toContain("Pilot &lt;run&gt;");
    expect(html).toContain('data-pdw-approve="00000000-0000-4000-8000-0000000000a1"');
    // the account's policy asks per run: "No further approval" cannot be picked
    expect(html).toMatch(/value="none"[^>]* disabled/);
  });

  test("an expired grant offers renewal and says runs get no PDW", () => {
    const html = panel(access({ state: "expired", grant_id: "g1", grant_access: "read", grant_expires_at: "2026-12-19T12:00:00Z" }));
    expect(html).toContain("expired");
    expect(html).toContain("24 hours ago");
    expect(html).toContain("Runs get no PDW</b> since the grant expired");
    expect(html).toContain(">Renew<");
  });

  test("a broader grant of the workflow's own is not offered a narrower one", () => {
    const html = panel(access({ state: "granted", grant_id: "g1", grant_access: "write", grant_expires_at: null, runs_get_pdw: true, effective_access: "write" }));
    expect(html).toContain("Revoke it first");
    expect(html).not.toContain('id="pdw-grant"');
    expect(html).toContain('id="pdw-revoke"');
  });

  test("a workflow that opts out of PDW is told so, and how to opt back in", () => {
    const html = panel(access({ declared_access: "" }));
    expect(html).toContain("opts out of PDW");
    expect(html).toContain("Default (as PDW settings say)");
    expect(html).not.toContain('id="pdw-default"');
    expect(panel(access({ v2: false, state: "not_v2" }))).toContain("Save this workflow as a V2 workflow");
  });

  test("a workflow that names no PDW access asks for read-only by default and reads start-here with it", () => {
    const html = panel(access({ declared_access: "read", declared_by_default: true, runs_get_pdw: true, covered_by: "account", effective_access: "read" }));
    expect(html).toContain('id="pdw-default"');
    expect(html).toContain("read-only PDW by default");
    expect(html).toContain("start-here");
    expect(html).toContain("No PDW");
    expect(html).not.toContain("opts out of PDW");
    // An older server's row, without the column, shows no default note.
    expect(panel(access({ declared_access: "read" }))).not.toContain('id="pdw-default"');
  });

  test("after the workflow's grant: a matching repository grant over the account's, else lost", () => {
    const repo = { id: "r1", principal_kind: "repo", principal: "github.com/example/app", access: "read", approval: "per_run", delivery: null, expires_at: null };
    const acct = { id: "a1", principal_kind: "account_default", principal: "", access: "write", approval: null, delivery: null, expires_at: null };
    expect(afterText(access({ state: "granted", broader_grants: [repo, acct] }))).toContain("fall back to the grant of the repository github.com/example/app (read-only, PDW approved by you for each run)");
    expect(afterText(access({ state: "granted", broader_grants: [acct] }))).toContain("fall back to the account-wide grant");
    expect(afterText(access({ state: "granted" }))).toContain("their next PDW request is refused");
    // no fixed project: a repository grant reaches only runs in that repository
    const loose = afterText(access({ state: "granted", fixed_repo: null, broader_grants: [{ ...repo, principal: "github.com/example/docs" }] }));
    expect(loose).toContain("only runs that work in a repository granted above keep PDW");
    expect(loose).not.toContain("refused");
    // after a revoke with the repository grant still there, nothing promises PDW ends
    const html = panel(access({ state: "none", covered_by: "repo", runs_get_pdw: true, effective_access: "read", effective_delivery: "proxy", broader_grants: [repo] }));
    expect(html).toContain("through the grant of the repository github.com/example/app");
    expect(html).not.toContain("refused.");
  });

  test("two aliases of the fixed repository that differ: ambiguous, both shown, neither promised", () => {
    const loose = { id: "r1", principal_kind: "repo", principal: "atlas", access: "read", approval: "none", delivery: null, expires_at: null };
    const strict = { id: "r2", principal_kind: "repo", principal: "github.com/example/atlas", access: "read", approval: "per_run", delivery: null, expires_at: null };
    const base = { fixed_repo: "https://github.com/example/atlas", catalog_approval: "none", broader_grants: [loose, strict] };
    // after a revoke: the repository's grants decide, and the broker takes either
    const html = panel(
      access({ ...base, state: "none", covered_by: "repo", runs_get_pdw: true, coverage_ambiguous: true, effective_access: "read", effective_approval: null, effective_delivery: "proxy" }),
    );
    expect(html).toContain("Coverage is ambiguous.");
    expect(html).toContain("atlas (read-only, no further approval) or github.com/example/atlas (read-only, PDW approved by you for each run)");
    expect(html).toContain("uses whichever it reads first");
    expect(html).toContain("depends on which of the grants above applies");
    expect(html).not.toContain("PDW requests are refused until you approve PDW for it here");
    expect(html).not.toContain("no further approval; it gets PDW as it starts");
    expect(html).toContain("Revoke all but one of them");
    // with the workflow's own grant, what follows it says the same
    const after = afterText(access({ ...base, state: "granted", covered_by: "workflow" }));
    expect(after).toContain("fall back to one of the 2 grants of this repository, which differ");
    expect(after).toContain("atlas (read-only, no further approval) or github.com/example/atlas (read-only, PDW approved by you for each run)");
    expect(after).not.toContain("they keep PDW through it");
    // aliases that agree are named together, with their shared terms
    const agree = afterText(access({ ...base, state: "granted", broader_grants: [{ ...loose, approval: "per_run" }, strict] }));
    expect(agree).toContain("the 2 grants of this repository (atlas, github.com/example/atlas), which agree (read-only, PDW approved by you for each run)");
  });

  test("Refresh reads the approvals again, so a run that asked after the page loaded shows", async () => {
    const dom = installDom({ html: `<body><div id="pdw-access"></div></body>` });
    try {
      const WF2 = "00000000-0000-4000-8000-00000000000b";
      const row = access({ workflow_id: WF2, state: "granted", grant_id: "g1", grant_access: "read", grant_expires_at: "2026-12-27T12:00:00Z", runs_get_pdw: true, effective_access: "read", covered_by: "workflow", effective_delivery: "proxy" });
      let pending: unknown[][] = [];
      let sqlCalls = 0;
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
        const q = String((JSON.parse(opts.body || "{}") as { query?: string }).query);
        if (url === "/api/sql") sqlCalls++;
        const rows = q.includes("workflow_pdw_access") ? [[row]] : pending;
        return { ok: true, status: 200, text: async () => JSON.stringify({ rows }) };
      };
      const root = dom.document.getElementById("pdw-access") as unknown as HTMLElement;
      mountPDWAccess(root, WF2, () => now);
      await tick(5);
      expect(root.innerHTML).toContain("No run is waiting.");
      expect(root.innerHTML).toContain("does not update by itself");

      // A run starts while the editor is open: nothing changes until Refresh.
      pending = [["00000000-0000-4000-8000-0000000000a2", "00000000-0000-4000-8000-0000000000b2", "Late run", "2026-12-20T11:59:00Z"]];
      await tick(5);
      expect(root.innerHTML).not.toContain("Late run");
      const before = sqlCalls;
      (root.querySelector("#pdw-refresh") as HTMLButtonElement).click();
      await tick(10);
      expect(sqlCalls).toBe(before + 2);
      expect(root.innerHTML).toContain("Late run");
      expect(root.innerHTML).toContain('data-pdw-approve="00000000-0000-4000-8000-0000000000a2"');
      expect(root.innerHTML).toContain("Refreshed at");
    } finally {
      await dom.cleanup();
    }
  });

  test("the waiting list reads only approvals the owner can still decide, as pending_approvals counts them", async () => {
    const queries: string[] = [];
    (globalThis as Record<string, unknown>).fetch = async (_url: string, opts: { method: string; body?: string }) => {
      queries.push(String((JSON.parse(opts.body || "{}") as { query?: string }).query));
      return { ok: true, status: 200, text: async () => JSON.stringify({ rows: [] }) };
    };
    await loadPDWAccess(WF);
    const list = queries.find((q) => !q.includes("workflow_pdw_access")) ?? "";
    expect(list).toContain("FROM secret_approval_status");
    expect(list).toContain("AND actionable");
    expect(list).not.toContain("status = 'pending'");
  });

  test("a decision the server refuses because the run ended shows why, and the list is read again", async () => {
    const dom = installDom({ html: `<body><div id="pdw-access"></div></body>` });
    try {
      const WF3 = "00000000-0000-4000-8000-00000000000c";
      const row = access({ workflow_id: WF3, state: "granted", grant_id: "g1", grant_access: "read", grant_expires_at: "2026-12-27T12:00:00Z", runs_get_pdw: true, effective_access: "read", effective_approval: "per_run", covered_by: "workflow", effective_delivery: "proxy", pending_approvals: 1 });
      let pending: unknown[][] = [["00000000-0000-4000-8000-0000000000a3", "00000000-0000-4000-8000-0000000000b3", "Ended run", "2026-12-20T11:00:00Z"]];
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
        if (url === "/api/sql") {
          const q = String((JSON.parse(opts.body || "{}") as { query?: string }).query);
          return { ok: true, status: 200, text: async () => JSON.stringify({ rows: q.includes("workflow_pdw_access") ? [[row]] : pending }) };
        }
        // The run ended after the page loaded: refused, and no longer listed.
        pending = [];
        return { ok: false, status: 409, text: async () => "this run has ended: its request is no longer open, and nothing was approved or denied" };
      };
      const root = dom.document.getElementById("pdw-access") as unknown as HTMLElement;
      mountPDWAccess(root, WF3, () => now);
      await tick(5);
      expect(root.innerHTML).toContain("Ended run");
      (root.querySelector('[data-pdw-approve="00000000-0000-4000-8000-0000000000a3"]') as HTMLButtonElement).click();
      await tick(10);
      expect(root.innerHTML).toContain("run has ended");
      expect(root.innerHTML).not.toContain("Ended run");
      expect(root.innerHTML).not.toContain("Approved PDW for that run.");
    } finally {
      await dom.cleanup();
    }
  });

  test("relative times", () => {
    expect(relative("2026-12-20T12:30:00Z", now)).toBe("in 30 minutes");
    expect(relative("2026-12-20T18:00:00Z", now)).toBe("in 6 hours");
    expect(relative("2026-12-17T12:00:00Z", now)).toBe("3 days ago");
  });

  test("grant, setup and revoke call the API and read the access again", async () => {
    const dom = installDom({ html: `<body><div id="pdw-access"></div></body>` });
    try {
      const calls: { url: string; method: string; body: unknown }[] = [];
      let row = access({ state: "setup_needed", catalog_name: "", catalog_approval: null });
      (globalThis as Record<string, unknown>).confirm = () => true;
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
        const body = opts.body ? JSON.parse(opts.body) : undefined;
        calls.push({ url, method: opts.method, body });
        if (url === "/api/sql") {
          const q = String((body as { query: string }).query);
          const rows = q.includes("workflow_pdw_access") ? [[row]] : [];
          return { ok: true, status: 200, text: async () => JSON.stringify({ rows }) };
        }
        if (opts.method === "PUT") row = access({ state: "granted", grant_id: "g1", grant_access: "read", grant_expires_at: "2026-12-27T12:00:00Z", runs_get_pdw: true, effective_access: "read", covered_by: "workflow" });
        if (opts.method === "DELETE") row = access({ state: "none" });
        return { ok: true, status: 200, text: async () => "{}" };
      };
      const root = dom.document.getElementById("pdw-access") as unknown as HTMLElement;
      mountPDWAccess(root, WF, () => now);
      await tick(5);
      expect(root.innerHTML).toContain("PDW is not set up");

      // Without the setup box ticked, nothing is sent.
      (root.querySelector("#pdw-grant") as HTMLButtonElement).click();
      await tick(5);
      expect(calls.filter((c) => c.method === "PUT")).toEqual([]);
      expect(root.innerHTML).toContain("Tick Set up PDW");

      const setUp = root.querySelector("#pdw-setup") as HTMLInputElement;
      setUp.checked = true;
      setUp.dispatchEvent(new dom.window.Event("change") as unknown as Event);
      (root.querySelector("#pdw-grant") as HTMLButtonElement).click();
      await tick(10);
      const put = calls.find((c) => c.method === "PUT");
      expect(put?.url).toBe(`/api/workflows/${WF}/pdw-access`);
      const sent = put?.body as { approval: string; set_up: boolean; expires_at: string };
      expect([sent.approval, sent.set_up, typeof sent.expires_at]).toEqual(["per_run", true, "string"]);
      expect(root.innerHTML).toContain("Granted: read-only PDW until");
      expect(root.innerHTML).toContain('id="pdw-revoke"');

      (root.querySelector("#pdw-revoke") as HTMLButtonElement).click();
      await tick(10);
      expect(calls.find((c) => c.method === "DELETE")?.url).toBe(`/api/workflows/${WF}/pdw-access`);
      expect(root.innerHTML).toContain("Revoked this workflow's own PDW grant. No other grant covers its runs");
      expect(root.innerHTML).toContain("no PDW grant of its own");
    } finally {
      await dom.cleanup();
    }
  });
});

describe("PDW access panel and standing read", () => {
  test("links to PDW settings, and names standing read when it covers the workflow", () => {
    const off = panel(access({}));
    expect(off).toContain('id="pdw-standing-link"');
    expect(off).toContain('href="/settings/pdw"');
    expect(off).toContain("current and future");
    const on = panel(
      access({ standing_read: true, covered_by: "standing", runs_get_pdw: true, effective_access: "read", effective_approval: "none", effective_delivery: "proxy", broader_grants: [] }),
    );
    expect(on).toContain("through standing read-only PDW for every V2 workflow (PDW settings)");
    expect(on).toContain("no further approval; it gets PDW as it starts");
    expect(on).toContain("covers this workflow&#39;s new runs");
    expect(on).toContain("its new runs follow standing read-only PDW");
  });

  test("standing full access: what a workflow gets by default, by saying read-only, and before a broker enforces it", () => {
    const full = { standing_read: true, standing_full: true, covered_by: "standing" as const, runs_get_pdw: true, effective_approval: "none", broader_grants: [] };
    const on = panel(access({ ...full, declared_access: "read", declared_by_default: true, effective_access: "write" }));
    expect(on).toContain("read and write PDW through the gateway");
    expect(on).toContain("get the full access PDW settings gives");
    const own = panel(access({ ...full, declared_access: "read", declared_by_default: false, effective_access: "read" }));
    expect(own).toContain('id="pdw-own-read"');
    expect(own).toContain("standing full access does not change it");
    const saved = panel(access({ ...full, declared_access: "read", declared_by_default: true, effective_access: "read" }));
    expect(saved).toContain("<b>Runs get</b> read-only PDW");
    expect(saved).toContain("whether the secret broker enforces it yet");
  });

  test("a grant moved to standing read says it decides only for earlier runs", () => {
    const html = panel(
      access({ state: "granted", grant_id: "g1", grant_access: "read", grant_expires_at: "2026-12-22T12:00:00Z", grant_superseded_at: "2026-12-20T11:00:00Z", standing_read: true, covered_by: "standing", runs_get_pdw: true, effective_access: "read", effective_approval: "none" }),
    );
    expect(html).toContain("moved to standing read");
    expect(html).toContain("decides only for runs that started before");
  });
});

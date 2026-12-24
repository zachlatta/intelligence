import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import { auditHTML, mountStanding, standingHTML, type StandingException, type StandingPDWRead, type StandingState } from "./lib/pdwstanding";

const G1 = "00000000-0000-4000-8000-0000000000a1";
const G2 = "00000000-0000-4000-8000-0000000000a2";

function ex(over: Partial<StandingException>): StandingException {
  return {
    id: G1,
    principal_kind: "workflow",
    principal: "00000000-0000-4000-8000-0000000000f1",
    workflow_name: "Pilot",
    access: "read",
    approval: "per_run",
    effective_approval: "per_run",
    delivery: null,
    expires_at: "2027-01-10T12:00:00Z",
    granted_by: "owner",
    granted_at: "2026-12-01T12:00:00Z",
    selectable: true,
    reason: "",
    ...over,
  };
}

function row(over: Partial<StandingPDWRead>): StandingPDWRead {
  return {
    account_id: 1,
    catalog_id: "c1",
    catalog_name: "pdw",
    catalog_approval: "per_run",
    state: "off",
    grant_id: null,
    granted_by: null,
    granted_at: null,
    blocked_reason: "",
    account_grants: [],
    exceptions: [],
    superseded: [],
    review_token: "tok",
    issuer_sealed: true,
    last_child_minted_at: null,
    full_state: "off",
    full_access_at: null,
    full_access_by: null,
    broker_enforces_full: false,
    full_review_token: "full-tok",
    read_workflows: [],
    ...over,
  };
}

const state = (r: StandingPDWRead | null, over: Partial<StandingState> = {}): StandingState => ({ row: r, selected: new Set(), confirmed: false, fullConfirmed: false, events: [], ...over });

describe("PDW settings: standing read-only access", () => {
  test("the pilot: the per_run grant is offered to move, unselected by default, and nothing is allowed until confirmed", () => {
    const r = row({ exceptions: [ex({}), ex({ id: G2, workflow_name: "Writer", access: "write", selectable: false, reason: "it allows writes: revoke it on its own first" })] });
    const html = standingHTML(state(r));
    expect(html).toContain('data-move="' + G1 + '"');
    expect(html).not.toContain('data-move="' + G2 + '"');
    expect(html).toContain("Stays: it allows writes");
    expect(html).not.toMatch(/data-move="[^"]+" checked/);
    expect(html).toContain("No grant is moved.");
    expect(html).toMatch(/id="pdw-standing-enable" disabled/);
    expect(html).toContain("every current and future V2 workflow");
    expect(html).toContain("Write access, other secrets, SSH and runs already started are not changed");
    // before confirming: the issuer's assertion list is not an access restriction (pdwMint fallback)
    expect(html).toContain('id="pdw-standing-assertion"');
    expect(html).toContain("ordinary agent token (without the workflow's identity, and read-only by the proxy)");
    expect(html).toContain("not a project or workflow access restriction");
    expect(html.indexOf("pdw-standing-assertion") < html.indexOf("pdw-standing-confirm")).toBe(true);

    const chosen = standingHTML(state(r, { selected: new Set([G1]), confirmed: true }));
    expect(chosen).toContain("moves this grant to standing read: Workflow Pilot");
    expect(chosen).toContain("1 other grant keeps deciding");
    expect(chosen).not.toMatch(/id="pdw-standing-enable" disabled/);
  });

  test("on: status, exceptions, moved grants and revoke", () => {
    const html = standingHTML(
      state(
        row({
          state: "on",
          granted_by: "owner",
          granted_at: "2026-12-20T12:00:00Z",
          exceptions: [ex({ id: G2, workflow_name: "Other" })],
          superseded: [{ id: G1, principal: "p", workflow_name: "Pilot", access: "read", approval: "per_run", expires_at: null, superseded_at: "2026-12-20T12:00:00Z", superseded_by: "owner" }],
        }),
      ),
    );
    expect(html).toContain(">on<");
    expect(html).toContain("exceptions to standing read");
    expect(html).toContain("Workflow Other: read-only, your approval of each run");
    expect(html).toContain('id="pdw-superseded"');
    expect(html).toContain('id="pdw-standing-revoke"');
    expect(html).not.toContain('id="pdw-standing-enable"');
  });

  test("an account-wide grant blocks it, and an unsealed issuer is said", () => {
    const html = standingHTML(state(row({ blocked_reason: "account_grant", issuer_sealed: false })));
    expect(html).toContain('id="pdw-standing-blocked"');
    expect(html).not.toContain('id="pdw-standing-enable"');
    expect(html).toContain("holds no PDW issuer");
    expect(html).toContain("not confirmed: no secret broker has reported");
    expect(standingHTML(state(null))).toContain("PDW is not set up for this account yet");
  });

  test("the audit names who, when and scope, escaped", () => {
    const html = auditHTML([{ at: "2026-12-20T12:00:00Z", actor: "owner<x>", action: "standing_read_enabled", scope: "read-only <scope>" }]);
    expect(html).toContain("Turned standing read-only PDW on");
    expect(html).toContain("owner&lt;x&gt;");
    expect(html).toContain("read-only &lt;scope&gt;");
    expect(auditHTML([])).toContain("No changes yet");
  });
});

describe("PDW settings: saved policy, broker enforcement and issuer reach", () => {
  test("saved on, but an older broker: not claimed as enforced", () => {
    const html = standingHTML(state(row({ state: "on", granted_at: "2026-12-20T12:00:00Z", broker_enforces_standing: false, broker_seen_at: null })));
    expect(html).toContain("on (saved)");
    expect(html).toContain("An older broker ignores it");
    expect(html).not.toContain("enforced: a secret broker");
  });

  test("enforced by a broker that reported, and the issuer's reach counts only its own children", () => {
    const html = standingHTML(
      state(
        row({
          state: "on",
          broker_enforces_standing: true,
          broker_version: "v9",
          broker_seen_at: "2026-12-20T12:00:00Z",
          issuer_sealed_at: "2026-12-19T12:00:00Z",
          children_since_issuer: 0,
          last_child_minted_at: null,
          unasserted_workflows: ["Nightly <digest>"],
        }),
      ),
    );
    expect(html).toContain("enforced: a secret broker that knows standing read (v9)");
    expect(html).toContain("minted 0 run tokens.");
    expect(html).toContain("known only when one of its runs asks");
    expect(html).toContain("not a limit on which workflows reach PDW");
    expect(html).not.toContain("read-only agent token");
    expect(html).toContain("without asserting Nightly &lt;digest&gt;");
    expect(html).not.toContain("every workflow can");
  });
});

describe("PDW settings: standing read saved but overridden", () => {
  const on = { state: "on" as const, grant_id: "s1", granted_by: "owner", granted_at: "2026-12-20T12:00:00Z" };

  test("an account-wide grant added later decides instead, with its terms", () => {
    const html = standingHTML(
      state(row({ ...on, blocked_reason: "account_grant", account_grants: [{ id: "acct-1", access: "write", approval: null, expires_at: null, granted_by: "owner" }] })),
    );
    expect(html).toContain("on (saved), but not in effect");
    expect(html).toContain("on, not in effect");
    expect(html).toContain("An account-wide PDW grant decides for every run instead");
    expect(html).toContain('data-account-grant="acct-1"');
    expect(html).toContain("read and write");
    expect(html).toContain("your approval of each run, no expiry");
    expect(html).not.toContain("read PDW with no further approval");
    expect(html).toContain('id="pdw-standing-revoke"');
  });

  test("a per_use catalog policy overrides it", () => {
    const html = standingHTML(state(row({ ...on, catalog_approval: "per_use", blocked_reason: "catalog_per_use" })));
    expect(html).toContain("on, not in effect");
    expect(html).toContain("asks for approval of every use");
    expect(html).not.toContain("read PDW with no further approval");
    expect(html).toContain('id="pdw-standing-revoke"');
  });
});

describe("PDW settings: full access over standing read", () => {
  const on = { state: "on" as const, grant_id: "s1", granted_by: "owner", granted_at: "2026-12-20T12:00:00Z" };

  test("offered only once standing read is on and in effect, and nothing is allowed until confirmed", () => {
    expect(standingHTML(state(row({})))).not.toContain('id="pdw-full"');
    expect(standingHTML(state(row({ ...on, blocked_reason: "account_grant" })))).not.toContain('id="pdw-full"');
    const html = standingHTML(state(row({ ...on, read_workflows: ["Nightly <digest>"] })));
    expect(html).toMatch(/id="pdw-full-enable" disabled/);
    expect(html).toContain("every PDW tool and every connected tool, writes and proposals included");
    expect(html).toContain("say read-only themselves and keep it: Nightly &lt;digest&gt;");
    expect(html).toContain("No run can approve a mutation");
    expect(standingHTML(state(row(on), { fullConfirmed: true }))).not.toMatch(/id="pdw-full-enable" disabled/);
    expect(html).not.toContain("moved to standing read");
  });

  test("before confirming, the workflows whose grants were moved to standing read are named as getting it", () => {
    const moved = { id: G1, principal: "p", workflow_name: "Pilot <one>", access: "read", approval: "per_run", expires_at: null, superseded_at: "2026-12-20T12:00:00Z", superseded_by: "owner" };
    const html = standingHTML(state(row({ ...on, superseded: [moved] })));
    expect(html).toContain("So do the workflows whose own read-only grants you moved to standing read: Pilot &lt;one&gt;.");
  });

  test("on while another policy decides: said to be not in effect, and it can still be returned to read-only", () => {
    const saved = { ...on, full_state: "on" as const, full_access_at: "2026-12-21T12:00:00Z", full_access_by: "owner", broker_enforces_full: true };
    for (const [reason, why] of [
      ["account_grant", "the account-wide grant above decides for every run"],
      ["catalog_per_use", "the account's PDW policy asks for approval of every use"],
    ] as const) {
      const html = standingHTML(state(row({ ...saved, blocked_reason: reason })));
      expect(html).toContain("full access on, not in effect");
      expect(html).toContain(`no run gets it while ${why}`);
      expect(html).toContain('id="pdw-full-revoke"');
      expect(html).toContain('id="pdw-standing-revoke"');
      expect(html).not.toContain("have the same PDW tools as V1 runs");
      expect(html).not.toContain('id="pdw-full-enable"');
    }
  });

  test("saved is not called enforced until a broker that knows it reports", () => {
    const saved = { ...on, full_state: "on" as const, full_access_at: "2026-12-21T12:00:00Z", full_access_by: "owner" };
    const html = standingHTML(state(row({ ...saved, broker_enforces_standing: true })));
    expect(html).toContain("full access saved");
    expect(html).toContain("Until one does, runs get read-only.");
    expect(html).not.toContain("The secret broker enforces it.");
    expect(html).toContain('id="pdw-full-revoke"');
    expect(standingHTML(state(row({ ...saved, broker_enforces_full: true })))).toContain("The secret broker enforces it.");
  });

  test("the owner's decision names the review it was made on, and the way back names the grant", async () => {
    const dom = installDom({ html: `<body><div id="root"></div></body>` });
    try {
      let r = row(on);
      const sent: [string, string, unknown][] = [];
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
        const body = JSON.parse(opts.body || "{}") as { query?: string };
        if (url !== "/api/sql") {
          sent.push([opts.method, url, body]);
          r = row({ ...on, full_state: opts.method === "POST" ? "on" : "off" });
        }
        return { ok: true, status: 200, text: async () => JSON.stringify({ rows: body.query?.includes("pdw_standing_full") ? [[r]] : [] }) };
      };
      const root = dom.document.getElementById("root") as unknown as HTMLElement;
      mountStanding(root, null, null);
      await tick(5);
      root.querySelector<HTMLButtonElement>("#pdw-full-enable")?.click();
      expect(sent).toEqual([]);
      const box = root.querySelector<HTMLInputElement>("#pdw-full-confirm");
      if (!box) throw new Error("no confirmation");
      box.checked = true;
      box.dispatchEvent(new dom.window.Event("change") as unknown as Event);
      root.querySelector<HTMLButtonElement>("#pdw-full-enable")?.click();
      await tick(5);
      root.querySelector<HTMLButtonElement>("#pdw-full-revoke")?.click();
      await tick(5);
      expect(sent).toEqual([
        ["POST", "/api/pdw/standing-read", { access: "full", confirm: true, review_token: "full-tok" }],
        ["DELETE", "/api/pdw/standing-read", { access: "full", grant_id: "s1" }],
      ]);
    } finally {
      await dom.cleanup();
    }
  });
});

import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import {
  type Access,
  type Policy,
  afterText,
  grantApproval,
  grantBlocked,
  grantReviewHTML,
  headerTemplate,
  mountProxySecrets,
  reachText,
  registerReviewHTML,
  warnings,
} from "./lib/proxysecrets";

// Synthetic rows only.
const policy: Policy = {
  catalog_id: "c0000000-0000-4000-8000-000000000001",
  name: "acme/BILLING_API",
  vault_item_id: "4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f",
  field: "password",
  delivery_default: "proxy",
  host: "api.billing.example.com",
  path_prefix: "/v1/invoices",
  methods: ["GET"],
  header_template: "Authorization: Bearer {{value}}",
  sensitivity: "high",
  approval: "per_run",
  max_lease_seconds: 3600,
  updated_at: "2026-12-20T10:00:00Z",
  eligible: true,
  ineligible_reason: null,
  live_grants: [],
  declared_by: [{ id: "w1", name: "Billing sync" }],
};

const access = (over: Partial<Access> = {}): Access => ({
  catalog_id: policy.catalog_id,
  catalog_name: policy.name,
  workflow_id: "00000000-0000-4000-8000-0000000000a1",
  workflow_name: "Billing sync",
  v2: true,
  declared: true,
  project_mode: "match",
  fixed_repo: null,
  project_repos: [],
  eligible: true,
  catalog_approval: "per_run",
  grant_id: null,
  grant_approval: null,
  grant_delivery: null,
  grant_expires_at: null,
  grant_granted_by: null,
  state: "none",
  broader_grants: [],
  covered_by: "none",
  coverage_ambiguous: false,
  effective_approval: null,
  effective_delivery: null,
  runs_get_secret: false,
  pending_approvals: 0,
  review_digest: "0123456789abcdef0123456789abcdef",
  ...over,
});

const now = new Date("2026-12-20T12:00:00Z");

describe("proxy secret review text", () => {
  test("registration shows every term, and that the item id is only a reference", () => {
    const html = registerReviewHTML({
      name: "acme/BILLING_API", vault_item_id: policy.vault_item_id, field: "", host: "api.billing.example.com",
      path_prefix: "/v1/invoices", methods: ["GET", "POST"], header_name: "X-Api-Key", header_scheme: "", sensitivity: "spend",
      approval: "", max_lease_minutes: 30,
    });
    expect(html).toContain("https://api.billing.example.com/v1/invoices");
    expect(html).toContain("X-Api-Key: {{value}}");
    expect(html).toContain("you approve every request");
    expect(html).toContain("not proof");
    expect(html).toContain("grants it to nothing");
    expect(headerTemplate("", "Bearer")).toBe("Authorization: Bearer {{value}}");
  });

  test("a workflow grant's reach is every run of the workflow, not one run or repository", () => {
    expect(reachText(access())).toContain("whatever repository");
    expect(reachText(access({ project_mode: "map", project_repos: ["/srv/a", "/srv/b"] }))).toContain("any of its 2 mapped repositories");
    expect(reachText(access({ project_mode: "fixed", fixed_repo: "https://github.com/acme/billing" }))).toContain("fixed project");
    const html = grantReviewHTML(policy, access(), { until: new Date(now.getTime() + 24 * 3600e3), approval: "" }, now, true);
    expect(html).toContain("not access to one run or one repository");
    expect(html).toContain("What will change");
    expect(html).toContain("about 24 hours");
    expect(html).toContain("never enters a run");
    // Ending the grant, re-evaluation and fallback are said apart, and prompt enforcement is not promised.
    expect(html).not.toContain("at once");
    expect(html).toContain("only this grant ends");
    expect(html).toContain("decides each run's next request again");
    expect(html).toContain("older gateway may reuse a delivery");
    expect(html).toContain("cannot tell which releases are deployed");
    expect(html).toContain("not one version");
    expect(html).toContain("Runs already going");
    expect(html).toContain("not asked again");
  });

  test("stricter broader grants carry in, fallbacks are named, and a replaced grant is said", () => {
    const a = access({
      fixed_repo: "https://github.com/acme/billing",
      project_mode: "fixed",
      state: "granted",
      grant_id: "g1",
      grant_approval: "per_run",
      grant_expires_at: "2026-12-21T00:00:00Z",
      broader_grants: [{ id: "b1", principal_kind: "repo", principal: "billing", approval: "per_use", delivery: null, expires_at: null }],
    });
    expect(grantApproval(a, { until: now, approval: "" })).toBe("per_use");
    expect(afterText(a)).toContain("the grant of the repository billing");
    const html = grantReviewHTML(policy, a, { until: new Date(now.getTime() + 3600e3), approval: "" }, now, true);
    expect(html).toContain("Ends its current grant");
    expect(html).toContain("a stricter policy already applies");
    expect(afterText(access())).toContain("refused");
  });

  test("missing setup and missing declaration are explained; ineligible and broader are blocked", () => {
    const w = warnings(policy, access({ declared: false }), false);
    expect(w.join(" ")).toContain("BROKER_SOCKET");
    expect(w.join(" ")).toContain("does not declare");
    expect(grantBlocked({ ...policy, eligible: false, ineligible_reason: "its sensitivity is low" }, access())).toContain("sensitivity is low");
    expect(grantBlocked(policy, access({ state: "broader" }))).toContain("Revoke it first");
    expect(grantBlocked(policy, access({ v2: false }))).toContain("V2");
    expect(grantBlocked(policy, access())).toBe("");
  });
});

const page = `<body><main id="proxy-secrets" data-broker="configured">
<p id="ps-status"></p>
<div id="ps-register"><input data-field="name" value=""><input data-field="vault_item_id" value="">
<input data-field="field" value="password"><input data-field="host" value=""><input data-field="path_prefix" value="">
<input type="checkbox" data-field="methods" value="GET" checked><input data-field="header_name" value="Authorization">
<select data-field="header_scheme"><option value="Bearer" selected>Bearer</option></select>
<select data-field="sensitivity"><option value="high" selected>high</option></select><select data-field="approval"><option value="" selected></option></select>
<input data-field="max_lease_minutes" value="60"><button type="button" id="ps-register-review-btn">Review</button>
<div id="ps-register-review" hidden></div></div>
<div id="ps-list"></div></main></body>`;

function fill(doc: Document, values: Record<string, string>): void {
  for (const [k, v] of Object.entries(values)) {
    (doc.querySelector(`[data-field="${k}"]`) as unknown as HTMLInputElement).value = v;
  }
}

interface Call {
  method: string;
  url: string;
  body: Record<string, unknown> | null;
}

describe("proxy secrets page", () => {
  test("a draft is cleared when the page is hidden, and the panel has nothing a browser could submit", async () => {
    const dom = installDom({ html: page });
    try {
      (globalThis as Record<string, unknown>).fetch = async () => ({ ok: true, status: 200, statusText: "", text: async () => '{"rows":[]}' });
      const doc = dom.document;
      mountProxySecrets(doc.getElementById("proxy-secrets") as unknown as HTMLElement, () => now);
      await tick(5);
      expect(doc.querySelector("#ps-register [name]")).toBeNull();
      expect(doc.querySelector("form")).toBeNull();
      fill(doc as unknown as Document, { vault_item_id: policy.vault_item_id, host: "api.billing.example.com" });
      (doc.getElementById("ps-register-review-btn") as unknown as HTMLButtonElement).click();
      await tick(5);
      expect((doc.getElementById("ps-register-review") as unknown as HTMLElement).hidden).toBe(false);
      dom.window.dispatchEvent(new dom.window.Event("pagehide"));
      expect((doc.querySelector('[data-field="vault_item_id"]') as unknown as HTMLInputElement).value).toBe("");
      expect((doc.querySelector('[data-field="host"]') as unknown as HTMLInputElement).value).toBe("");
      expect((doc.querySelector('[data-field="field"]') as unknown as HTMLInputElement).value).toBe("password");
      expect((doc.getElementById("ps-register-review") as unknown as HTMLElement).hidden).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });

  test("register, grant and revoke each go through a review, then one JSON call", async () => {
    const dom = installDom({ html: page });
    try {
      const calls: Call[] = [];
      let granted = false;
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
        const body = opts.body ? (JSON.parse(opts.body) as Record<string, unknown>) : null;
        calls.push({ method: opts.method, url, body });
        let out: unknown = {};
        if (url === "/api/sql") {
          const q = String(body?.query);
          out = q.includes("proxy_secret_policy")
            ? { rows: [[policy]] }
            : { rows: [[granted ? access({ state: "granted", grant_id: "g1", grant_expires_at: "2026-12-21T12:00:00Z", covered_by: "workflow" }) : access()]] };
        } else if (url === "/api/proxy-secrets") {
          out = policy;
        } else if (url.endsWith("/grants")) {
          granted = true;
        } else if (url.includes("/grants/")) {
          granted = false;
        }
        const text = JSON.stringify(out);
        return { ok: true, status: url === "/api/proxy-secrets" ? 201 : 200, statusText: "", text: async () => text };
      };
      const doc = dom.document;
      mountProxySecrets(doc.getElementById("proxy-secrets") as unknown as HTMLElement, () => now);
      await tick(10);
      expect(doc.getElementById("ps-list")?.textContent).toContain("acme/BILLING_API");

      // Register: review first, nothing sent until confirmed; no value is ever sent.
      fill(doc as unknown as Document, { name: "acme/BILLING_API", vault_item_id: policy.vault_item_id, host: "api.billing.example.com", path_prefix: "/v1/invoices" });
      (doc.getElementById("ps-register-review-btn") as unknown as HTMLButtonElement).click();
      await tick(5);
      expect(calls.filter((c) => c.url === "/api/proxy-secrets").length).toBe(0);
      expect(doc.getElementById("ps-register-review")?.textContent).toContain("Authorization: Bearer {{value}}");
      (doc.querySelector("[data-confirm-register]") as unknown as HTMLButtonElement).click();
      await tick(10);
      const reg = calls.find((c) => c.url === "/api/proxy-secrets");
      expect(reg?.method).toBe("POST");
      expect(Object.keys(reg?.body || {}).sort()).toEqual(
        ["approval", "field", "header_name", "header_scheme", "host", "max_lease_minutes", "methods", "name", "path_prefix", "sensitivity", "vault_item_id"],
      );

      // Grant: the review shows what changes; the confirm carries the reviewed digest.
      (doc.querySelector("[data-grant] [data-review-grant]") as unknown as HTMLButtonElement).click();
      await tick(5);
      expect(calls.filter((c) => c.url.endsWith("/grants")).length).toBe(0);
      expect(doc.querySelector(".ps-review")?.textContent).toContain("What will change");
      (doc.querySelector("[data-confirm-grant]") as unknown as HTMLButtonElement).click();
      await tick(10);
      const g = calls.find((c) => c.url.endsWith("/grants"));
      expect(g?.url).toBe(`/api/proxy-secrets/${policy.catalog_id}/grants`);
      expect(g?.body?.review_digest).toBe("0123456789abcdef0123456789abcdef");
      expect(g?.body?.workflow_id).toBe("00000000-0000-4000-8000-0000000000a1");
      expect(new Date(String(g?.body?.expires_at)).getTime() - now.getTime()).toBe(24 * 3600e3);

      // Revoke: the exact grant, after its own review.
      (doc.querySelector("[data-revoke]") as unknown as HTMLButtonElement).click();
      await tick(5);
      const revokeText = doc.querySelector("[data-confirm-revoke]")?.closest("li")?.textContent || "";
      expect(revokeText).toContain("Ends exactly this grant");
      expect(revokeText).toContain("decides each run's next request again");
      expect(revokeText).toContain("older gateway");
      (doc.querySelector("[data-confirm-revoke]") as unknown as HTMLButtonElement).click();
      await tick(10);
      const r = calls.find((c) => c.method === "DELETE");
      expect(r?.url).toBe(`/api/proxy-secrets/${policy.catalog_id}/grants/g1`);
      expect(doc.getElementById("ps-status")?.textContent).toContain("Revoked");
    } finally {
      await dom.cleanup();
    }
  });
});

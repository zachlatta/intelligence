import { describe, expect, test } from "bun:test";
import { setLinkedText } from "./lib/linktext";
import type { Policy } from "./lib/proxysecrets";
import {
  type RepoAccess,
  type RepoRequest,
  appAccessHTML,
  mountRepoSecrets,
  normalizeRepo,
  repoGrantApproval,
  repoGrantBlocked,
  repoGrantReviewHTML,
  repoHTML,
  repoList,
} from "./lib/reposecrets";
import { installDom, tick } from "./testutil/dom.ts";

// Synthetic rows only.
const repo = "github.com/example/demo";
const now = new Date("2026-12-20T12:00:00Z");
const policy: Policy = {
  catalog_id: "c0000000-0000-4000-8000-000000000001",
  name: "example/MAPS_KEY",
  vault_item_id: "4f1c2b8e-1d2a-4c3b-9e8f-0a1b2c3d4e5f",
  field: "password",
  delivery_default: "proxy",
  host: "maps.example.com",
  path_prefix: "/v1/tiles",
  methods: ["GET"],
  header_template: "Authorization: Bearer {{value}}",
  sensitivity: "high",
  approval: "per_run",
  max_lease_seconds: 3600,
  updated_at: "2026-12-20T10:00:00Z",
  eligible: true,
  ineligible_reason: null,
  live_grants: [],
  declared_by: [],
};
const request = (over: Partial<RepoRequest> = {}): RepoRequest => ({
  repo,
  name: policy.name,
  why: "the map tests call the live service",
  declared: true,
  last_run_id: null,
  catalog_id: policy.catalog_id,
  catalog_status: "eligible",
  ineligible_reason: null,
  ...over,
});
const access = (over: Partial<RepoAccess> = {}): RepoAccess => ({
  catalog_id: policy.catalog_id,
  catalog_name: policy.name,
  repo,
  declared: true,
  why: "the map tests call the live service",
  eligible: true,
  catalog_approval: "per_run",
  grant_id: null,
  grant_approval: null,
  grant_delivery: null,
  grant_expires_at: null,
  state: "none",
  other_grants: [],
  review_digest: "0123456789abcdef0123456789abcdef",
  ...over,
});
const other = (principal_kind: "repo" | "account_default", principal: string, approval: string | null = null) => ({
  id: "o1",
  principal_kind,
  principal,
  approval,
  delivery: null,
  expires_at: null,
});
const form = { until: new Date("2026-12-21T12:00:00Z"), approval: "" };

describe("repository secrets", () => {
  test("a repository is named in any usual form, and nothing else is one", () => {
    for (const ok of ["github.com/Example/Demo", "https://github.com/example/demo.git", "git@" + "github.com:example/demo", " https://github.com/example/demo/ "]) {
      expect(normalizeRepo(ok)).toBe(repo);
    }
    for (const bad of ["", "example/demo", "https://gitlab.com/example/demo", "github.com/example", "github.com/example/demo' OR 1=1", "github.com/example/.."]) {
      expect(normalizeRepo(bad)).toBe("");
    }
  });

  test("the linked repository comes first, and one with neither a request nor a grant is left out", () => {
    const s = {
      requests: [request({ repo: "github.com/example/zebra" }), request()],
      access: [access({ repo: "github.com/example/idle" }), access({ repo: "github.com/example/granted", grant_id: "g", state: "granted" })],
      policies: [policy],
    };
    expect(repoList(s, "")).toEqual([repo, "github.com/example/granted", "github.com/example/zebra"]);
    expect(repoList(s, "github.com/example/zebra")[0]).toBe("github.com/example/zebra");
  });

  test("repository grants under another name appear without a request, but account defaults alone do not", () => {
    const wide = { ...other("account_default", ""), id: "wide" };
    const s = {
      requests: [],
      access: [
        access({ declared: false, why: null, other_grants: [other("repo", "demo"), wide] }),
        access({ repo: "github.com/example/idle", declared: false, why: null, other_grants: [wide] }),
      ],
      policies: [policy],
    };
    expect(repoList(s, "")).toEqual([repo]);
    const html = repoHTML(repo, s, false, now);
    expect(html).toContain("Revoke the grant to demo");
    expect(html).not.toContain("granted to the whole account");
    expect(html).not.toContain("ps-repo-more");
  });

  test("load and revoke each clone URL and short-name grant by ID without choosing a repository", async () => {
    const dom = installDom({ html: '<section id="repos"><div id="ps-repo-list"></div></section>' });
    try {
      const grants = [other("repo", "https://github.com/Example/Demo"), { ...other("repo", "Demo"), id: "o2" }];
      const writes: string[] = [];
      let query = "";
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
        const q = opts.body ? String(JSON.parse(opts.body).query) : "";
        let rows: unknown[][] = [];
        if (q.includes("proxy_secret_policy")) rows = [[policy]];
        if (q.includes("proxy_secret_repo_access")) {
          query = q;
          if (grants.length) rows = [[access({ declared: false, why: null, other_grants: grants })]];
        }
        if (url !== "/api/sql") {
          writes.push(`${opts.method} ${url}`);
          grants.shift();
        }
        return { ok: true, status: 200, statusText: "", text: async () => JSON.stringify({ rows }) };
      };
      const root = dom.window.document.getElementById("repos") as unknown as HTMLElement;
      mountRepoSecrets(root, { repo: "", broker: true, now: () => now });
      await tick(10);
      expect(query).toContain(`other_grants @> '[{"principal_kind":"repo"}]'`);
      expect(root.textContent).toContain(repo);
      expect(root.textContent).not.toContain("not granted");
      for (const [i, g] of [...grants].entries()) {
        const button = root.querySelector<HTMLButtonElement>(`[data-repo-revoke="${g.id}"]`);
        expect(button?.textContent).toContain(g.principal);
        button?.click();
        expect(root.querySelector("[data-revoke-review]")?.textContent).toContain(g.principal);
        expect(writes.length).toBe(i);
        root.querySelector<HTMLButtonElement>("[data-repo-revoke-confirm]")?.click();
        await tick(10);
        expect(writes[i]).toBe(`DELETE /api/proxy-secrets/${policy.catalog_id}/repo-grants/${g.id}`);
        expect(root.querySelectorAll("[data-repo-revoke]").length).toBe(1 - i);
      }
      expect(root.textContent).not.toContain(repo);
    } finally {
      await dom.cleanup();
    }
  });

  test("each state says what is missing, with the reason the repository gives", () => {
    const s = { requests: [request(), request({ name: "search-key", catalog_id: null, catalog_status: "not_registered", why: "<b>search</b>" })], access: [access()], policies: [policy] };
    const html = repoHTML(repo, s, true, now);
    expect(html).toContain("the map tests call the live service");
    expect(html).toContain("not granted");
    expect(html).toContain("not registered yet");
    expect(html).toContain("&lt;b&gt;search");
    expect(html.match(/data-repo-review/g)?.length).toBe(1);
    const ineligible = repoHTML(repo, { requests: [request({ catalog_status: "ineligible", ineligible_reason: "it has no proxy rule" })], access: [access({ eligible: false })], policies: [{ ...policy, eligible: false }] }, false, now);
    expect(ineligible).toContain("it has no proxy rule");
    expect(ineligible).not.toContain("data-repo-review");
    expect(repoHTML("github.com/example/new", { requests: [], access: [], policies: [policy] }, true, now)).toContain("No V2 run of yours");
  });

  test("a broader grant, or one under another name, is revoked first; an account-wide one's approval carries", () => {
    expect(repoGrantBlocked(policy, access())).toBe("");
    expect(repoGrantBlocked(policy, access({ state: "broader", grant_id: "g" }))).toContain("Revoke it first");
    expect(repoGrantBlocked(policy, access({ other_grants: [other("repo", "demo")] }))).toContain("demo");
    const wide = access({ other_grants: [other("account_default", "", "per_use")] });
    expect(repoGrantBlocked(policy, wide)).toBe("");
    expect(repoGrantApproval(wide, form)).toBe("per_use");
    expect(repoHTML(repo, { requests: [request()], access: [wide], policies: [policy] }, false, now)).toContain("granted to the whole account");
    expect(repoGrantApproval(access({ state: "granted", grant_id: "g", grant_approval: "per_use" }), form)).toBe("per_use");
  });

  test("the review says whom it reaches and how it ends", () => {
    const html = repoGrantReviewHTML(policy, access(), form, now, false);
    for (const want of [repo, "every V2 run", "about 24 hours", "https://maps.example.com/v1/tiles", "never enters a run", "BROKER_SOCKET"]) expect(html).toContain(want);
    expect(repoGrantReviewHTML(policy, access({ declared: false }), form, now, true)).toContain("reaches nothing");
  });

  test("the App check links only to GitHub", () => {
    const denied = { repo, status: "denied" as const, reason: "Not <included>.", settings_url: "https://github.com/settings/installations/1" };
    expect(appAccessHTML(denied)).toContain('href="https://github.com/settings/installations/1"');
    expect(appAccessHTML(denied)).toContain("&lt;included&gt;");
    expect(appAccessHTML({ ...denied, settings_url: "https://github.com.example.com/x" })).not.toContain("href");
    expect(appAccessHTML({ ...denied, status: "allowed" })).toContain("can reach");
  });

  test("grant and revoke each go through a review, then one JSON call with the reviewed digest", async () => {
    const dom = installDom({
      html: '<section id="repos"><input id="ps-repo-pick"><button id="ps-repo-show"></button><p id="ps-repo-status"></p><div id="ps-repo-list"></div></section>',
    });
    try {
      const calls: { method: string; url: string; body: Record<string, unknown> | null }[] = [];
      let granted = false;
      let changed = 0;
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
        const body = opts.body ? (JSON.parse(opts.body) as Record<string, unknown>) : null;
        calls.push({ method: opts.method, url, body });
        let out: unknown = {};
        const q = String(body?.query);
        if (q.includes("proxy_secret_policy")) out = { rows: [[policy]] };
        else if (q.includes("repository_secret_requests")) out = { rows: [[request()]] };
        else if (q.includes("proxy_secret_repo_access")) {
          out = { rows: [[granted ? access({ state: "granted", grant_id: "g1", grant_expires_at: "2026-12-21T12:00:00Z" }) : access()]] };
        } else if (url.endsWith("/repo-grants")) granted = true;
        else if (url.includes("/repo-grants/")) granted = false;
        const text = JSON.stringify(out);
        return { ok: true, status: 200, statusText: "", text: async () => text };
      };
      const doc = dom.window.document;
      const click = async (sel: string): Promise<void> => {
        const el = doc.querySelector(sel) as unknown as HTMLElement | null;
        if (!el) throw new Error(`no ${sel}`);
        el.click();
        await tick(10);
      };
      const writes = () => calls.filter((c) => c.url !== "/api/sql");
      mountRepoSecrets(doc.getElementById("repos") as unknown as HTMLElement, { repo: "https://github.com/example/demo", broker: true, now: () => now, changed: () => changed++ });
      await tick(10);
      expect((doc.getElementById("ps-repo-pick") as unknown as HTMLInputElement).value).toBe(repo);
      await click("[data-repo-review]");
      expect(writes()).toEqual([]);
      await click("[data-repo-confirm]");
      expect(writes()[0]?.url).toBe(`/api/proxy-secrets/${policy.catalog_id}/repo-grants`);
      expect([writes()[0]?.body?.repo, writes()[0]?.body?.approval, writes()[0]?.body?.review_digest]).toEqual([repo, "", access().review_digest]);
      expect(doc.getElementById("ps-repo-list")?.textContent).toContain("granted until");
      expect(changed).toBe(1);
      await click("[data-repo-revoke]");
      expect(writes().length).toBe(1);
      await click("[data-repo-revoke-confirm]");
      expect([writes()[1]?.method, writes()[1]?.url]).toEqual(["DELETE", `/api/proxy-secrets/${policy.catalog_id}/repo-grants/g1`]);
      expect(changed).toBe(2);
    } finally {
      await dom.cleanup();
    }
  });
});

test("a refusal's GitHub link is clickable and the rest of it stays text", async () => {
  const dom = installDom({ html: '<p id="e"></p>' });
  try {
    const el = dom.window.document.getElementById("e") as unknown as HTMLElement;
    const msg = "Add <b>it</b> here: https://github.com/settings/installations/1. Or https://example.com/x";
    setLinkedText(el, msg);
    expect(el.textContent).toBe(msg);
    expect(el.querySelectorAll("a").length).toBe(1);
    expect(el.querySelector("a")?.getAttribute("href")).toBe("https://github.com/settings/installations/1");
    expect(el.querySelector("b")).toBeNull();
    setLinkedText(el, "");
    expect(el.textContent).toBe("");
  } finally {
    await dom.cleanup();
  }
});

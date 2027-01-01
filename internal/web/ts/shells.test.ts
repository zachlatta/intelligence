import { describe, expect, test } from "bun:test";
import { type ShellApproval, loadShells, mountShells, opens, shellsHTML } from "./lib/shells";
import { installDom, tick } from "./testutil/dom.ts";

// Synthetic rows only.
const A1 = "00000000-0000-4000-8000-0000000000a1";
const A2 = "00000000-0000-4000-8000-0000000000a2";
const S1 = "11111111-0000-4000-8000-0000000000b1";
const S2 = "22222222-0000-4000-8000-0000000000b2";

const approval = (over: Partial<ShellApproval> = {}): ShellApproval => ({
  id: A1,
  shell_id: S1,
  host: "host-1",
  repo_url: "github.com/acme/app",
  catalog_name: "pdw",
  catalog_engine: "pdw",
  proxy_host: null,
  proxy_path: null,
  proxy_methods: null,
  scope: "per_run",
  requested_at: "2026-12-20T12:00:00Z",
  effective_status: "pending",
  actionable: true,
  ...over,
});

const secret = (over: Partial<ShellApproval> = {}): ShellApproval =>
  approval({ id: A2, catalog_name: "acme/BILLING_API", catalog_engine: "static", proxy_host: "api.billing.example.com", proxy_path: "/v1/invoices", proxy_methods: ["GET"], ...over });

const session = (id: string) => ({ id, host: "host-1", repo_url: "", created_at: "2026-12-20T11:59:00Z" });

describe("the Shells page", () => {
  test("says what a yes opens, for which shell and for how long", () => {
    expect(opens(approval())).toContain("cannot write");
    expect(opens(secret())).toBe("GET requests to https://api.billing.example.com/v1/invoices, with the key added by the gateway. The key does not enter the shell.");
    expect(opens(secret({ proxy_methods: null, proxy_path: null }))).toContain("Any requests to https://api.billing.example.com,");
    const html = shellsHTML({ approvals: [approval(), secret({ scope: "per_use" })], open: [session(S1)] }, false);
    expect(html).toContain("Shell 11111111 on host-1, in github.com/acme/app");
    expect(html).toContain("for this shell alone, and ends when it exits");
    expect(html).toContain("A yes is for one use.");
    expect(html).toContain(`data-deny="${A2}"`);
  });

  test("offers no decision on one already made, and escapes what a shell names", () => {
    const html = shellsHTML({ approvals: [approval({ effective_status: "denied", actionable: false }), secret({ catalog_name: "<b>x" })], open: [session(S1)] }, false);
    expect(html).not.toContain(`data-approve="${A1}"`);
    expect(html).toContain("Read-only PDW: denied");
    expect(html).not.toContain("<b>x");
    expect(shellsHTML({ approvals: [], open: [] }, false)).toContain("No shell waits for an approval.");
    const decided = Array.from({ length: 200 }, () => approval({ effective_status: "approved", actionable: false }));
    expect(shellsHTML({ approvals: decided, open: [session(S1)] }, false)).toContain("No shell waits for an approval.");
    expect(shellsHTML({ approvals: [approval({ id: A2 }), ...decided], open: [session(S1)] }, false)).toContain(`data-approve="${A2}"`);
  });

  test("shows personal boxes, reattach commands and retention reminders", () => {
    const html = shellsHTML({ approvals: [], open: [], boxes: [
      { id: S1, repo: "acme/<app>", host: "host-a", phase: "running", terminals: 2, last_activity_at: "today" },
      { id: S2, repo: "", host: "host-b", phase: "stopped", terminals: 0, last_activity_at: "yesterday", reminder_sent_at: "today" },
    ] }, false);
    expect(html).toContain("intelligence shell attach " + S1);
    expect(html).toContain("intelligence shell resume " + S2);
    expect(html).toContain("30 days");
    expect(html).not.toContain("<app>");
  });

  test("reads only open shells, what waits before what was decided, and the oldest first, so that a new one moves no button", async () => {
    const queries: string[] = [];
    (globalThis as Record<string, unknown>).fetch = async (_url: string, opts: { body?: string }) => {
      queries.push(String((JSON.parse(opts.body || "{}") as { query?: string }).query));
      return { ok: true, status: 200, text: async () => JSON.stringify({ rows: [] }) };
    };
    await loadShells();
    expect(queries[0]).toContain("WHERE shell_ended_at IS NULL AND (actionable OR scope = 'per_run') ORDER BY actionable DESC, CASE WHEN actionable THEN requested_at END, decided_at DESC, id LIMIT 200");
    expect(queries[1]).toContain("FROM shell_sessions WHERE ended_at IS NULL");
  });

  const mounted = async (answer: { status: number }, run: (root: HTMLElement, calls: string[], rows: { approvals: ShellApproval[] }) => Promise<void>): Promise<void> => {
    const dom = installDom({ html: `<body><p id="shells-note"></p><div id="shells-body"></div></body>` });
    try {
      const calls: string[] = [];
      const rows = { approvals: [approval(), approval({ id: A2, shell_id: S2 })] };
      (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { body?: string }) => {
        if (url === "/api/sql") {
          const q = String((JSON.parse(opts.body || "{}") as { query?: string }).query);
          const out = q.includes("shell_approval_status") ? rows.approvals : q.includes("FROM boxes") ? [] : [session(S1), session(S2)];
          return { ok: true, status: 200, text: async () => JSON.stringify({ rows: out.map((x) => [x]) }) };
        }
        calls.push(url);
        rows.approvals = rows.approvals.filter((a) => !url.includes(a.id));
        return { ok: answer.status === 204, status: answer.status, text: async () => "" };
      };
      const root = dom.document.getElementById("shells-body") as unknown as HTMLElement;
      mountShells(root);
      await tick(5);
      await run(root, calls, rows);
    } finally {
      await dom.cleanup();
    }
  };
  const note = (): string => document.getElementById("shells-note")?.textContent ?? "";

  test("a yes is for the one request clicked, once, and leaves the other shell's", async () => {
    await mounted({ status: 204 }, async (root, calls) => {
      const b = root.querySelector(`[data-approve="${A1}"]`) as HTMLButtonElement;
      b.click();
      (root.querySelector(`[data-approve="${A1}"]`) as HTMLButtonElement).click();
      await tick(10);
      expect(calls).toEqual([`/api/secret-approvals/${A1}/approve`]);
      expect(root.querySelector(`[data-approve="${A1}"]`)).toBeNull();
      expect((root.querySelector(`[data-approve="${A2}"]`) as HTMLButtonElement).disabled).toBe(false);
      expect(note()).toBe("Approved Read-only PDW for shell 11111111.");
    });
  });

  test("a no goes to deny", async () => {
    await mounted({ status: 204 }, async (root, calls) => {
      (root.querySelector(`[data-deny="${A2}"]`) as HTMLButtonElement).click();
      await tick(10);
      expect(calls).toEqual([`/api/secret-approvals/${A2}/deny`]);
      expect(note()).toContain("Denied Read-only PDW for shell 22222222");
    });
  });

  test("a shell that ended meanwhile says so", async () => {
    await mounted({ status: 409 }, async (root) => {
      (root.querySelector(`[data-approve="${A1}"]`) as HTMLButtonElement).click();
      await tick(10);
      expect(note()).toContain("nothing was approved or denied");
      expect(root.querySelector(`[data-approve="${A1}"]`)).toBeNull();
    });
  });
});

import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import { APIError } from "./api/client";
import {
  accessHTML,
  accessText,
  deliveryText,
  approvalHistory,
  failure,
  grantHistory,
  mountAccess,
  newAccessState,
  type AccessApproval,
  type AccessData,
  type AccessState,
  type SSHGrantRow,
} from "./workflows_run/access";

const RUN = "00000000-0000-4000-8000-0000000000a1";
const A1 = "00000000-0000-4000-8000-0000000000b1";
const A2 = "00000000-0000-4000-8000-0000000000b2";
const G1 = "00000000-0000-4000-8000-0000000000c1";
const now = new Date("2026-12-20T12:00:00Z");
const MARKER = "printf synthetic-marker-7f3a";

function approval(over: Partial<AccessApproval>): AccessApproval {
  return {
    id: A1,
    catalog_name: "pdw",
    catalog_engine: "pdw",
    scope: "per_run",
    why: "",
    cost_estimate: "",
    status: "pending",
    effective_status: "pending",
    actionable: true,
    requested_at: "2026-12-20T11:57:00Z",
    decided_at: null,
    decided_by: "",
    used_at: null,
    requested_access: "read",
    requested_delivery: "proxy",
    request_source: "workflow",
    catalog_delivery: "proxy",
    live_grants: 1,
    grant_accesses: ["write"],
    possible_deliveries: ["proxy"],
    ...over,
  };
}

function grant(over: Partial<SSHGrantRow>): SSHGrantRow {
  return {
    id: G1,
    target: "web-1",
    login: "ops",
    address: "web-1.example.com",
    port: 22,
    command: "systemctl status web",
    reason: "",
    granted_by: "someone",
    granted_at: "2026-12-20T11:55:00Z",
    expires_at: "2026-12-20T12:25:00Z",
    revoked_at: null,
    revoked_by: "",
    revoke_reason: "",
    state: "live",
    sessions: 2,
    open_sessions: 1,
    last_session_at: "2026-12-20T11:59:00Z",
    ...over,
  };
}

const T1 = "00000000-0000-4000-8000-0000000000d1";
const T2 = "00000000-0000-4000-8000-0000000000d2";
const target = { id: T1, name: "web-1", login: "ops", address: "web-1.example.com", port: 22, max_session_seconds: 3600 };

function data(over: Partial<AccessData> = {}): AccessData {
  return { runStatus: "running", v2: true, approvals: [], targets: [target], grants: [], sessions: [], ...over };
}

function state(over: Partial<AccessState> = {}): AccessState {
  return { ...newAccessState(RUN, "Rotate certificates"), loaded: true, data: data(), ...over };
}

describe("run Access panel markup", () => {
  test("a waiting PDW and proxy approval show the run, scope, name, requested access and delivery, with Approve and Deny", () => {
    const html = accessHTML(
      state({
        data: data({
          approvals: [
            approval({}),
            approval({ id: A2, catalog_name: "example/STATUS_API_KEY", catalog_engine: "static", scope: "per_use", requested_access: null, why: "check the status page", cost_estimate: "under $0.01" }),
          ],
        }),
      }),
      now,
    );
    expect(html).toContain("Rotate certificates");
    expect(html).toContain("00000000"); // the run's short id
    expect(html).toContain("<b class=\"mono\">pdw</b>");
    expect(html).toContain("this whole run");
    expect(html).toContain("read-only: the run asked for read-only");
    expect(html).toContain("proxy: through the gateway, the value never enters the container");
    expect(html).toContain("example/STATUS_API_KEY");
    expect(html).toContain("one use (asked again for every call)");
    expect(html).toContain("check the status page");
    expect(html).toContain("under $0.01");
    expect(html).toContain(`data-approve="${A1}"`);
    expect(html).toContain(`data-deny="${A1}"`);
    expect(html).toContain("Approve PDW for this run");
    expect(html).toContain("Approve one use");
  });

  test("history tells approved, used, denied and ended apart, and grants expired, ended and revoked", () => {
    expect(approvalHistory(approval({ status: "approved", effective_status: "approved", actionable: false, decided_by: "someone", decided_at: "2026-12-20T11:00:00Z" })).label).toBe("approved");
    expect(approvalHistory(approval({ scope: "per_use", status: "approved", effective_status: "approved", actionable: false, used_at: "2026-12-20T11:01:00Z" })).label).toBe("approved, used");
    expect(approvalHistory(approval({ status: "denied", effective_status: "denied", actionable: false })).label).toBe("denied");
    const endedA = approvalHistory(approval({ effective_status: "run_ended", actionable: false }));
    expect(endedA.label).toBe("ended");
    expect(endedA.detail).toContain("nothing was approved");
    expect(grantHistory(grant({ state: "expired" }), now).label).toBe("expired");
    expect(grantHistory(grant({ state: "revoked", revoke_reason: "run_ended", revoked_at: "2026-12-20T11:30:00Z" }), now).detail).toContain("with the run");
    expect(grantHistory(grant({ state: "revoked", revoke_reason: "target_disabled" }), now).detail).toContain("target was removed");
    expect(grantHistory(grant({ state: "revoked", revoke_reason: "manual", revoked_by: "someone" }), now).label).toBe("revoked");
    expect(grantHistory(grant({}), now).detail).toContain("in 25 minutes");
  });

  test("an ended run offers no decision, no grant and no revocation, and opens its history", () => {
    const html = accessHTML(
      state({
        data: data({
          runStatus: "canceled",
          approvals: [approval({ effective_status: "run_ended", actionable: false })],
          grants: [grant({ state: "revoked", revoke_reason: "run_ended", revoked_at: "2026-12-20T11:30:00Z" })],
        }),
      }),
      now,
    );
    expect(html).toContain("This run has ended");
    expect(html).not.toContain("data-approve=");
    expect(html).not.toContain("data-revoke=");
    expect(html).not.toContain("run-access-grant-form");
    expect(html).toContain('id="run-access-history" open');
  });

  test("with no enabled target there is nothing to grant", () => {
    const html = accessHTML(state({ data: data({ targets: [] }) }), now);
    expect(html).toContain("run-access-no-targets");
    expect(html).not.toContain("run-access-target");
  });

  test("the grant form defaults to one exact command for 30 minutes; any command is a separate choice with a warning", () => {
    let html = accessHTML(state(), now);
    expect(html).toContain('id="run-access-mode-exact" checked');
    expect(html).toContain('<option value="30" selected>30 minutes</option>');
    expect(html).toContain('id="run-access-command"');
    expect(html).not.toContain("run-access-understood");
    html = accessHTML(state({ mode: "any" }), now);
    expect(html).toContain("Unrestricted access is a separate choice");
    expect(html).toContain('id="run-access-understood"');
    expect(html).not.toContain('id="run-access-command"');
  });

  test("the review shows who, where, duration and command scope before anything is granted", () => {
    const html = accessHTML(state({ review: { target, minutes: 15, mode: "exact", command: "systemctl status web", reason: "after deploy" } }), now);
    expect(html).toContain("Confirm this SSH grant");
    expect(html).toContain("Rotate certificates");
    expect(html).toContain("ops on web-1.example.com");
    expect(html).toContain("15 minutes");
    expect(html).toContain("each session at most 1 hour");
    expect(html).toContain("exactly <code class=\"ra-cmd\">systemctl status web</code>");
    expect(html).toContain('id="run-access-grant"');
    const any = accessHTML(state({ review: { target, minutes: 5, mode: "any", command: "", reason: "" } }), now);
    expect(any).toContain("run-access-any-warning");
    expect(any).toContain("any command");
  });

  test("a live grant shows its scope and sessions, and Revoke asks first", () => {
    let html = accessHTML(state({ data: data({ grants: [grant({})] }) }), now);
    expect(html).toContain(`data-revoke="${G1}"`);
    expect(html).toContain("1 open");
    expect(html).not.toContain("data-revoke-confirm");
    html = accessHTML(state({ revoking: G1, data: data({ grants: [grant({})] }) }), now);
    expect(html).toContain(`data-revoke-confirm="${G1}"`);
    expect(html).toContain("open sessions end at once");
  });

  test("markup is escaped", () => {
    const html = accessHTML(state({ title: "<img src=x>", data: data({ approvals: [approval({ why: "<script>x</script>" })] }) }), now);
    expect(html).not.toContain("<script>x");
    expect(html).not.toContain("<img src=x>");
  });
});

describe("run Access panel failures", () => {
  test("each refusal is said plainly and never repeats the command", () => {
    expect(failure(new APIError("not found", 404, "", null), "decide")).toContain("already decided");
    expect(failure(new APIError("not found", 404, "", null), "revoke")).toContain("already ended");
    expect(failure(new APIError("run has ended", 409, "", null), "decide")).toContain("run has ended");
    expect(failure(new APIError("unauthorized", 401, "", null), "grant")).toContain("signed out");
    expect(failure(new APIError("forbidden", 403, "", null), "grant")).toContain("signed-in browser session");
    const msg = failure(new APIError(`bad: ${MARKER}`, 400, "", null), "grant", MARKER);
    expect(msg).not.toContain("synthetic-marker");
    expect(failure(new TypeError("offline"), "grant")).toContain("could not be reached");
  });
});

interface Call {
  url: string;
  method: string;
  body: string;
}

function fakeServer(d: () => AccessData, onWrite: (c: Call) => { status: number; text?: string }) {
  const calls: Call[] = [];
  (globalThis as Record<string, unknown>).fetch = async (url: string, opts: { method: string; body?: string }) => {
    const c = { url, method: opts.method, body: opts.body ?? "" };
    calls.push(c);
    if (url === "/api/sql") {
      const q = String((JSON.parse(c.body) as { query: string }).query);
      const x = d();
      const rows = q.includes("FROM workflow_runs")
        ? [[x.runStatus, x.v2 ? "container" : "paseo"]]
        : q.includes("secret_approval_status")
          ? x.approvals.map((a) => [a])
          : q.includes("ssh_grant_status")
            ? x.grants.map((g) => [JSON.stringify(g)])
            : q.includes("FROM ssh_targets")
              ? x.targets.map((t) => [t])
              : [];
      return { ok: true, status: 200, statusText: "OK", text: async () => JSON.stringify({ rows }) };
    }
    const r = onWrite(c);
    return { ok: r.status < 300, status: r.status, statusText: "", text: async () => r.text ?? "" };
  };
  return calls;
}

const html = `<body><section id="run-access" data-run-access="${RUN}" data-run-title="Rotate certificates"><div id="run-access-body"></div></section></body>`;

describe("run Access panel actions", () => {
  test("Approve posts the owner's decision once and reads the panel again; a stale second click says it was already decided", async () => {
    const dom = installDom({ html });
    try {
      let approvals = [approval({})];
      let decided = false;
      const calls = fakeServer(
        () => data({ approvals }),
        (c) => {
          if (c.url.endsWith("/approve") && !decided) {
            decided = true;
            approvals = [approval({ status: "approved", effective_status: "approved", actionable: false, decided_by: "someone", decided_at: now.toISOString() })];
            return { status: 204 };
          }
          return { status: 404, text: "not found" };
        },
      );
      const section = dom.document.getElementById("run-access") as unknown as HTMLElement;
      const panel = mountAccess(section, () => now);
      await tick(10);
      const body = section.querySelector("#run-access-body") as HTMLElement;
      const stale = body.querySelector(`[data-approve="${A1}"]`) as HTMLButtonElement;
      stale.click();
      await tick(10);
      expect(calls.filter((c) => c.url === `/api/secret-approvals/${A1}/approve`).length).toBe(1);
      expect(body.innerHTML).toContain("Approved PDW pdw for this run.");
      expect(body.innerHTML).toContain("approved");
      expect(body.querySelector("[data-approve]")).toBeNull();

      // Another tab still shows it waiting: its click is stale.
      approvals = [approval({})];
      await panel?.reload();
      approvals = [approval({ status: "denied", effective_status: "denied", actionable: false })];
      (body.querySelector(`[data-deny="${A1}"]`) as HTMLButtonElement).click();
      await tick(10);
      expect(body.innerHTML).toContain("already decided");
      expect(body.innerHTML).toContain("denied");
    } finally {
      await dom.cleanup();
    }
  });

  test("an exact-command grant is reviewed, then sent with a short explicit expiry; the notice never holds the command", async () => {
    const dom = installDom({ html });
    try {
      let grants: SSHGrantRow[] = [];
      const calls = fakeServer(
        () => data({ grants }),
        (c) => {
          if (c.url === "/api/ssh-grants") {
            grants = [grant({ command: MARKER })];
            return { status: 201, text: `{"id":"${G1}"}` };
          }
          return { status: 404 };
        },
      );
      const section = dom.document.getElementById("run-access") as unknown as HTMLElement;
      mountAccess(section, () => now);
      await tick(10);
      const body = section.querySelector("#run-access-body") as HTMLElement;
      const sel = body.querySelector("#run-access-target") as HTMLSelectElement;
      sel.value = T1;
      sel.dispatchEvent(new Event("change"));
      (body.querySelector("#run-access-review-btn") as HTMLButtonElement).click();
      await tick(1);
      expect(body.innerHTML).toContain("Enter the exact command");
      const cmd = body.querySelector("#run-access-command") as HTMLInputElement;
      cmd.value = MARKER;
      cmd.dispatchEvent(new Event("input"));
      (body.querySelector("#run-access-review-btn") as HTMLButtonElement).click();
      await tick(1);
      expect(body.innerHTML).toContain("Confirm this SSH grant");
      expect(calls.some((c) => c.url === "/api/ssh-grants")).toBe(false); // nothing until Grant
      (body.querySelector("#run-access-grant") as HTMLButtonElement).click();
      await tick(10);
      const sent = calls.find((c) => c.url === "/api/ssh-grants");
      const req = JSON.parse(sent?.body ?? "{}") as { run_id: string; target: string; target_id: string; command: string; expires_at: string };
      expect(req.run_id).toBe(RUN);
      expect(req.target).toBe("web-1");
      expect(req.target_id).toBe(T1);
      expect(req.command).toBe(MARKER);
      expect(new Date(req.expires_at).getTime() - now.getTime()).toBe(30 * 60e3);
      const notice = body.querySelector("#run-access-status")?.textContent ?? "";
      expect(notice).toContain("Granted web-1 to this run, for one exact command");
      expect(notice).not.toContain("synthetic-marker");
      expect(body.innerHTML).toContain(`data-revoke="${G1}"`);
    } finally {
      await dom.cleanup();
    }
  });

  test("any command needs its own tick before review, and a refused grant names no command", async () => {
    const dom = installDom({ html });
    try {
      const calls = fakeServer(
        () => data(),
        () => ({ status: 400, text: "the run has ended" }),
      );
      const section = dom.document.getElementById("run-access") as unknown as HTMLElement;
      mountAccess(section, () => now);
      await tick(10);
      const body = section.querySelector("#run-access-body") as HTMLElement;
      const sel = body.querySelector("#run-access-target") as HTMLSelectElement;
      sel.value = T1;
      sel.dispatchEvent(new Event("change"));
      const any = body.querySelector("#run-access-mode-any") as HTMLInputElement;
      any.checked = true;
      any.dispatchEvent(new Event("change"));
      (body.querySelector("#run-access-review-btn") as HTMLButtonElement).click();
      await tick(1);
      expect(body.innerHTML).toContain("Tick I understand");
      const ok = body.querySelector("#run-access-understood") as HTMLInputElement;
      ok.checked = true;
      ok.dispatchEvent(new Event("change"));
      (body.querySelector("#run-access-review-btn") as HTMLButtonElement).click();
      await tick(1);
      expect(body.innerHTML).toContain("run-access-any-warning");
      (body.querySelector("#run-access-grant") as HTMLButtonElement).click();
      await tick(10);
      const req = JSON.parse(calls.find((c) => c.url === "/api/ssh-grants")?.body ?? "{}") as { command: string };
      expect(req.command).toBe("");
      expect(body.querySelector("#run-access-error")?.textContent).toContain("Not changed: the run has ended");
    } finally {
      await dom.cleanup();
    }
  });

  test("Revoke asks, then revokes once; a grant that already ended says so", async () => {
    const dom = installDom({ html });
    try {
      let grants = [grant({})];
      let revoked = false;
      const calls = fakeServer(
        () => data({ grants }),
        (c) => {
          if (!revoked && c.url === `/api/ssh-grants/${G1}/revoke`) {
            revoked = true;
            grants = [grant({ state: "revoked", revoke_reason: "manual", revoked_by: "someone", revoked_at: now.toISOString() })];
            return { status: 204 };
          }
          return { status: 404, text: "not found" };
        },
      );
      const section = dom.document.getElementById("run-access") as unknown as HTMLElement;
      const panel = mountAccess(section, () => now);
      await tick(10);
      const body = section.querySelector("#run-access-body") as HTMLElement;
      (body.querySelector(`[data-revoke="${G1}"]`) as HTMLButtonElement).click();
      await tick(1);
      expect(calls.some((c) => c.url.endsWith("/revoke"))).toBe(false);
      (body.querySelector(`[data-revoke-confirm="${G1}"]`) as HTMLButtonElement).click();
      await tick(10);
      expect(body.innerHTML).toContain("Revoked the SSH grant to web-1");
      expect(body.innerHTML).toContain("revoked");

      // A tab that still shows it live.
      grants = [grant({})];
      await panel?.reload();
      grants = [grant({ state: "revoked", revoke_reason: "run_ended", revoked_at: now.toISOString() })];
      (body.querySelector(`[data-revoke="${G1}"]`) as HTMLButtonElement).click();
      await tick(1);
      (body.querySelector(`[data-revoke-confirm="${G1}"]`) as HTMLButtonElement).click();
      await tick(10);
      expect(body.innerHTML).toContain("already ended or been revoked");
      expect(body.innerHTML).toContain("with the run");
    } finally {
      await dom.cleanup();
    }
  });

  test("a signed-out read says to sign in again", async () => {
    const dom = installDom({ html });
    try {
      (globalThis as Record<string, unknown>).fetch = async () => ({ ok: false, status: 401, statusText: "", text: async () => "unauthorized" });
      const section = dom.document.getElementById("run-access") as unknown as HTMLElement;
      mountAccess(section, () => now);
      await tick(10);
      expect(section.innerHTML).toContain("signed out");
    } finally {
      await dom.cleanup();
    }
  });
});

describe("run Access panel scope it cannot guarantee", () => {
  test("PDW shows read-only only when the request or every grant guarantees it", () => {
    expect(accessText(approval({})).text).toContain("read-only");
    expect(accessText(approval({ requested_access: null, grant_accesses: ["read"] })).text).toContain("every live grant that could cover the run is read-only");
    const open = accessText(approval({ requested_access: null, grant_accesses: ["read", "write"] }));
    expect(open.text).not.toContain("read-only:");
    expect(open.text).toContain("may include write");
    expect(open.warn).toBe(true);
    const none = accessText(approval({ requested_access: null, live_grants: 0, grant_accesses: [] }));
    expect(none.text).toContain("no live grant covers the run");
    const html = accessHTML(state({ data: data({ approvals: [approval({ requested_access: null })] }) }), now);
    expect(html).toContain("Approve PDW for this run (may include write)");
    expect(html).not.toContain("read-only:");
  });

  test("delivery follows a grant's pin where it differs from the request, and flags a value entering the container", () => {
    const pinned = deliveryText(approval({ catalog_engine: "static", possible_deliveries: ["exec_env"] }));
    expect(pinned.text).toContain("the run asked for proxy; the grant gives exec_env");
    expect(pinned.text).toContain("enters the container");
    expect(pinned.warn).toBe(true);
    const either = deliveryText(approval({ catalog_engine: "static", possible_deliveries: ["exec_env", "proxy"] }));
    expect(either.text).toContain("depends on which grant covers the run: exec_env or proxy");
    expect(either.warn).toBe(true);
    expect(deliveryText(approval({})).warn).toBe(false);
  });
});

describe("run Access panel stale target", () => {
  test("a reviewed target removed and replaced under its name drops the review; Grant cannot reach the new one", async () => {
    const dom = installDom({ html });
    try {
      let targets = [target];
      const calls = fakeServer(
        () => data({ targets }),
        () => ({ status: 404, text: "not found" }),
      );
      const section = dom.document.getElementById("run-access") as unknown as HTMLElement;
      const panel = mountAccess(section, () => now);
      await tick(10);
      const body = section.querySelector("#run-access-body") as HTMLElement;
      const sel = body.querySelector("#run-access-target") as HTMLSelectElement;
      sel.value = T1;
      sel.dispatchEvent(new Event("change"));
      const cmd = body.querySelector("#run-access-command") as HTMLInputElement;
      cmd.value = "uptime";
      cmd.dispatchEvent(new Event("input"));
      (body.querySelector("#run-access-review-btn") as HTMLButtonElement).click();
      await tick(1);
      expect(body.innerHTML).toContain("web-1.example.com");

      // Removed and replaced under the same name while the review is open.
      targets = [{ ...target, id: T2, address: "web-2.example.com" }];
      await panel?.reload();
      expect(body.querySelector("#run-access-review")).toBeNull();
      expect(body.innerHTML).toContain("The target you reviewed was removed or replaced");
      expect(calls.some((c) => c.url === "/api/ssh-grants")).toBe(false);

      // A grant sent before the panel noticed: the server refuses the reviewed id.
      targets = [target];
      await panel?.reload();
      const sel2 = body.querySelector("#run-access-target") as HTMLSelectElement;
      sel2.value = T1;
      sel2.dispatchEvent(new Event("change"));
      (body.querySelector("#run-access-review-btn") as HTMLButtonElement).click();
      await tick(1);
      (body.querySelector("#run-access-grant") as HTMLButtonElement).click();
      await tick(10);
      const sent = JSON.parse(calls.find((c) => c.url === "/api/ssh-grants")?.body ?? "{}") as { target_id: string };
      expect(sent.target_id).toBe(T1);
      expect(body.querySelector("#run-access-error")?.textContent).toContain("removed or replaced");
    } finally {
      await dom.cleanup();
    }
  });
});

describe("run Access panel redraws", () => {
  test("a section the owner opened (grant form, history, help) stays open after reload, and one they closed stays closed", async () => {
    const dom = installDom({ html });
    try {
      fakeServer(
        () => data({ grants: [grant({ state: "expired" })] }),
        () => ({ status: 404 }),
      );
      const section = dom.document.getElementById("run-access") as unknown as HTMLElement;
      const panel = mountAccess(section, () => now);
      await tick(10);
      const body = section.querySelector("#run-access-body") as HTMLElement;
      const details = (id: string): HTMLDetailsElement => body.querySelector(`#${id}`) as unknown as HTMLDetailsElement;
      for (const id of ["run-access-grant-form", "run-access-history", "run-access-help"]) {
        expect(details(id).open).toBe(false);
        details(id).open = true;
      }
      await tick(5); // toggle events are queued
      await panel?.reload();
      await panel?.reload();
      for (const id of ["run-access-grant-form", "run-access-history", "run-access-help"]) {
        expect(details(id).open).toBe(true);
      }
      // The target dropdown is still there to choose from.
      expect(body.querySelector("#run-access-target")).not.toBeNull();
      details("run-access-help").open = false;
      await tick(5);
      await panel?.reload();
      expect(details("run-access-help").open).toBe(false);
      expect(details("run-access-grant-form").open).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });
});

test("a section the owner never touched follows the markup's default: History opens once the run ends", async () => {
  const dom = installDom({ html });
  try {
    let status = "running";
    fakeServer(
      () => data({ runStatus: status, grants: [grant({ state: "expired" })] }),
      () => ({ status: 404 }),
    );
    const section = dom.document.getElementById("run-access") as unknown as HTMLElement;
    const panel = mountAccess(section, () => now);
    await tick(10);
    const body = section.querySelector("#run-access-body") as HTMLElement;
    expect((body.querySelector("#run-access-history") as unknown as HTMLDetailsElement).open).toBe(false);
    status = "succeeded";
    await panel?.reload();
    await tick(5);
    expect((body.querySelector("#run-access-history") as unknown as HTMLDetailsElement).open).toBe(true);
  } finally {
    await dom.cleanup();
  }
});

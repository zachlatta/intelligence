import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";
import { durationText, mountDevboxes, type DevboxesController } from "./hosts/devboxes.ts";
import type { DevboxesPayload, DevboxProposalView, DevboxView } from "./api/types.gen.ts";

// hosts/devboxes.ts renders the Devboxes section of /hosts from GET /api/devboxes/stream's
// `event: devboxes` and keeps its countdowns moving between events.

const NOW = Date.parse("2026-12-02T21:00:00Z");
const PAGE = `<body><main>
  <section class="devboxes card" id="devboxes" data-devboxes-configured="true" hidden>
    <div class="card-head"><h2>Devboxes</h2><span class="dbx-month" data-dbx-month></span></div>
    <div class="dbx-list" data-dbx-list><p class="dbx-empty">Connecting…</p></div>
  </section></main></body>`;

function iso(offsetMin: number): string {
  return new Date(NOW + offsetMin * 60000).toISOString();
}

function box(over: Partial<DevboxView>): DevboxView {
  return {
    id: "11111111-0000-4000-8000-000000000001", host_name: "devbox-20261202-a1b2c3", provider: "hetzner_auction",
    hourly_usd: 0.25, state: "bootstrapping", step: "install", step_at: iso(-2), created_at: iso(-12),
    ready_at: null, last_active_at: null, idle_since: null, idle_timeout_min: 60, hard_expires_at: iso(468),
    spend_cap_usd: 2.5, accrued_usd: 0.25, hard_cap_warned_at: null, wiping_started_at: null, wipe_method: "",
    wipe_verified_at: null, deleted_at: null, delete_reason: "", last_error: "", active: true, online: false,
    availability: "", host_draining: false, agents: 0, running_agents: 0, minute: null, cpus: 0, cpu_avg_pct: null,
    load1: null, mem_total: 0, mem_used_pct: null, active_runs: 0, burst_moves: 0,
    repos: [], reported_repos: [], ssh_host_key: "", ssh_fingerprint: "",
    readiness_json: null, readiness_checked_at: null,
    events: [
      { at: iso(-12), state: "provisioning", step: "", detail: "", error: "" },
      { at: iso(-12), state: "provisioning", step: "order", detail: "ordering a 64 GiB auction server", error: "" },
      { at: iso(-11), state: "provisioning", step: "robot_ready", detail: "ordered listing 1000006", error: "" },
      { at: iso(-6), state: "bootstrapping", step: "", detail: "", error: "" },
      { at: iso(-6), state: "bootstrapping", step: "rescue", detail: "server 2300101 delivered", error: "" },
      { at: iso(-2), state: "bootstrapping", step: "install", detail: "installing image abcdef123456", error: "" },
    ],
    runs: [], burst_runs: [],
    ...over,
  };
}

function payload(boxes: DevboxView[], over: Partial<DevboxesPayload> = {}): DevboxesPayload {
  return { configured: true, month_spent_usd: 3.2, month_budget_usd: 40, proposals: [], boxes, ...over };
}

function proposal(over: Partial<DevboxProposalView> = {}): DevboxProposalView {
  return {
    id: "22222222-0000-4000-8000-000000000002", provider: "hetzner_auction",
    spec_json: { provider: "hetzner_auction", productId: "1000006", location: "FSN1", cpus: 8, ramGiB: 64, diskGB: 1024, hourlyUsd: 0.18, monthlyUsd: 120, bootEstMin: 8 },
    hourly_usd: 0.18, est_hours: 2, est_total_usd: 0.36, idle_timeout_min: 60, hard_lifetime_min: 480, spend_cap_usd: 2.5,
    trigger_reason: "2 runs queued on host-1 for 6m", repos: [{ repo: "acme/app" }], created_at: iso(-3), expires_at: iso(27),
    ...over,
  };
}

let dom: DomEnv;
let ctl: DevboxesController | null = null;
let section: HTMLElement;

beforeEach(() => {
  dom = installDom({ html: PAGE, url: "https://intelligence.test/hosts" });
  FakeEventSource.sources = [];
  (globalThis as Record<string, unknown>).EventSource = FakeEventSource;
  Date.now = () => NOW;
  section = document.getElementById("devboxes") as HTMLElement;
  ctl = mountDevboxes(section, { now: () => NOW });
});

afterEach(async () => {
  ctl?.stop();
  ctl = null;
  await dom.cleanup();
});

function stream(): FakeEventSource {
  const es = FakeEventSource.sources[0];
  if (!es) throw new Error("no stream opened");
  return es;
}

function text(sel: string): string {
  return (section.querySelector(sel)?.textContent ?? "").replace(/\s+/g, " ").trim();
}

function stepStates(list: string): Record<string, string> {
  const out: Record<string, string> = {};
  for (const li of section.querySelectorAll<HTMLElement>(`ol.dbx-steps[data-chain="${list}"] li`)) {
    out[li.dataset.step ?? ""] = li.dataset.status ?? "";
  }
  return out;
}

describe("hosts/devboxes.ts", () => {
  test("opens the devboxes stream and stays hidden until it says what to show", () => {
    expect(stream().url).toBe("/api/devboxes/stream");
    expect(section.hidden).toBe(true);
    stream().emit("devboxes", payload([], { configured: false, month_spent_usd: 0, month_budget_usd: 0 }));
    expect(section.hidden).toBe(true);
    stream().emit("devboxes", payload([], { month_spent_usd: 0 }));
    expect(section.hidden).toBe(false);
    expect(text("[data-dbx-list]")).toContain("No devboxes in the last 24 hours");
    expect(text("[data-dbx-month]")).toBe("This month: $0.00 of $40.00 budget");
    const link = section.querySelector<HTMLAnchorElement>("[data-dbx-month] a");
    expect(link?.getAttribute("href")).toBe("/settings#devboxes");
    expect(link?.textContent).toBe("of $40.00 budget");
  });

  test("shows a provisioning box's step timeline, with each step's detail", () => {
    stream().emit("devboxes", payload([box({})]));
    expect(section.hidden).toBe(false);
    expect(text(".dbx-state")).toBe("bootstrapping");
    expect(text(".dbx-name")).toBe("devbox-20261202-a1b2c3");
    expect(stepStates("provision")).toEqual({
      order: "done", robot_ready: "done", rescue: "done", install: "current", reboot: "todo", unlock: "todo", connect: "todo", repos: "todo", verify: "todo",
    });
    expect(section.querySelector('li[data-step="rescue"]')?.getAttribute("title")).toContain("server 2300101 delivered");
    expect(text('li[data-step="install"]')).toContain("Install");
    expect(text(".dbx-now")).toBe("Install: installing image abcdef123456 (2m)");
    expect(section.querySelector('ol.dbx-steps[data-chain="teardown"]')).toBeNull();
    expect(section.querySelector(".dbx-metrics")).toBeNull();
    expect(section.querySelector(".dbx-work")).toBeNull();
    expect(text("[data-dbx-month]")).toBe("This month: $3.20 of $40.00 budget");
    expect(text(".dbx-cost")).toContain("$0.25 of $2.50 cap · $0.25/h");
    expect(text(".dbx-age")).toBe("age 12m");
  });

  test("shows a ready box's load, work, timers and cost", () => {
    stream().emit("devboxes", payload([box({
      state: "ready", step: "connect", ready_at: iso(-3), online: true, availability: "available", idle_since: iso(-10),
      last_active_at: iso(-10), minute: iso(-1), cpus: 16, cpu_avg_pct: 37.6, load1: 3.25, mem_total: 64 * 2 ** 30,
      mem_used_pct: 25, agents: 3, running_agents: 2, active_runs: 1, burst_moves: 1, accrued_usd: 0.5,
      runs: [{ id: "run-1", title: "Fix the <flaky> test", status: "running" }],
      burst_runs: [{ id: "run-1", title: "Fix the <flaky> test", status: "running", from_host: "primary-1" }],
    })]));
    expect(stepStates("provision")).toEqual({
      order: "done", robot_ready: "done", rescue: "done", install: "done", reboot: "done", unlock: "done", connect: "done", repos: "done", verify: "done",
    });
    expect(text(".dbx-metrics")).toContain("CPU 38%");
    expect(text(".dbx-metrics")).toContain("MEM 25% of 64.0 GB");
    expect(text(".dbx-metrics")).toContain("LD 3.25");
    expect(section.querySelector<HTMLAnchorElement>(".dbx-metrics a")?.getAttribute("href")).toBe("/resources#devbox-20261202-a1b2c3");
    expect(text(".dbx-work")).toContain("1 active run");
    expect(text(".dbx-work")).toContain("2 of 3 agents running");
    expect(text(".dbx-work")).toContain("1 run burst-moved here");
    const run = section.querySelector<HTMLAnchorElement>(".dbx-runs a");
    expect(run?.getAttribute("href")).toBe("/workflow-runs/run-1");
    expect(run?.textContent).toBe("Fix the <flaky> test");
    expect(section.innerHTML).not.toContain("<flaky>");
    expect(text(".dbx-idle")).toBe("idle 10m · tears down in 50m");
    expect(text(".dbx-hardcap")).toBe("hard cap in 7h 48m");
    expect(text(".dbx-cost")).toContain("$0.50 of $2.50 cap");
    expect(section.querySelector<HTMLElement>(".dbx-cost .dbx-bar i")?.style.width).toBe("20%");
  });

  test("a busy box says so instead of an idle countdown", () => {
    stream().emit("devboxes", payload([box({ state: "ready", ready_at: iso(-3), last_active_at: iso(0), idle_since: null })]));
    expect(text(".dbx-idle")).toBe("busy · idle teardown after 1h 00m idle");
  });

  test("updates live: teardown steps, then the deleted box's reason and lifetime", () => {
    stream().emit("devboxes", payload([box({ state: "draining", ready_at: iso(-60), idle_since: iso(-56) })]));
    expect(text(".dbx-state")).toBe("draining");
    expect(stepStates("teardown")).toEqual({ draining: "current", wiping: "todo", deleting: "todo", deleted: "todo" });
    expect(text(".dbx-idle")).toBe("idle 56m · tears down in 4m");

    stream().emit("devboxes", payload([box({ state: "wiping", ready_at: iso(-60), wiping_started_at: iso(0), delete_reason: "idle" })]));
    expect(stepStates("teardown")).toEqual({ draining: "done", wiping: "current", deleting: "todo", deleted: "todo" });
    expect(text(".dbx-reason")).toBe("teardown: idle");

    stream().emit("devboxes", payload([box({
      state: "deleted", active: false, created_at: iso(-72), ready_at: iso(-60), deleted_at: iso(-5), delete_reason: "hard_lifetime",
      wipe_method: "nvme_crypto", accrued_usd: 1.25,
    })]));
    expect(stepStates("teardown")).toEqual({ draining: "done", wiping: "done", deleting: "done", deleted: "done" });
    expect(text(".dbx-reason")).toBe("teardown: hard lifetime · wiped nvme_crypto");
    expect(text(".dbx-age")).toBe("deleted 5m ago after 1h 07m");
    expect(section.querySelector(".dbx-idle")).toBeNull();
    expect(section.querySelector(".dbx-hardcap")).toBeNull();
    expect(section.querySelector(".dbx-metrics")).toBeNull();
  });

  test("a failed box shows where it stopped and why", () => {
    stream().emit("devboxes", payload([box({
      state: "failed", active: false, step: "unlock", delete_reason: "provision_failed",
      last_error: "devbox server 2300101 (cancelled): cryptroot-unlock refused the key",
    })]));
    expect(text(".dbx-state")).toBe("failed");
    expect(stepStates("provision").unlock).toBe("failed");
    expect(stepStates("provision").connect).toBe("todo");
    expect(stepStates("provision").reboot).toBe("done");
    expect(text(".dbx-error")).toBe("devbox server 2300101 (cancelled): cryptroot-unlock refused the key");
  });

  test("keeps the history open across updates and moves countdowns every second", () => {
    let now = NOW;
    ctl?.stop();
    FakeEventSource.sources = [];
    ctl = mountDevboxes(section, { now: () => now });
    stream().emit("devboxes", payload([box({ state: "ready", ready_at: iso(-3), idle_since: iso(-10) })]));
    const hist = section.querySelector<HTMLDetailsElement>("details.dbx-history");
    expect(hist).not.toBeNull();
    expect(text("details.dbx-history summary")).toBe("History (6 events)");
    hist!.open = true;
    stream().emit("devboxes", payload([box({ state: "ready", ready_at: iso(-3), idle_since: iso(-10), accrued_usd: 0.5 })]));
    expect(section.querySelector<HTMLDetailsElement>("details.dbx-history")?.open).toBe(true);

    now += 61000;
    ctl!.tick();
    expect(text(".dbx-idle")).toBe("idle 11m · tears down in 48m");
  });

  test("shows readiness checks, SSH fingerprint, repos, and posts add-repo and verify", async () => {
    const calls: Array<{ url: string; method: string; body: string }> = [];
    const origFetch = globalThis.fetch;
    globalThis.fetch = (async (url: string | URL | Request, init?: RequestInit) => {
      calls.push({ url: String(url), method: String(init?.method || "GET"), body: String(init?.body || "") });
      if (String(url).endsWith("/repos")) {
        return new Response(JSON.stringify({ devboxId: "11111111-0000-4000-8000-000000000001", hostName: "devbox-20261202-a1b2c3", repo: "acme/tools", repos: [{ repo: "acme/tools" }], commandId: "cmd-1" }), { status: 200 });
      }
      return new Response(JSON.stringify({ devboxId: "11111111-0000-4000-8000-000000000001", hostName: "devbox-20261202-a1b2c3", state: "verifying" }), { status: 200 });
    }) as typeof fetch;
    try {
      stream().emit("devboxes", payload([box({
        state: "verifying", step: "verify", ssh_fingerprint: "SHA256:testfp",
        repos: [{ repo: "acme/app", directory: "/w/app" }],
        reported_repos: ["/w/app"],
        readiness_checked_at: iso(-1),
        readiness_json: {
          ok: false,
          checkedAt: iso(-1),
          checks: [
            { name: "paseo", ok: true, detail: "connected" },
            { name: "providers", ok: false, error: "antigravity unavailable" },
            { name: "repositories", ok: true, detail: "/w/app" },
            { name: "git", ok: true, detail: "fetch and push ok" },
          ],
        },
      })]));
      expect(text(".dbx-state")).toBe("verifying");
      expect(stepStates("provision").verify).toBe("current");
      expect(text(".dbx-ssh")).toContain("SHA256:testfp");
      expect(text(".dbx-readiness")).toContain("antigravity unavailable");
      expect(section.querySelectorAll('.dbx-check[data-ok="true"]')).toHaveLength(3);
      expect(section.querySelectorAll('.dbx-check[data-ok="false"]')).toHaveLength(1);
      expect(text(".dbx-repos")).toContain("acme/app (/w/app)");

      const repoInput = section.querySelector<HTMLInputElement>('form.dbx-add-repo input[name="repo"]')!;
      const dirInput = section.querySelector<HTMLInputElement>('form.dbx-add-repo input[name="directory"]')!;
      repoInput.value = "acme/tools";
      dirInput.value = "/w/tools";
      section.querySelector<HTMLFormElement>("form.dbx-add-repo")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
      await new Promise((r) => setTimeout(r, 10));
      expect(calls[0]!.url).toBe("/api/devboxes/11111111-0000-4000-8000-000000000001/repos");
      expect(JSON.parse(calls[0]!.body)).toEqual({ repo: "acme/tools", directory: "/w/tools" });
      expect(text(".dbx-repo-msg")).toContain("Queued clone for acme/tools");

      section.querySelector<HTMLButtonElement>(".dbx-verify-btn")!.click();
      await new Promise((r) => setTimeout(r, 10));
      expect(calls[1]!.url).toBe("/api/devboxes/11111111-0000-4000-8000-000000000001/verify");
    } finally {
      globalThis.fetch = origFetch;
    }
  });

  test("End machine asks first, says what moves, and then shows the box on its way out", async () => {
    const calls: string[] = [];
    const asked: string[] = [];
    const origFetch = globalThis.fetch;
    const origConfirm = globalThis.confirm;
    let yes = false;
    let refuse = true;
    globalThis.confirm = (msg?: string) => { asked.push(String(msg)); return yes; };
    globalThis.fetch = (async (url: string | URL | Request, init?: RequestInit) => {
      calls.push(`${init?.method} ${String(url)}`);
      if (refuse) return new Response("devbox is not active", { status: 409 });
      return new Response(JSON.stringify({ devboxId: "11111111-0000-4000-8000-000000000001", hostName: "devbox-20261202-a1b2c3", state: "draining" }), { status: 200 });
    }) as typeof fetch;
    const press = async (): Promise<void> => {
      section.querySelector<HTMLButtonElement>(".dbx-end-btn")!.click();
      await new Promise((r) => setTimeout(r, 10));
    };
    try {
      const runs = [{ id: "r1", title: "Fix it", status: "running" }, { id: "r2", title: "Test it", status: "running" }];
      stream().emit("devboxes", payload([box({ state: "ready", runs })]));
      await press();
      expect(asked[0]).toContain("End devbox-20261202-a1b2c3? Its 2 runs will move to your own machines");
      expect(calls).toHaveLength(0);
      yes = true;
      await press();
      expect(calls).toEqual(["POST /api/devboxes/11111111-0000-4000-8000-000000000001/end"]);
      expect(text(".dbx-end-msg")).toBe("devbox is not active");
      refuse = false;
      await press();
      expect(section.querySelector<HTMLButtonElement>(".dbx-end-btn")!.disabled).toBe(true);
      stream().emit("devboxes", payload([box({ state: "draining", end_requested_at: iso(-1), runs })]));
      expect(section.querySelector(".dbx-end-btn")).toBeNull();
      expect(text(".dbx-end")).toContain("Moving 2 runs off it first.");
      stream().emit("devboxes", payload([box({ state: "provisioning" })]));
      expect(section.querySelector(".dbx-end")).toBeNull();

      // One that nobody would sell is ordered again by itself until its owner stops that.
      stream().emit("devboxes", payload([box({ state: "failed", active: false, order_again_until: iso(120) })]));
      expect(text(".dbx-end")).toContain("Nothing was bought. It is ordered again by itself");
      const before = asked.length;
      await press();
      expect(asked).toHaveLength(before);
      expect(calls.at(-1)).toBe("POST /api/devboxes/11111111-0000-4000-8000-000000000001/end");
      stream().emit("devboxes", payload([box({ state: "failed", active: false, end_requested_at: iso(-1) })]));
      expect(section.querySelector(".dbx-end")).toBeNull();
    } finally {
      globalThis.fetch = origFetch;
      globalThis.confirm = origConfirm;
    }
  });

  test("a pending proposal shows its cost and reason, and Approve and Deny decide it", async () => {
    const calls: Array<{ url: string; method: string; body: string }> = [];
    const origFetch = globalThis.fetch;
    let refuse = false;
    globalThis.fetch = (async (url: string | URL | Request, init?: RequestInit) => {
      calls.push({ url: String(url), method: String(init?.method || "GET"), body: String(init?.body || "") });
      if (refuse) return new Response("devbox proposal has expired", { status: 409 });
      if (String(url).endsWith("/deny")) return new Response(null, { status: 204 });
      return new Response(JSON.stringify({ proposalId: "22222222-0000-4000-8000-000000000002", devboxId: "d1", hostName: "devbox-x", state: "provisioning" }), { status: 200 });
    }) as typeof fetch;
    try {
      stream().emit("devboxes", payload([], { proposals: [proposal()] }));
      expect(section.hidden).toBe(false);
      const card = section.querySelector<HTMLElement>('.dbx-proposal[data-proposal="22222222-0000-4000-8000-000000000002"]');
      expect(card).not.toBeNull();
      expect(text(".dbx-proposal")).toContain("8c · 64 GB · $0.18/h");
      expect(text(".dbx-proposal")).toContain("2 runs queued on host-1 for 6m");
      expect(text(".dbx-proposal")).toContain("acme/app");
      const notice = "If the provider will not sell it now, it is ordered again by itself for 3 hours, within the same limits.";
      const approve = card!.querySelector(".dbx-approve")!;
      expect(approve.closest(".dbx-actions")!.previousElementSibling?.textContent).toBe(notice);
      expect(text(".dbx-proposal [data-mode=\"until\"]")).toContain("27m");

      section.querySelector<HTMLButtonElement>(".dbx-approve")!.click();
      await new Promise((r) => setTimeout(r, 10));
      expect(calls[0]).toEqual({ url: "/api/devbox/proposals/22222222-0000-4000-8000-000000000002/approve", method: "POST", body: "{}" });
      expect(text(".dbx-proposal-msg")).toContain("Approved");

      section.querySelector<HTMLButtonElement>(".dbx-deny")!.click();
      await new Promise((r) => setTimeout(r, 10));
      expect(calls[1]).toEqual({ url: "/api/devbox/proposals/22222222-0000-4000-8000-000000000002/deny", method: "POST", body: "{}" });

      refuse = true;
      section.querySelector<HTMLButtonElement>(".dbx-approve")!.click();
      await new Promise((r) => setTimeout(r, 10));
      expect(text(".dbx-proposal-msg")).toContain("expired");
      expect(section.querySelector<HTMLButtonElement>(".dbx-approve")!.disabled).toBe(false);

      // the stream drops a decided proposal
      stream().emit("devboxes", payload([]));
      expect(section.querySelector(".dbx-proposal")).toBeNull();
    } finally {
      globalThis.fetch = origFetch;
    }
  });

  describe("Propose burst devbox", () => {
    const PROPOSAL_ID = "33333333-0000-4000-8000-000000000003";
    const proposed = {
      proposalId: PROPOSAL_ID, provider: "hetzner_auction", cpus: 8, ramGiB: 64, hourlyUsd: 0.18, estTotalUsd: 0.36,
      idleTimeoutMin: 60, hardLifetimeMin: 480, spendCapUsd: 2.5, triggerReason: "Proposed by zach", expiresAt: iso(30),
    };
    type Call = { url: string; method: string; body: string };
    let calls: Call[];
    let origFetch: typeof fetch;
    let reply: () => Promise<Response>;

    beforeEach(() => {
      calls = [];
      origFetch = globalThis.fetch;
      reply = async () => new Response(JSON.stringify(proposed), { status: 200 });
      globalThis.fetch = (async (url: string | URL | Request, init?: RequestInit) => {
        calls.push({ url: String(url), method: String(init?.method || "GET"), body: String(init?.body || "") });
        return reply();
      }) as typeof fetch;
    });
    afterEach(() => {
      globalThis.fetch = origFetch;
    });

    const form = (): HTMLFormElement => section.querySelector<HTMLFormElement>("form.dbx-propose")!;
    const submit = (): void => {
      form().dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    };
    const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 10));

    test("shows the form only when autoscaling is configured, and it survives the stream's re-renders", () => {
      stream().emit("devboxes", payload([], { configured: false, proposals: [proposal()] }));
      expect(form().hidden).toBe(true);
      stream().emit("devboxes", payload([]));
      expect(form().hidden).toBe(false);
      expect(text("form.dbx-propose button[type=\"submit\"]")).toBe("Propose burst devbox");
      const repo = form().querySelector<HTMLInputElement>('input[name="repo"]')!;
      expect(repo.required).toBe(false);
      repo.value = "acme/app";
      stream().emit("devboxes", payload([box({})]));
      expect(form().querySelector<HTMLInputElement>('input[name="repo"]')!.value).toBe("acme/app");
    });

    test("proposes without repos, shows the new card at once, and never approves", async () => {
      stream().emit("devboxes", payload([]));
      submit();
      await settle();
      expect(calls).toEqual([{ url: "/api/devbox/proposals", method: "POST", body: "{}" }]);
      expect(text(".dbx-propose-msg")).toContain("Proposed");
      const card = section.querySelector<HTMLElement>(`.dbx-proposal[data-proposal="${PROPOSAL_ID}"]`);
      expect(card).not.toBeNull();
      expect(card!.querySelector(".dbx-approve")).not.toBeNull();
      expect(card!.querySelector(".dbx-deny")).not.toBeNull();
      expect(card!.textContent).toContain("8c · 64 GB · $0.18/h");
      expect(card!.textContent).toContain("Proposed by zach");
      // only the proposal: nothing approved
      expect(calls.some((c) => c.url.endsWith("/approve"))).toBe(false);

      // the stream's own copy replaces it without a duplicate
      stream().emit("devboxes", payload([], { proposals: [proposal({ id: PROPOSAL_ID })] }));
      expect(section.querySelectorAll(`.dbx-proposal[data-proposal="${PROPOSAL_ID}"]`)).toHaveLength(1);
    });

    test("proposes with a repo and directory in the add-repo format", async () => {
      reply = async () => new Response(JSON.stringify({ ...proposed, repos: [{ repo: "acme/app", directory: "/w/app" }] }), { status: 200 });
      stream().emit("devboxes", payload([]));
      form().querySelector<HTMLInputElement>('input[name="repo"]')!.value = " acme/app ";
      form().querySelector<HTMLInputElement>('input[name="directory"]')!.value = "/w/app";
      submit();
      await settle();
      expect(JSON.parse(calls[0]!.body)).toEqual({ repos: [{ repo: "acme/app", directory: "/w/app" }] });
      expect(text(`.dbx-proposal[data-proposal="${PROPOSAL_ID}"]`)).toContain("acme/app (/w/app)");
      // a proposal made clears the fields
      expect(form().querySelector<HTMLInputElement>('input[name="repo"]')!.value).toBe("");
    });

    test("a directory without a repository is refused before posting", async () => {
      stream().emit("devboxes", payload([]));
      form().querySelector<HTMLInputElement>('input[name="directory"]')!.value = "/w/app";
      submit();
      await settle();
      expect(calls).toHaveLength(0);
      expect(text(".dbx-propose-msg")).toContain("repository");
    });

    test("disables the button while quoting and ignores a second submit", async () => {
      let release!: () => void;
      reply = () => new Promise((r) => { release = () => r(new Response(JSON.stringify(proposed), { status: 200 })); });
      stream().emit("devboxes", payload([]));
      submit();
      await settle();
      const btn = form().querySelector<HTMLButtonElement>('button[type="submit"]')!;
      expect(btn.disabled).toBe(true);
      expect(form().getAttribute("aria-busy")).toBe("true");
      expect(text(".dbx-propose-msg")).toContain("Quoting");
      // the stream re-rendering mid-quote does not re-enable it
      stream().emit("devboxes", payload([]));
      submit();
      await settle();
      expect(calls).toHaveLength(1);
      release();
      await settle();
      expect(btn.disabled).toBe(false);
      expect(form().getAttribute("aria-busy")).toBeNull();
    });

    test("a conflict says a proposal or box is already active", async () => {
      reply = async () => new Response("a devbox proposal is already pending\n", { status: 409 });
      stream().emit("devboxes", payload([]));
      form().querySelector<HTMLInputElement>('input[name="repo"]')!.value = "acme/app";
      submit();
      await settle();
      const msg = section.querySelector<HTMLElement>(".dbx-propose-msg")!;
      expect(msg.classList.contains("is-err")).toBe(true);
      expect(msg.textContent).toContain("already pending");
      expect(form().querySelector<HTMLButtonElement>('button[type="submit"]')!.disabled).toBe(false);
      // the draft stays for another try
      expect(form().querySelector<HTMLInputElement>('input[name="repo"]')!.value).toBe("acme/app");
      expect(section.querySelector(".dbx-proposal")).toBeNull();
    });

    const reason = (): HTMLInputElement => form().querySelector<HTMLInputElement>('input[name="reason"]')!;

    test("sends the reason typed, clears it once proposed, and says when one is needed", async () => {
      stream().emit("devboxes", payload([]));
      expect(reason().maxLength).toBe(140);
      const help = document.getElementById(reason().getAttribute("aria-describedby")!)!;
      expect(help.textContent).toContain("nothing is waiting and no machine is full");
      reason().value = "  big work planned ";
      submit();
      await settle();
      expect(JSON.parse(calls[0]!.body)).toEqual({ reason: "big work planned" });
      expect(reason().value).toBe("");
    });

    test("a request that needs a reason marks the field and keeps the draft", async () => {
      reply = async () => new Response("nothing is waiting: add a short reason\n", { status: 422 });
      stream().emit("devboxes", payload([]));
      form().querySelector<HTMLInputElement>('input[name="repo"]')!.value = "acme/app";
      submit();
      await settle();
      expect(text(".dbx-propose-msg")).toContain("short reason");
      expect(section.querySelector(".dbx-propose-msg")!.classList.contains("is-err")).toBe(true);
      expect(reason().getAttribute("aria-invalid")).toBe("true");
      expect(document.activeElement).toBe(reason());
      expect(form().querySelector<HTMLInputElement>('input[name="repo"]')!.value).toBe("acme/app");
      // typing one clears the mark
      reason().value = "a test";
      reason().dispatchEvent(new Event("input", { bubbles: true }));
      expect(reason().hasAttribute("aria-invalid")).toBe(false);
      // another failure does not blame the reason
      reply = async () => new Response("a devbox proposal is already pending\n", { status: 409 });
      submit();
      await settle();
      expect(reason().hasAttribute("aria-invalid")).toBe(false);
      expect(reason().value).toBe("a test");
    });

    test("a reason with HTML in it shows as text, from the answer and from the stream", async () => {
      const evil = `Proposed by Alex for "<img src=x onerror=alert(1)><script>alert(1)</script>" with nothing waiting.`;
      reply = async () => new Response(JSON.stringify({ ...proposed, triggerReason: evil }), { status: 200 });
      stream().emit("devboxes", payload([]));
      reason().value = "<img src=x onerror=alert(1)>";
      submit();
      await settle();
      const check = (): void => {
        const card = section.querySelector<HTMLElement>(`.dbx-proposal[data-proposal="${PROPOSAL_ID}"]`)!;
        expect(card.querySelector("img, script")).toBeNull();
        expect(card.querySelector(".dbx-reason")!.textContent).toBe(evil);
      };
      check();
      stream().emit("devboxes", payload([], { proposals: [proposal({ id: PROPOSAL_ID, trigger_reason: evil })] }));
      check();
    });

    const DEFAULTS = {
      defaults: { minRamGiB: 128, minCpus: 4, maxHourlyUsd: 0.3125, locations: ["fsn1", "nbg1", "hel1"], preferFast: false },
      saved: false, saved_fields: {}, max_hourly_limit_usd: 1, locations: ["fsn1", "nbg1", "hel1"], hard_lifetime_min: 480,
    };
    const field = (name: string): HTMLInputElement => form().querySelector<HTMLInputElement>(`input[name="${name}"]`)!;
    const loc = (l: string): HTMLInputElement => form().querySelector<HTMLInputElement>(`input[name="location"][value="${l}"]`)!;

    test("shows the spec and price fields with the defaults as placeholders", () => {
      stream().emit("devboxes", payload([], { propose_defaults: DEFAULTS }));
      expect(field("min_ram_gib").placeholder).toBe("128");
      expect(field("min_cpus").placeholder).toBe("4");
      expect(field("max_hourly_usd").placeholder).toBe("0.3125");
      expect(field("min_ram_gib").value).toBe("");
      expect(text(".dbx-per-lifetime")).toBe("$2.50 per 8h");
      field("max_hourly_usd").value = "0.5";
      field("max_hourly_usd").dispatchEvent(new Event("input", { bubbles: true }));
      expect(text(".dbx-per-lifetime")).toBe("$4.00 per 8h");
      expect(["fsn1", "nbg1", "hel1"].map((l) => loc(l).checked)).toEqual([true, true, true]);
      expect(field("prefer_fast").checked).toBe(false);
      // a re-render keeps what was typed
      stream().emit("devboxes", payload([box({})], { propose_defaults: DEFAULTS }));
      expect(field("max_hourly_usd").value).toBe("0.5");
    });

    test("sends the specs and price it was given, and only those", async () => {
      stream().emit("devboxes", payload([], { propose_defaults: DEFAULTS }));
      field("min_ram_gib").value = "96";
      field("min_cpus").value = "8";
      field("max_hourly_usd").value = "0.5";
      loc("hel1").checked = false;
      field("prefer_fast").checked = true;
      submit();
      await settle();
      expect(calls).toHaveLength(1);
      expect(JSON.parse(calls[0]!.body)).toEqual({
        quote: { minRamGiB: 96, minCpus: 8, maxHourlyUsd: 0.5, locations: ["fsn1", "nbg1"], preferFast: true },
      });
    });

    test("refuses specs that are not whole numbers, and no location, before posting", async () => {
      stream().emit("devboxes", payload([], { propose_defaults: DEFAULTS }));
      field("min_ram_gib").value = "1.5";
      submit();
      await settle();
      expect(calls).toHaveLength(0);
      expect(text(".dbx-propose-msg")).toContain("RAM");
      field("min_ram_gib").value = "";
      for (const l of ["fsn1", "nbg1", "hel1"]) loc(l).checked = false;
      submit();
      await settle();
      expect(calls).toHaveLength(0);
      expect(text(".dbx-propose-msg")).toContain("location");
    });

    test("Save as my default saves only the fields entered, then proposes", async () => {
      // the save answers with the defaults as they now are, then the proposal
      reply = async () => new Response(JSON.stringify(calls.length === 1 ? { ...DEFAULTS, saved: true } : proposed), { status: 200 });
      stream().emit("devboxes", payload([], { propose_defaults: DEFAULTS }));
      field("min_ram_gib").value = "96";
      field("save_default").checked = true;
      submit();
      await settle();
      expect(calls.map((c) => c.url)).toEqual(["/api/devbox/quote-defaults", "/api/devbox/proposals"]);
      // nothing else is pinned: threads, price, locations and the queue's RAM keep the server's defaults
      expect(JSON.parse(calls[0]!.body)).toEqual({ minRamGiB: 96 });
      expect(JSON.parse(calls[1]!.body)).toEqual({ quote: { minRamGiB: 96 } });
      expect(field("save_default").checked).toBe(false);
    });

    test("saving a second field keeps the first one saved", async () => {
      const saved = {
        ...DEFAULTS, saved: true, saved_fields: { maxHourlyUsd: 0.4 },
        defaults: { ...DEFAULTS.defaults, maxHourlyUsd: 0.4 },
      };
      reply = async () => new Response(JSON.stringify(calls.length === 1 ? saved : proposed), { status: 200 });
      stream().emit("devboxes", payload([], { propose_defaults: saved }));
      field("min_cpus").value = "8";
      field("save_default").checked = true;
      submit();
      await settle();
      expect(JSON.parse(calls[0]!.body)).toEqual({ maxHourlyUsd: 0.4, minCpus: 8 });
    });

    test("Reset to server defaults clears the saved ones and shows the server's", async () => {
      const saved = {
        ...DEFAULTS, saved: true, saved_fields: { minRamGiB: 96, locations: ["fsn1"] },
        defaults: { ...DEFAULTS.defaults, minRamGiB: 96, locations: ["fsn1"] },
      };
      reply = async () => new Response(JSON.stringify(DEFAULTS), { status: 200 });
      stream().emit("devboxes", payload([], { propose_defaults: DEFAULTS }));
      const reset = (): HTMLButtonElement => form().querySelector<HTMLButtonElement>("button.dbx-reset-defaults")!;
      expect(reset().hidden).toBe(true);
      stream().emit("devboxes", payload([], { propose_defaults: saved }));
      expect(reset().hidden).toBe(false);
      expect(field("min_ram_gib").placeholder).toBe("96");
      expect(["fsn1", "nbg1", "hel1"].map((l) => loc(l).checked)).toEqual([true, false, false]);
      reset().click();
      await settle();
      expect(calls).toEqual([{ url: "/api/devbox/quote-defaults", method: "POST", body: "{}" }]);
      expect(field("min_ram_gib").placeholder).toBe("128");
      expect(["fsn1", "nbg1", "hel1"].map((l) => loc(l).checked)).toEqual([true, true, true]);
      expect(reset().hidden).toBe(true);
      expect(text(".dbx-propose-msg")).toContain("server defaults");
    });

    test("nothing matching shows a note and the closest listings, not an error, and Use these specs fills the form", async () => {
      const spec = (productId: string, ramGiB: number, cpus: number, location: string, hourlyUsd: number) => ({
        provider: "hetzner_auction", productId, location, cpus, ramGiB, diskGB: 1024, hourlyUsd, monthlyUsd: 0, bootEstMin: 15,
      });
      reply = async () => new Response(JSON.stringify({
        proposalId: "", provider: "", cpus: 0, ramGiB: 0, hourlyUsd: 0, estTotalUsd: 0, idleTimeoutMin: 0, hardLifetimeMin: 0,
        spendCapUsd: 0, triggerReason: "", expiresAt: "",
        limits: { minRamGiB: 128, minCpus: 4, maxHourlyUsd: 0.3125, locations: ["fsn1", "nbg1", "hel1"], preferFast: false },
        matches: [],
        closest: [spec("1000006", 64, 12, "fsn1", 0.2356), spec("1000007", 64, 16, "hel1", 0.2749), spec("1000004", 128, 32, "nbg1", 0.5236)],
        note: "No auction listing matches these specs right now",
      }), { status: 200 });
      stream().emit("devboxes", payload([], { propose_defaults: DEFAULTS }));
      submit();
      await settle();
      const msg = section.querySelector<HTMLElement>(".dbx-propose-msg")!;
      expect(msg.classList.contains("is-err")).toBe(false);
      expect(section.querySelector(".dbx-error, [role=alert]")).toBeNull();
      expect(text(".dbx-nomatch")).toContain("No auction listing matches these specs right now");
      const items = [...section.querySelectorAll<HTMLElement>(".dbx-nomatch li")];
      expect(items).toHaveLength(3);
      expect(items[0]!.textContent).toContain("64 GB");
      expect(items[0]!.textContent).toContain("12 threads");
      expect(items[0]!.textContent).toContain("fsn1");
      expect(items[0]!.textContent).toContain("$0.2356/h");
      expect(section.querySelector(".dbx-proposal")).toBeNull();

      items[2]!.querySelector<HTMLButtonElement>("button.dbx-use-specs")!.click();
      expect(field("min_ram_gib").value).toBe("128");
      expect(field("min_cpus").value).toBe("32");
      expect(field("max_hourly_usd").value).toBe("0.5236");
      expect(loc("nbg1").checked).toBe(true);

      // the next proposal that matches clears the note
      reply = async () => new Response(JSON.stringify(proposed), { status: 200 });
      submit();
      await settle();
      expect(JSON.parse(calls[1]!.body)).toEqual({ quote: { minRamGiB: 128, minCpus: 32, maxHourlyUsd: 0.5236 } });
      expect(section.querySelector<HTMLElement>(".dbx-nomatch")!.hidden).toBe(true);
    });

    test("an auction it cannot reach is an error that says to try again", async () => {
      reply = async () => new Response("could not reach the devbox auction (hetzner_auction): robot answered 503; try again in a minute\n", { status: 502 });
      stream().emit("devboxes", payload([], { propose_defaults: DEFAULTS }));
      submit();
      await settle();
      const msg = section.querySelector<HTMLElement>(".dbx-propose-msg")!;
      expect(msg.classList.contains("is-err")).toBe(true);
      expect(msg.textContent).toContain("try again");
    });

    test("a proposal card shows the specs and price it asked for", () => {
      const pr = proposal();
      pr.spec_json.limits = { minRamGiB: 128, minCpus: 4, maxHourlyUsd: 0.5, locations: ["fsn1"], preferFast: true };
      stream().emit("devboxes", payload([], { proposals: [pr] }));
      expect(text(".dbx-proposal .dbx-asked")).toBe("Asked for ≥128 GB · ≥4 threads · ≤$0.50/h · fsn1 · fastest CPU");
    });

    test("unconfigured autoscaling (503) says so", async () => {
      reply = async () => new Response("devbox autoscaling is not configured on this server\n", { status: 503 });
      stream().emit("devboxes", payload([]));
      submit();
      await settle();
      expect(text(".dbx-propose-msg")).toContain("not configured");
      expect(section.querySelector<HTMLElement>(".dbx-propose-msg")!.classList.contains("is-err")).toBe(true);
    });
  });

  test("durationText", () => {
    expect(durationText(45000)).toBe("45s");
    expect(durationText(12 * 60000)).toBe("12m");
    expect(durationText(65 * 60000)).toBe("1h 05m");
    expect(durationText(26 * 3600000)).toBe("1d 2h");
    expect(durationText(-5)).toBe("0s");
  });
});

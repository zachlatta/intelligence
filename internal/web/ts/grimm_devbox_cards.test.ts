import { describe, expect, test } from "bun:test";
import type { DevboxProposal } from "./grimm/types.ts";
import { loadGrimmRuns } from "./testutil/grimm.ts";

function sampleProposal(overrides: Partial<DevboxProposal> = {}): DevboxProposal {
  return {
    id: "dbp-0001",
    status: "pending",
    effective_status: "pending",
    provider: "hetzner_auction",
    spec_json: {
      provider: "hetzner_auction",
      productId: "auction-i7-64g",
      location: "fsn1",
      cpus: 6,
      ramGiB: 64,
      diskGB: 1024,
      hourlyUsd: 0.18,
      monthlyUsd: 111,
      bootEstMin: 10,
    },
    hourly_usd: 0.18,
    est_hours: 4,
    est_total_usd: 0.72,
    idle_timeout_min: 60,
    hard_lifetime_min: 480,
    spend_cap_usd: 2.5,
    trigger_reason: "2 runs queued on host-1 (oldest 7m)",
    created_at: "2026-11-29T14:00:00Z",
    expires_at: "2026-11-29T14:30:00Z",
    ...overrides,
  };
}

describe("grimm_runs.js devbox approval cards", () => {
  test("pending devbox proposal renders inline and in Needs you tray with editable caps and approve -> Create", async () => {
    const calls: Array<{ url: string; method: string; body: string }> = [];
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-1"></div>
        <span id="g-needs-count" hidden></span>
        <section id="g-needs-tray" hidden></section>
        <div id="g-thread"></div></body>`,
      {
        fetch: async (url: string, init?: { method?: string; body?: string }) => {
          calls.push({ url: String(url), method: String(init?.method || "GET"), body: String(init?.body || "") });
          return {
            ok: true,
            status: 200,
            text: async () => JSON.stringify({
              proposalId: "dbp-0001",
              devboxId: "devbox-uuid-1",
              hostName: "devbox-20261129-a1b2",
              provider: "hetzner_auction",
              providerInstanceId: "hetzner_auction-1",
              state: "provisioning",
              hourlyUsd: 0.18,
              idleTimeoutMin: 30,
              hardLifetimeMin: 240,
              spendCapUsd: 2.0,
            }),
          };
        },
      },
    );
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const countEl = dom.document.getElementById("g-needs-count") as unknown as HTMLElement;
      const thread = dom.document.getElementById("g-thread") as unknown as HTMLElement;

      const prop = sampleProposal();
      api.updateDevboxProposals?.([prop]);

      expect(tray.hidden).toBe(false);
      expect(countEl.textContent).toBe("1");
      expect(tray.textContent).toContain("Needs you (1)");
      expect(tray.textContent).toContain("1 burst devbox");
      expect(tray.textContent).toContain("Hetzner Auction");
      expect(tray.textContent).toContain("64 GB RAM");
      expect(tray.textContent).toContain("$0.18/h");
      expect(tray.textContent).toContain("est. ~$0.72");

      // Render inline card in the Grimm thread too.
      const inlineNode = api.renderDevboxCard?.({
        item_id: "m-devbox-1",
        kind: "devbox_proposal",
        data: { proposalId: "dbp-0001" },
        body: "Burst devbox proposed",
      });
      if (!inlineNode) throw new Error("renderDevboxCard returned nothing");
      thread.append(inlineNode);

      const idleInput = inlineNode.querySelector(".gw-devbox-idle") as HTMLInputElement | null;
      const hardInput = inlineNode.querySelector(".gw-devbox-hard") as HTMLInputElement | null;
      const capInput = inlineNode.querySelector(".gw-devbox-cap") as HTMLInputElement | null;
      if (!idleInput || !hardInput || !capInput) throw new Error("missing cap inputs: " + inlineNode.innerHTML);

      idleInput.value = "30";
      idleInput.dispatchEvent(new Event("input"));
      hardInput.value = "240";
      hardInput.dispatchEvent(new Event("input"));
      capInput.value = "2.00";
      capInput.dispatchEvent(new Event("input"));

      // Live cost estimate updates to 3.5h * $0.18 = $0.63.
      expect(inlineNode.textContent).toContain("est. ~$0.63 (3.5h)");

      const approveBtn = inlineNode.querySelector(".gw-devbox-approve") as HTMLButtonElement | null;
      if (!approveBtn) throw new Error("missing Approve button");
      approveBtn.click();
      await new Promise((r) => setTimeout(r, 10));

      expect(calls).toHaveLength(1);
      expect(calls[0]!.url).toBe("/api/devbox/proposals/dbp-0001/approve");
      expect(calls[0]!.method).toBe("POST");
      expect(JSON.parse(calls[0]!.body)).toEqual({
        idleTimeoutMin: 30,
        hardLifetimeMin: 240,
        spendCapUsd: 2,
      });

      expect(inlineNode.textContent).toContain("Approved · provisioning");
      expect(inlineNode.textContent).toContain("devbox-20261129-a1b2");
      expect(inlineNode.textContent).toContain("closing this page does not stop it");
      expect(tray.hidden).toBe(true);
      expect(countEl.hidden).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });

  test("deny button posts to /deny and clears Needs you tray", async () => {
    const calls: Array<{ url: string; method: string }> = [];
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-1"></div>
        <span id="g-needs-count" hidden></span>
        <section id="g-needs-tray" hidden></section></body>`,
      {
        fetch: async (url: string, init?: { method?: string }) => {
          calls.push({ url: String(url), method: String(init?.method || "GET") });
          return { ok: true, status: 204, text: async () => "" };
        },
      },
    );
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      api.updateDevboxProposals?.([sampleProposal({ id: "dbp-deny" })]);
      const denyBtn = tray.querySelector(".gw-devbox-deny") as HTMLButtonElement | null;
      if (!denyBtn) throw new Error("missing Deny button");
      denyBtn.click();
      await new Promise((r) => setTimeout(r, 10));

      expect(calls).toEqual([{ url: "/api/devbox/proposals/dbp-deny/deny", method: "POST" }]);
      expect(tray.hidden).toBe(true);
    } finally {
      await dom.cleanup();
    }
  });

  test("Propose devbox posts the session, reports the quote, and shows the server's refusal", async () => {
    const calls: Array<{ url: string; method: string; body: string }> = [];
    let reply: { ok: boolean; status: number; body: string } = {
      ok: true,
      status: 200,
      body: JSON.stringify({
        proposalId: "dbp-hand",
        sessionId: "sess-1",
        provider: "hetzner_auction",
        cpus: 6,
        ramGiB: 64,
        hourlyUsd: 0.18,
        estTotalUsd: 0.72,
        idleTimeoutMin: 60,
        hardLifetimeMin: 480,
        spendCapUsd: 2.5,
        triggerReason: "Proposed by zach",
        expiresAt: "2026-11-29T14:30:00Z",
      }),
    };
    const { dom } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-1"></div>
        <section class="g-devbox-propose" id="wide"><button type="button" class="g-devbox-propose-btn">Propose devbox</button>
        <span class="g-devbox-propose-status"></span></section>
        <div class="g-devbox-propose" id="phone"><button type="button" class="g-devbox-propose-btn">Propose devbox</button>
        <span class="g-devbox-propose-status"></span></div></body>`,
      {
        fetch: async (url: string, init?: { method?: string; body?: string }) => {
          calls.push({ url: String(url), method: String(init?.method || "GET"), body: String(init?.body || "") });
          return { ok: reply.ok, status: reply.status, statusText: "", text: async () => reply.body };
        },
      },
    );
    try {
      const btn = dom.document.querySelector("#wide .g-devbox-propose-btn") as unknown as HTMLButtonElement;
      const status = dom.document.querySelector("#wide .g-devbox-propose-status") as unknown as HTMLElement;
      const phoneBtn = dom.document.querySelector("#phone .g-devbox-propose-btn") as unknown as HTMLButtonElement;
      const phoneStatus = dom.document.querySelector("#phone .g-devbox-propose-status") as unknown as HTMLElement;
      btn.click();
      expect(btn.disabled).toBe(true);
      expect(phoneBtn.disabled).toBe(true);
      phoneBtn.click(); // one request at a time across both copies
      await new Promise((r) => setTimeout(r, 10));

      expect(calls).toHaveLength(1);
      expect(calls[0]!.url).toBe("/api/devbox/proposals");
      expect(calls[0]!.method).toBe("POST");
      expect(JSON.parse(calls[0]!.body)).toEqual({ sessionId: "sess-1" });
      expect(btn.disabled).toBe(false);
      expect(status.textContent).toContain("Hetzner Auction");
      expect(status.textContent).toContain("64 GB");
      expect(status.textContent).toContain("$0.18/h");
      expect(status.textContent).toContain("Needs you");
      expect(phoneStatus.textContent).toBe(status.textContent);
      expect(phoneBtn.disabled).toBe(false);

      reply = { ok: false, status: 409, body: "a devbox proposal is already pending" };
      phoneBtn.click();
      await new Promise((r) => setTimeout(r, 10));
      expect(calls).toHaveLength(2);
      expect(status.textContent).toContain("already pending");
      expect(status.querySelector(".g-err")).not.toBe(null);
    } finally {
      await dom.cleanup();
    }
  });

  test("proposal card pre-fills default repos and sends edited repos on approve", async () => {
    const calls: Array<{ url: string; method: string; body: string }> = [];
    const { dom, api } = loadGrimmRuns(
      `<body><div id="grimm" data-session="sess-1"></div>
        <span id="g-needs-count" hidden></span>
        <section id="g-needs-tray" hidden></section>
        <div id="g-thread"></div></body>`,
      {
        fetch: async (url: string, init?: { method?: string; body?: string }) => {
          calls.push({ url: String(url), method: String(init?.method || "GET"), body: String(init?.body || "") });
          return {
            ok: true,
            status: 200,
            text: async () => JSON.stringify({
              proposalId: "dbp-repos",
              devboxId: "devbox-uuid-2",
              hostName: "devbox-20261202-r1",
              provider: "hetzner_auction",
              providerInstanceId: "hetzner_auction-2",
              state: "provisioning",
              hourlyUsd: 0.18,
              idleTimeoutMin: 60,
              hardLifetimeMin: 480,
              spendCapUsd: 2.5,
            }),
          };
        },
      },
    );
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      api.updateDevboxProposals?.([sampleProposal({
        id: "dbp-repos",
        repos: [{ repo: "acme/default-repo" }],
      })]);
      const reposInput = tray.querySelector(".gw-devbox-repos") as HTMLTextAreaElement | null;
      if (!reposInput) throw new Error("missing repos textarea");
      expect(reposInput.value).toBe("acme/default-repo");

      reposInput.value = "acme/app:/w/app\nacme/tools";
      reposInput.dispatchEvent(new Event("input"));
      (tray.querySelector(".gw-devbox-approve") as HTMLButtonElement).click();
      await new Promise((r) => setTimeout(r, 10));

      expect(calls).toHaveLength(1);
      expect(JSON.parse(calls[0]!.body)).toEqual({
        idleTimeoutMin: 60,
        hardLifetimeMin: 480,
        spendCapUsd: 2.5,
        repos: [
          { repo: "acme/app", directory: "/w/app" },
          { repo: "acme/tools" },
        ],
      });
    } finally {
      await dom.cleanup();
    }
  });
});

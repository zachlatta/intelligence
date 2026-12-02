import { describe, expect, test } from "bun:test";
import type { GrimmWorkflowItem } from "./grimm/types.ts";
import { loadGrimmRuns } from "./testutil/grimm.ts";

// A run proposal that declares secret slots (--secret-slot / --multiline-secret-slot) shows them on
// its Grimm card, in the chat and in the Needs you tray, with inline fields, so Approve & start
// attaches the secrets in one step. A proposal without slots keeps its compact card.

type Fetched = { url: string; method: string; body: unknown };

function setup(secretsConfigured = true) {
  const calls: Fetched[] = [];
  const fetch = async (url: string, init?: RequestInit) => {
    calls.push({ url, method: String(init?.method ?? "GET"), body: init?.body ? JSON.parse(String(init.body)) : undefined });
    const body = url.includes("/approve") ? { decision: "approve" } : { rows: [] };
    return { ok: true, status: 200, json: async () => body, text: async () => JSON.stringify(body) };
  };
  const loaded = loadGrimmRuns(
    `<body><div id="grimm" data-session="sess-1" data-secrets-configured="${secretsConfigured}"></div><section id="g-needs-tray" class="gw-tray" hidden></section>
      <div class="g-msg grimm" data-id="t3.1"><div class="gw-msg-actions" hidden></div></div></body>`,
    { grimmMd: (t) => "<p>" + t + "</p>", fetch },
  );
  return { ...loaded, calls };
}

const prop = (n: number, extra: object = {}) => ({
  item_key: `${n}${n}${n}${n}bbbb-1111-4111-8111-11111111111${n}`, proposal_id: `${n}${n}${n}${n}bbbb-1111-4111-8111-11111111111${n}`,
  proposal_operation: "run", workflow_name: "Factory Task", host: "host-1", summary: `Task ${n}`, input: `Do task ${n}`,
  proposal_status: "pending", run_id: null, run_status: "", secret_slot_count: 0, secret_slots: [],
  created_at: `2026-11-29T01:0${n}:00Z`, ...extra,
});
const rows = (...items: object[]) => items as unknown as GrimmWorkflowItem[];
const tick = () => new Promise((r) => setTimeout(r, 0));

describe("grimm_runs.js launch secrets on proposal cards", () => {
  test("a proposal with no secret slots keeps its compact card", async () => {
    const { dom, api } = setup();
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      api.update(rows(prop(1)));
      const card = tray.querySelector(".gw-tray-item") as unknown as HTMLElement;
      expect(card).toBeTruthy();
      expect(card.querySelector(".gw-launch-secrets")).toBeNull();
      expect(card.querySelector(".gw-tag-secret")).toBeNull();
      expect(card.querySelector("input[type=password], textarea")).toBeNull();
      expect(card.querySelector(".gw-approve")?.textContent).toBe("Approve & start");
    } finally {
      await dom.cleanup();
    }
  });

  test("single-line and multiline slots render inline and are sent with Approve & start", async () => {
    const { dom, api, calls } = setup();
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const p = prop(2, {
        secret_slot_count: 2,
        secret_slots: [
          { name: "Stripe API key", purpose: "Read invoices", username: "demo-billing" },
          { name: "Deploy key", purpose: "Push to the mirror", multiline: true },
        ],
      });
      api.update(rows(p));
      const card = () => tray.querySelector(`.gw-tray-item[data-item-key="${p.item_key}"]`) as unknown as HTMLElement;
      const box = card().querySelector(".gw-launch-secrets") as unknown as HTMLElement;
      expect(box).toBeTruthy();
      expect(box.textContent).toContain("2 secrets requested");
      expect(box.textContent).toContain("Optional");
      expect(box.textContent).toContain("Stripe API key");
      expect(box.textContent).toContain("Read invoices");
      expect(box.textContent).toContain("demo-billing");
      expect(box.textContent).toContain("Deploy key");
      expect(box.textContent).toContain("Push to the mirror");
      expect(card().querySelector(".gw-tag-secret")?.textContent).toBe("2 secrets");

      const single = box.querySelector('input[type="password"].gw-launch-secret-input') as unknown as HTMLInputElement;
      const multi = box.querySelector("textarea.gw-launch-secret-input") as unknown as HTMLTextAreaElement;
      expect(single).toBeTruthy();
      expect(multi).toBeTruthy();
      expect(multi.className).toContain("masked");
      expect(single.getAttribute("autocomplete")).toBe("new-password");

      single.value = "sk_live_SECRET1";
      single.dispatchEvent(new dom.window.Event("input", { bubbles: true }) as unknown as Event);
      multi.value = "-----BEGIN KEY-----\nSECRET2\n-----END KEY-----";
      multi.dispatchEvent(new dom.window.Event("input", { bubbles: true }) as unknown as Event);

      // A live update rerenders the card; typed values survive, and never land in markup.
      api.update(rows({ ...p }));
      expect(card().innerHTML).not.toContain("SECRET1");
      expect(card().innerHTML).not.toContain("SECRET2");
      expect((card().querySelector('input[type="password"].gw-launch-secret-input') as unknown as HTMLInputElement).value).toBe("sk_live_SECRET1");

      (card().querySelector(".gw-approve") as unknown as HTMLButtonElement).click();
      await tick();
      await tick();
      const approve = calls.filter((c) => c.url.endsWith("/approve"));
      expect(approve).toEqual([{
        url: `/api/workflow-proposals/${p.proposal_id}/approve`,
        method: "POST",
        body: {
          secrets: [
            { name: "Stripe API key", value: "sk_live_SECRET1" },
            { name: "Deploy key", value: "-----BEGIN KEY-----\nSECRET2\n-----END KEY-----", multiline: true },
          ],
        },
      }]);
      // Values are wiped once sent.
      const after = card();
      if (after) {
        expect(after.innerHTML).not.toContain("SECRET");
        for (const f of after.querySelectorAll<HTMLInputElement>(".gw-launch-secret-input")) expect(f.value).toBe("");
      }
    } finally {
      await dom.cleanup();
    }
  });

  test("blank slots approve without secrets; storage off disables the fields", async () => {
    const { dom, api, calls } = setup(false);
    try {
      const tray = dom.document.getElementById("g-needs-tray") as unknown as HTMLElement;
      const p = prop(3, { secret_slot_count: 1, secret_slots: [{ name: "Token", multiline: true }] });
      api.update(rows(p));
      const card = tray.querySelector(".gw-tray-item") as unknown as HTMLElement;
      const box = card.querySelector(".gw-launch-secrets") as unknown as HTMLElement;
      expect(box.textContent).toContain("1 secret requested");
      expect(box.textContent).toContain("INTELLIGENCE_SECRETS_KEY");
      expect((box.querySelector("textarea.gw-launch-secret-input") as unknown as HTMLTextAreaElement).disabled).toBe(true);
      (card.querySelector(".gw-approve") as unknown as HTMLButtonElement).click();
      await tick();
      await tick();
      expect(calls.filter((c) => c.url.endsWith("/approve"))).toEqual([
        { url: `/api/workflow-proposals/${p.proposal_id}/approve`, method: "POST", body: {} },
      ]);
    } finally {
      await dom.cleanup();
    }
  });

  test("Approve all leaves secret proposals out and says so", async () => {
    const { dom, api } = setup();
    try {
      const msgNode = dom.document.querySelector(".g-msg") as unknown as HTMLElement;
      const slot = msgNode.querySelector(".gw-msg-actions") as unknown as HTMLElement;
      const a = prop(4), b = prop(5);
      const s = prop(6, { secret_slot_count: 1, secret_slots: [{ name: "API key" }] });
      api.update(rows(a, b, s));
      api.setMessageAttachments("t3.1", [a, b, s].map((r) => ({ itemKey: r.item_key, proposalId: r.proposal_id, note: "" })));
      api.syncMessageActions(msgNode, "Three proposals.", "t3.1");
      const bar = slot.querySelector(".gw-batch") as unknown as HTMLElement;
      expect(bar.textContent).toContain("Approve all (2)");
      expect(bar.innerHTML).not.toContain(s.summary);
      expect(bar.textContent).toContain("1 asks for secrets: approve on its own card");
      expect(bar.textContent).not.toContain("individual review");
    } finally {
      await dom.cleanup();
    }
  });
});

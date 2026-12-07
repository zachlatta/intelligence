import { describe, expect, test } from "bun:test";
import { installDom, tick } from "./testutil/dom.ts";
import { wireClientGatewayTokens } from "./lib/gatewaytokens";

const page = `<body>
<form id="gateway-token-create">
  <input name="name" value="T3 Code">
  <select name="host"><option value="host-a">host-a</option></select>
  <input type="checkbox" name="providers" value="claude" checked>
  <input type="checkbox" name="providers" value="codex" checked>
  <input type="checkbox" name="providers" value="antigravity">
  <input name="ttl_days" value="365">
  <input name="cap_tokens" value="">
  <button id="gateway-token-submit">Create</button>
  <p id="gateway-token-progress"></p>
  <div id="gateway-token-secret" hidden><input id="gateway-token-value"><button type="button" id="gateway-token-dismiss">Done</button></div>
</form>
<table><tbody id="gateway-tokens-list" data-gateway-tokens-sql="SELECT tokens"></tbody></table>
</body>`;

interface Call {
  url: string;
  body: Record<string, unknown>;
}

function fakeFetch(calls: Call[]): (url: string, opts: { body: string }) => Promise<unknown> {
  return async (url, opts) => {
    calls.push({ url, body: JSON.parse(opts.body) });
    if (url === "/api/gateway-tokens") {
      return {
        ok: true,
        json: async () => ({ credential_id: "c1", token: "igt_secret", host: "host-a", expires_at: "2027-12-07T00:00:00Z" }),
      };
    }
    if (url === "/api/sql") {
      return {
        ok: true,
        json: async () => ({
          rows: [["c1", "T3 Code", "host-a", ["claude", "codex"], null, "2026-12-07T00:00:00Z", null, "2027-12-07T00:00:00Z"]],
        }),
      };
    }
    return { ok: true, text: async () => "", json: async () => ({}) };
  };
}

describe("client gateway tokens", () => {
  test("create posts the form, shows the token once, lists it, and revoke ends it", async () => {
    const dom = installDom({ html: page });
    try {
      const calls: Call[] = [];
      (globalThis as Record<string, unknown>).fetch = fakeFetch(calls);
      (globalThis as Record<string, unknown>).confirm = () => true;
      wireClientGatewayTokens();
      const doc = dom.document;
      (doc.getElementById("gateway-token-submit") as unknown as HTMLButtonElement).click();
      await tick(10);

      expect(calls[0]).toEqual({
        url: "/api/gateway-tokens",
        body: { name: "T3 Code", host: "host-a", providers: ["claude", "codex"], ttl_days: 365 },
      });
      expect(calls[1]?.url).toBe("/api/sql");
      expect(calls[1]?.body.query).toBe("SELECT tokens");
      expect((doc.getElementById("gateway-token-value") as unknown as HTMLInputElement).value).toBe("igt_secret");
      expect((doc.getElementById("gateway-token-secret") as unknown as HTMLElement).hidden).toBe(false);
      const list = doc.getElementById("gateway-tokens-list");
      expect(list?.textContent).toContain("T3 Code");
      expect(list?.textContent).toContain("claude, codex");
      expect(list?.textContent).toContain("never");

      (doc.getElementById("gateway-token-dismiss") as unknown as HTMLButtonElement).click();
      expect((doc.getElementById("gateway-token-value") as unknown as HTMLInputElement).value).toBe("");
      expect((doc.getElementById("gateway-token-secret") as unknown as HTMLElement).hidden).toBe(true);

      (doc.querySelector("button.gateway-token-revoke") as unknown as HTMLButtonElement).click();
      await tick(10);
      expect(calls[2]).toEqual({ url: "/api/gateway-tokens/c1/revoke", body: {} });
      expect(doc.getElementById("gateway-token-progress")?.textContent).toBe("Gateway token revoked.");
    } finally {
      await dom.cleanup();
    }
  });

  test("a cap is sent only when set, and no provider is refused before any call", async () => {
    const dom = installDom({ html: page });
    try {
      const calls: Call[] = [];
      (globalThis as Record<string, unknown>).fetch = fakeFetch(calls);
      wireClientGatewayTokens();
      const doc = dom.document;
      (doc.querySelector('input[name="cap_tokens"]') as unknown as HTMLInputElement).value = "5000000";
      (doc.getElementById("gateway-token-submit") as unknown as HTMLButtonElement).click();
      await tick(10);
      expect(calls[0]?.body.cap_tokens).toBe(5000000);

      for (const box of Array.from(doc.querySelectorAll('input[name="providers"]'))) {
        (box as unknown as HTMLInputElement).checked = false;
      }
      (doc.getElementById("gateway-token-dismiss") as unknown as HTMLButtonElement).click();
      const before = calls.length;
      (doc.getElementById("gateway-token-submit") as unknown as HTMLButtonElement).click();
      await tick(10);
      expect(calls.length).toBe(before);
      expect(doc.getElementById("gateway-token-progress")?.textContent).toBe("Pick at least one provider.");
    } finally {
      await dom.cleanup();
    }
  });
});

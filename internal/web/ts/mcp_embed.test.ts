import { afterEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick, type DomEnv } from "./testutil/dom.ts";

let dom: DomEnv | undefined;

afterEach(async () => {
  if (dom) {
    await dom.cleanup();
    dom = undefined;
  }
});

const PROPOSAL_ID = "11111111-1111-4111-8111-111111111111";
const EMBED_TOKEN = "v1.1.1000.2000.sig-prop-1";

function pendingEmbedHTML(withSecret = false): string {
  return `<body>
    <div id="embed" class="panel"
      data-state="ready"
      data-proposal-id="${PROPOSAL_ID}"
      data-token="${EMBED_TOKEN}"
      data-status="pending"
      data-operation="run" data-revision="1"
      data-decided="">
      ${withSecret ? `<input id="secret-API_KEY" type="password" name="secret:API_KEY" form="approve-form" data-secret-name="API_KEY">` : ""}
      <div class="actions">
        <form id="approve-form" class="action-form" method="POST" action="/embed/form/workflow-proposals/${PROPOSAL_ID}/approve">
          <input type="hidden" name="token" value="${EMBED_TOKEN}">
          <input type="hidden" name="theme" value="">
          <button type="submit" class="primary" data-action="approve">Approve</button>
        </form>
        <form id="reject-form" class="action-form" method="POST" action="/embed/form/workflow-proposals/${PROPOSAL_ID}/reject">
          <input type="hidden" name="token" value="${EMBED_TOKEN}">
          <input type="hidden" name="theme" value="">
          <button type="submit" class="danger" data-action="reject">Reject</button>
        </form>
        <input id="reject-reason" name="reason" form="reject-form" type="text" placeholder="Rejection reason (optional)">
      </div>
      <p id="err" class="error" role="alert"></p>
    </div>
  </body>`;
}

describe("mcp_embed.ts", () => {
  for (const [kind, form, label, field] of [
    ["signoff", "reply-form", "reply", '<textarea name="text"></textarea>'],
    ["signoff", "reply-form", "focused reply", '<textarea name="text"></textarea>'],
    ["signoff", "decide-form", "without secrets", '<input id="without-secrets" type="checkbox" name="withoutSecrets">'],
    ["signoff", "approve-form", "password", '<input type="password" name="password">'],
    ["proposal", "reject-form", "decline reason", '<input id="reject-reason" name="reason">'],
    ["proposal", "approve-form", "optional secret", '<input type="password" name="secret:garden">'],
    ["agent_token", "decide-form", "note", '<input name="note">'],
    ["agent_token", "decide-form", "duration", '<select name="ttl"><option>Default</option><option>Short</option></select>'],
  ] as const) {
    test("expiry keeps the panel in place after editing the " + label, async () => {
      dom = installDom({
        html: `<body><div id="embed" data-bots data-kind="${kind}" data-version="same" data-token="b1.demo">
          <p id="err" role="alert"></p>
          <form id="${form}" method="dialog" data-post="/embed/form/decision">
            ${field}<button type="submit" name="once" disabled>Send</button>
          </form></div></body>`,
      });
      Object.defineProperty(window.location, "ancestorOrigins", { value: ["null", window.location.origin] });
      let navigated = false;
      Object.defineProperty(window.location, "replace", { value: () => { navigated = true; } });
      const messages: string[] = [];
      Object.defineProperty(window, "parent", { value: { postMessage: (msg: { type: string }) => messages.push(msg.type) } });
      loadTSModule("mcp_embed.ts");
      await tick(410);
      const submit = document.querySelector("button")!;
      expect(submit.disabled).toBe(false);
      const input = document.querySelector<HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement>("input,textarea,select")!;
      input.focus();
      if (input instanceof HTMLInputElement && input.type === "checkbox") input.checked = true;
      else input.value = input instanceof HTMLSelectElement ? "Short" : "Water the garden";
      input.dispatchEvent(new Event("input", { bubbles: true }));
      if (label !== "focused reply") input.blur();
      await tick();
      const now = Date.now;
      Date.now = () => now() + 13 * 60_000;
      document.dispatchEvent(new Event("visibilitychange"));
      const notice = document.querySelector<HTMLElement>("[role=alert]")!;
      expect(notice.hidden).toBe(false);
      expect(notice.textContent).toMatch(/expired.*password.*secret.*cleared.*copy.*reload/i);
      input.blur();
      await tick();
      expect(navigated).toBe(false);
      expect(messages).not.toContain("intelligence:embed-renewing");
      expect(messages).not.toContain("intelligence:embed-unavailable");
      expect(input.isConnected).toBe(true);
      if (input instanceof HTMLInputElement && input.type === "checkbox") expect(input.checked).toBe(true);
      else if (input.type === "password") expect(input.value).toBe("");
      else expect(input.value).toBe(input instanceof HTMLSelectElement ? "Short" : "Water the garden");
      Date.now = now;
      expect(submit.disabled).toBe(true);
      expect(document.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }))).toBe(false);
    });
  }

  for (const version of ["same", "edited"]) {
    test("permission choices on renewal with the " + version + " version", async () => {
      dom = installDom({
        url: "https://intelligence.test/embed/agent-tokens/" + PROPOSAL_ID + "?renew=1#version=same&actions=approve",
        html: `<body><div id="embed" data-bots data-kind="agent_token" data-version="${version}">
          <form id="decide-form" method="dialog" data-post="/embed/form/agent-tokens/request/deny">
            <input type="checkbox" name="actions" value="approve" checked>
            <input type="checkbox" name="actions" value="deny" checked>
            <button name="once" disabled>Approve</button>
          </form></div></body>`,
      });
      Object.defineProperty(window.location, "ancestorOrigins", { value: ["null", window.location.origin] });
      const posted: unknown[] = [];
      Object.defineProperty(window, "parent", { value: { postMessage: (msg: unknown) => posted.push(msg) } });
      loadTSModule("mcp_embed.ts");
      if (version === "same") {
        expect(document.querySelector<HTMLInputElement>("[value=approve]")?.checked).toBe(true);
        expect(document.querySelector<HTMLInputElement>("[value=deny]")?.checked).toBe(false);
      } else {
        expect(document.querySelector("form")?.method).toBe("dialog");
        expect(posted).toContainEqual({ type: "intelligence:embed-unavailable", reason: "review" });
      }
    });
  }

  // An Approve that waits (for a setup file still being read, say) arrives off. In Bots every decision
  // button does, until the frame is checked, so there the waiting one is marked.
  for (const bots of [false, true]) {
    test("a button the server turned off stays off after settling" + (bots ? " in Bots" : ""), async () => {
      const guard = bots ? " disabled name=\"once\"" : "";
      dom = installDom({
        html: `<body><div id="embed" ${bots ? "data-bots" : ""} data-kind="signoff" data-version="same" data-token="b1.demo">
          <p id="err" role="alert"></p>
          <form id="decide-form" method="dialog" data-post="/embed/form/decision">
            <button type="submit" disabled hidden></button>
            <button type="submit" data-action="approve" disabled${bots ? " data-keep-disabled" + guard : ""}>Approve</button>
            <button type="submit" data-action="reply"${guard}>Reply</button>
          </form></div></body>`,
      });
      if (bots) Object.defineProperty(window.location, "ancestorOrigins", { value: ["null", window.location.origin] });
      loadTSModule("mcp_embed.ts");
      const off = (action: string): boolean => document.querySelector<HTMLButtonElement>(`[data-action=${action}]`)!.disabled;
      expect([off("approve"), off("reply")]).toEqual([true, true]);
      await tick(410);
      expect([off("approve"), off("reply")]).toEqual([true, false]);
    });
  }

  for (const failure of ["refused", "not sent"]) {
    test("a button the server turned off stays off after a decision that was " + failure, async () => {
      dom = installDom({
        url: `https://intel.example.test/embed/workflow-proposals/${PROPOSAL_ID}?token=${EMBED_TOKEN}`,
        html: pendingEmbedHTML().replace("data-action=\"approve\"", "data-action=\"approve\" disabled"),
      });
      globalThis.fetch = (async () => {
        if (failure === "not sent") throw new Error("No connection");
        return new Response("Try again", { status: 500 });
      }) as unknown as typeof fetch;
      loadTSModule("mcp_embed.ts");
      await tick(410);
      document.getElementById("reject-form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
      await tick();
      expect(document.getElementById("err")!.textContent).not.toBe("");
      expect(document.querySelector<HTMLButtonElement>("[data-action=approve]")!.disabled).toBe(true);
      expect(document.querySelector<HTMLButtonElement>("[data-action=reject]")!.disabled).toBe(false);
    });
  }

  test("single-click Approve submits immediately with presigned token and optional secrets (no cookies)", async () => {
    dom = installDom({
      url: `https://intel.example.test/embed/workflow-proposals/${PROPOSAL_ID}?token=${EMBED_TOKEN}`,
      html: pendingEmbedHTML(true),
    });

    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", {
      configurable: true,
      value: { postMessage: (msg: unknown) => posted.push(msg) },
    });

    const calls: Array<{ url: string; init?: RequestInit }> = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url, init });
      return new Response(JSON.stringify({ decision: "approve" }), { status: 200 });
    }) as typeof fetch;

    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));

    (document.getElementById("secret-API_KEY") as unknown as HTMLInputElement).value = "shh-value";
    const approveForm = document.getElementById("approve-form") as unknown as HTMLFormElement;
    approveForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await tick();

    expect(calls).toHaveLength(1);
    expect(calls[0]!.url).toBe(`/embed/api/workflow-proposals/${PROPOSAL_ID}/approve`);
    expect(calls[0]!.init?.method).toBe("POST");
    expect(calls[0]!.init?.credentials).toBe("omit");
    expect((calls[0]!.init?.headers as Record<string, string>)["X-Embed-Token"]).toBe(EMBED_TOKEN);
    expect(JSON.parse(String(calls[0]!.init?.body))).toEqual({
      revision: 1, secrets: [{ name: "API_KEY", value: "shh-value" }],
    });
    expect(posted).toContainEqual({
      type: "intelligence:embed-decided",
      proposalId: PROPOSAL_ID,
      decision: "approve",
    });
  });

  test("approving a run on a burst devbox says its warning was read", async () => {
    dom = installDom({
      url: `https://intel.example.test/embed/workflow-proposals/${PROPOSAL_ID}?token=${EMBED_TOKEN}`,
      html: pendingEmbedHTML().replace('<input type="hidden" name="theme" value="">', '<input type="hidden" name="acceptNoLogins" value="true">'),
    });
    let body = "";
    globalThis.fetch = (async (_url: string, init?: RequestInit) => {
      body = String(init?.body);
      return new Response("Try again", { status: 500 });
    }) as typeof fetch;
    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    document.getElementById("approve-form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await tick();
    expect(JSON.parse(body)).toEqual({ revision: 1, acceptNoLogins: true });
  });

  test("single-click Reject submits immediately with optional reason and presigned token", async () => {
    dom = installDom({
      url: `https://intel.example.test/embed/workflow-proposals/${PROPOSAL_ID}?token=${EMBED_TOKEN}`,
      html: pendingEmbedHTML(),
    });

    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", {
      configurable: true,
      value: { postMessage: (msg: unknown) => posted.push(msg) },
    });

    const calls: Array<{ url: string; init?: RequestInit }> = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url, init });
      return new Response(JSON.stringify({ decision: "reject" }), { status: 200 });
    }) as typeof fetch;

    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));

    (document.getElementById("reject-reason") as unknown as HTMLInputElement).value = "Not needed";
    const rejectForm = document.getElementById("reject-form") as unknown as HTMLFormElement;
    rejectForm.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await tick();

    expect(calls).toHaveLength(1);
    expect(calls[0]!.url).toBe(`/embed/api/workflow-proposals/${PROPOSAL_ID}/reject`);
    expect(calls[0]!.init?.method).toBe("POST");
    expect(calls[0]!.init?.credentials).toBe("omit");
    expect((calls[0]!.init?.headers as Record<string, string>)["X-Embed-Token"]).toBe(EMBED_TOKEN);
    expect(JSON.parse(String(calls[0]!.init?.body))).toEqual({ revision: 1, reason: "Not needed" });
    expect(posted).toContainEqual({
      type: "intelligence:embed-decided",
      proposalId: PROPOSAL_ID,
      decision: "reject",
    });
  });

  test("opaque-origin sandbox allows single-click native form submit and blocks duplicate submits", async () => {
    dom = installDom({
      url: `https://intel.example.test/embed/workflow-proposals/${PROPOSAL_ID}?token=${EMBED_TOKEN}`,
      html: pendingEmbedHTML(),
    });
    Object.defineProperty(window, "origin", { configurable: true, value: "null" });

    let fetchCalls = 0;
    globalThis.fetch = (async () => {
      fetchCalls++;
      return new Response("{}", { status: 200 });
    }) as typeof fetch;

    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));

    const approveForm = document.getElementById("approve-form") as unknown as HTMLFormElement;
    const first = new Event("submit", { bubbles: true, cancelable: true });
    approveForm.dispatchEvent(first);
    expect(first.defaultPrevented).toBe(false);
    expect(fetchCalls).toBe(0);

    const second = new Event("submit", { bubbles: true, cancelable: true });
    approveForm.dispatchEvent(second);
    expect(second.defaultPrevented).toBe(true);
  });

  for (const state of ["expired", "invalid"]) {
    test(`an ${state} link tells the card the embed is unavailable, not ready`, async () => {
      dom = installDom({
        url: `https://intel.example.test/embed/workflow-proposals/${PROPOSAL_ID}?token=bad`,
        html: `<body><div id="embed" class="panel" data-state="${state}" data-proposal-id="${PROPOSAL_ID}" data-token=""><p id="err" class="error"></p></div></body>`,
      });
      const posted: unknown[] = [];
      Object.defineProperty(window, "parent", {
        configurable: true,
        value: { postMessage: (msg: unknown) => posted.push(msg) },
      });

      loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
      await tick();

      expect(posted).toContainEqual({ type: "intelligence:embed-unavailable", reason: `link-${state}` });
      expect(posted).not.toContainEqual({ type: "intelligence:embed-ready" });
    });
  }

  test("a schedule panel's Approve posts the version it shows to the schedule's own route", async () => {
    const SCHEDULE_ID = "33333333-4444-4555-8666-777777777777";
    dom = installDom({
      url: `https://intel.example.test/embed/workflow-schedules/${SCHEDULE_ID}?token=${EMBED_TOKEN}`,
      html: `<body><div id="embed" class="panel" data-kind="schedule" data-state="ready" data-schedule-id="${SCHEDULE_ID}"
        data-token="${EMBED_TOKEN}" data-version="1766145600123456" data-status="pending_approval" data-decided="">
        <form id="approve-form" class="action-form" method="POST" action="/embed/form/workflow-schedules/${SCHEDULE_ID}/approve">
          <input type="hidden" name="token" value="${EMBED_TOKEN}">
          <input type="hidden" name="version" value="1766145600123456">
          <button type="submit" class="primary" data-action="approve">Approve</button>
        </form>
        <p id="err" class="error" role="alert"></p></div></body>`,
    });
    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => posted.push(msg) } });
    const calls: Array<{ url: string; init?: RequestInit }> = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url, init });
      return new Response(JSON.stringify({ decision: "approve" }), { status: 200 });
    }) as typeof fetch;

    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    (document.getElementById("approve-form") as unknown as HTMLFormElement).dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await tick();

    expect(calls).toHaveLength(1);
    expect(calls[0]!.url).toBe(`/embed/api/workflow-schedules/${SCHEDULE_ID}/approve`);
    expect(calls[0]!.init?.credentials).toBe("omit");
    expect((calls[0]!.init?.headers as Record<string, string>)["X-Embed-Token"]).toBe(EMBED_TOKEN);
    expect(JSON.parse(String(calls[0]!.init?.body))).toEqual({ version: "1766145600123456" });
    expect(posted).toContainEqual({ type: "intelligence:embed-decided", scheduleId: SCHEDULE_ID, decision: "approve" });
  });
  test("an agent token panel never fetches: it submits natively once and reports a decision", async () => {
    const id = "44444444-5555-4666-8777-888888888888";
    const html = (decided: string) => `<body>
      <div id="embed" class="panel" data-kind="agent_token" data-state="ready" data-agent-token-id="${id}" data-version="abc" data-status="pending" data-decided="${decided}">
        <form id="decide-form" method="POST" action="/embed/form/agent-tokens/${id}/deny">
          <input type="hidden" name="token" value="${EMBED_TOKEN}">
          <input type="hidden" name="theme" value="">
          <button type="submit" data-action="approve" formaction="/embed/form/agent-tokens/${id}/approve">Approve</button>
          <button type="submit" data-action="deny" formaction="/embed/form/agent-tokens/${id}/deny">Deny</button>
        </form>
        <p id="err" class="error" role="alert"></p>
      </div></body>`;
    dom = installDom({ url: `https://intel.example.test/embed/agent-tokens/${id}?token=${EMBED_TOKEN}`, html: html("") });
    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => posted.push(msg) } });
    let fetched = 0;
    globalThis.fetch = (async () => {
      fetched++;
      return new Response("{}", { status: 200 });
    }) as unknown as typeof fetch;
    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    await tick();
    expect(posted).toContainEqual({ type: "intelligence:embed-ready", version: "abc" });
    const form = document.getElementById("decide-form") as unknown as HTMLFormElement;
    const first = new Event("submit", { bubbles: true, cancelable: true });
    form.dispatchEvent(first);
    expect(first.defaultPrevented).toBe(false);
    const second = new Event("submit", { bubbles: true, cancelable: true });
    form.dispatchEvent(second);
    expect(second.defaultPrevented).toBe(true);
    await tick();
    expect(fetched).toBe(0);
    // A command over postMessage decides nothing.
    window.dispatchEvent(new MessageEvent("message", { source: window.parent, data: { type: "intelligence:embed-approve", password: "x" } }));
    await tick();
    expect(fetched).toBe(0);
    await dom.cleanup();

    dom = installDom({ url: `https://intel.example.test/embed/agent-tokens/${id}?token=${EMBED_TOKEN}&decided=deny`, html: html("deny") });
    const after: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => after.push(msg) } });
    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    await tick();
    expect(after).toContainEqual({ type: "intelligence:embed-decided", agentTokenId: id, decision: "deny" });
  });

  test("compact Not now button posts intelligence:embed-not-now and time tags format locally without Z", async () => {
    const schedID = "33333333-4444-4555-8666-777777777777";
    dom = installDom({
      url: `https://intel.example.test/embed/workflow-schedules/${schedID}?token=${EMBED_TOKEN}&compact=1`,
      html: `<body>
        <div id="embed" class="panel compact" data-kind="schedule" data-state="ready" data-schedule-id="${schedID}" data-token="${EMBED_TOKEN}" data-version="1766145600123456" data-status="pending_approval" data-decided="">
          <time datetime="2026-12-22T18:24:16Z">2026-12-22T18:24:16Z</time>
          <button type="button" data-action="not-now">Not now</button>
          <p id="err" class="error" role="alert"></p>
        </div></body>`,
    });
    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => posted.push(msg) } });
    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    await tick();
    const timeEl = document.querySelector("time");
    expect(timeEl?.textContent).not.toContain("2026-12-22T18:24:16Z");
    (document.querySelector('[data-action="not-now"]') as HTMLButtonElement).click();
    expect(posted).toContainEqual({ type: "intelligence:embed-not-now" });
  });

  test("server refusal posts intelligence:embed-failed for proposal API and native agent_token/signoff errors", async () => {
    dom = installDom({
      url: `https://intel.example.test/embed/workflow-proposals/${PROPOSAL_ID}?token=${EMBED_TOKEN}`,
      html: `<body>
        <div id="embed" class="panel" data-state="ready" data-proposal-id="${PROPOSAL_ID}" data-token="${EMBED_TOKEN}" data-revision="2" data-decided="">
          <form id="approve-form"><button type="submit">Approve</button></form>
          <p id="err" class="error" role="alert"></p>
        </div></body>`,
    });
    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => posted.push(msg) } });
    globalThis.fetch = (async () => new Response("Not allowed", { status: 403 })) as unknown as typeof fetch;
    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    await tick();
    (document.getElementById("approve-form") as unknown as HTMLFormElement).dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    await tick();
    expect(posted).toContainEqual({ type: "intelligence:embed-failed", proposalId: PROPOSAL_ID });
    await dom.cleanup();

    const tokenID = "44444444-5555-4666-8777-888888888888";
    dom = installDom({
      url: `https://intel.example.test/embed/agent-tokens/${tokenID}?token=${EMBED_TOKEN}`,
      html: `<body>
        <div id="embed" class="panel" data-kind="agent_token" data-state="ready" data-agent-token-id="${tokenID}" data-decided="">
          <p id="err" class="error" role="alert">Request expired.</p>
        </div></body>`,
    });
    const tokenPosted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => tokenPosted.push(msg) } });
    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    await tick();
    expect(tokenPosted).toContainEqual({ type: "intelligence:embed-failed", agentTokenId: tokenID });
    await dom.cleanup();

    const runID = "55555555-6666-4777-8888-999999999999";
    dom = installDom({
      url: `https://intel.example.test/embed/signoffs/${runID}?token=${EMBED_TOKEN}`,
      html: `<body>
        <div id="embed" class="panel" data-kind="signoff" data-state="ready" data-run-id="${runID}" data-decided="">
          <p id="err" class="error" role="alert">Wrong password.</p>
        </div></body>`,
    });
    const signoffPosted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => signoffPosted.push(msg) } });
    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    await tick();
    expect(signoffPosted).toContainEqual({ type: "intelligence:embed-failed", runId: runID });
  });

  test("a sign-off reports the session decision mode without sending form fields", () => {
    dom = installDom({ url: "https://intel.example.test/embed/", html: `<body>
      <div id="embed" data-kind="signoff" data-state="ready" data-needs-password="false">
        <form id="approve-form"><input name="token" value="example"></form>
      </div></body>` });
    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => posted.push(msg) } });
    loadTSModule("mcp_embed.ts");
    expect(posted).toContainEqual({ type: "intelligence:embed-ready", needsPassword: false });
  });

  test("a question sends one answer, whichever of its forms goes first", async () => {
    dom = installDom({ url: "https://intel.example.test/embed/", html: `<body>
      <div id="embed" data-kind="signoff" data-state="ready" data-needs-password="false">
        <form class="choice-form" id="a"><button type="submit" data-choice="A">Prune</button></form>
        <form class="choice-form" id="b"><button type="submit" data-choice="B">Wait</button></form>
        <form id="reply-form"><textarea name="text"></textarea><button type="submit" data-action="reply">Send answer</button></form>
      </div></body>` });
    loadTSModule("mcp_embed.ts");
    const submit = (id: string): boolean => document.getElementById(id)!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    expect(submit("a")).toBe(false); // the buttons just came
    await new Promise((resolve) => setTimeout(resolve, 410));
    expect(submit("b")).toBe(true);
    expect(["b", "a", "reply-form"].map(submit)).toEqual([false, false, false]);
    await tick();
    expect([...document.querySelectorAll("button")].every((b) => b.disabled)).toBe(true);
  });

  describe("a question's answers", () => {
    const html = (extra = ""): string => `<body><div id="embed" data-kind="signoff" data-signoff-kind="question" data-version="run:7" data-state="ready" data-needs-password="false">
      <div class="choices"><form class="choice-form" id="a"><button type="submit" data-choice="A">Prune</button></form>
        <form class="choice-form" id="b"><button type="submit" data-choice="B">Wait</button></form></div>
      <form id="reply-form">${extra}<textarea name="text" placeholder="Your answer"></textarea>
        <div class="compact-actions"><button type="button" data-action="not-now">Not now</button><button type="submit" data-action="reply">Send answer</button></div>
        <p id="answer-note" role="status"></p></form></div></body>`;
    const pause = (ms: number): Promise<void> => new Promise((resolve) => setTimeout(resolve, ms));
    let sent: string[];
    let top: number;
    let above: ((press: unknown) => void) | null; // what the frames above do when they are asked about a press
    const open = (extra = ""): void => {
      above = (press) => told("intelligence:embed-checked", { press });
      dom = installDom({ url: "https://intel.example.test/embed/", html: html(extra) });
      Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (m: Record<string, unknown>) => { if (m.type === "intelligence:embed-check") above?.(m.press); } } });
      sent = [];
      top = 10;
      document.querySelectorAll("button").forEach((b, i) => {
        b.getBoundingClientRect = () => ({ left: 0, top: top + i * 50, width: 100, height: 44 }) as DOMRect;
      });
      loadTSModule("mcp_embed.ts");
      document.addEventListener("submit", (ev) => {
        if (!ev.defaultPrevented) sent.push((ev.target as HTMLElement).id);
        ev.preventDefault();
      });
    };
    const choice = (key: string): HTMLButtonElement => document.querySelector<HTMLButtonElement>(`[data-choice=${key}]`)!;
    const mouse = (el: Element, type: string, pointerId?: number): void => {
      el.dispatchEvent(Object.assign(new MouseEvent(type, { bubbles: true, cancelable: true, detail: 1 }), pointerId === undefined ? {} : { pointerId }));
    };
    const told = (type: string, more: Record<string, unknown> = {}): void => {
      window.dispatchEvent(new MessageEvent("message", { source: window.parent as unknown as Window, data: { type, ...more } }));
    };
    const note = async (): Promise<string> => {
      await pause(40);
      return document.getElementById("answer-note")!.textContent ?? "";
    };

    test("a press in the first moment sends nothing and says so; the next one sends", async () => {
      open();
      mouse(choice("A").closest("form")!, "click"); // a disabled button takes no press of its own
      expect(await note()).toBe("Nothing sent. Tap again.");
      mouse(choice("A").closest("form")!, "pointerdown");
      await pause(410);
      mouse(choice("A"), "click"); // begun in the pause, let go after it
      expect(sent).toEqual([]);
      expect(await note()).toBe("Nothing sent. Tap again.");
      mouse(choice("A"), "pointerdown");
      mouse(choice("A"), "click");
      expect(sent).toEqual(["a"]);
    });

    test("a press where the answers have just moved, or that spans a move, sends nothing; the keyboard still does", async () => {
      open();
      await pause(430);
      top = 60; // B's place is A's now
      mouse(choice("B"), "pointerdown");
      mouse(choice("B"), "click");
      expect(sent).toEqual([]);
      expect(await note()).toBe("Nothing sent. Tap again.");
      await pause(410);
      const spans: (() => Promise<void> | void)[] = [
        async () => { top = 10; await pause(40); top = 60; await pause(40); }, // away and back
        () => told("intelligence:embed-moved"), // the card did, and nothing here
      ];
      for (const move of spans) {
        document.getElementById("answer-note")!.textContent = "";
        mouse(choice("B"), "pointerdown");
        await move();
        await pause(430); // the pause is over before it is let go
        mouse(choice("B"), "click");
        expect(sent).toEqual([]);
        expect(await note()).toBe("Nothing sent. Tap again.");
      }
      told("intelligence:embed-moved");
      choice("B").click(); // Enter or Space: it is on the button it names
      expect(sent).toEqual(["b"]);
    });

    test("a pointer's choice waits until the frames above have looked, and is not sent if they moved or are silent", async () => {
      open();
      await pause(410);
      const asked: unknown[] = [];
      above = (press) => { asked.push(press); };
      const tap = (key: string): void => { mouse(choice(key), "pointerdown"); mouse(choice(key), "click"); };
      tap("A"); // the card moved just now, and the news comes only with the answer
      tap("B"); // a second one while the first waits does nothing
      expect(asked).toHaveLength(1);
      expect(String(asked[0]).startsWith("run:7:")).toBe(true); // the ask it is for
      told("intelligence:embed-checked", { press: "run:7:another" });
      told("intelligence:embed-moved");
      told("intelligence:embed-checked", { press: asked[0] });
      expect(sent).toEqual([]);
      expect(await note()).toBe("Nothing sent. Tap again.");
      told("intelligence:embed-checked", { press: asked[0] }); // it is over
      expect(sent).toEqual([]);
      await pause(410);
      document.getElementById("answer-note")!.textContent = "";
      tap("A");
      await pause(1050); // no answer
      expect(sent).toEqual([]);
      expect(await note()).toBe("Nothing sent. Tap again. If this happens again, reload the page.");
      // One that comes when its second is over is late, also where the timer is behind.
      const late = globalThis.setTimeout;
      globalThis.setTimeout = (() => 0) as unknown as typeof setTimeout;
      tap("A");
      globalThis.setTimeout = late;
      await pause(1050);
      told("intelligence:embed-checked", { press: asked[2] });
      expect(sent).toEqual([]);
      expect(await note()).toBe("Nothing sent. Tap again. If this happens again, reload the page.");
      const wall = Date.now;
      Date.now = () => 1; // the names of two presses differ, whatever the clock says
      tap("A");
      told("intelligence:embed-checked", { press: "" });
      expect(sent).toEqual([]);
      told("intelligence:embed-checked", { press: asked[3] });
      expect(sent).toEqual(["a"]);
      Date.now = wall;
      expect(new Set(asked).size).toBe(4);
    });

    test("Send answer waits as a choice does, and Not now asks nothing", async () => {
      open();
      await pause(410);
      const asked: unknown[] = [];
      above = (press) => { asked.push(press); };
      const words = document.querySelector("textarea")!;
      const tap = (action: string): void => {
        const button = document.querySelector(`[data-action=${action}]`)!;
        mouse(button, "pointerdown");
        mouse(button, "click");
      };
      tap("not-now");
      expect(asked).toEqual([]);
      words.value = "Only the west bed.";
      tap("reply"); // it has just come here, and the news of that comes with the answer
      told("intelligence:embed-moved");
      told("intelligence:embed-checked", { press: asked[0] });
      expect(sent).toEqual([]);
      expect(await note()).toBe("Nothing sent. Tap again.");
      await pause(410);
      tap("reply");
      expect(sent).toEqual([]);
      told("intelligence:embed-checked", { press: asked[1] });
      expect(sent).toEqual(["reply-form"]);
    });

    test("whatever is filled in while a tap waits drops it, and stays", async () => {
      for (const button of ["[data-choice=A]", "[data-action=reply]"]) {
        for (const [what, event] of [["textarea", "input"], ['[name="secret:s"]', "input"], ["#without-secrets", "change"]] as const) {
          open(`<fieldset id="secret-fields"><input type="password" name="secret:s" placeholder="Secret value"></fieldset>
            <input type="checkbox" id="without-secrets" name="withoutSecrets" value="1">`);
          await pause(410);
          const field = document.querySelector<HTMLInputElement>('[name="secret:s"]')!;
          Object.defineProperty(field, "value", { configurable: true, get: () => { throw new Error("the script read a secret"); }, set: () => { throw new Error("the script changed a secret"); } });
          const matches = field.matches.bind(field);
          field.matches = ((sel: string): boolean => sel === ":placeholder-shown" || matches(sel)) as typeof field.matches;
          const words = document.querySelector("textarea")!;
          const box = document.querySelector<HTMLInputElement>("#without-secrets")!;
          let asked: unknown;
          above = (press) => { asked = press; };
          const tap = (): void => { mouse(document.querySelector(button)!, "pointerdown"); mouse(document.querySelector(button)!, "click"); };
          tap();
          if (what === "textarea") words.value = "Only the west bed.";
          if (what === "#without-secrets") box.checked = true;
          document.querySelector(what)!.dispatchEvent(new Event(event, { bubbles: true }));
          told("intelligence:embed-checked", { press: asked });
          expect(sent).toEqual([]);
          expect(await note()).toBe("Nothing sent. Tap again.");
          expect([words.value, box.checked]).toEqual([what === "textarea" ? "Only the west bed." : "", what === "#without-secrets"]);
          if (button === "[data-action=reply]") {
            expect(Reflect.deleteProperty(field, "value")).toBe(true); // the page empties it once it was sent
            tap();
            told("intelligence:embed-checked", { press: asked });
            expect(sent).toEqual(["reply-form"]); // as it is now
          }
          await dom!.cleanup();
        }
      }
      dom = undefined;
    });

    test("a pointer that was canceled or let go long ago is forgotten", async () => {
      for (const [end, ms] of [["pointercancel", 430], ["pointerup", 1050]] as const) {
        open();
        await pause(410);
        mouse(choice("A"), "pointerdown", 1);
        mouse(choice("A"), end, 1); // no click came of it
        told("intelligence:embed-moved");
        await pause(ms);
        mouse(choice("A"), "click", 1); // a screen reader's comes without a pointerdown
        expect(sent).toEqual(["a"]);
        await dom!.cleanup();
      }
      dom = undefined;
    });

    test("a second finger does not stand in for the first", async () => {
      for (const named of [true, false]) { // some browsers do not say which pointer a click is of
        open();
        await pause(410);
        mouse(choice("A"), "pointerdown", 1);
        told("intelligence:embed-moved");
        await pause(430);
        mouse(choice("B"), "pointerdown", 2);
        mouse(choice("A"), "pointerup", 1);
        mouse(choice("A"), "click", named ? 1 : undefined);
        expect(sent).toEqual([]);
        expect(await note()).toBe("Nothing sent. Tap again.");
        mouse(choice("B"), "pointerup", 2);
        mouse(choice("B"), "click", named ? 2 : undefined);
        expect(sent).toEqual(["b"]);
        await dom!.cleanup();
      }
      dom = undefined;
    });

    test("a choice does not drop typed words or a filled secret field, and reads no secret", async () => {
      open(`<fieldset id="secret-fields"><input type="password" name="secret:s" placeholder="Secret value"></fieldset>`);
      await pause(410);
      const field = document.querySelector<HTMLInputElement>('[name="secret:s"]')!;
      Object.defineProperty(field, "value", { get: () => { throw new Error("the script read a secret"); }, set: () => {} });
      let filled = false;
      const matches = field.matches.bind(field);
      field.matches = ((sel: string): boolean => (sel === ":placeholder-shown" ? !filled : matches(sel))) as typeof field.matches;
      const words = document.querySelector("textarea")!;
      words.value = "Only the west bed.";
      choice("A").click();
      expect(sent).toEqual([]);
      expect(await note()).toBe("Nothing sent. Clear what you typed, or use Send answer.");
      expect(words.value).toBe("Only the west bed.");
      words.value = " ";
      filled = true;
      choice("A").click();
      expect(sent).toEqual([]);
      filled = false;
      choice("A").click();
      expect(sent).toEqual(["a"]);
    });

    test("the card can say that a tap came too early, and nothing else", async () => {
      open();
      await pause(410);
      told("intelligence:embed-early");
      expect(await note()).toBe("Nothing sent. Tap again.");
      expect(sent).toEqual([]);
    });
  });

  test("a sign-off's secret fields are shown, masked and turned off, but never read or passed on", async () => {
    const run = "44444444-5555-4666-8777-888888888888";
    dom = installDom({
      url: `https://intel.example.test/embed/signoffs/${run}?ask=7&token=${EMBED_TOKEN}`,
      html: `<!doctype html><html><body><div id="embed" data-kind="signoff" data-state="ready" data-run-id="${run}" data-version="${run}:7">
        <p id="err"></p><form id="decide-form" method="POST"><fieldset id="secret-fields">
          <input type="password" id="secret-a" name="secret:a" required><button type="button" data-toggle-secret="secret-a" aria-label="Show “A”">Show</button>
          <textarea class="masked" id="secret-b" name="secret:b" required></textarea><button type="button" data-toggle-secret="secret-b" aria-label="Show “B”">Show</button>
        </fieldset><input type="checkbox" id="without-secrets" name="withoutSecrets" value="1">
        <input type="password" id="approve-password" name="password"></form></div></body></html>`,
    });
    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => posted.push(msg) } });
    const field = (id: string): HTMLInputElement => document.getElementById(id) as unknown as HTMLInputElement;
    for (const id of ["secret-a", "secret-b", "approve-password"]) {
      Object.defineProperty(field(id), "value", { set: (value: string) => expect(value).toBe(""), get: () => { throw new Error("the script read " + id); } });
    }
    loadTSModule("mcp_embed.ts");
    await new Promise((resolve) => setTimeout(resolve, 410));
    const [a, b] = [...document.querySelectorAll<HTMLButtonElement>("[data-toggle-secret]")];
    a!.click();
    b!.click();
    expect([field("secret-a").type, field("secret-b").className, a!.textContent, a!.getAttribute("aria-label")]).toEqual(["text", "", "Hide", "Hide “A”"]);
    a!.click();
    b!.click();
    expect([field("secret-a").type, field("secret-b").className, a!.textContent]).toEqual(["password", "masked", "Show"]);

    const without = field("without-secrets");
    for (const on of [true, false]) {
      without.checked = on;
      without.dispatchEvent(new Event("change"));
      expect((document.getElementById("secret-fields") as unknown as HTMLFieldSetElement).disabled).toBe(on);
    }

    // The form goes once, by the browser: the script stops only a second submission.
    const submit = (): boolean => document.getElementById("decide-form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
    expect(submit()).toBe(true);
    expect(submit()).toBe(false);
    await tick();
    expect(posted.every((m) => /^intelligence:embed-(ready|height|activity)$/.test((m as { type: string }).type))).toBe(true);
  });
});

for (const [kind, action] of [["schedule", "delete"], ["agent_token", "revoke"]]) {
  test(action + " requires a settled confirmation before one submission", async () => {
    dom = installDom({ url: "https://intel.example.test/embed/", html: `<body><div id="embed" data-kind="${kind}" data-state="ready">
      <form data-native method="post"><button type="submit" data-action="${action}" data-confirm="Confirm?">Continue</button></form></div></body>` });
    loadTSModule("mcp_embed.ts");
    let sent = 0;
    document.querySelector("form")!.addEventListener("submit", (e) => {
      if (!e.defaultPrevented) sent++;
      e.preventDefault();
    });
    const button = document.querySelector("button")!;
    await new Promise((resolve) => setTimeout(resolve, 420));
    button.click();
    button.click();
    expect(button.textContent).toBe("Confirm?");
    expect(sent).toBe(0);
    expect(button.disabled).toBe(true);
    await new Promise((resolve) => setTimeout(resolve, 420));
    button.click();
    button.click();
    expect(sent).toBe(1);
    await tick();
  });
}

describe("a panel in Bots", () => {
  const ORIGIN = "https://intel.example.test";
  const DECIDE = `/embed/form/workflow-proposals/${PROPOSAL_ID}/approve`;
  const DENY = `/embed/form/agent-tokens/${PROPOSAL_ID}/deny`;

  function open(above: string[] | undefined): { posted: unknown[]; submit: () => boolean; approve: HTMLButtonElement; form: HTMLFormElement } {
    dom = installDom({
      url: `${ORIGIN}/embed/workflow-proposals/${PROPOSAL_ID}?token=b1.x`,
      html: `<body><div id="embed" data-bots data-state="ready" data-proposal-id="${PROPOSAL_ID}" data-revision="1" data-token="b1.x" data-status="pending">
        <div data-framed><p>To decide this, open the request in Intelligence.</p><a href="/workflow-proposals/${PROPOSAL_ID}" target="_blank" data-action="open">Open in Intelligence</a></div>
        <form id="approve-form" method="dialog" data-post="${DECIDE}"><button type="submit" data-action="approve" disabled name="once" value="t1">Approve</button></form>
        <form id="reject-form" method="dialog" data-post="${DENY}"><button type="submit" data-action="deny" disabled name="once" value="t2" data-post="${DENY}">Not now</button></form>
        <p id="err"></p></div></body>`,
    });
    Object.defineProperty(window, "origin", { configurable: true, value: "null" });
    if (above) Object.defineProperty(window.location, "ancestorOrigins", { configurable: true, value: above });
    const posted: unknown[] = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: unknown) => posted.push(msg) } });
    loadTSModule("mcp_embed.ts");
    const form = document.getElementById("approve-form") as unknown as HTMLFormElement;
    return {
      posted, form, approve: form.querySelector("button")!,
      submit: () => form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })),
    };
  }
  const settled = (): Promise<unknown> => new Promise((resolve) => setTimeout(resolve, 420));

  test("in a card of a page of this site it takes one tap", async () => {
    const p = open(["null", ORIGIN]);
    expect(p.approve.disabled).toBe(true);
    expect(p.submit()).toBe(false); // not before it settles
    await settled();
    expect(p.approve.disabled).toBe(false);
    expect([p.form.getAttribute("method"), p.form.getAttribute("action")]).toEqual(["post", DECIDE]);
    expect(document.querySelector("#reject-form button")!.getAttribute("formaction")).toBe(DENY);
    expect(document.querySelector("[data-framed]") === null).toBe(true);
    expect(p.submit()).toBe(true);
    expect(p.submit()).toBe(false); // the second of a double tap
    await tick();
    expect(p.approve.disabled).toBe(true);
  });

  for (const [where, above] of [
    ["a browser that does not say", undefined],
    ["a page of its own", []],
    ["one frame", [ORIGIN]],
    ["one frame with no origin", ["null"]],
    ["another site", ["null", "https://other.example"]],
    ["another site's plain frame", ["https://other.example"]],
    ["another site between", ["https://other.example", ORIGIN]],
    ["a frame too many", ["null", "https://other.example", ORIGIN]],
    ["a third frame of this site", ["null", ORIGIN, ORIGIN]],
    ["the order turned round", [ORIGIN, "null"]],
    ["a name that begins the same", ["null", ORIGIN + ".other.example"]],
  ] as [string, string[] | undefined][]) {
    test("it stays off in " + where, async () => {
      const p = open(above);
      await settled();
      expect([...document.querySelectorAll<HTMLButtonElement>("button")].map((b) => b.disabled)).toEqual([true, true]);
      expect([p.form.getAttribute("action"), p.form.getAttribute("method")]).toEqual([null, "dialog"]);
      expect(p.submit()).toBe(false);
      expect(document.querySelector("[data-framed]")!.textContent).toContain("open the request in Intelligence");
      const link = document.querySelector("a")!;
      expect(link.getAttribute("href")).toBe("/workflow-proposals/" + PROPOSAL_ID);
      link.click();
      expect(p.posted).toContainEqual({ type: "intelligence:embed-open" });
    });
  }

  test("a panel another app shows is not asked where it is", async () => {
    dom = installDom({ url: `${ORIGIN}/embed/workflow-proposals/${PROPOSAL_ID}?token=m1.x`, html: pendingEmbedHTML() });
    Object.defineProperty(window, "origin", { configurable: true, value: "null" });
    Object.defineProperty(window.location, "ancestorOrigins", { configurable: true, get: () => { throw new Error("asked"); } });
    loadTSModule("mcp_embed.ts");
    await settled();
    expect(document.querySelector<HTMLButtonElement>("[data-action=approve]")!.disabled).toBe(false);
    expect(document.getElementById("approve-form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }))).toBe(true);
  });
});

describe("a panel the card holds", () => {
  async function held(allowReload: boolean) {
    dom = installDom({
      url: `https://intel.example.test/embed/signoffs/${PROPOSAL_ID}?token=b1.x`,
      html: `<body><div id="embed" data-bots data-kind="signoff" data-version="same"><p id="err" role="alert"></p>
        <form id="reply-form" method="dialog" data-post="/embed/form/x"><input type="checkbox" name="selected" value="a" checked>
          <textarea name="text"></textarea><input type="text" name="secret:garden"><input type="password" name="password">
          <button type="submit" name="once" disabled>Send</button></form></div></body>`,
    });
    Object.defineProperty(window.location, "ancestorOrigins", { value: ["null", window.location.origin] });
    const went: string[] = [];
    Object.defineProperty(window.location, "replace", { value: (url: string) => { went.push(url); } });
    const posted: Array<Record<string, unknown>> = [];
    const parent = { postMessage: (msg: Record<string, unknown>) => posted.push(msg) };
    Object.defineProperty(window, "parent", { configurable: true, value: parent });
    loadTSModule("mcp_embed.ts");
    await tick(410);
    const field = (selector: string) => document.querySelector(selector) as HTMLInputElement;
    const type = (selector: string, value: string): void => {
      field(selector).value = value;
      field(selector).dispatchEvent(new Event("input", { bubbles: true }));
    };
    const say = (data: unknown, source: unknown = parent): void => { window.dispatchEvent(new MessageEvent("message", { source: source as Window, data })); };
    const hold = (): void => say({ type: "intelligence:embed-hold", message: "This request changed <b>now</b>", allowReload, reload: "Review updated request" });
    return { went, posted, field, type, say, hold };
  }

  test("says only that it holds changes, never what they are", async () => {
    const p = await held(true);
    const dirty = () => p.posted.filter((m) => m.type === "intelligence:embed-activity").at(-1)?.dirty;
    expect(dirty()).toBe("none");
    p.field("[name=selected]").checked = false;
    p.field("[name=selected]").dispatchEvent(new Event("input", { bubbles: true }));
    expect(dirty()).toBe("choices");
    p.type("textarea", "Water tomorrow");
    p.type("[name=password]", "garden-example");
    expect(dirty()).toBe("draft");
    expect(JSON.stringify(p.posted)).not.toMatch(/Water tomorrow|garden-example/);
  });

  for (const allowReload of [true, false]) {
    test("is kept for reading, with nothing left to send" + (allowReload ? ", until the reader asks" : ""), async () => {
      const p = await held(allowReload);
      p.type("textarea", "Water tomorrow");
      p.type("[name=password]", "garden-example");
      p.type('[name="secret:garden"]', "gate-code");
      p.say({ type: "intelligence:embed-hold", message: "x", allowReload }, {}); // not the card
      expect(p.field("[name=password]").value).toBe("garden-example");
      p.hold();
      p.hold();
      expect(p.field("textarea").value).toBe("Water tomorrow");
      for (const name of ["[name=password]", '[name="secret:garden"]']) expect([p.field(name).value, p.field(name).disabled]).toEqual(["", true]);
      expect(document.getElementById("err")!.textContent).toBe("This request changed <b>now</b>");
      await tick(420);
      expect(p.field("[name=once]").disabled).toBe(true);
      expect(document.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }))).toBe(false);
      p.say({ type: "intelligence:embed-renew" });
      expect(p.went).toEqual([]);
      const reload = document.querySelectorAll<HTMLButtonElement>('[data-action="restart"]');
      expect(reload).toHaveLength(allowReload ? 1 : 0);
      expect(p.posted.some((m) => m.type === "intelligence:embed-restart")).toBe(false);
      if (!allowReload) return;
      expect([reload[0]!.type, reload[0]!.textContent]).toEqual(["button", "Review updated request"]);
      reload[0]!.click();
      expect(p.posted.at(-1)).toEqual({ type: "intelligence:embed-restart" });
    });
  }

  test("the page of a refused press takes a hold too, and has nothing to send", async () => {
    dom = installDom({
      url: "https://intel.example.test/embed/form/signoffs/x/reply",
      html: `<body><div id="embed" data-bots data-state="changed"><p id="err" role="alert">Nothing was recorded.</p></div></body>`,
    });
    const posted: Array<Record<string, unknown>> = [];
    const parent = { postMessage: (msg: Record<string, unknown>) => posted.push(msg) };
    Object.defineProperty(window, "parent", { configurable: true, value: parent });
    loadTSModule("mcp_embed.ts");
    expect(posted).toContainEqual({ type: "intelligence:embed-changed" });
    window.dispatchEvent(new MessageEvent("message", { source: parent as unknown as Window, data: { type: "intelligence:embed-hold", message: "Not kept.", allowReload: true, reload: "Review again" } }));
    expect(document.getElementById("err")!.textContent).toBe("Not kept.");
    const button = document.querySelector<HTMLButtonElement>('[data-action="restart"]')!;
    expect([button.type, button.textContent]).toEqual(["button", "Review again"]);
    button.click();
    expect(posted.at(-1)).toEqual({ type: "intelligence:embed-restart" });
  });

  test("a new address for the same version takes only the choices", async () => {
    const p = await held(true);
    p.field("[name=selected]").checked = false;
    p.field("[name=selected]").dispatchEvent(new Event("input", { bubbles: true }));
    p.say({ type: "intelligence:embed-renew", url: "https://other.example/embed/signoffs/x?token=b1.y" });
    expect(p.went).toEqual([]);
    p.say({ type: "intelligence:embed-renew", url: `https://intel.example.test/embed/signoffs/${PROPOSAL_ID}?token=b1.y` });
    const to = new URL(p.went[0]!);
    expect([to.searchParams.get("token"), to.hash]).toEqual(["b1.y", "#version=same"]);
  });

  test("a renewed panel still says that its choices were changed", async () => {
    dom = installDom({
      url: "https://intel.example.test/embed/bot-groups/x?renew=1#version=same&selected=b",
      html: `<body><div id="embed" data-bots data-kind="group" data-version="same"><form id="group-form" method="dialog" data-post="/embed/form/x">
        <input type="checkbox" name="selected" value="a" checked><input type="checkbox" name="selected" value="b" checked><button name="once" disabled>Approve</button></form></div></body>`,
    });
    Object.defineProperty(window.location, "ancestorOrigins", { value: ["null", window.location.origin] });
    const posted: Array<Record<string, unknown>> = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: Record<string, unknown>) => posted.push(msg) } });
    loadTSModule("mcp_embed.ts");
    expect(posted).toContainEqual({ type: "intelligence:embed-activity", busy: false, dirty: "choices" });
  });
});

describe("a press the panel stops, with what the reader entered still there", () => {
  const ORIGIN = "https://intel.example.test";

  async function open(kind: string, body: string) {
    dom = installDom({
      url: `${ORIGIN}/embed/x/${PROPOSAL_ID}?token=b1.x&compact=1`,
      html: `<body><div id="embed" class="panel compact" data-bots data-kind="${kind}" data-state="ready" data-proposal-id="${PROPOSAL_ID}" data-revision="1" data-version="same" data-token="b1.x">
        <p id="err" class="error" role="alert"></p>${body}</div></body>`,
    });
    Object.defineProperty(window, "origin", { configurable: true, value: "null" });
    Object.defineProperty(window.location, "ancestorOrigins", { value: ["null", window.location.origin] });
    const posted: Array<Record<string, unknown>> = [];
    Object.defineProperty(window, "parent", { configurable: true, value: { postMessage: (msg: Record<string, unknown>) => posted.push(msg) } });
    loadTSModule("mcp_embed.ts");
    const sent: string[] = [];
    document.querySelectorAll("form").forEach((form) => form.addEventListener("submit", (ev) => {
      if (!ev.defaultPrevented) sent.push((ev as SubmitEvent).submitter?.dataset.action ?? "");
      ev.preventDefault();
    }));
    await tick(420);
    const field = (selector: string) => document.querySelector(selector) as unknown as HTMLInputElement;
    return {
      posted, sent, field,
      enter(selector: string, value: string): void {
        field(selector).value = value;
        field(selector).dispatchEvent(new Event("input", { bubbles: true }));
      },
      tickBox(selector: string, on: boolean): void {
        field(selector).checked = on;
        field(selector).dispatchEvent(new Event("input", { bubbles: true }));
      },
      press: (action: string): void => document.querySelector<HTMLButtonElement>(`[data-action="${action}"]`)!.click(),
      said: (): string => document.getElementById("err")!.textContent ?? "",
      deferrals: (): number => posted.filter((m) => m.type === "intelligence:embed-not-now").length,
    };
  }

  const SEEDS = "aaaaaaaa-0000-4000-8000-000000000001";
  const HEDGES = "aaaaaaaa-0000-4000-8000-000000000002";
  const narrowForm = (workflows: boolean): string => `
    <form id="decide-form" method="dialog" data-post="/embed/form/agent-tokens/x/deny">
      <button type="submit" data-action="deny" name="once" value="t1" disabled data-post="/embed/form/agent-tokens/x/deny">Not now</button>
      <button type="submit" data-action="approve" name="once" value="t2" disabled data-post="/embed/form/agent-tokens/x/approve">Approve</button>
      <details class="compact-more"><summary>Narrow or add note</summary>
        ${workflows ? `<input type="checkbox" name="workflows" value="${SEEDS}" checked><input type="checkbox" name="workflows" value="${HEDGES}" checked>` : ""}
        <select name="ttl"><option>As asked</option><option>1 hour</option></select>
        <select name="scope"><option value="" selected>As asked</option><option value="workflow">Narrow to One workflow</option><option value="run">Narrow to One run</option></select>
        <input type="text" name="scopeValue"><input type="text" name="note">
      </details></form>`;

  for (const name of ["scope", "ttl"]) {
    test("the " + name + " select cancels Enter but allows Space and arrows", async () => {
      const p = await open("agent_token", narrowForm(false));
      const select = p.field(`select[name=${name}]`);
      for (const key of [" ", "ArrowDown", "ArrowUp", "Enter"]) {
        const event = new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true });
        select.dispatchEvent(event);
        expect(event.defaultPrevented).toBe(key === "Enter");
      }
    });
  }

  test("a narrowing target with no kind of scope is not sent as asked", async () => {
    const p = await open("agent_token", narrowForm(false));
    p.enter("[name=scopeValue]", SEEDS);
    p.enter("[name=note]", "Seeds only");
    p.press("approve");
    expect(p.sent).toEqual([]);
    expect(p.said()).toContain("As asked");
    expect([p.field("[name=scopeValue]").value, p.field("[name=note]").value]).toEqual([SEEDS, "Seeds only"]);
    expect(document.querySelector("details")!.hasAttribute("open")).toBe(true);
    expect(p.field("[data-action=approve]").disabled).toBe(false);
    p.enter("[name=scope]", "workflow");
    expect(p.said()).toBe("");
    p.press("approve");
    expect(p.sent).toEqual(["approve"]);
    await tick();
  });

  test("one workflow whose box is off is not sent", async () => {
    const p = await open("agent_token", narrowForm(true));
    p.enter("[name=scope]", "workflow");
    p.enter("[name=scopeValue]", ` ${SEEDS.toUpperCase()} `);
    p.tickBox(`[value="${SEEDS}"]`, false);
    p.press("approve");
    expect(p.sent).toEqual([]);
    expect(p.said()).toContain("not checked");
    expect([p.field("[name=scope]").value, p.field(`[value="${SEEDS}"]`).checked, p.field(`[value="${HEDGES}"]`).checked]).toEqual(["workflow", false, true]);
    p.tickBox(`[value="${SEEDS}"]`, true);
    p.press("approve");
    expect(p.sent).toEqual(["approve"]);
    await tick();
  });

  test("a conflict in what would be granted does not stop Not now", async () => {
    const p = await open("agent_token", narrowForm(false));
    p.enter("[name=scopeValue]", SEEDS);
    p.press("deny");
    expect(p.sent).toEqual(["deny"]);
    await tick();
  });

  const NOT_NOW = '<button type="button" data-action="not-now">Not now</button>';
  const separate = `
    <form id="approve-form"><button data-action="approve">Approve</button></form>
    <details><summary>Reply without approving</summary>
      <form id="reply-form"><textarea name="text"></textarea><button data-action="reply">Send reply</button></form>
    </details>`;

  test("Enter never decides a Bots sign-off, even on a focused button", async () => {
    const p = await open("signoff", separate);
    for (const selector of ["[data-action=approve]", "[data-action=reply]", "textarea"]) {
      const event = new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true });
      p.field(selector).dispatchEvent(event);
      expect(event.defaultPrevented).toBe(selector !== "textarea");
    }
  });

  for (const empty of ["", "   \n\t  "]) {
    test("approval after a " + (empty ? "whitespace-only" : "cleared") + " separate reply", async () => {
      const p = await open("signoff", separate);
      p.enter("textarea", "Water tomorrow");
      p.press("approve");
      expect(p.sent).toEqual([]);
      expect(p.said()).toBe("Your reply is not sent with an approval. Send it, or clear it to approve.");
      expect(document.querySelector("details")!.open).toBe(true);
      expect(p.field("textarea").value).toBe("Water tomorrow");
      expect(JSON.stringify(p.posted)).not.toContain("Water");
      p.enter("textarea", empty);
      expect(p.said()).toBe("");
      p.press("approve");
      expect(p.sent).toEqual(["approve"]);
      await tick();
    });
  }

  test("a separate reply keeps an unsent approval note", async () => {
    const p = await open("signoff", separate.replace("Approve</button>", 'Approve</button><input name="text">'));
    p.enter("input", "Beds only");
    p.enter("textarea", "Change the plan");
    p.press("reply");
    expect(p.sent).toEqual([]);
    expect(p.said()).toContain("approval note");
    expect(p.field("input").value).toBe("Beds only");
    p.enter("input", "");
    p.press("reply");
    expect(p.sent).toEqual(["reply"]);
    await tick();
  });

  test("approval with secrets includes its shared note", async () => {
    const p = await open("signoff", `<form id="decide-form">
      <input type="password" name="secret:garden"><textarea name="text"></textarea>
      <button data-action="approve">Approve</button></form>`);
    p.enter("textarea", "Water tomorrow");
    p.press("approve");
    expect(p.sent).toEqual(["approve"]);
    expect(p.said()).toBe("");
    await tick();
  });

  test("declining keeps a proposal secret until cleared", async () => {
    const p = await open("proposal", `
      <form id="approve-form"></form><textarea data-secret-name="garden" form="approve-form"></textarea>
      <form id="reject-form"><button data-action="reject">Not now</button></form>`);
    p.enter("textarea", "garden value");
    p.press("reject");
    expect(p.sent).toEqual([]);
    expect(p.said()).toContain("secret");
    expect(p.field("textarea").value).toBe("garden value");
    p.enter("textarea", "");
    p.press("reject");
    expect(p.sent).toEqual(["reject"]);
    await tick();
  });

  test("approval keeps an edited launch restriction when launch is unchecked", async () => {
    const p = await open("agent_token", `<form id="decide-form">
      <input type="checkbox" name="actions" value="launch"><input name="launchRepos">
      <button data-action="approve">Approve</button></form>`);
    p.enter("[name=launchRepos]", "/w/garden");
    p.press("approve");
    expect(p.sent).toEqual([]);
    expect(p.said()).toContain("Launch only in");
    expect(p.field("[name=launchRepos]").value).toBe("/w/garden");
    p.tickBox("[name=actions]", true);
    p.press("approve");
    expect(p.sent).toEqual(["approve"]);
    await tick();
  });

  for (const [layout, body] of [
    ["a reply under Reply without approving", `
      <form id="approve-form" method="dialog" data-post="/embed/form/x/approve"><input type="password" name="password">${NOT_NOW}
        <button type="submit" data-action="approve" name="once" disabled>Approve</button></form>
      <details class="reply-instead compact-more" open><form id="reply-form" method="dialog" data-post="/embed/form/x/reply"><textarea name="text"></textarea>
        <button type="submit" data-action="reply" name="once" disabled>Send reply</button></form></details>`],
    ["the note of a sign-off with secrets", `
      <form id="decide-form" method="dialog" data-post="/embed/form/x/reply"><input type="password" name="secret:garden"><input type="password" name="password">${NOT_NOW}
        <button type="submit" data-action="approve" name="once" disabled>Approve</button>
        <details class="reply-instead compact-more" open><textarea name="text"></textarea></details></form>`],
  ] as const) {
    test("Not now on an untouched sign-off takes one tap: " + layout, async () => {
      const p = await open("signoff", body);
      p.press("not-now");
      expect(p.deferrals()).toBe(1);
      expect(p.said()).toBe("");
    });

    test("Not now does not discard " + layout + " without asking", async () => {
      const p = await open("signoff", body);
      const button = p.field("[data-action=not-now]");
      p.enter("textarea", "Water tomorrow");
      p.press("not-now");
      p.press("not-now"); // the second of a double tap
      expect(p.deferrals()).toBe(0);
      expect(p.field("textarea").value).toBe("Water tomorrow");
      expect(p.said()).toBe("You have unsaved text. Press again to discard it and leave for later, or keep editing.");
      expect([button.disabled, button.textContent]).toEqual([true, "Discard draft"]);
      await tick(420);
      expect([button.disabled, p.deferrals()]).toEqual([false, 0]);
      // Editing on takes the question back, so the next tap asks again.
      p.enter("textarea", "Water on Friday");
      expect([button.textContent, p.said()]).toEqual(["Not now", ""]);
      p.press("not-now");
      expect(p.deferrals()).toBe(0);
      await tick(420);
      p.press("not-now");
      expect(p.deferrals()).toBe(1);
      expect(p.sent).toEqual([]);
      expect(JSON.stringify(p.posted)).not.toContain("Water");
    });
  }

  test("a decline reason over 2,000 bytes stays to be shortened", async () => {
    const p = await open("proposal", `
      <form id="reject-form" method="dialog" data-post="/embed/form/x/reject"><button type="submit" data-action="reject" name="once" disabled>Not now</button></form>
      <details class="compact-more"><summary>Add note</summary><input id="reject-reason" name="reason" form="reject-form" type="text"></details>`);
    const long = "水".repeat(700); // 2,100 bytes in 700 characters
    p.enter("#reject-reason", long);
    p.press("reject");
    expect(p.sent).toEqual([]);
    expect(p.said()).toBe("Reason must be at most 2,000 bytes. Shorten it and try again.");
    expect(p.field("#reject-reason").value === long).toBe(true);
    expect(document.querySelector("details")!.hasAttribute("open")).toBe(true);
    p.enter("#reject-reason", ` ${"水".repeat(666)}ab `); // 2,000 without the spaces around it
    expect(p.said()).toBe("");
    p.press("reject");
    expect(p.sent).toEqual(["reject"]);
    await tick();
  });
});

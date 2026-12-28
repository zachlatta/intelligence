import { afterEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick, type DomEnv } from "./testutil/dom.ts";

let dom: DomEnv | undefined;
let origSetInterval: typeof setInterval;

afterEach(async () => {
  if (dom) {
    await dom.cleanup();
    dom = undefined;
  }
  // After cleanup: installDom saved the stub (set before it) and cleanup puts that back.
  if (origSetInterval) globalThis.setInterval = origSetInterval;
});

describe("workflows_run.ts", () => {
  test("run page Resume button is wired initially and after live refresh", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;

    dom = installDom({
      url: "https://intelligence.test/workflow-runs/run-1",
      html: `<body>
        <main data-run-id="run-1">
          <div id="live"><button id="resume" type="button">Resume</button></div>
          <p id="error" hidden></p>
          <div id="ask"></div>
          <div id="steps"></div>
          <div id="run-secrets"></div>
        </main>
      </body>`,
    });

    const calls: { url: string; method?: string; headers?: HeadersInit; body?: string }[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url, method: init?.method, headers: init?.headers, body: init?.body ? String(init.body) : undefined });
      if (init?.method === "POST") {
        return new Response(null, { status: 204 });
      }
      return new Response(
        `<html><head><title>Sample</title></head><body><div id="live"><button id="resume" type="button">Resume again</button></div></body></html>`,
        { status: 200 },
      );
    }) as typeof fetch;

    loadTSModule("workflows_run.ts");

    const first = dom.document.getElementById("resume") as unknown as HTMLButtonElement;
    expect(typeof first.onclick).toBe("function");

    first.click();
    expect(first.disabled).toBe(true);
    await tick();

    const posts = calls.filter((c) => c.method === "POST");
    expect(posts.length).toBe(1);
    expect(posts[0]?.url).toBe("/api/workflow-runs/run-1/resume");
    expect((posts[0]?.headers as Record<string, string>)["Content-Type"]).toBe("application/json");
    expect(posts[0]?.body).toBe("{}");

    const replacement = dom.document.getElementById("resume") as unknown as HTMLButtonElement;
    expect(replacement).not.toBe(first);
    expect(replacement.textContent).toBe("Resume again");
    expect(typeof replacement.onclick).toBe("function");
  });
  test("closing a live check posts what was seen and the link", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;
    dom = installDom({
      url: "https://intelligence.test/workflow-runs/run-1",
      html: `<body><main data-run-id="run-1"><div id="live"></div><p id="error" hidden></p><div id="run-side">
        <form data-close-live-check="7"><input name="result" value=" 12 rows came in. "><input name="link" value="https://app.example.com/1"><button>Close check</button></form>
      </div></main></body>`,
    });
    const posts: { url: string; body: string }[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (init?.method === "POST") posts.push({ url, body: String(init.body) });
      return new Response("{}", { status: 200 });
    }) as typeof fetch;
    loadTSModule("workflows_run.ts");
    const form = dom.document.querySelector("[data-close-live-check]") as unknown as HTMLFormElement;
    form.dispatchEvent(new Event("submit", { cancelable: true }));
    await tick();
    expect(posts).toEqual([
      { url: "/api/live-checks/7/close", body: JSON.stringify({ result: "12 rows came in.", link: "https://app.example.com/1" }) },
    ]);
  });
  test("prefill: dismissing a drafted reply clears an untouched draft and keeps an edited one", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;
    const askHTML = (draft: string): string => `<div id="ask"><section class="card note"><div class="card-head"><h2>The orchestrator is asking you</h2></div>
      <div class="card-body"><div class="md" id="note"><p>Which region?</p></div>
      <div id="ask-prefill" data-prefill-id="pf-1" data-prefill-text="us-east-1"><span class="badge">Recommends answer</span>
        <button type="button" data-dismiss-prefill="pf-1">Dismiss</button></div>
      <div class="reply-host"><textarea id="reply">${draft}</textarea><div class="side"><button id="send" data-run-action="reply">Send</button></div></div>
      </div></section></div>`;
    for (const [edited, want] of [
      [false, ""],
      [true, "us-east-1, then eu-west-1"],
    ] as const) {
      dom = installDom({
        url: "https://intelligence.test/workflow-runs/run-1",
        html: `<body><main data-run-id="run-1"><div id="live"></div><p id="error" hidden></p>${askHTML("us-east-1")}<div id="steps"></div><div id="run-secrets"></div></main></body>`,
      });
      const posts: { url: string; body?: string }[] = [];
      globalThis.fetch = (async (url: string, init?: RequestInit) => {
        if (init?.method === "POST") {
          posts.push({ url, body: init?.body ? String(init.body) : undefined });
          return new Response(null, { status: 204 });
        }
        // The server no longer renders the prefill, and has no draft of its own.
        return new Response(`<html><head><title>Run</title></head><body>${askHTML("").replace(/<div id="ask-prefill"[\s\S]*?<\/div>\n/, "")}</body></html>`, { status: 200 });
      }) as typeof fetch;
      loadTSModule("workflows_run.ts");
      const reply = dom.document.getElementById("reply") as unknown as HTMLTextAreaElement;
      expect(reply.value).toBe("us-east-1");
      if (edited) reply.value = "us-east-1, then eu-west-1";
      (dom.document.querySelector("[data-dismiss-prefill]") as unknown as HTMLButtonElement).click();
      await tick();
      await tick();
      expect(posts).toEqual([{ url: "/api/workflow-prefills/pf-1/dismiss", body: "{}" }]);
      expect(dom.document.getElementById("ask-prefill")).toBeNull();
      expect((dom.document.getElementById("reply") as unknown as HTMLTextAreaElement).value).toBe(want);
      await dom.cleanup();
      dom = undefined;
    }
  });
  test("follow-up composer posts chosen provider and model to /follow-up", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;

    dom = installDom({
      url: "https://intelligence.test/workflow-runs/run-1",
      html: `<body>
        <main data-run-id="run-1">
          <div id="live"></div>
          <p id="error" hidden></p>
          <div id="ask">
            <section class="card composer-card">
              <div class="card-body">
                <select id="follow-up-model">
                  <option value="">Default (resume orchestrator)</option>
                  <option value="claude/claude-opus-5-5">claude · Opus 5.5 (claude-opus-5-5)</option>
                </select>
                <div class="reply-host">
                  <textarea id="follow-up-input"></textarea>
                  <div class="side"><button id="send" data-run-action="follow-up">Send</button></div>
                </div>
              </div>
            </section>
          </div>
          <div id="steps"></div>
          <div id="run-secrets"></div>
        </main>
      </body>`,
    });

    const posts: { url: string; body?: string }[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      posts.push({ url, body: init?.body ? String(init.body) : undefined });
      return new Response(JSON.stringify({ id: "run-2" }), { status: 201 });
    }) as typeof fetch;

    loadTSModule("workflows_run.ts");

    const sel = dom.document.getElementById("follow-up-model") as unknown as HTMLSelectElement;
    const input = dom.document.getElementById("follow-up-input") as unknown as HTMLTextAreaElement;
    const send = dom.document.getElementById("send") as unknown as HTMLButtonElement;
    sel.value = "claude/claude-opus-5-5";
    input.value = "Try another angle";
    send.click();
    await tick();
    await tick();

    expect(posts).toEqual([
      {
        url: "/api/workflow-runs/run-1/follow-up",
        body: JSON.stringify({ text: "Try another angle", provider: "claude", model: "claude-opus-5-5" }),
      },
    ]);
  });
  test("Approve stays off after a failed reply while the setup file is not read yet", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;
    for (const [state, waits] of [["unread", true], ["unchanged", false], ["unreadable", false]] as const) {
      dom = installDom({
        url: "https://intelligence.test/workflow-runs/run-1",
        html: `<body><main data-run-id="run-1"><div id="live"></div><p id="error" hidden></p>
          <div id="ask"><section class="card note"><div class="card-body"><div id="signoff-environment" data-state="${state}"></div>
            <div class="reply-host"><textarea id="reply"></textarea><div class="side"><button id="approve-signoff" data-run-action="reply"${waits ? " disabled" : ""}>Approve sign-off</button>
              <button id="send" data-run-action="reply">Send reply</button></div></div>
          </div></section></div><div id="steps"></div><div id="run-secrets"></div></main></body>`,
      });
      globalThis.fetch = (async () => new Response("the server is restarting", { status: 503 })) as unknown as typeof fetch;
      loadTSModule("workflows_run.ts");
      const approve = dom.document.getElementById("approve-signoff") as unknown as HTMLButtonElement;
      const send = dom.document.getElementById("send") as unknown as HTMLButtonElement;
      (dom.document.getElementById("reply") as unknown as HTMLTextAreaElement).value = "What does it change?";
      send.click();
      await tick();
      await tick();
      expect(send.disabled).toBe(false);
      expect(approve.disabled).toBe(waits);
      await dom.cleanup();
      dom = undefined;
    }
  });
  test("A live refresh shows what was read of the setup file and keeps what is typed", async () => {
    origSetInterval = globalThis.setInterval;
    let poll = (): void => undefined;
    globalThis.setInterval = ((fn: () => void) => {
      poll = fn;
      return 0;
    }) as unknown as typeof setInterval;
    const askHTML = (state: string): string => {
      const off = state === "unread" ? " disabled" : "";
      const setup = state ? `<div id="signoff-environment" data-state="${state}"><p>Setup file: ${state}</p></div>` : "";
      return `<div id="ask"><section class="card note"><div class="card-head"><h2>The orchestrator is asking you</h2></div><div class="card-body">
        <div class="md" id="note"><p>Please look at it.</p></div>${setup}
        <input type="password" data-secret-id="s1"><button type="button" id="store-secrets">Store</button><button type="button" id="store-secrets-approve"${off}>Store and approve</button>
        <div class="reply-host"><textarea id="reply"></textarea><div class="side"><button id="approve-signoff" data-run-action="reply"${off}>Approve sign-off</button>
          <button id="send" data-run-action="reply">Send reply</button></div></div></div></section></div>`;
    };
    for (const [from, to, waits] of [
      ["unread", "changed", false],
      ["unread", "unreadable", false],
      ["unread", "", false],
      ["", "unread", true],
    ] as const) {
      dom = installDom({
        url: "https://intelligence.test/workflow-runs/run-1",
        html: `<body><main data-run-id="run-1"><div id="live"></div><p id="error" hidden></p>${askHTML(from)}<div id="steps"></div><div id="run-secrets"></div></main></body>`,
      });
      const doc = dom.document;
      const button = (id: string): HTMLButtonElement => doc.getElementById(id) as unknown as HTMLButtonElement;
      const read = (state: string): Response => new Response(`<html><head><title>Run</title></head><body>${askHTML(state)}</body></html>`, { status: 200 });
      let answer: (r: Response) => void = () => undefined;
      globalThis.fetch = (async (_url: string, init?: RequestInit) =>
        init?.method === "POST" ? new Promise<Response>((resolve) => (answer = resolve)) : read(to)) as unknown as typeof fetch;
      loadTSModule("workflows_run.ts");
      const reply = doc.getElementById("reply") as unknown as HTMLTextAreaElement;
      const secret = doc.querySelector("[data-secret-id]") as unknown as HTMLInputElement;
      reply.value = "What does it change?";
      secret.value = "typed";
      poll();
      await tick();
      await tick();
      expect(doc.getElementById("signoff-environment")?.getAttribute("data-state") ?? "").toBe(to);
      expect(doc.getElementById("signoff-environment")?.textContent ?? "").toBe(to ? `Setup file: ${to}` : "");
      expect(button("approve-signoff").disabled).toBe(waits);
      expect(button("store-secrets-approve").disabled).toBe(waits);
      expect(doc.getElementById("reply") as unknown).toBe(reply);
      expect(reply.value).toBe("What does it change?");
      expect(secret.value).toBe("typed");

      // While a reply is sent nothing offers an approval. One that fails leaves the buttons as the page last had them.
      secret.value = "";
      secret.disabled = true;
      button("send").click();
      poll();
      await tick();
      expect(button("approve-signoff").disabled).toBe(true);
      answer(new Response("the server is restarting", { status: 503 }));
      await tick();
      await tick();
      expect(button("approve-signoff").disabled).toBe(waits);
      expect(reply.value).toBe("What does it change?");
      await dom.cleanup();
      dom = undefined;
    }
  });
  test("Send with every requested secret blank asks first, and posts only once confirmed", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;
    const field = (id: string, name: string): string =>
      `<div class="secret-field"><label for="secret-${id}">${name}</label><div class="secret-input-row"><input type="password" id="secret-${id}" data-secret-id="${id}" data-secret-name="${name}"></div></div>`;
    dom = installDom({
      url: "https://intelligence.test/workflow-runs/run-1",
      html: `<body><main data-run-id="run-1"><div id="live"></div><p id="error" hidden></p>
        <div id="ask"><section class="card note"><div class="card-body"><div class="md" id="note"><p>Mint the tokens.</p></div>
          <div class="secret-box" id="secret-box">${field("s1", "Token alpha")}${field("s2", "Token beta")}
            <div class="secret-actions"><button type="button" class="btn primary sm" id="store-secrets">Store secrets &amp; reply</button></div></div>
          <div class="reply-host"><textarea id="reply"></textarea><div class="side"><button id="send" data-run-action="reply">Send plain reply</button></div></div>
        </div></section></div><div id="steps"></div><div id="run-secrets"></div></main></body>`,
    });
    const posts: { url: string; body?: string }[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (init?.method === "POST") {
        posts.push({ url, body: init?.body ? String(init.body) : undefined });
        return new Response(null, { status: 204 });
      }
      return new Response(`<html><head><title>Run</title></head><body></body></html>`, { status: 200 });
    }) as typeof fetch;
    loadTSModule("workflows_run.ts");
    const doc = dom.document;
    const reply = doc.getElementById("reply") as unknown as HTMLTextAreaElement;
    reply.value = "done";
    (doc.getElementById("send") as unknown as HTMLButtonElement).click();
    await tick();
    expect(posts).toEqual([]);
    const confirmBox = doc.getElementById("secrets-confirm") as unknown as HTMLElement;
    expect(confirmBox).not.toBeNull();
    expect(confirmBox.hidden).toBe(false);
    expect(confirmBox.textContent).toContain("2 requested secret(s) are still empty: Token alpha, Token beta. Send the reply without them?");
    const store = doc.getElementById("secrets-confirm-store") as unknown as HTMLButtonElement;
    const sendAnyway = doc.getElementById("secrets-confirm-send") as unknown as HTMLButtonElement;
    expect(store.classList.contains("primary")).toBe(true);
    expect(sendAnyway.classList.contains("primary")).toBe(false);

    // "Store secrets" goes back to the first empty field, and sends nothing.
    store.click();
    await tick();
    expect(posts).toEqual([]);
    expect(confirmBox.hidden).toBe(true);
    expect(doc.activeElement?.id).toBe("secret-s1");

    // Asked again, "Send without them" sends the plain reply.
    (doc.getElementById("send") as unknown as HTMLButtonElement).click();
    await tick();
    expect(posts).toEqual([]);
    expect(confirmBox.hidden).toBe(false);
    sendAnyway.click();
    await tick();
    await tick();
    expect(posts).toEqual([{ url: "/api/workflow-runs/run-1/reply", body: JSON.stringify({ text: "done" }) }]);
  });
  test("Send with a requested secret filled in asks to store it or clear it, and posts nothing", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;
    dom = installDom({
      url: "https://intelligence.test/workflow-runs/run-1",
      html: `<body><main data-run-id="run-1"><div id="live"></div><p id="error" hidden></p>
        <div id="ask"><section class="card note"><div class="card-body">
          <div class="secret-box" id="secret-box"><input type="password" id="secret-s1" data-secret-id="s1" data-secret-name="Token alpha">
            <div class="secret-actions"><button type="button" class="btn primary sm" id="store-secrets">Store secret &amp; reply</button></div></div>
          <div class="reply-host"><textarea id="reply"></textarea><div class="side"><button id="send" data-run-action="reply">Send plain reply</button></div></div>
        </div></section></div><div id="steps"></div><div id="run-secrets"></div></main></body>`,
    });
    const posts: string[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      if (init?.method === "POST") posts.push(url);
      return new Response(null, { status: 204 });
    }) as typeof fetch;
    loadTSModule("workflows_run.ts");
    const doc = dom.document;
    (doc.getElementById("secret-s1") as unknown as HTMLInputElement).value = "tok_typed";
    (doc.getElementById("reply") as unknown as HTMLTextAreaElement).value = "done";
    (doc.getElementById("send") as unknown as HTMLButtonElement).click();
    await tick();
    expect(posts).toEqual([]);
    const error = doc.getElementById("error") as unknown as HTMLElement;
    expect(error.hidden).toBe(false);
    expect(error.textContent).toContain("Store secret");
  });
});

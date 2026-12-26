import { afterEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick, type DomEnv } from "./testutil/dom.ts";

let dom: DomEnv | undefined;
let origSetTimeout: typeof setTimeout;
let origClearTimeout: typeof clearTimeout;
let origSetInterval: typeof setInterval;

afterEach(async () => {
  if (origSetTimeout) globalThis.setTimeout = origSetTimeout;
  if (origClearTimeout) globalThis.clearTimeout = origClearTimeout;
  if (origSetInterval) globalThis.setInterval = origSetInterval;
  if (dom) {
    await dom.cleanup();
    dom = undefined;
  }
});

describe("proposals.ts", () => {
  for (const initialPending of ["true", "false"] as const) {
    test(`thread refresh preserves draft and pauses when hidden or idle (pending=${initialPending})`, async () => {
      origSetTimeout = globalThis.setTimeout;
      origClearTimeout = globalThis.clearTimeout;
      origSetInterval = globalThis.setInterval;

      dom = installDom({
        url: "https://example.com/workflow-proposals/demo",
        html: `<body>
          <main data-proposal-id="demo">
            <p id="error"></p>
            <section id="discussion">
              <div id="proposal-thread" data-pending="${initialPending}"><p>Question</p></div>
              <p id="thread-update"></p>
              <form id="proposal-comment">
                <textarea id="comment-text"></textarea>
                <button type="submit">Ask</button>
                <p id="comment-error"></p>
              </form>
            </section>
          </main>
        </body>`,
      });

      const form = dom.document.getElementById("proposal-comment") as unknown as HTMLFormElement;
      const text = dom.document.getElementById("comment-text") as unknown as HTMLTextAreaElement;
      const button = form.querySelector("button") as unknown as HTMLButtonElement;
      const errEl = dom.document.getElementById("comment-error") as unknown as HTMLElement;
      text.value = "An unfinished follow-up";

      let timerFn: (() => unknown) | null = null;
      globalThis.setTimeout = ((fn: () => unknown, ms?: number) => {
        if (ms === 4000) {
          expect(timerFn).toBeNull();
          timerFn = fn;
          return 1 as unknown as ReturnType<typeof setTimeout>;
        }
        return origSetTimeout(fn, ms);
      }) as typeof setTimeout;
      // The thread refreshes on a single 4-second timeout only while an answer is pending, never on
      // an unconditional interval.
      globalThis.setInterval = (() => {
        throw new Error("unconditional polling interval");
      }) as unknown as typeof setInterval;
      globalThis.clearTimeout = ((id?: ReturnType<typeof setTimeout>) => {
        if (id === (1 as unknown as ReturnType<typeof setTimeout>)) timerFn = null;
        else origClearTimeout(id);
      }) as typeof clearTimeout;

      let hidden = false;
      Object.defineProperty(dom.document, "hidden", {
        configurable: true,
        get: () => hidden,
      });

      let responsePending = "false";
      let gets = 0;
      let posts = 0;
      let failPost = false;
      let releaseGet: (() => void) | undefined;

      globalThis.fetch = (async (_url: string, init?: RequestInit) => {
        if (init?.method === "POST") {
          posts++;
          return new Response(failPost ? "Could not dispatch" : "{}", { status: failPost ? 500 : 201 });
        }
        gets++;
        return new Promise<Response>((resolve) => {
          releaseGet = () =>
            resolve(
              new Response(
                `<html><body><div id="proposal-thread" data-pending="${responsePending}"><p>Automatic answer</p></div></body></html>`,
                { status: 200 },
              ),
            );
        });
      }) as typeof fetch;

      loadTSModule("proposals.ts");

      if (initialPending === "true") {
        errEl.textContent = "An answer is already queued";
        expect(timerFn).not.toBeNull();
        const fn = timerFn!;
        timerFn = null;
        const poll = fn();
        await tick();
        // Triggering visibilitychange while a poll is in flight must not start an overlapping request.
        document.dispatchEvent(new Event("visibilitychange"));
        expect(gets).toBe(1);
        releaseGet!();
        await poll;
        expect(dom.document.getElementById("proposal-thread")!.innerHTML).toContain("Automatic answer");
        expect(timerFn).toBeNull();
        expect(errEl.textContent).toBe("");
      } else {
        expect(timerFn).toBeNull();
        document.dispatchEvent(new Event("visibilitychange"));
        expect(gets).toBe(0);
      }

      expect(text.value).toBe("An unfinished follow-up");
      expect(dom.document.getElementById("proposal-comment")).toBe(form as unknown as typeof form);

      // Failed dispatch preserves draft and restores controls.
      failPost = true;
      await form.onsubmit!({ preventDefault() {}, currentTarget: form } as unknown as SubmitEvent);
      expect(text.value).toBe("An unfinished follow-up");
      expect(button.disabled).toBe(false);
      expect(text.readOnly).toBe(false);
      expect(errEl.textContent).toBe("Could not dispatch");

      // Post finishing while tab is hidden preserves pending state and resumes on return.
      failPost = false;
      responsePending = "true";
      hidden = true;
      await form.onsubmit!({ preventDefault() {}, currentTarget: form } as unknown as SubmitEvent);
      expect((dom.document.getElementById("proposal-thread") as unknown as HTMLElement).dataset.pending).toBe("true");
      expect(timerFn).toBeNull();

      hidden = false;
      document.dispatchEvent(new Event("visibilitychange"));
      await tick();
      releaseGet!();
      await tick();
      expect(text.value).toBe("");
      expect(posts).toBe(2);
      expect(errEl.textContent).toBe("");
      expect(button.disabled).toBe(false);
      expect(timerFn).not.toBeNull();

      // Hidden tab pauses polling; returning and seeing answered stops polling.
      hidden = true;
      document.dispatchEvent(new Event("visibilitychange"));
      expect(timerFn).toBeNull();

      hidden = false;
      responsePending = "false";
      document.dispatchEvent(new Event("visibilitychange"));
      await tick();
      releaseGet!();
      await tick();
      expect(timerFn).toBeNull();

      // Retry answer button error and success.
      const retryBtn = document.createElement("button");
      retryBtn.dataset.retryAnswer = "7";
      document.getElementById("discussion")!.append(retryBtn);

      failPost = true;
      retryBtn.click();
      await tick();
      expect(retryBtn.disabled).toBe(false);
      expect(errEl.textContent).toBe("Could not dispatch");

      failPost = false;
      responsePending = "true";
      retryBtn.click();
      await tick();
      releaseGet!();
      await tick();
      expect(errEl.textContent).toBe("");
    });
  }
  test("prefill: applying sends the edited fields and dismissing posts once", async () => {
    origSetTimeout = globalThis.setTimeout;
    origClearTimeout = globalThis.clearTimeout;
    origSetInterval = globalThis.setInterval;
    dom = installDom({
      url: "https://example.com/workflow-proposals/demo",
      html: `<body><main data-proposal-id="demo"><p id="error"></p>
        <section id="prefill" data-prefill-id="pf-9">
          <input id="prefill-summary" value="Better title"><input id="prefill-repo" value="/w/app"><input id="prefill-host" value="">
          <textarea id="prefill-input">Do the work, carefully.</textarea>
          <button type="button" data-prefill-apply="pf-9">Apply edits</button>
          <button type="button" data-dismiss-prefill="pf-9">Dismiss</button>
          <p id="prefill-error"></p>
        </section></main></body>`,
    });
    const posts: { url: string; body: unknown }[] = [];
    let fail = "";
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      posts.push({ url, body: JSON.parse(String(init?.body ?? "null")) });
      return fail ? new Response(fail, { status: 409 }) : new Response(null, { status: 204 });
    }) as typeof fetch;
    loadTSModule("proposals.ts");
    (document.getElementById("prefill-input") as unknown as HTMLTextAreaElement).value = "Do the work, carefully, with tests.";
    fail = "cannot edit input: request is no longer pending";
    (document.querySelector("[data-prefill-apply]") as unknown as HTMLButtonElement).click();
    await tick();
    expect(posts[0]).toEqual({
      url: "/api/workflow-proposals/demo/edit",
      body: { summary: "Better title", input: "Do the work, carefully, with tests.", repo: "/w/app", host: "" },
    });
    expect(document.getElementById("prefill-error")!.textContent).toBe(fail);
    expect((document.querySelector("[data-prefill-apply]") as unknown as HTMLButtonElement).disabled).toBe(false);
    fail = "";
    (document.querySelector("[data-dismiss-prefill]") as unknown as HTMLButtonElement).click();
    await tick();
    expect(posts[1]).toEqual({ url: "/api/workflow-prefills/pf-9/dismiss", body: {} });
  });

  test("single-click Approve and Reject post immediately without confirmation", async () => {
    origSetTimeout = globalThis.setTimeout;
    origClearTimeout = globalThis.clearTimeout;
    origSetInterval = globalThis.setInterval;
    dom = installDom({
      url: "https://example.com/workflow-proposals/demo",
      html: `<body><main data-proposal-id="demo">
        <div class="decision-dock">
          <button type="button" data-action="approve">Approve run</button>
          <button type="button" data-action="reject">Reject</button>
          <p id="error"></p>
        </div>
      </main></body>`,
    });
    const posts: { url: string; method?: string; body: unknown }[] = [];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      posts.push({ url, method: init?.method, body: JSON.parse(String(init?.body ?? "null")) });
      return new Response("{}", { status: 200 });
    }) as typeof fetch;

    loadTSModule("proposals.ts");
    (document.querySelector('[data-action="approve"]') as unknown as HTMLButtonElement).click();
    await tick();
    expect(posts).toEqual([{ url: "/api/workflow-proposals/demo/approve", method: "POST", body: {} }]);

    // Re-enable to verify single-click reject too.
    const rejectBtn = document.querySelector('[data-action="reject"]') as unknown as HTMLButtonElement;
    rejectBtn.disabled = false;
    rejectBtn.click();
    await tick();
    expect(posts[1]).toEqual({ url: "/api/workflow-proposals/demo/reject", method: "POST", body: {} });
  });

  test("approving a run on a burst devbox says the page's warning was read", async () => {
    dom = installDom({
      url: "https://example.com/workflow-proposals/demo",
      html: `<body><main data-proposal-id="demo"><p id="error"></p>
        <button data-action="approve" data-accept-no-logins>Approve</button><button data-action="reject">Reject</button></main></body>`,
    });
    const bodies: string[] = [];
    globalThis.fetch = (async (_url: string, init?: RequestInit) => {
      bodies.push(String(init?.body));
      return new Response("Try again", { status: 500 });
    }) as typeof fetch;
    loadTSModule("proposals.ts");
    document.querySelector<HTMLButtonElement>('[data-action="approve"]')!.click();
    await tick();
    expect(JSON.parse(bodies[0]!)).toEqual({ acceptNoLogins: true });
  });

  test("an edit of a message for Channels is saved before it can be approved", async () => {
    dom = installDom({
      url: "https://example.com/workflow-proposals/demo",
      html: `<body><main data-proposal-id="demo" data-proposal-revision="1"><button data-action="approve">Approve and post</button><p id="error"></p>
        <form id="edit-post-form"><input id="post-channel" value="general"><input id="post-topic" value="Beans"><textarea id="post-text">First</textarea>
        <button type="submit">Save edits</button><p id="edit-post-error"></p></form></main></body>`,
    });
    const calls: Array<[string, unknown]> = [];
    const realFetch = globalThis.fetch;
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push([url, JSON.parse(String(init?.body))]);
      return new Response(JSON.stringify({ error: "the topic is open already" }), { status: 400 });
    }) as unknown as typeof fetch;
    try {
      loadTSModule("proposals.ts");
      const approve = dom.document.querySelector('[data-action="approve"]') as unknown as HTMLButtonElement;
      const words = dom.document.getElementById("post-text") as unknown as HTMLTextAreaElement;
      expect(approve.disabled).toBe(false);
      words.value = "Better";
      words.dispatchEvent(new dom.window.Event("input", { bubbles: true }) as unknown as Event);
      expect(approve.disabled).toBe(true);
      const form = dom.document.getElementById("edit-post-form") as unknown as HTMLFormElement;
      form.dispatchEvent(new dom.window.Event("submit", { bubbles: true, cancelable: true }) as unknown as Event);
      await tick();
      await tick();
      expect(calls).toEqual([["/api/workflow-proposals/demo/edit", { post: { text: "Better", topic: "Beans", channel: "general" } }]]);
      expect(dom.document.getElementById("edit-post-error")?.textContent).toBe("the topic is open already");
      expect(approve.disabled).toBe(true);
    } finally {
      globalThis.fetch = realFetch;
    }
  });
});

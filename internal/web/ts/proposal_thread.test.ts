import { describe, expect, test } from "bun:test";
import { installDom, runScript, templateScript, tick } from "./testutil/dom.ts";

// The proposal page's thread refresh script from proposals.html, against a happy-dom page. Timers
// are the script's own fakes so a test can see each scheduled poll; fetch GETs wait for release().

const thread = (pending: string, html: string) => `<div id="proposal-thread" data-pending="${pending}">${html}</div>`;

async function run(pending: "true" | "false"): Promise<void> {
  const dom = installDom({
    html: `<body><section id="discussion">${thread(pending, "Question")}
      <button data-retry-answer="7">Retry answer</button></section>
      <p id="thread-update"></p><p id="comment-error"></p>
      <form id="proposal-comment"><textarea>An unfinished follow-up</textarea><button>Ask</button></form></body>`,
  });
  try {
    let hidden = false;
    Object.defineProperty(dom.document, "hidden", { configurable: true, get: () => hidden });
    let timer: (() => Promise<void>) | null = null;
    let responsePending = "false";
    let gets = 0, posts = 0, failPost = false;
    let release: () => void = () => { throw new Error("no refresh in flight"); };
    const { refreshThread } = runScript(
      templateScript("proposals.html", "// Use the run page's", "</script>"),
      {
        location: { href: "https://example.com/workflow-proposals/demo" },
        setInterval: () => { throw new Error("unconditional polling interval"); },
        setTimeout: (fn: () => Promise<void>, ms: number) => {
          expect(ms).toBe(4000);
          expect(timer).toBeNull(); // no overlapping timers
          timer = fn;
          return 1;
        },
        clearTimeout: () => { timer = null; },
        fetch: async (_url: string, init: { method?: string }) => {
          if (init.method === "POST") { posts++; return { ok: !failPost, text: async () => "Could not dispatch" }; }
          gets++;
          return new Promise((resolve) => {
            release = () => resolve({ ok: true, text: async () => thread(responsePending, "<p>Automatic answer</p>") });
          });
        },
      },
      ["refreshThread"],
    ) as { refreshThread: () => Promise<void> };

    const $ = (id: string) => dom.document.getElementById(id) as unknown as HTMLElement;
    const form = $("proposal-comment") as HTMLFormElement;
    const text = form.querySelector("textarea") as unknown as HTMLTextAreaElement;
    const button = form.querySelector("button") as unknown as HTMLButtonElement;
    const visibility = async (): Promise<void> => {
      dom.document.dispatchEvent(new dom.window.Event("visibilitychange"));
      await tick(0);
    };
    const submit = () => (form.onsubmit as unknown as (e: unknown) => Promise<void>)({ preventDefault() {}, currentTarget: form });
    const timerFn = (): (() => Promise<void>) => {
      if (!timer) throw new Error("no poll scheduled");
      return timer;
    };

    if (pending === "true") {
      $("comment-error").textContent = "An answer is already queued";
      const poll = timerFn()();
      await tick(0);
      await refreshThread();
      expect(gets).toBe(1); // overlapping polls start no more requests
      release();
      await poll;
      expect($("proposal-thread").innerHTML).toContain("Automatic answer");
      expect(timer).toBeNull(); // an answered thread stops polling
      expect($("comment-error").textContent).toBe(""); // no stale 409 error
    } else {
      expect(timer).toBeNull(); // an idle thread does not poll
      await visibility();
      expect(gets).toBe(0); // nor on becoming visible
    }
    expect(text.value).toBe("An unfinished follow-up"); // refresh kept the draft
    expect($("proposal-comment")).toBe(form); // and the form

    failPost = true;
    await submit();
    expect(text.value).toBe("An unfinished follow-up");
    expect(button.disabled).toBe(false);
    expect(text.readOnly).toBe(false);
    expect($("comment-error").textContent).toBe("Could not dispatch");
    failPost = false;

    // A post can finish after the user switches tabs. It must resume on return, even if the old
    // thread had no pending questions when the post began.
    responsePending = "true";
    hidden = true;
    await submit();
    expect($("proposal-thread").dataset.pending).toBe("true");
    expect(timer).toBeNull(); // a hidden post does not start polling
    hidden = false;
    await visibility();
    release();
    await tick(0);
    expect(text.value).toBe(""); // a confirmed question is cleared
    expect(posts).toBe(2);
    expect($("comment-error").textContent).toBe("");
    expect(button.disabled).toBe(false);
    expect(timer).not.toBeNull(); // posting a question restarts polling
    hidden = true;
    await visibility();
    expect(timer).toBeNull(); // a hidden tab pauses polling
    hidden = false;
    responsePending = "false";
    await visibility();
    release();
    await tick(0);
    expect(timer).toBeNull(); // a resolved question stops polling after returning

    const retry = dom.document.querySelector("[data-retry-answer]") as unknown as HTMLButtonElement;
    failPost = true;
    retry.click();
    await tick(0);
    expect(retry.disabled).toBe(false);
    expect($("comment-error").textContent).toBe("Could not dispatch");
    failPost = false;
    responsePending = "true";
    retry.click();
    await tick(0);
    release();
    await tick(0);
    expect($("comment-error").textContent).toBe(""); // a successful retry leaves no stale error
  } finally {
    await dom.cleanup();
  }
}

describe("proposals.html thread refresh", () => {
  test("refreshes replies without losing the draft, from a pending thread", () => run("true"));
  test("refreshes replies without losing the draft, from an idle thread", () => run("false"));
});

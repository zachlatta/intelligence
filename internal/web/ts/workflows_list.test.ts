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

describe("workflows_list.ts", () => {
  test("task composer locks during upload, recovers on error, and navigates on success", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;

    dom = installDom({
      html: `<body>
        <p id="error" hidden></p>
        <section id="task-dictation">
          <textarea id="task"></textarea>
          <select id="task-workflow"><option value="wf-1" data-host="host-1" selected>Task</option></select>
          <select id="task-host"><option value="">Workflow’s host</option><option value="host-2">host-2</option></select>
          <div id="task-attachments"></div>
          <p id="task-error" hidden></p>
          <p id="task-status"></p>
          <button id="submit-task" type="button">Submit task</button>
        </section>
        <script id="workflows-list-data" type="application/json">{"starting":{},"hosts":["host-1"]}</script>
      </body>`,
    });

    let upload: ((v: string) => void) | undefined;
    let locked = false;
    (globalThis as Record<string, unknown>).imageAttachments = () => ({
      hasImages: () => false,
      hasFiles: () => false,
      setDisabled(v: boolean) {
        locked = v;
      },
      clear() {},
      prompt: () =>
        new Promise<string>((resolve) => {
          upload = resolve;
        }),
    });

    let posts = 0;
    let fail = true;
    let sentHost = "";
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      posts++;
      expect(url).toBe("/api/workflow-runs");
      const body = JSON.parse(String(init?.body ?? "{}")) as { input: string; host: string };
      expect(body.input).toBe("task\nimage");
      sentHost = body.host;
      if (fail) return new Response("Try again", { status: 500 });
      return new Response(JSON.stringify({ id: "run" }), { status: 200 });
    }) as typeof fetch;

    loadTSModule("workflows_list.ts");

    const text = dom.document.getElementById("task") as unknown as HTMLTextAreaElement;
    const button = dom.document.getElementById("submit-task") as unknown as HTMLButtonElement;
    const hostSel = dom.document.getElementById("task-host") as unknown as HTMLSelectElement;
    const errEl = dom.document.getElementById("task-error") as unknown as HTMLElement;

    expect(hostSel.options[0]?.textContent).toBe("Workflow’s host (host-1), or another when it is full");
    expect(button.disabled).toBe(true);

    text.value = "task";
    text.dispatchEvent(new Event("input"));
    expect(button.disabled).toBe(false);

    button.click();
    expect(button.disabled).toBe(true);
    expect(text.readOnly).toBe(true);
    expect(locked).toBe(true);
    expect(hostSel.disabled).toBe(true);

    button.click();
    expect(posts).toBe(0);

    upload!("task\nimage");
    await tick();

    expect(posts).toBe(1);
    expect(button.disabled).toBe(false);
    expect(text.readOnly).toBe(false);
    expect(locked).toBe(false);
    expect(text.value).toBe("task");
    expect(errEl.textContent).toBe("Try again");
    expect(sentHost).toBe("");
    expect(hostSel.disabled).toBe(false);

    hostSel.value = "host-2";
    fail = false;
    button.click();
    upload!("task\nimage");
    await tick();

    expect(posts).toBe(2);
    expect(dom.window.location.pathname).toBe("/workflow-runs/run");
    expect(sentHost).toBe("host-2");
    expect(button.disabled).toBe(true);
  });

  test("picking a burst devbox shows its warning, and submitting then accepts it", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;
    dom = installDom({
      html: `<body>
        <p id="error" hidden></p>
        <section id="task-dictation">
          <textarea id="task"></textarea>
          <select id="task-workflow"><option value="wf-1" data-host="host-1" selected>Task</option></select>
          <select id="task-host"><option value="">Workflow’s host</option><option value="box-1" data-warning="box-1 has no PDW or vault login">box-1</option></select>
          <p id="task-host-warning" hidden></p>
          <p id="task-error" hidden></p>
          <p id="task-status"></p>
          <button id="submit-task" type="button">Submit task</button>
        </section>
        <script id="workflows-list-data" type="application/json">{"starting":{},"hosts":["host-1"]}</script>
      </body>`,
    });
    const sent: Record<string, unknown>[] = [];
    globalThis.fetch = (async (_url: string, init?: RequestInit) => {
      sent.push(JSON.parse(String(init?.body)) as Record<string, unknown>);
      return new Response("Try again", { status: 500 });
    }) as typeof fetch;
    loadTSModule("workflows_list.ts");
    const text = dom.document.getElementById("task") as unknown as HTMLTextAreaElement;
    const host = dom.document.getElementById("task-host") as unknown as HTMLSelectElement;
    const warning = dom.document.getElementById("task-host-warning") as unknown as HTMLElement;
    const button = dom.document.getElementById("submit-task") as unknown as HTMLButtonElement;
    text.value = "task";
    text.dispatchEvent(new Event("input"));
    button.click();
    await tick();
    expect(warning.hidden).toBe(true);
    expect("acceptNoLogins" in sent[0]!).toBe(false);

    host.value = "box-1";
    host.dispatchEvent(new Event("change"));
    expect(warning.hidden).toBe(false);
    expect(warning.textContent).toBe("box-1 has no PDW or vault login");
    button.click();
    await tick();
    expect(sent[1]?.host).toBe("box-1");
    expect(sent[1]?.acceptNoLogins).toBe(true);

    host.value = "";
    host.dispatchEvent(new Event("change"));
    expect(warning.hidden).toBe(true);
  });

  test("resume button works via delegated click after runs table refresh", async () => {
    origSetInterval = globalThis.setInterval;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;

    dom = installDom({
      html: `<body>
        <p id="error" hidden></p>
        <div id="runs"></div>
        <script id="workflows-list-data" type="application/json">{"starting":{},"hosts":[]}</script>
      </body>`,
    });

    const calls: { url: string; method?: string; body?: string }[] = [];
    let reloaded = 0;
    dom.window.location.reload = () => {
      reloaded++;
    };
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      calls.push({ url, method: init?.method, body: init?.body ? String(init.body) : undefined });
      return new Response(null, { status: 204 });
    }) as typeof fetch;

    loadTSModule("workflows_list.ts");

    // Button inserted after handlers were installed (simulating table poll replacement).
    const btn = document.createElement("button");
    btn.dataset.resumeRun = "run-1";
    document.getElementById("runs")!.append(btn);

    btn.click();
    await tick();

    expect(calls.length).toBe(1);
    expect(calls[0]).toEqual({ url: "/api/workflow-runs/run-1/resume", method: "POST", body: "{}" });
    expect(reloaded).toBe(1);

    // Disabled button must not send twice.
    btn.click();
    await tick();
    expect(calls.length).toBe(1);
  });
});

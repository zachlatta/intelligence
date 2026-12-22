import { afterEach, expect, test } from "bun:test";
import { installDom, tick, type DomEnv } from "./testutil/dom.ts";
import { mountDevboxWork } from "./hosts/devbox_work.ts";

let dom: DomEnv | undefined;
afterEach(async () => {
  await dom?.cleanup();
  dom = undefined;
});

test("allowing and removing work call the API and reload; a refusal is shown", async () => {
  dom = installDom({
    html: `<body><section id="devboxes"><details id="devbox-work">
      <ul><li><button type="button" data-devbox-disallow="wf-1" data-repository="acme/app">Remove</button></li></ul>
      <form data-devbox-allow>
        <select name="workflow"><option value="wf-2" selected>Task</option></select>
        <input name="repository" value=" acme/site ">
        <button type="submit">Allow</button>
      </form>
      <p data-devbox-work-error hidden></p>
    </details></section></body>`,
  });
  let reloads = 0;
  dom.window.location.reload = () => {
    reloads++;
  };
  const calls: { method?: string; url: string; body?: string }[] = [];
  let refuse = true;
  globalThis.fetch = (async (url: string, init?: RequestInit) => {
    calls.push({ method: init?.method, url, body: init?.body as string | undefined });
    return refuse ? new Response("no such workflow", { status: 404 }) : new Response(null, { status: 204 });
  }) as typeof fetch;
  mountDevboxWork(document.getElementById("devboxes")!);
  const form = document.querySelector("form")!;
  const error = document.querySelector<HTMLElement>("[data-devbox-work-error]")!;

  form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  await tick();
  expect(error.hidden).toBe(false);
  expect(error.textContent).toContain("no such workflow");
  expect(reloads).toBe(0);

  refuse = false;
  form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  await tick();
  document.querySelector<HTMLButtonElement>("[data-devbox-disallow]")!.click();
  await tick();
  expect(reloads).toBe(2);
  expect(calls[1]).toEqual({ method: "POST", url: "/api/devbox/allowed-work", body: '{"workflowId":"wf-2","repository":"acme/site"}' });
  expect(calls[2]).toEqual({ method: "DELETE", url: "/api/devbox/allowed-work/wf-1/acme/app", body: undefined });
});

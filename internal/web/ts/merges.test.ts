import { afterEach, beforeEach, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { mountMerges } from "./lib/merges.ts";

let dom: DomEnv;
let sent: { url: string; body: unknown }[];
let status: number;
let saved: number;
let said: string | null;
const realFetch = globalThis.fetch;

beforeEach(() => {
  dom = installDom({
    html: `<body><p id="merge-progress"></p>
      <section data-merge-switch><button data-act="off">Stop</button></section>
      <li data-merge="7"><button data-act="retry">Again</button><button data-act="remove">Not</button></li></body>`,
    url: "https://intelligence.test/queue",
  });
  sent = [];
  status = 200;
  saved = 0;
  said = "a bad deploy";
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    sent.push({ url, body: JSON.parse(String(init.body)) });
    return new Response(JSON.stringify({ message: "It is merging now." }), { status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;
  mountMerges(
    document,
    () => void saved++,
    () => said,
  );
});

afterEach(async () => {
  globalThis.fetch = realFetch;
  await dom.cleanup();
});

async function press(act: string): Promise<HTMLButtonElement> {
  const button = document.querySelector(`[data-act="${act}"]`) as HTMLButtonElement;
  button.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  await new Promise((r) => setTimeout(r, 5));
  return button;
}

test("the switch and each branch's buttons call their routes", async () => {
  await press("off");
  await press("retry");
  await press("remove");
  expect(sent).toEqual([
    { url: "/api/merges/switch", body: { on: false, why: "a bad deploy" } },
    { url: "/api/merges/7/retry", body: {} },
    { url: "/api/merges/7/remove", body: { why: "a bad deploy" } },
  ]);
  expect(saved).toBe(3);
});

test("a question that is dismissed sends nothing, and a refusal shows", async () => {
  said = null;
  await press("off");
  expect(sent).toEqual([]);
  status = 409;
  const button = await press("retry");
  expect(document.querySelector("#merge-progress")?.textContent).toBe("Not saved: It is merging now.");
  expect(button.disabled).toBe(false);
  expect(saved).toBe(0);
});

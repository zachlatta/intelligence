import { afterEach, beforeEach, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { mountGateReviews } from "./lib/gatereviews.ts";

let dom: DomEnv;
let sent: { method: string; url: string; body: unknown }[];
let status: number;
let saved: number;
const realFetch = globalThis.fetch;

beforeEach(() => {
  dom = installDom({
    html: `<body><section id="gate-reviews"><button data-gate-reviews="off">Turn off</button><p class="progress"></p></section></body>`,
    url: "https://intelligence.test/settings",
  });
  sent = [];
  status = 200;
  saved = 0;
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    sent.push({ method: init.method ?? "", url, body: JSON.parse(String(init.body)) });
    return new Response(status === 200 ? `{"enforced":false}` : "no", { status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;
  mountGateReviews(document.querySelector("#gate-reviews") as HTMLElement, () => void saved++);
});

afterEach(async () => {
  globalThis.fetch = realFetch;
  await dom.cleanup();
});

async function press(): Promise<HTMLButtonElement> {
  const button = document.querySelector("button") as HTMLButtonElement;
  button.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  await new Promise((r) => setTimeout(r, 5));
  return button;
}

test("the button saves what it says", async () => {
  await press();
  expect(sent).toEqual([{ method: "PUT", url: "/api/gate-reviews", body: { enforced: false } }]);
  expect(saved).toBe(1);
});

test("a refusal is said, and the button works again", async () => {
  status = 403;
  const button = await press();
  expect(saved).toBe(0);
  expect(document.querySelector(".progress")?.textContent).toContain("Not saved: ");
  expect(button.disabled).toBe(false);
});

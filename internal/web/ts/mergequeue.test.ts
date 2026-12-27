import { afterEach, beforeEach, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { mountMergeQueue, parseNames } from "./lib/mergequeue.ts";

const RUN = "00000001-0000-4000-8000-000000000000";
let dom: DomEnv;
let sent: { method: string; url: string; body: unknown }[];
let status: number;
let saved: number;
let said: string | null;
const realFetch = globalThis.fetch;

beforeEach(() => {
  dom = installDom({
    html: `<body><p id="queue-progress"></p>
      <section data-queue="github.com/acme/app"><button data-act="stop">Stop</button></section>
      <li data-change="${RUN}"><button data-act="first">First</button><button data-act="remove">Out</button></li>
      <li data-change="gone"><button data-act="undo">Back</button></li>
      <datalist id="queue-bots"><option value="helper" data-id="bot-1"></option></datalist>
      <section data-queue-settings="github.com/acme/app"><form><select name="mode"><option value="shadow">Shadow</option><option value="off" selected>Off</option></select>
        <input name="stop" value="gardener, helper"><input name="reorder" value=""><button type="submit">Save</button></form></section></body>`,
    url: "https://intelligence.test/queue",
  });
  sent = [];
  status = 200;
  saved = 0;
  said = "the greenhouse is down";
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    sent.push({ method: init.method ?? "", url, body: JSON.parse(String(init.body)) });
    return new Response(`{"message":"no"}`, { status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;
  mountMergeQueue(
    document,
    () => void saved++,
    () => said,
  );
});

afterEach(async () => {
  globalThis.fetch = realFetch;
  await dom.cleanup();
});

async function press(selector: string): Promise<HTMLButtonElement> {
  const button = document.querySelector(selector) as HTMLButtonElement;
  button.dispatchEvent(new MouseEvent("click", { bubbles: true }));
  await new Promise((r) => setTimeout(r, 5));
  return button;
}

test("each button calls its own route", async () => {
  await press('[data-act="stop"]');
  await press('[data-act="first"]');
  await press('[data-act="remove"]');
  await press('[data-act="undo"]');
  expect(sent).toEqual([
    { method: "POST", url: "/api/queue/stop", body: { repo: "github.com/acme/app", why: "the greenhouse is down" } },
    { method: "POST", url: `/api/queue/items/${RUN}/prioritize`, body: {} },
    { method: "POST", url: `/api/queue/items/${RUN}/remove`, body: { why: "the greenhouse is down" } },
    { method: "POST", url: "/api/queue/items/gone/remove", body: { undo: true } },
  ]);
  expect(saved).toBe(4);
});

test("a question that is not answered sends nothing", async () => {
  said = null;
  await press('[data-act="stop"]');
  await press('[data-act="remove"]');
  expect(sent).toEqual([]);
});

test("saving mode leaves both bot grants alone", async () => {
  document.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  await new Promise((r) => setTimeout(r, 5));
  expect(sent).toEqual([
    { method: "POST", url: "/api/queue/settings", body: { repo: "github.com/acme/app", mode: "off" } },
  ]);
  expect(parseNames(" ")).toEqual([]);
});

test("an edited role is bound to the displayed bot", async () => {
  (document.querySelector('[name="reorder"]') as HTMLInputElement).value = "helper";
  document.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  await new Promise((r) => setTimeout(r, 5));
  expect(sent[0]?.body).toEqual({ repo: "github.com/acme/app", mode: "off", reorderBotSlugs: ["helper"], botIds: { helper: "bot-1" } });
});

test("a refusal is said, and the button works again", async () => {
  status = 403;
  const button = await press('[data-act="first"]');
  expect(saved).toBe(0);
  expect(document.querySelector("#queue-progress")?.textContent).toContain("Not saved: ");
  expect(button.disabled).toBe(false);
});

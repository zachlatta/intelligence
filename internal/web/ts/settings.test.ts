import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { mountLimit, parseCount, parseUSD } from "./lib/spendlimits.ts";

const FORM = `<body><form data-limit="monthly">
  <input name="usd" value="10.00"><button type="submit">Save</button>
  <button type="button" data-act="clear">Use the server's value</button>
  <div class="limit-confirm" hidden><p data-confirm-text></p>
    <button type="button" data-act="confirm">Yes</button><button type="button" data-act="cancel">Keep</button></div>
  <p class="progress"></p></form></body>`;

let dom: DomEnv;
let form: HTMLFormElement;
let sent: { method: string; url: string; body: unknown }[];
let answers: { status: number; body: unknown }[];
let saved: number;
const realFetch = globalThis.fetch;

beforeEach(() => {
  dom = installDom({ html: FORM, url: "https://intelligence.test/settings" });
  sent = [];
  answers = [];
  saved = 0;
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    sent.push({ method: init.method ?? "", url, body: JSON.parse(String(init.body)) });
    const a = answers.shift() ?? { status: 200, body: {} };
    return new Response(JSON.stringify(a.body), { status: a.status, headers: { "Content-Type": "application/json" } });
  }) as unknown as typeof fetch;
  form = document.querySelector("form") as HTMLFormElement;
  mountLimit(form, () => void saved++);
});

afterEach(async () => {
  globalThis.fetch = realFetch;
  await dom.cleanup();
});

const el = <T extends HTMLElement>(sel: string): T => form.querySelector<T>(sel) as T;
const settle = (): Promise<void> => new Promise((r) => setTimeout(r, 5));

async function save(value: string): Promise<void> {
  el<HTMLInputElement>("input").value = value;
  form.dispatchEvent(new Event("submit", { cancelable: true, bubbles: true }));
  await settle();
}

async function click(act: string): Promise<void> {
  el(`[data-act="${act}"]`).dispatchEvent(new MouseEvent("click", { bubbles: true }));
  await settle();
}

describe("spend limits in Settings", () => {
  test("reads dollars strictly: a mistyped amount is an error, never the server's value", () => {
    expect(parseUSD("25")).toBe(25);
    expect(parseUSD(" $1,250.50 ")).toBe(1250.5);
    expect(parseUSD(".50")).toBe(0.5);
    expect(parseUSD("  ")).toBeNull();
    for (const bad of ["0", "0.00", "-5", "abc", "1e3", "NaN", "Infinity", "10,50", "1.234", "5 dollars", "$"]) {
      expect(typeof parseUSD(bad)).toBe("string");
    }
  });

  test("saves an amount, and an empty field or the button for the server's value", async () => {
    await save("25");
    await save("");
    await click("clear");
    expect(sent).toEqual([
      { method: "PUT", url: "/api/devbox/spend-limits/monthly", body: { usd: 25 } },
      { method: "PUT", url: "/api/devbox/spend-limits/monthly", body: { usd: null } },
      { method: "PUT", url: "/api/devbox/spend-limits/monthly", body: { usd: null } },
    ]);
    expect(saved).toBe(3);
  });

  test("a bad amount says so and sends nothing", async () => {
    await save("ten");
    expect(sent).toEqual([]);
    expect(el(".progress").textContent).toContain("dollars");
  });

  test("a large raise asks once more, and only then saves the amount it asked about", async () => {
    const ask = { status: 409, body: { error: "confirm", confirmNeeded: true, fromUsd: 10, toUsd: 1000 } };
    answers = [ask, ask];
    await save("1000");
    expect(saved).toBe(0);
    expect(el(".limit-confirm").hidden).toBe(false);
    expect(el("[data-confirm-text]").textContent).toContain("from $10.00 to $1,000.00");
    await click("cancel");
    expect(el(".limit-confirm").hidden).toBe(true);
    expect(el<HTMLInputElement>("input").value).toBe("10.00");
    expect(sent).toHaveLength(1);

    await save("1000");
    await click("confirm");
    expect(sent.at(-1)?.body).toEqual({ usd: 1000, confirm: true });
    expect(saved).toBe(1);
  });

  test("editing the amount takes the question back", async () => {
    answers = [{ status: 409, body: { error: "confirm", confirmNeeded: true, fromUsd: 10, toUsd: 1000 } }];
    await save("1000");
    el("input").dispatchEvent(new Event("input", { bubbles: true }));
    expect(el(".limit-confirm").hidden).toBe(true);
    await click("confirm");
    expect(sent).toHaveLength(1);
  });

  test("a refusal shows why and lets the person try again", async () => {
    answers = [{ status: 403, body: { error: "change this from a page of this site" } }];
    await save("20");
    expect(el(".progress").textContent).toContain("change this from a page of this site");
    expect(el<HTMLButtonElement>("button[type=submit]").disabled).toBe(false);
    expect(saved).toBe(0);
  });
});

describe("max devboxes at once in Settings", () => {
  beforeEach(() => {
    form.outerHTML = form.outerHTML.replace('data-limit="monthly"', 'data-limit="active"').replace('name="usd" value="10.00"', 'name="count" value="1"');
    form = document.querySelector("form") as HTMLFormElement;
    mountLimit(form, () => void saved++);
  });

  test("reads a whole number strictly", () => {
    expect(parseCount(" 3 ")).toBe(3);
    expect(parseCount("")).toBeNull();
    for (const bad of ["0", "-1", "1.5", "2.0", "1e1", "three", "$3", "1,000", "NaN"]) {
      expect(typeof parseCount(bad)).toBe("string");
    }
  });

  test("saves a count, or none for the server's", async () => {
    await save("3");
    await click("clear");
    expect(sent).toEqual([
      { method: "PUT", url: "/api/devbox/max-active", body: { count: 3 } },
      { method: "PUT", url: "/api/devbox/max-active", body: { count: null } },
    ]);
    expect(saved).toBe(2);
  });

  test("a bad count says so and sends nothing", async () => {
    await save("2.5");
    expect(sent).toEqual([]);
    expect(el(".progress").textContent).toContain("whole number");
  });

  test("a large raise asks once more in devboxes, not dollars", async () => {
    answers = [{ status: 409, body: { error: "confirm", confirmNeeded: true, from: 1, to: 10 } }];
    await save("10");
    expect(saved).toBe(0);
    expect(el("[data-confirm-text]").textContent).toContain("from 1 to 10 devboxes at once");
    await click("confirm");
    expect(sent.at(-1)?.body).toEqual({ count: 10, confirm: true });
    expect(saved).toBe(1);
  });
});

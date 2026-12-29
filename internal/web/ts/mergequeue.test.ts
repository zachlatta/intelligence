import { afterEach, beforeEach, expect, test } from "bun:test";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { mountMergeQueue, parseNames } from "./lib/mergequeue.ts";

const RUN = "00000001-0000-4000-8000-000000000000";
let dom: DomEnv;
let sent: { method: string; url: string; body: unknown }[];
let status: number;
let answer: unknown;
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
      <section data-queue-settings="github.com/acme/app"><form>
        <input name="stop" value="gardener, helper"><input name="reorder" value=""><button type="submit">Save</button></form></section>
      <section data-queue-hosts="github.com/acme/app"><form><fieldset data-hosts><input name="release" value="builder"><input name="runs" value="runner-1"></fieldset>
        <fieldset data-hosts><input name="release" value=""><input name="runs" value=""></fieldset><button type="submit">Save hosts</button></form><p data-result></p></section>
      <div data-resolve="train-1"><button data-act="resolve">Resolve</button><p data-result></p></div>
      <div data-clear="lease-1" data-repo="github.com/acme/app" data-tip="tip-1"><form><input name="why"><button type="submit">Clear</button></form><p data-result></p></div>
      <section data-queue-mode="github.com/acme/app"><button data-act="mode-off">Off</button><button data-act="mode-shadow">Shadow</button>
        <button data-act="mode-land" aria-expanded="false">Land</button>
        <div data-land-panel hidden><form data-binding="binding-1"><input name="password" type="password"><button type="submit">Turn on</button></form></div>
        <p data-result></p><button data-act="check-login">Check</button></section></body>`,
    url: "https://intelligence.test/queue",
  });
  sent = [];
  status = 200;
  answer = { message: "no" };
  saved = 0;
  said = "the greenhouse is down";
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    sent.push({ method: init.method ?? "", url, body: JSON.parse(String(init.body)) });
    return new Response(JSON.stringify(answer), { status, headers: { "Content-Type": "application/json" } });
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

async function submit(selector: string): Promise<void> {
  document.querySelector(selector)!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  await new Promise((r) => setTimeout(r, 5));
}

const SETTINGS = "[data-queue-settings] form";
const HOSTS = "[data-queue-hosts] form";
const CONFIRM = "[data-land-panel] form";
const modeSays = (): string | null | undefined => document.querySelector("[data-queue-mode] [data-result]")?.textContent;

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

test("off and shadow take one click, no password, and leave both bot grants alone", async () => {
  await press('[data-act="mode-off"]');
  await press('[data-act="mode-shadow"]');
  expect(sent).toEqual([
    { method: "POST", url: "/api/queue/settings", body: { repo: "github.com/acme/app", mode: "off" } },
    { method: "POST", url: "/api/queue/settings", body: { repo: "github.com/acme/app", mode: "shadow" } },
  ]);
  expect(saved).toBe(2);
});

test("saving names that did not change sends nothing", async () => {
  await submit(SETTINGS);
  expect(sent).toEqual([]);
  expect(document.querySelector("#queue-progress")?.textContent).toBe("Nothing changed.");
  expect(parseNames(" ")).toEqual([]);
});

test("land opens the confirmation, and only the typed password sends it", async () => {
  const panel = document.querySelector("[data-land-panel]") as HTMLElement;
  const password = document.querySelector('[name="password"]') as HTMLInputElement;
  const land = await press('[data-act="mode-land"]');
  expect(panel.hidden).toBe(false);
  expect(land.getAttribute("aria-expanded")).toBe("true");
  await submit(CONFIRM);
  expect(sent).toEqual([]);
  expect(modeSays()).toBe("Type your password.");
  password.value = " pass word ";
  await submit(CONFIRM);
  expect(sent).toEqual([
    { method: "POST", url: "/api/queue/settings", body: { repo: "github.com/acme/app", mode: "land", password: " pass word ", landBinding: "binding-1" } },
  ]);
  expect(password.value).toBe("");
  expect(saved).toBe(1);
});

for (const [code, words] of [
  [403, "The password was not accepted."],
  [429, "Too many tries. Wait 15 minutes."],
  [409, "The release setup changed. Reload the page."],
  [409, "Check the release login first."],
] as const) {
  test(`a refused confirmation says "${words}" beside it, and can be tried again`, async () => {
    status = code;
    answer = { error: words };
    const password = document.querySelector('[name="password"]') as HTMLInputElement;
    password.value = "wrong";
    await submit(CONFIRM);
    expect(modeSays()).toBe(words);
    expect(password.value).toBe("");
    expect((document.querySelector(`${CONFIRM} button`) as HTMLButtonElement).disabled).toBe(false);
    expect(saved).toBe(0);
  });
}

test("the login check says the broker's reason, and draws the page again", async () => {
  answer = { ok: false, code: "too_wide", reason: "The release App has more permissions than it needs." };
  await press('[data-act="check-login"]');
  expect(sent).toEqual([{ method: "POST", url: "/api/queue/check-login", body: { repo: "github.com/acme/app" } }]);
  expect(modeSays()).toBe("The release App has more permissions than it needs.");
  expect(saved).toBe(1);
});

test("resolving a stuck release names it alone, and says a refusal beside it", async () => {
  status = 409;
  answer = { error: "The push may still be under way." };
  const button = await press('[data-act="resolve"]');
  expect(sent).toEqual([{ method: "POST", url: "/api/queue/trains/train-1/resolve", body: {} }]);
  expect(document.querySelector("[data-resolve] [data-result]")?.textContent).toBe("The push may still be under way.");
  expect(button.disabled).toBe(false);
  expect(saved).toBe(0);
});

const CLEAR = "[data-clear] form";
const clearSays = (): string | null | undefined => document.querySelector("[data-clear] [data-result]")?.textContent;

test("clearing a stopped release needs a reason, and sends the lease and the tip that the page showed", async () => {
  await submit(CLEAR);
  expect(sent).toEqual([]);
  expect(clearSays()).toBe("Write why it can be cleared.");
  (document.querySelector('[name="why"]') as HTMLInputElement).value = " the job passed on a second run ";
  await submit(CLEAR);
  await submit(CLEAR); // a second press while the page is drawn again
  const body = { repo: "github.com/acme/app", resolveLease: "lease-1", observedTip: "tip-1", sendersDrained: true, resolution: "the job passed on a second run" };
  expect(sent).toEqual([{ method: "POST", url: "/api/queue/settings", body }]);
  expect(saved).toBe(1);
});

test("a refusal to clear is said beside it, and the reason stays", async () => {
  status = 409;
  answer = { error: "The branch moved since you looked at it. Nothing was changed. Reload the page." };
  const why = document.querySelector('[name="why"]') as HTMLInputElement;
  why.value = "it is fine";
  await submit(CLEAR);
  expect(clearSays()).toBe("The branch moved since you looked at it. Nothing was changed. Reload the page.");
  expect(why.value).toBe("it is fine");
  expect((document.querySelector(`${CLEAR} button`) as HTMLButtonElement).disabled).toBe(false);
  expect(saved).toBe(0);
});

test("an edited role is bound to the displayed bot, and names no mode", async () => {
  (document.querySelector('[name="reorder"]') as HTMLInputElement).value = "helper";
  await submit(SETTINGS);
  expect(sent[0]?.body).toEqual({ repo: "github.com/acme/app", reorderBotSlugs: ["helper"], botIds: { helper: "bot-1" } });
});

test("a refusal is said, and the button works again", async () => {
  status = 403;
  const button = await press('[data-act="first"]');
  expect(saved).toBe(0);
  expect(document.querySelector("#queue-progress")?.textContent).toContain("Not saved: ");
  expect(button.disabled).toBe(false);
});

const hostsSay = (): string | null | undefined => document.querySelector("[data-queue-hosts] [data-result]")?.textContent;
const hostField = (row: number, name: string): HTMLInputElement =>
  document.querySelectorAll("[data-hosts]")[row]!.querySelector(`[name="${name}"]`) as HTMLInputElement;

test("the hosts a release host may test for are saved whole, and name no mode", async () => {
  await submit(HOSTS);
  expect(sent).toEqual([]);
  expect(hostsSay()).toBe("Nothing changed.");
  hostField(0, "runs").value = "runner-1, runner-2";
  hostField(1, "release").value = " second ";
  hostField(1, "runs").value = "runner-3";
  await submit(HOSTS);
  expect(sent).toEqual([
    {
      method: "POST",
      url: "/api/queue/settings",
      body: { repo: "github.com/acme/app", unwalledHostAllowlist: { builder: ["runner-1", "runner-2"], second: ["runner-3"] } },
    },
  ]);
  expect(saved).toBe(1);
});

test("emptying the last row clears the list", async () => {
  hostField(0, "runs").value = "";
  await submit(HOSTS);
  expect(sent[0]?.body).toEqual({ repo: "github.com/acme/app", unwalledHostAllowlist: {} });
});

test("run hosts without a release host are not dropped silently", async () => {
  hostField(1, "runs").value = "runner-3";
  await submit(HOSTS);
  expect(sent).toEqual([]);
  expect(hostsSay()).toBe("Name the release host that may test runs from runner-3.");
});

test("a refused host list says why beside it", async () => {
  status = 400;
  answer = { message: "invalid host name" };
  hostField(0, "runs").value = "-";
  await submit(HOSTS);
  expect(hostsSay()).toBe("invalid host name");
  expect(saved).toBe(0);
});

test("closing the confirmation forgets the password", async () => {
  const password = document.querySelector('[name="password"]') as HTMLInputElement;
  await press('[data-act="mode-land"]');
  password.value = "typed";
  const land = await press('[data-act="mode-land"]');
  expect(password.value).toBe("");
  expect(land.getAttribute("aria-expanded")).toBe("false");
  expect(sent).toEqual([]);
});

test("container release login check accepts GitHubRepoCheck JSON and refreshes the page", async () => {
  answer = { ok: true, branch: "main", app_id: "123456", permissions: { contents: "write", metadata: "read" } };
  await press('[data-act="check-login"]');
  expect(sent).toEqual([{ method: "POST", url: "/api/queue/check-login", body: { repo: "github.com/acme/app" } }]);
  expect(modeSays()).toBe("The release login has what it needs.");
  expect(saved).toBe(1);
});

test("confirming with an empty binding refuses locally without posting", async () => {
  const form = document.querySelector(CONFIRM) as HTMLFormElement;
  form.dataset.binding = "";
  const password = document.querySelector('[name="password"]') as HTMLInputElement;
  password.value = "secret";
  await submit(CONFIRM);
  expect(sent).toEqual([]);
  expect(modeSays()).toBe("The release setup is not ready. Reload the page.");
  expect(password.value).toBe("");
});

test("rules error panel opens without a confirmation form and posts nothing", async () => {
  const panel = document.querySelector("[data-land-panel]") as HTMLElement;
  panel.innerHTML = `<p class="banner" data-rules-error>Could not seal .intelligence/release.json: invalid JSON</p>`;
  const land = await press('[data-act="mode-land"]');
  expect(panel.hidden).toBe(false);
  expect(land.getAttribute("aria-expanded")).toBe("true");
  expect(panel.querySelector("form")).toBeNull();
  expect(sent).toEqual([]);
});

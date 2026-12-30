import { afterEach, beforeEach, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotStreamCard } from "./api/types.gen.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { PDWCard } from "./bots_next/pdw_card.tsx";
import { callPDW } from "./lib/pdw_session.ts";
import { installDom, type DomEnv } from "./testutil/dom.ts";

// A PDW request's card: what it shows, and that what PDW answers goes to its own frame and nowhere else.

const TOKENS = "pdw-review:tokens";
const FRAME_URL = "https://pdw.example.com/mutation-review/frame/req_1?for=example-frame";
const card = (id: string): BotStreamCard => ({ id: `card-${id}`, server: "pdw", resourceUri: "ui://pdw/mutation-review", appUrl: "/api/bots/mcp/resource?server=pdw&uri=ui%3A%2F%2Fpdw%2Fmutation-review", structuredContent: { request_id: id } });

let n = 0;
let PDW = "";
let dom: DomEnv;
let root: Root;
let at: HTMLElement;
let asked: { method: string; params: Record<string, unknown> }[];
let answer: (method: string) => Response | Promise<Response>;
const realFetch = globalThis.fetch;
const result = (r: unknown): Response => new Response(JSON.stringify({ jsonrpc: "2.0", id: 1, result: r }));
const settle = async (): Promise<void> => { for (let i = 0; i < 5; i++) await new Promise((r) => setTimeout(r, 1)); flushSync(() => {}); };

beforeEach(() => {
  PDW = `https://pdw${++n}.example.com`; // a page keeps the app's HTML by its origin
  dom = installDom({ url: "https://example.com/bots/chief", html: `<head><meta http-equiv="Content-Security-Policy" content="connect-src 'self' ${PDW}; frame-src 'self'"></head><body></body>` });
  Object.defineProperty(navigator, "locks", { configurable: true, value: { request: async (_: string, _o: LockOptions, f: () => unknown) => f() } });
  asked = [];
  answer = (method) => result(method === "resources/read" ? { contents: [{ text: "<p>PDW's app</p>" }] } : { structuredContent: { request_id: "req_1", frame_url: FRAME_URL } });
  globalThis.fetch = (async (_url: string, init: RequestInit) => {
    const { method, params } = JSON.parse(String(init.body)) as (typeof asked)[number];
    asked.push({ method, params });
    return answer(method);
  }) as unknown as typeof fetch;
  at = document.createElement("div");
  document.body.append(at);
  root = createRoot(at);
});
afterEach(async () => {
  flushSync(() => root.unmount());
  globalThis.fetch = realFetch;
  await dom.cleanup();
});

const signIn = (): void => localStorage.setItem(TOKENS, JSON.stringify({ origin: PDW, access: "a", refresh: "r", sent: 0, epoch: localStorage.getItem("pdw-review:epoch") ?? "" }));
const show = (...ids: string[]): void => flushSync(() => root.render(<>{ids.map((id) => <PDWCard key={id} card={card(id)} origin={PDW} />)}</>));

/** win gives the card's frame a window that keeps what it is sent. */
function win(id: string): { heard: Record<string, unknown>[]; say: (data: unknown, from?: unknown) => Promise<void>; frame: HTMLIFrameElement } {
  const frame = at.querySelector<HTMLIFrameElement>(`[data-pdw-card="${id}"] iframe`) as HTMLIFrameElement;
  const heard: Record<string, unknown>[] = [];
  const w = { postMessage: (m: Record<string, unknown>) => heard.push(m) };
  Object.defineProperty(frame, "contentWindow", { configurable: true, value: w });
  return { heard, frame, say: async (data, from = w) => {
    window.dispatchEvent(Object.assign(new Event("message"), { source: from, origin: "null", data }));
    await settle();
  } };
}
const status = (request: string, name = "mutation_review_status"): unknown => ({ jsonrpc: "2.0", id: 7, method: "tools/call", params: { name, arguments: { request_id: request } } });
const buttons = (): (string | null)[] => [...at.querySelectorAll("button")].map((b) => b.textContent);
const links = (): (string | null)[] => [...at.querySelectorAll("a")].map((a) => a.getAttribute("href"));

test("signed out it is the link and one button, and PDW is not asked", () => {
  show("req_1");
  expect([links(), buttons(), at.querySelectorAll("iframe").length, asked.length]).toEqual([[`${PDW}/mutation-review/requests/req_1`], ["Sign in to PDW to review here"], 0, 0]);
});

test("signed in it is PDW's app, in a frame without this origin, and another window's sign-in shows it too", async () => {
  show("req_1");
  signIn();
  flushSync(() => void window.dispatchEvent(Object.assign(new Event("storage"), { key: TOKENS })));
  const w = win("req_1");
  expect(w.frame.getAttribute("sandbox")).toBe("allow-scripts allow-forms");
  await w.say({ jsonrpc: "2.0", method: "intelligence/frame-ready", params: {} });
  expect(w.heard).toEqual([{ jsonrpc: "2.0", method: "intelligence/app-html", params: { html: "<p>PDW's app</p>" } }]);
  expect([buttons(), links()]).toEqual([[], []]);
  await w.say({ jsonrpc: "2.0", method: "ui/notifications/initialized" });
  const last = w.heard.at(-1) as { method: string; params: { structuredContent: unknown } };
  expect([last.method, last.params.structuredContent]).toEqual(["ui/notifications/tool-result", { request_id: "req_1", status: "pending_review" }]);
});

test("a status goes to the frame that asked for its own request, and nowhere else in the page", async () => {
  signIn();
  show("req_1", "req_2");
  const [one, two] = [win("req_1"), win("req_2")];
  await one.say(status("req_1"));
  expect(one.heard).toEqual([{ jsonrpc: "2.0", id: 7, result: { structuredContent: { request_id: "req_1", frame_url: FRAME_URL } } }]);
  expect(two.heard).toEqual([]);
  expect(asked).toEqual([{ method: "tools/call", params: { name: "mutation_review_status", arguments: { request_id: "req_1" } } }]);
  const kept = document.documentElement.outerHTML + JSON.stringify([Object.entries(localStorage), Object.entries(sessionStorage)]);
  expect(kept).not.toContain("example-frame");
});

test("another request, another tool or another window gets nothing", async () => {
  signIn();
  show("req_1", "req_2");
  const [one, two] = [win("req_1"), win("req_2")];
  await one.say(status("req_2"));
  await one.say(status("req_1", "propose_mutation"));
  await one.say({ jsonrpc: "2.0", id: 8, method: "resources/read", params: { uri: "ui://pdw/mutation-review" } });
  expect(one.heard.map((m) => "error" in m)).toEqual([true, true, true]);
  await one.say(status("req_1"), {}); // some other frame of the page
  await one.say(status("req_1"), window);
  expect([one.heard.length, two.heard.length, asked.length]).toEqual([3, 0, 0]);
});

test("a card taken away while PDW is asked sends the answer to nobody", async () => {
  signIn();
  let come: (r: Response) => void = () => {};
  answer = () => new Promise((r) => { come = r; });
  show("req_1");
  const w = win("req_1");
  await w.say(status("req_1"));
  expect(asked.length).toBe(1);
  show();
  w.heard.length = 0;
  come(result({ structuredContent: { frame_url: FRAME_URL } }));
  await settle();
  expect(w.heard).toEqual([]);
});

test("while PDW is down it is the link and one button, and it comes back by itself", async () => {
  signIn();
  answer = () => { throw new TypeError("Failed to fetch"); };
  show("req_1");
  await win("req_1").say({ jsonrpc: "2.0", method: "intelligence/frame-ready", params: {} });
  expect([links(), buttons(), at.textContent?.includes("PDW cannot be reached.")]).toEqual([[`${PDW}/mutation-review/requests/req_1`], ["Sign in to PDW to review here"], true]);
  answer = () => result({ contents: [{ text: "<p>PDW's app</p>" }] });
  flushSync(() => void window.dispatchEvent(new Event("online")));
  await win("req_1").say({ jsonrpc: "2.0", method: "intelligence/frame-ready", params: {} });
  expect([links(), buttons()]).toEqual([[], []]);
});

test("a sign-in that ended leaves one button and no further question", async () => {
  signIn();
  answer = () => new Response("{}", { status: 401 });
  const real = globalThis.fetch;
  let renewals = 0;
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    if (!url.endsWith("/oauth/token")) return real(url, init);
    renewals++;
    return new Response(JSON.stringify({ error: "invalid_grant" }), { status: 400 });
  }) as unknown as typeof fetch;
  show("req_1", "req_2");
  const w = win("req_1");
  await w.say(status("req_1"));
  await settle();
  expect([renewals, at.querySelectorAll("iframe").length, buttons().length]).toEqual([1, 0, 2]); // one button on each card
});

test("a page kept from before the setting was on has no strict policy, so it shows only the link", () => {
  signIn();
  document.querySelector("meta")?.setAttribute("content", "frame-src 'self'");
  show("req_1");
  expect([links().length, buttons(), at.querySelectorAll("iframe").length]).toEqual([1, [], 0]);
});

test("a card that names no request, or another app, shows nothing", () => {
  signIn();
  flushSync(() => root.render(<>
    <PDWCard card={card("../evil")} origin={PDW} />
    <PDWCard card={{ ...card("req_1"), resourceUri: "ui://pdw/other" }} origin={PDW} />
    <PDWCard card={{ ...card("req_1"), structuredContent: undefined }} origin={PDW} />
  </>));
  expect(at.innerHTML).toBe("");
});

test("the app drops a sign-in when this account does not review PDW's requests here", () => {
  const none: KeyValue = { read: () => null, write: () => {}, keys: () => [] };
  const boot = { version: "v", account: "1", roster: { bots: [] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 };
  const begin = (more: object, deps: object = {}): string | null => {
    signIn();
    new Engine({ boot: { ...boot, ...more }, local: none, session: none, ...deps } as ConstructorParameters<typeof Engine>[0]);
    return localStorage.getItem(TOKENS);
  };
  expect(begin({ pdwReview: PDW })).not.toBeNull();
  expect(begin({ account: "" })).not.toBeNull(); // the page kept on the device knows nothing yet
  expect(begin({})).toBeNull();
});

test("the setting going off, or another account opening the app, while PDW is asked: the answer signs nobody in", async () => {
  const none: KeyValue = { read: () => null, write: () => {}, keys: () => [] };
  for (const [status, body] of [[200, { access_token: "a2", refresh_token: "r2" }], [503, { error: "temporarily_unavailable" }], [403, {}]] as const) {
    signIn();
    globalThis.fetch = (async (url: string) => {
      if (!url.endsWith("/oauth/token")) return new Response("{}", { status: 401 });
      new Engine({ boot: { version: "v", account: "2", roster: { bots: [] }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local: none, session: none });
      return new Response(JSON.stringify(body), { status });
    }) as unknown as typeof fetch;
    await callPDW(PDW, "tools/list", {}).catch(() => {});
    expect(localStorage.getItem(TOKENS)).toBeNull();
  }
});

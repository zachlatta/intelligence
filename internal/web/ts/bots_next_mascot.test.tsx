import { afterEach, beforeEach, expect, test } from "bun:test";
import { createElement, type ReactElement } from "react";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow } from "./api/types.gen.ts";
import { sharesCheckout } from "./bots/logic.ts";
import { Engine } from "./bots_next/engine.ts";
import { lookOf, SHAPE_NAMES } from "./bots_next/mascot_shapes.ts";
import { BotMascot } from "./bots_next/mascot.tsx";
import { EditBot, NewBot } from "./bots_next/studio.tsx";
import { Avatar, EngineContext } from "./bots_next/ui.tsx";
import { resetQueriesForTest } from "./bots_next/workspace_data.ts";
import { installDom } from "./testutil/dom.ts";

let dom: ReturnType<typeof installDom>;
let root: Root;
let host: HTMLElement;
const realFetch = globalThis.fetch;
const sent: [string, string, Record<string, unknown>][] = [];
let answer: { status: number; body: unknown } = { status: 200, body: {} };

const bot = (over: Partial<BotRosterRow> = {}): BotRosterRow => ({ id: "b1", slug: "fern", name: "Fern", avatar: "F", tone: 1, avatarShape: "", avatarColor: "", status: "active", archived: false,
  primary: false, label: "Idle", lastMessageRole: "", lastMessageAt: null, defaultThreadId: "th-1", ...over }) as BotRosterRow;
const settle = async (): Promise<void> => { for (let i = 0; i < 6; i++) await new Promise((r) => setTimeout(r, 0)); };

beforeEach(() => {
  resetQueriesForTest();
  dom = installDom({ html: "<main></main>", url: "https://intelligence.test/bots" });
  HTMLDialogElement.prototype.showModal ??= () => {};
  sent.length = 0;
  answer = { status: 200, body: {} };
  globalThis.fetch = (async (url: string, init: RequestInit) => {
    const body = JSON.parse(String(init.body)) as Record<string, unknown>;
    const json = (v: unknown, status = 200): Response => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
    if (url === "/api/sql") return json({ columns: [], rows: String(body["query"]).includes("FROM model_groups") ? [["g1", "Main group"]] : [] });
    sent.push([String(init.method), url, body]);
    return json(answer.body, answer.status);
  }) as unknown as typeof fetch;
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});
afterEach(async () => {
  flushSync(() => root.unmount());
  globalThis.fetch = realFetch;
  resetQueriesForTest();
  await dom.cleanup();
});

function show(node: ReactElement, bots: BotRosterRow[] = []): void {
  const none = { read: () => null, write: () => {}, keys: () => [] };
  const engine = new Engine({ boot: { version: "v", account: "1", roster: { bots }, needs: { items: [], total: 0, recent: 0 }, presets: [{ key: "blank", label: "Blank", template: "blank", emoji: "🤖", role: "" }], dictation: "", pingMs: 60_000 }, local: none, session: none });
  flushSync(() => root.render(createElement(EngineContext.Provider, { value: engine }, node)));
}
const hero = (): SVGElement => host.querySelector(".studio-hero svg")!;
const cta = (): HTMLButtonElement => host.querySelector("button[type=submit]")!;
const type = (el: HTMLInputElement | HTMLTextAreaElement, value: string): void => {
  const proto = el instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
  Object.getOwnPropertyDescriptor(proto, "value")!.set!.call(el, value);
  flushSync(() => el.dispatchEvent(new Event("input", { bubbles: true })));
};
const pick = (name: string, value: string): void => flushSync(() => { host.querySelector<HTMLInputElement>(`[name=${name}][value=${value}]`)!.click(); });
const submit = (): void => flushSync(() => { host.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })); });

test("a bot that chose no character has the one its slug gives, as on the server and in the Android app", () => {
  expect(lookOf({ slug: "alpha-bot" })).toEqual({ shape: "cloud", color: "coral" });
  expect(lookOf({ slug: "beta-bot" })).toEqual({ shape: "cloud", color: "earth" });
  expect(lookOf({ slug: "helper" })).toEqual({ shape: "drop", color: "amber" });
  expect(lookOf({ slug: "alpha-bot", primary: true })).toEqual({ shape: "orb", color: "white" });
  expect(lookOf({ slug: "alpha-bot", primary: true, avatarColor: "pink" })).toEqual({ shape: "orb", color: "pink" });
  expect(lookOf({ slug: "helper", avatarShape: "flake", avatarColor: "gone" })).toEqual({ shape: "flake", color: "amber" });
});

test("a character's eyes go with its mood, and only a large one has a sheen", () => {
  for (const shape of SHAPE_NAMES) {
    show(createElement(BotMascot, { look: { shape, color: "teal" }, size: 72 }));
    expect([host.querySelectorAll(".mascot-lid").length, host.querySelectorAll("linearGradient").length]).toEqual([2, 1]);
  }
  show(createElement(BotMascot, { look: { shape: "orb", color: "teal" }, size: 24, mood: "happy" }));
  expect([host.querySelectorAll(".mascot-lid").length, host.querySelectorAll(".mascot-gaze path").length, host.querySelectorAll("linearGradient").length]).toEqual([0, 2, 0]);
  show(createElement(BotMascot, { look: { shape: "orb", color: "teal" }, size: 24, mood: "paused", picked: true }));
  expect([host.querySelectorAll(".mascot-gaze rect").length, host.querySelectorAll(".mascot-ring").length]).toEqual([2, 1]);
});

test("an avatar thinks while its bot works, sleeps while it is paused, and is happy for a moment when it writes", async () => {
  const mood = (over: Partial<BotRosterRow>): string | null | undefined => {
    show(createElement(Avatar, { bot: bot(over) }));
    return host.querySelector("svg")?.getAttribute("data-mood");
  };
  expect([mood({}), mood({ label: "Running" }), mood({ status: "paused" }), mood({ archived: true })]).toEqual(["idle", "thinking", "paused", "paused"]);
  mood({ lastMessageRole: "bot", lastMessageAt: "2026-01-01T00:00:00Z" });
  await settle();
  mood({ lastMessageRole: "bot", lastMessageAt: "2026-01-01T00:01:00Z" });
  await settle();
  expect(host.querySelector("svg")?.getAttribute("data-mood")).toBe("happy");
  show(createElement(Avatar, { bot: bot({ primary: true }) }));
  expect([host.querySelector("svg")?.getAttribute("data-mascot"), host.textContent]).toEqual(["orb", "★"]);
});

test("an avatar stops being happy when the newest message is no longer its bot's", async () => {
  const mood = (over: Partial<BotRosterRow>): string | null | undefined => {
    show(createElement(Avatar, { bot: bot(over) }));
    return host.querySelector("svg")?.getAttribute("data-mood");
  };
  mood({ lastMessageRole: "bot", lastMessageAt: "2026-01-01T00:00:00Z" });
  await settle();
  mood({ lastMessageRole: "bot", lastMessageAt: "2026-01-01T00:01:00Z" });
  await settle();
  expect(host.querySelector("svg")?.getAttribute("data-mood")).toBe("happy");
  mood({ lastMessageRole: "user", lastMessageAt: "2026-01-01T00:01:01Z" }); // answered before the moment was over
  await settle();
  expect(host.querySelector("svg")?.getAttribute("data-mood")).toBe("idle");
});

test("New bot: a name is enough; what is picked shows at once and is sent", async () => {
  show(createElement(NewBot, { onClose: () => {} }));
  await settle();
  expect(host.querySelectorAll("[name=shape]").length).toBe(14);
  expect(host.querySelectorAll("[name=color]").length).toBe(11);
  expect(cta().disabled).toBe(true);
  type(host.querySelector<HTMLInputElement>("[name=name]")!, "Fern Keeper");
  expect(cta().disabled).toBe(false);
  const at = hero().getAttribute("data-mascot");
  pick("shape", "flower");
  pick("color", "pink");
  expect(at).not.toBe("flower");
  await settle();
  expect(["data-mascot", "data-color", "data-mood"].map((a) => hero().getAttribute(a))).toEqual(["flower", "pink", "happy"]);
  answer = { status: 409, body: { error: "taken" } };
  submit();
  expect([cta().getAttribute("aria-busy"), cta().textContent, host.querySelectorAll(".studio-spinner").length]).toEqual(["true", "Creating…", 1]);
  await settle();
  expect([host.querySelector("[role=alert]")?.textContent, cta().disabled]).toEqual(["taken", false]);
  const [method, url, body] = sent[0]!;
  expect([method, url]).toEqual(["POST", "/api/bots"]);
  const { slug, name, avatarShape, avatarColor, modelGroup, maxTurns, ownerMain, commsWakesEnabled } = body;
  expect({ slug, name, avatarShape, avatarColor, modelGroup, maxTurns, ownerMain, commsWakesEnabled }).toEqual({ slug: "fern-keeper", name: "Fern Keeper", avatarShape: "flower", avatarColor: "pink", modelGroup: "g1", maxTurns: 2, ownerMain: true, commsWakesEnabled: true });
});

test("New bot: the primary bot starts as the white orb, until another is picked", async () => {
  show(createElement(NewBot, { onClose: () => {} }));
  await settle();
  flushSync(() => host.querySelector<HTMLInputElement>("[name=primary]")!.click());
  expect([hero().getAttribute("data-mascot"), hero().getAttribute("data-color")]).toEqual(["orb", "white"]);
  pick("color", "teal");
  expect([hero().getAttribute("data-mascot"), hero().getAttribute("data-color")]).toEqual(["orb", "teal"]);
});

test("Edit Bot sends only what changed", async () => {
  let closed = 0;
  const now = { name: "Fern", emoji: "🌿", role: "Waters", modelGroup: "g1", bgModelGroup: "g1", runtime: "paseo", notifyPolicy: "all", quietStart: "22:00", quietEnd: "07:00", quietTz: "UTC", maxTurns: "3", primary: true, ownerMain: true };
  const open = (): void => show(createElement(EditBot, { key: closed, bot: bot({ avatarShape: "clover", avatarColor: "emerald" }), now, onClose: () => { closed++; } })); // a new form each time
  open();
  await settle();
  expect([hero().getAttribute("data-mascot"), hero().getAttribute("data-color")]).toEqual(["clover", "emerald"]);
  submit();
  await settle();
  expect([closed, sent.length]).toEqual([1, 0]); // nothing changed: nothing is sent
  open();
  await settle();
  type(host.querySelector<HTMLInputElement>("[name=name]")!, "Fern II");
  type(host.querySelector<HTMLTextAreaElement>("[name=role]")!, "Waters the ferns");
  pick("shape", "hex");
  submit();
  await settle();
  expect(sent).toEqual([["PUT", "/api/bots/b1", { name: "Fern II", role: "Waters the ferns", avatarShape: "hex" }]]);
  expect(closed).toBe(2);
});

test("a bot whose turns share a checkout is not asked for a main chat apart from its work", () => {
  expect([sharesCheckout({ runtime: "paseo", repo: "/srv/app" }), sharesCheckout({ runtime: "", repoUrl: "github.com/example/app" }), sharesCheckout({ runtime: "container", repo: "/srv/app" }), sharesCheckout({ runtime: "paseo", repo: " " })]).toEqual([true, true, false, false]);
});

import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { flushSync } from "react-dom";
import { createRoot, type Root } from "react-dom/client";
import type { BotRosterRow, BotStreamCard, BotStreamMessage, BotStreamPost, BotStreamState, BotStreamStop, BotStreamTurn } from "./api/types.gen.ts";
import { ChatPane } from "./bots_next/chat.tsx";
import { applyEvent, chatItems, emptyThread, quickReplies, type OutMessage, type ThreadState } from "./bots_next/chatstate.ts";
import { Engine } from "./bots_next/engine.ts";
import type { KeyValue } from "./bots_next/memory.ts";
import { OfflineCache } from "./bots_next/offline_cache.ts";
import { splitFiles, withFiles } from "./bots_next/outbox.ts";
import { EngineContext } from "./bots_next/ui.tsx";
import { installDom, type DomEnv } from "./testutil/dom.ts";
import { FakeEventSource } from "./testutil/eventsource.ts";

// A question's quick replies, the reader's messages that wait, and the mark of a turn they stopped.

const TH = "th-chief";
const msg = (id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage =>
  ({ id, threadId: TH, role: "bot", originClass: "bot", body: `Words ${id}`, html: `<p>Words ${id}</p>`, turnId: "", createdAt: `2024-01-02T10:0${id}:00Z`, ...over }) as BotStreamMessage;
const mine = (id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage => msg(id, { role: "user", originClass: "owner", fromOwner: true, ...over });
const turn = (id: string, status: string, over: Partial<BotStreamTurn> = {}): BotStreamTurn =>
  ({ id, kind: "message", status, agentId: "", agentUrl: "", error: "", startedAt: status === "queued" ? null : "2024-01-02T10:01:30Z", createdAt: "2024-01-02T10:01:00Z", ...over }) as BotStreamTurn;
const stop = (turnId: string, messageId: number, over: Partial<BotStreamStop> = {}): BotStreamStop => ({ turnId, messageId, began: true, at: "2024-01-02T10:02:30Z", ...over });
const state = (over: Partial<BotStreamState> = {}): BotStreamState => ({ status: "active", goals: [], workingThreads: [], ...over }) as unknown as BotStreamState;
const thread = (messages: BotStreamMessage[], over: Partial<ThreadState> = {}): ThreadState =>
  ({ ...emptyThread(), ready: true, messages, firstId: messages[0]?.id ?? 0, lastId: messages.at(-1)?.id ?? 0, ...over });
const asks = (id: number, over: Partial<BotStreamMessage> = {}): BotStreamMessage => msg(id, { choices: ["Tonight", "Tomorrow"], ...over });

function memory(): KeyValue {
  const data = new Map<string, string>();
  return {
    read: <T,>(k: string) => (data.has(k) ? (JSON.parse(data.get(k) ?? "") as T) : null),
    write: (k, v) => void (v === null ? data.delete(k) : data.set(k, JSON.stringify(v))),
    keys: (prefix) => [...data.keys()].filter((k) => k.startsWith(prefix)),
  };
}

describe("quick replies", () => {
  const offered = (t: ThreadState, out: Partial<OutMessage>[] = []): string[] => quickReplies(t, out as OutMessage[])?.choices ?? [];
  test("are the newest question's, until anything comes after it", () => {
    const yes = ["Tonight", "Tomorrow"];
    expect(offered(thread([mine(1), asks(2)]))).toEqual(yes);
    expect(offered(thread([asks(2), msg(3, { betweenBots: true })]))).toEqual(yes); // no word to the reader
    expect(offered(thread([asks(2), msg(3, { role: "system", originClass: "system" })]))).toEqual(yes); // the server's, which answers nothing
    expect(offered(thread([asks(2), mine(3)]))).toEqual([]);
    expect(offered(thread([asks(2), msg(3)]))).toEqual([]);
    expect(offered(thread([asks(2)]), [{ threadId: TH }])).toEqual([]);
    expect(offered(thread([asks(2)]), [{ threadId: "another" }])).toEqual(yes);
    expect(offered(thread([asks(2)], { ready: false, updating: true }))).toEqual([]); // a saved copy: answered already, perhaps
    expect(offered(thread([asks(2)], { windowed: true }))).toEqual([]);
  });
  test("never stand beside an approval", () => {
    const post = (over: Partial<BotStreamPost>): BotStreamPost => ({ id: "p", reason: "decision", status: "posted", title: "When?", about: [], ...over }) as BotStreamPost;
    expect(offered(thread([asks(2, { cards: [{ id: "c" } as BotStreamCard] })]))).toEqual([]);
    const linked = { id: "pdw-2-req_1" } as BotStreamCard; // only shown beside the message, for a link in it
    expect(offered(thread([asks(2, { cards: [linked] })]))).toHaveLength(2);
    expect(offered(thread([asks(2, { cards: [linked] }), msg(3, { role: "system", originClass: "system" })]))).toHaveLength(2); // and a line of the server's after it
    expect(offered(thread([asks(2, { cards: [linked, { id: "c" } as BotStreamCard] })]))).toEqual([]);
    expect(offered(thread([asks(2, { post: post({ request: { kind: "proposal", id: "x" } }) })]))).toEqual([]);
    expect(offered(thread([asks(2, { post: post({}) })]))).toHaveLength(2);
    expect(offered(thread([asks(2, { post: post({}) })], { bot: state({ posts: [post({ status: "dismissed" })] }) }))).toEqual([]); // as it is now
  });
});

test("a message's words and its files come apart as they were put together", () => {
  const files = [{ isImage: false, reference: "[attachment:a-1]" }, { isImage: true, reference: "[attachment:a-2]" }];
  for (const text of ["Two\n\nlines", ""]) {
    const body = withFiles(text, files);
    const { words, files: tail } = splitFiles(body);
    expect(words).toBe(text);
    expect([words, tail].filter(Boolean).join("\n\n")).toBe(body);
  }
  expect(splitFiles("Attached files: none")).toEqual({ words: "Attached files: none", files: "" });
});

describe("what a thread shows", () => {
  const rows = (t: ThreadState): string[] => chatItems(t, []).map((i) => i.key);
  test("the mark of a stopped turn is under its last message, or at its time, and in the saved copy", () => {
    const t = thread([mine(1, { turnId: "a" }), msg(3, { turnId: "b" }), msg(4)], { stops: [stop("a", 1), stop("run", 0, { at: "2024-01-02T10:03:30Z" }), stop("gone", 99)] });
    expect(rows(t)).toEqual(["m-1", "stop-a", "turn-b", "stop-run", "m-4"]);
    const cache = new OfflineCache(memory());
    cache.saveThread("1", "chief", TH, t);
    expect(cache.loadThread("1", "chief", TH)?.stops).toEqual(t.stops);
    expect(rows(applyEvent(t, TH, "stops", { stops: [] }))).toEqual(["m-1", "turn-b", "m-4"]);
  });
  test("a message is changed or taken away in place", () => {
    const t = thread([mine(1), mine(2)]);
    expect(applyEvent(t, TH, "edited", mine(1, { html: "<p>New</p>" })).messages.map((m) => m.html)).toEqual(["<p>New</p>", "<p>Words 2</p>"]);
    expect(applyEvent(t, TH, "removed", { id: 1 }).messages.map((m) => m.id)).toEqual([2]);
    expect(applyEvent(t, TH, "removed", { id: 9 })).toBe(t);
    expect(applyEvent(t, TH, "edited", mine(9))).toBe(t);
  });
  test("only the reader's own message that waits, and is no answer passed on, can be changed", () => {
    const can = (m: Partial<BotStreamMessage>, over: Partial<ThreadState> = {}): boolean =>
      chatItems(thread([mine(1, { turnId: "q", ...m })], { turns: [turn("q", "queued"), turn("r", "running")], ...over }), []).some((i) => i.kind === "message" && i.change === true);
    expect(can({})).toBe(true);
    expect(can({ fromOwner: false, sender: "Scout" })).toBe(false);
    expect(can({ copyOf: { id: 9, threadId: "x", text: "" } })).toBe(false);
    expect(can({ waitedUntil: "2024-01-02T10:01:00Z" })).toBe(false); // tried once
    expect(can({}, { turns: [turn("q", "running")] })).toBe(false);
    expect(can({}, { turns: [turn("q", "queued", { kind: "goal" })] })).toBe(false);
    expect(can({}, { bot: state({ posts: [{ id: "p", answerId: 1 } as BotStreamPost] }) })).toBe(false);
  });
});

describe("in a page", () => {
  const realES = globalThis.EventSource;
  const realFetch = globalThis.fetch;
  let dom: DomEnv;
  let engine: Engine;
  let local: KeyValue;
  let root: Root | null;
  let el: HTMLElement;
  let asked: { method: string; url: string; body: Record<string, unknown> | null }[];
  let answer: (method: string, url: string) => [number, unknown];

  beforeEach(() => {
    dom = installDom({ url: "https://example.com/bots/chief" });
    FakeEventSource.sources.length = 0;
    globalThis.EventSource = FakeEventSource as unknown as typeof EventSource;
    asked = [];
    answer = () => [200, { columns: [], rows: [], id: 50 }];
    globalThis.fetch = (async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (String(url).includes("/messages")) asked.push({ method, url: String(url), body: init?.body ? JSON.parse(String(init.body)) : null });
      const [status, body] = answer(method, String(url));
      return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    }) as unknown as typeof fetch;
    const bots = [{ id: "chief", slug: "chief", name: "Chief", model: "example-model", archived: false, defaultThreadId: TH } as BotRosterRow];
    local = memory();
    engine = new Engine({ boot: { version: "v", account: "1", roster: { bots }, needs: { items: [], total: 0, recent: 0 }, presets: [], dictation: "", pingMs: 60_000 }, local, session: memory() });
    engine.start();
    el = document.createElement("div");
    document.body.append(el);
    root = createRoot(el);
    flushSync(() => root?.render(<EngineContext value={engine}><ChatPane botId="chief" threadId={TH} shown /></EngineContext>));
  });
  afterEach(async () => {
    flushSync(() => root?.unmount());
    engine.stop();
    globalThis.EventSource = realES;
    globalThis.fetch = realFetch;
    await dom.cleanup();
  });

  const settle = (ms = 5): Promise<void> => new Promise((r) => setTimeout(r, ms));
  const emit = (event: string, data: unknown): void => flushSync(() => (FakeEventSource.sources.filter((x) => x.url.startsWith("/api/bots/chief/stream?")).at(-1) as FakeEventSource).emit(event, data));
  const come = (messages: BotStreamMessage[], turns: BotStreamTurn[] = [], over: Partial<BotStreamState> = {}): void => {
    emit("turns", { turns });
    emit("history", { firstId: 1, lastId: messages.at(-1)?.id ?? 0, unreadId: 0 });
    for (const m of messages) emit("message", m);
    emit("ready", state(over));
  };
  const button = (name: string): HTMLButtonElement => [...el.querySelectorAll("button")].find((b) => b.textContent === name) as HTMLButtonElement;
  const box = (): HTMLTextAreaElement => el.querySelector("textarea[name=text]") as HTMLTextAreaElement;
  const press = (key: string, over: KeyboardEventInit = {}, at: Element = document.activeElement ?? document.body): void =>
    void flushSync(() => at.dispatchEvent(new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true, ...over })));
  const sent = (): unknown[] => asked.filter((a) => a.method === "POST" && a.url.endsWith("/messages")).map((a) => a.body?.text);
  const type = (text: string): void => {
    const t = el.querySelector<HTMLTextAreaElement>("[data-edit] textarea");
    if (!t) throw new Error("no edit box");
    Object.getOwnPropertyDescriptor(Object.getPrototypeOf(t), "value")?.set?.call(t, text);
    flushSync(() => t.dispatchEvent(new Event("input", { bubbles: true })));
  };

  const pick = (...files: File[]): void => {
    const input = el.querySelector<HTMLInputElement>("input[type=file]")!;
    Object.defineProperty(input, "files", { configurable: true, value: files });
    flushSync(() => input.dispatchEvent(new Event("change", { bubbles: true })));
  };

  test("a picked picture has separate Open and Remove buttons, and only Remove releases it", () => {
    come([]);
    const freed: string[] = [];
    URL.createObjectURL = () => "blob:example";
    URL.revokeObjectURL = (url) => freed.push(url);
    pick(new File(["sun"], "sun.png", { type: "image/png" }), new File(["notes"], "notes.txt"));
    const open = el.querySelector<HTMLButtonElement>('button[aria-label="Open sun.png"]');
    const remove = el.querySelector<HTMLButtonElement>('button[aria-label="Remove sun.png"]');
    expect(open?.type).toBe("button");
    expect(open?.querySelector("img")?.alt).toBe("sun.png");
    expect(remove?.parentElement).toBe(open?.parentElement);
    expect(el.querySelector('button[aria-label="Open notes.txt"]')).toBeNull();
    expect(freed).toEqual([]);
    flushSync(() => remove?.click());
    expect(freed).toEqual(["blob:example"]);
    expect(sent()).toEqual([]);
    flushSync(() => el.querySelector<HTMLButtonElement>('button[aria-label="Remove notes.txt"]')?.click());
  });

  test("a tap sends an answer once, as an ordinary message, and the answers go", async () => {
    come([asks(1)]);
    const b = el.querySelectorAll<HTMLButtonElement>("[data-quick-reply]")[1] as HTMLButtonElement;
    expect(b.textContent).toBe("2Tomorrow");
    b.click();
    b.click();
    await settle();
    expect(sent()).toEqual(["Tomorrow"]);
    expect(Object.keys(asked[0]?.body ?? {}).filter((k) => /goal|post|answer/i.test(k))).toEqual([]);
    expect(el.querySelector("[data-quick-replies]")).toBe(null);
  });

  const goal = (question: string, id = "g"): Record<string, string> => ({ id, threadId: TH, title: "Paint", status: "needs_input", question });
  const goals = (...list: Record<string, string>[]): Partial<BotStreamState> => ({ goals: list }) as unknown as Partial<BotStreamState>;
  const target = (): (string | undefined)[] => [asked.at(-1)?.body?.text, asked.at(-1)?.body?.goalId, asked.at(-1)?.body?.notAnswer].map((x) => (x === undefined ? undefined : String(x)));

  test("a tap answers the goal whose round asked, whatever words that goal waits with, as the box says", async () => {
    come([asks(1, { choices: ["Red", "Blue"], goalId: "g" })], [], goals(goal("I need the colour of the shed from you")));
    expect(el.querySelector("[data-answering]")?.getAttribute("data-answering")).toBe("g");
    el.querySelector<HTMLButtonElement>("[data-quick-reply]")?.click();
    await settle();
    expect(target()).toEqual(["Red", "g", undefined]);
  });

  test("another question's answers never go to a goal that waits, though its words have them", async () => {
    come([asks(1, { choices: ["No", "Yes"] })], [], goals(goal("Which month: November or May?")));
    expect(el.querySelector("[data-quick-replies]")).toBe(null); // the box answers the goal
    flushSync(() => el.querySelector<HTMLButtonElement>("[data-answering] button")?.click());
    expect(el.querySelector("[data-answering]")).toBe(null);
    el.querySelector<HTMLButtonElement>("[data-quick-reply]")?.click();
    await settle();
    expect(target()).toEqual(["No", undefined, "true"]);
  });

  test("of two goals that wait, only the one the box answers has its answers up", () => {
    come([asks(1, { goalId: "h" })], [], goals(goal("Which month?"), goal("When?", "h")));
    expect(el.querySelector("[data-quick-replies]")).toBe(null);
    flushSync(() => engine.answering(TH, { id: "h", threadId: TH, title: "Paint" }));
    expect(el.querySelectorAll("[data-quick-reply]")).toHaveLength(2);
    // answered elsewhere, it is an ordinary question
    emit("bot", state(goals()));
    expect(el.querySelectorAll("[data-quick-reply]")).toHaveLength(2);
  });

  test("a number key picks only when nothing else can be meant", async () => {
    come([asks(1)]);
    box().focus();
    press("1"); // as they come
    await settle(650);
    press("3"); // no such answer
    press("1", { repeat: true });
    for (const k of ["metaKey", "ctrlKey", "altKey", "shiftKey"]) press("1", { [k]: true });
    box().value = "At ";
    press("1");
    box().value = "";
    const other = document.createElement("input");
    document.body.append(other);
    other.focus();
    press("1");
    const dialog = document.createElement("dialog");
    dialog.setAttribute("open", "");
    document.body.append(dialog);
    box().focus();
    press("1");
    dialog.remove();
    await settle();
    expect(sent()).toEqual([]);
    press("2");
    press("2");
    await settle();
    expect(sent()).toEqual(["Tomorrow"]);
  });

  const waits = (): void => come([mine(1, { turnId: "r" }), mine(2, { turnId: "q", body: "Water the ferns" })], [turn("q", "queued", { messageIds: [2] }), turn("r", "running", { messageIds: [1] })]);

  const drop = (...files: File[]): void => {
    const event = new Event("drop", { bubbles: true, cancelable: true });
    Object.defineProperty(event, "dataTransfer", { value: { files } });
    flushSync(() => el.querySelector("[data-composer]")!.dispatchEvent(event));
  };

  test("Edit keeps a full draft and the unsent message intact, then appends just once", async () => {
    come([]);
    const freed: string[] = [];
    URL.createObjectURL = () => "blob:restored";
    URL.revokeObjectURL = (url) => freed.push(url);
    answer = () => [400, { error: "Refused" }];
    await engine.outbox.send("chief", TH, "later", ["sun.png", "moon.png"].map((name) => ({
      name, blob: new Blob([name], { type: "image/png" }), isImage: true, reference: "", upload: async () => "[attachment:" + name + "]",
    }))).catch(() => {});
    box().value = "first";
    box().dispatchEvent(new Event("input"));
    drop(...Array.from({ length: 8 }, (_, i) => new File(["note"], i + ".txt")));
    const edit = (): void => el.querySelector<HTMLButtonElement>('[data-out=failed] button:nth-of-type(2)')!.click();
    edit();
    await settle();
    expect(engine.outbox.all()).toHaveLength(1);
    expect(engine.store.get().toast?.text).toContain("sun.png, moon.png");
    expect(box().value).toBe("first");
    expect(freed).toEqual([]);
    for (const i of [0, 1]) flushSync(() => el.querySelector<HTMLButtonElement>(`button[aria-label="Remove ${i}.txt"]`)!.click());
    edit();
    edit();
    await settle();
    expect(engine.outbox.all()).toHaveLength(0);
    expect(box().value).toBe("first\n\nlater");
    expect(el.querySelectorAll("[data-composer] li")).toHaveLength(8);
    expect(el.querySelectorAll("[data-composer] img")).toHaveLength(2);
    expect(freed).toEqual([]);
    flushSync(() => el.querySelector<HTMLButtonElement>('[data-composer] button[type=submit]')!.click());
    expect(freed).toEqual(["blob:restored", "blob:restored"]);
  });

  test("Edit into full local storage keeps the outbox and existing draft untouched", async () => {
    come([]);
    box().value = "Already here";
    box().dispatchEvent(new Event("input"));
    drop(new File(["old"], "old.txt"));
    answer = () => [400, { error: "Refused" }];
    await engine.outbox.send("chief", TH, "New words", [{
      name: "sun.png", blob: new Blob(["sun"], { type: "image/png" }), isImage: true,
      reference: "", upload: async () => "[attachment:sun]",
    }]).catch(() => {});
    await settle();
    const write = local.write;
    local.write = (k, v) => k.startsWith("draft:") ? false : write(k, v);
    const freed: string[] = [];
    URL.createObjectURL = () => "blob:unsaved";
    URL.revokeObjectURL = (url) => freed.push(url);
    button("Edit").click();
    await settle();
    expect(engine.outbox.all()).toHaveLength(1);
    expect(local.keys("out:")).toHaveLength(1);
    expect(engine.drafts.get(TH)).toBe("Already here");
    expect(engine.drafts.files(TH).map((f) => f.name)).toEqual(["old.txt"]);
    expect(box().value).toBe("Already here");
    expect(freed).toEqual(["blob:unsaved"]);
    expect(engine.store.get().toast?.text).toContain("Storage is full");
    local.write = write;
    button("Edit").click();
    await settle();
    expect(engine.outbox.all()).toHaveLength(0);
    expect(box().value).toBe("Already here\n\nNew words");
    expect(engine.drafts.files(TH).map((f) => f.name)).toEqual(["old.txt", "sun.png"]);
  });

  test("Edit on a lostFiles message recovers its words with a persistent notice in the composer", async () => {
    come([]);
    flushSync(() => engine.outbox.adopt({
      clientId: "old", botId: "chief", threadId: TH, text: "Keep these words", body: "", files: ["gone.png"],
      lostFiles: true, status: "failed", error: "The page closed", serverId: 0, createdAt: new Date().toISOString(),
    }));
    button("Edit").click();
    await settle();
    expect(engine.outbox.all()).toHaveLength(0);
    expect(box().value).toBe("Keep these words");
    drop(new File(["new"], "new.txt"));
    expect(el.querySelector("[data-composer] [role=alert]")?.textContent).toContain("gone.png");
    expect(engine.drafts.files(TH).map((f) => f.name)).toEqual(["new.txt"]);
  });

  test("a draft picture still open in the viewer is released only when the viewer closes", () => {
    come([]);
    const freed: string[] = [];
    URL.createObjectURL = () => "blob:still-viewing";
    URL.revokeObjectURL = (url) => freed.push(url);
    drop(new File(["sun"], "sun.png", { type: "image/png" }));
    const viewer = document.createElement("dialog");
    viewer.dataset.lightbox = "";
    viewer.innerHTML = '<img src="blob:still-viewing">';
    document.body.append(viewer);
    flushSync(() => el.querySelector<HTMLButtonElement>('button[aria-label="Remove sun.png"]')!.click());
    expect(freed).toEqual([]);
    viewer.dispatchEvent(new Event("close"));
    expect(freed).toEqual(["blob:still-viewing"]);
  });

  test("an edit that comes too late keeps what was typed, to send as a new message", async () => {
    waits();
    button("Edit").click();
    type("Water the mosses");
    answer = (method) => (method === "PUT" ? [409, { message: "The bot already has this message.", reason: "taken", current: mine(2, { turnId: "q", body: "Water the ferns", waitedUntil: "2024-01-02T10:03:00Z" }) }] : [200, { id: 50 }]);
    button("Save").click();
    await settle();
    expect(asked[0]).toEqual({ method: "PUT", url: "/api/bots/chief/messages/2", body: { text: "Water the mosses", expectText: "Water the ferns" } });
    expect(el.querySelector("[data-edit-note]")?.textContent).toContain("already has this message");
    expect(el.querySelector<HTMLTextAreaElement>("[data-edit] textarea")?.value).toBe("Water the mosses");
    flushSync(() => button("Send as a new message").click());
    await settle();
    expect(sent()).toEqual(["Water the mosses"]);
    expect(el.querySelector("[data-edit]")).toBe(null);
  });

  test("an edit of a message changed elsewhere says what it says now, and can take its place", async () => {
    waits();
    button("Edit").click();
    type("Mine");
    answer = (method) => (method === "PUT" ? [409, { message: "Changed.", reason: "changed", current: mine(2, { turnId: "q", body: "Theirs" }) }] : [200, {}]);
    button("Save").click();
    await settle();
    expect(el.querySelector("[data-edit-note]")?.textContent).toContain("“Theirs”");
    answer = () => [200, mine(2, { turnId: "q", body: "Mine", html: "<p>Mine</p>" })];
    button("Save mine instead").click();
    await settle();
    expect(asked[1]?.body).toEqual({ text: "Mine", expectText: "Theirs" });
    expect(el.querySelector("[data-message-id='2'] .prose")?.textContent).toBe("Mine");
  });

  /** hold keeps the server's answers about message 2 back; each is given by calling what is returned for it. */
  const hold = (): ((status: number, body: unknown) => void)[] => {
    const held: ((status: number, body: unknown) => void)[] = [];
    const record = globalThis.fetch;
    globalThis.fetch = ((url: string, init?: RequestInit) => {
      const now = record(url, init);
      if (!String(url).includes("/messages/2")) return now;
      return new Promise((done) => held.push((status, body) => done({
        ok: status < 400, status, statusText: "", headers: new Headers({ "Content-Type": "application/json" }), text: async () => JSON.stringify(body),
      } as Response)));
    }) as unknown as typeof fetch;
    return held;
  };
  /** promises lets those that are due run, and no timer or task: what a press meets that comes right after an answer. */
  const promises = async (): Promise<void> => {
    for (let i = 0; i < 100; i++) await Promise.resolve();
  };

  for (const how of ["click", "Enter"]) {
    test(`the note about a change elsewhere and a save that works come together, and each save is sent once (${how})`, async () => {
      const held = hold();
      const save = (name: string): void => {
        if (how === "Enter") press("Enter", {}, el.querySelector("[data-edit] textarea") as Element);
        else flushSync(() => button(name).click());
      };
      waits();
      button("Edit").click();
      type("Mine");
      save("Save");
      save("Save");
      const saves = [{ text: "Mine", expectText: "Water the ferns" }];
      expect(asked.map((a) => a.body)).toEqual(saves);
      for (const theirs of ["Theirs", "Theirs again"]) {
        held.at(-1)?.(409, { message: "Changed.", reason: "changed", current: mine(2, { turnId: "q", body: theirs }) });
        await promises();
        expect(el.querySelector("[data-edit-note]")?.textContent).toContain(`“${theirs}”`);
        save("Save mine instead");
        save("Save mine instead");
        saves.push({ text: "Mine", expectText: theirs });
        expect(asked.map((a) => a.body)).toEqual(saves);
      }
      held.at(-1)?.(200, mine(2, { turnId: "q", body: "Mine", html: "<p>Mine</p>" }));
      await promises();
      expect(el.querySelector("[data-edit]")).toBe(null);
      expect(el.querySelector("[data-message-id='2'] .prose")?.textContent).toBe("Mine");
    });
  }

  for (const [what, status, body, note, name] of [
    ["changed", 409, { message: "Changed.", reason: "changed", current: mine(2, { turnId: "q", body: "Theirs" }) }, "“Theirs”", "Save mine instead"],
    ["taken", 409, { reason: "taken", current: mine(2, { turnId: "q", waitedUntil: "2024-01-02T10:03:00Z" }) }, "already has this message", "Send as a new message"],
    ["heard", 409, { reason: "heard", current: mine(2, { turnId: "q" }) }, "has heard this message already", "Send as a new message"],
    ["failed", 500, { error: "Broken" }, "", "Save"],
  ] as const) {
    test(`the button works as soon as it says what became of an edit (${what})`, async () => {
      const held = hold();
      waits();
      button("Edit").click();
      type("Mine");
      flushSync(() => button("Save").click());
      expect(button("Save").disabled).toBe(true);
      held[0]?.(status, body);
      await promises();
      expect(el.querySelector("[data-edit-note]")?.textContent ?? "").toContain(note);
      expect(button(name).disabled).toBe(false);
      expect(el.querySelector<HTMLTextAreaElement>("[data-edit] textarea")?.value).toBe("Mine");
    });
  }

  test("Send now and Remove ask once, and work again as soon as a refusal is shown", async () => {
    const held = hold();
    waits();
    flushSync(() => button("Send now").click());
    for (const name of ["Send now", "Remove"]) flushSync(() => button(name).click());
    expect(asked.map((a) => a.method)).toEqual(["POST"]);
    held[0]?.(409, { message: "This message goes next.", reason: "not_now", current: mine(2, { turnId: "q" }) });
    await promises();
    expect(engine.store.get().toast?.text).toContain("goes next");
    flushSync(() => button("Remove").click());
    expect(asked.map((a) => a.method)).toEqual(["POST", "DELETE"]);
  });

  test("a message removed elsewhere while it is edited leaves the words in the box", () => {
    waits();
    button("Edit").click();
    type("Half a thought");
    emit("removed", { id: 2 });
    expect(el.querySelector("[data-message-id='2']")).toBe(null);
    expect(box().value).toBe("Half a thought");
  });

  test("Remove and Send now ask the server, and take its word", async () => {
    waits();
    answer = () => [409, { message: "The bot has answered and is finishing up. This message goes next.", reason: "not_now", current: mine(2, { turnId: "q", body: "Water the ferns" }) }];
    button("Send now").click();
    await settle();
    expect(engine.store.get().toast?.text).toContain("finishing up");
    expect(el.querySelector("[data-message-id='2'] [data-waiting]")).not.toBe(null);
    // known beforehand, it says so without asking
    emit("bot", state({ notNow: "This bot works in a container." }));
    const n = asked.length;
    button("Send now").click();
    expect([asked.length, engine.store.get().toast?.text]).toEqual([n, "This bot works in a container."]);
    answer = () => [200, {}];
    button("Remove").click();
    await settle();
    expect([asked.at(-1)?.method, asked.at(-1)?.url]).toEqual(["DELETE", "/api/bots/chief/messages/2"]);
    expect(el.querySelector("[data-message-id='2']")).toBe(null);
    flushSync(() => engine.store.get().toast?.action?.run());
    expect(box().value).toBe("Water the ferns");
  });

  test("what other work of the bot has heard is not taken back, and typed words stay", async () => {
    waits();
    button("Edit").click();
    type("Keep the ferns dry");
    answer = (method) => (method === "PUT" ? [409, { message: "Heard.", reason: "heard", current: mine(2, { turnId: "q", body: "Water the ferns" }) }] : [200, { id: 50 }]);
    button("Save").click();
    await settle();
    expect(el.querySelector("[data-edit-note]")?.textContent).toContain("has heard this message already");
    flushSync(() => button("Send as a new message").click());
    await settle();
    expect(sent()).toEqual(["Keep the ferns dry"]);
    // known beforehand, the buttons say so without asking
    emit("bot", state({ heardTo: 2 }));
    const n = asked.length;
    for (const name of ["Edit", "Remove"]) {
      flushSync(() => engine.say(""));
      flushSync(() => button(name).click());
      expect([asked.length, engine.store.get().toast?.text.includes("has heard this message already"), el.querySelector("[data-edit]")]).toEqual([n, true, null]);
    }
  });
});

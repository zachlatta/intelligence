import { afterEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, tick, type DomEnv } from "./testutil/dom.ts";

let dom: DomEnv | undefined;
let origMatchMedia: unknown;
let origSetInterval: typeof setInterval;
// Timeouts the page set (a delivered message reloads a page that is not live 1.5s later):
// cleared before cleanup, so none fires after the DOM is gone, in another file's test.
let timeouts: ReturnType<typeof setTimeout>[] = [];

afterEach(async () => {
  for (const id of timeouts) clearTimeout(id);
  timeouts = [];
  if (origMatchMedia === undefined) delete (globalThis as Record<string, unknown>).matchMedia;
  else (globalThis as Record<string, unknown>).matchMedia = origMatchMedia;
  if (dom) {
    await dom.cleanup();
    dom = undefined;
  }
  // After cleanup: installDom saved the stub (set before it) and cleanup puts that back.
  if (origSetInterval) globalThis.setInterval = origSetInterval;
});

describe("transcript.ts", () => {
  test("chat keys send once at a time and preserve behavior shortcuts", async () => {
    origSetInterval = globalThis.setInterval;
    origMatchMedia = (globalThis as Record<string, unknown>).matchMedia;
    globalThis.setInterval = (() => 0) as unknown as typeof setInterval;
    (globalThis as Record<string, unknown>).matchMedia = () => ({ matches: false });

    dom = installDom({
      html: `<body>
        <main id="transcript" data-base="/hosts/h/agents/a1" data-epoch="1"></main>
        <button id="latest"></button>
        <div id="working" hidden><span id="working-for"></span></div>
        <ul id="pending" hidden></ul>
        <form id="chat" data-commands="/api/hosts/h/commands" data-agent="a1" data-pending-sql="SELECT 1" data-queue-ttl="60s" data-status="running">
          <textarea name="text"></textarea>
          <button type="submit" data-behavior="queue">Queue</button>
          <button type="submit" data-behavior="interrupt">Interrupt</button>
          <button type="submit" data-behavior="steer">Steer</button>
          <p id="chat-hint" class="hint">Ready</p>
        </form>
      </body>`,
    });
    // After installDom, so its cleanup restores the real setTimeout.
    const realSetTimeout = globalThis.setTimeout;
    globalThis.setTimeout = ((fn: () => void, ms?: number) => {
      const id = realSetTimeout(fn, ms);
      timeouts.push(id);
      return id;
    }) as unknown as typeof setTimeout;

    (globalThis as Record<string, unknown>).imageAttachments = () => ({
      hasImages: () => false,
      hasFiles: () => false,
      setDisabled() {},
      clear() {},
      prompt: async (m: string) => m,
    });

    const posts: string[] = [];
    let release: (() => void) | undefined;
    globalThis.fetch = ((url: string, init?: RequestInit) => {
      if (url === "/api/sql") {
        return Promise.resolve(new Response(JSON.stringify({ rows: [] }), { status: 200 }));
      }
      const parsed = JSON.parse(String(init?.body ?? "{}")) as { args: { behavior: string } };
      posts.push(parsed.args.behavior);
      return new Promise<Response>((resolve) => {
        release = () =>
          resolve(
            new Response(JSON.stringify({ id: "00000000-0000-4000-8000-00000000000" + posts.length }), {
              status: 200,
            }),
          );
      });
    }) as typeof fetch;

    loadTSModule("transcript.ts");

    const form = dom.document.getElementById("chat") as unknown as HTMLFormElement;
    const text = form.elements.namedItem("text") as unknown as HTMLTextAreaElement;
    const interruptBtn = form.querySelector("[data-behavior=interrupt]") as unknown as HTMLButtonElement;

    function key(keys: KeyboardEventInit = {}): boolean {
      const ev = new KeyboardEvent("keydown", { key: "Enter", cancelable: true, bubbles: true, ...keys });
      text.dispatchEvent(ev);
      return ev.defaultPrevented;
    }

    text.value = "go";
    expect(key()).toBe(true);
    expect(posts).toEqual(["steer"]);

    // While that send is in flight nothing sends again, by key or by button.
    expect(key({ metaKey: true })).toBe(true);
    key({ ctrlKey: true });
    key({ altKey: true });
    key();
    const submitEv = new Event("submit", { cancelable: true });
    Object.defineProperty(submitEv, "submitter", { value: interruptBtn });
    form.dispatchEvent(submitEv);
    expect(posts).toEqual(["steer"]);

    release!();
    await tick();
    expect(interruptBtn.disabled).toBe(false);

    // A held key sends once.
    text.value = "again";
    expect(key({ metaKey: true, repeat: true })).toBe(true);
    expect(posts).toEqual(["steer"]);

    // Each key keeps its behavior.
    key({ metaKey: true });
    expect(posts.at(-1)).toBe("interrupt");
    release!();
    await tick();

    text.value = "x";
    key({ ctrlKey: true });
    expect(posts.at(-1)).toBe("interrupt");
    release!();
    await tick();

    text.value = "x";
    key({ altKey: true });
    expect(posts.at(-1)).toBe("queue");
    release!();
    await tick();

    text.value = "x";
    expect(key({ shiftKey: true })).toBe(false);
    expect(posts.length).toBe(4);

    // A disabled button's behavior does not send.
    interruptBtn.disabled = true;
    key({ metaKey: true });
    expect(posts.length).toBe(4);
    interruptBtn.disabled = false;
  });
});

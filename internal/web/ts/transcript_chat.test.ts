import { describe, expect, test } from "bun:test";
import { installDom, runScript, templateScript, tick } from "./testutil/dom.ts";

// The agent page's chat script from transcript.html, against a happy-dom chat form. The commands
// POST stays pending until the test lets it go.

describe("transcript.html chat", () => {
  test("sends once at a time, by key or button, each key with its behaviour", async () => {
    const dom = installDom({
      html: `<head><title>Agent</title></head><body>
        <form id="chat" data-commands="/api/hosts/h/commands" data-agent="a1" data-pending-sql="SELECT 1" data-queue-ttl="60s" data-status="running">
          <textarea name="text"></textarea>
          <button type="submit" data-behavior="queue">Queue</button>
          <button type="submit" data-behavior="interrupt">Interrupt</button>
          <button type="submit" data-behavior="steer">Steer</button>
        </form>
        <p id="chat-hint">Enter to send</p><ul id="pending" hidden></ul>
        <p id="working" hidden><span id="working-for"></span></p>
      </body>`,
    });
    try {
      const isWorking = templateScript("transcript.html", "const isWorking", "\n");
      const chat = templateScript("transcript.html", "// The chat box writes", "</script>");
      const posts: string[] = [];
      let release: () => void = () => { throw new Error("no send in flight"); };
      runScript(`${isWorking}\n${chat}`, {
        sessionStorage: { getItem: () => null, setItem() {}, removeItem() {} },
        location: { pathname: "/" },
        setInterval: () => 0,
        // attachments.js's picker, with no images picked
        imageAttachments: () => ({ hasImages: () => false, setDisabled() {}, clear() {}, prompt: async (m: string) => m }),
        fetch: (url: string, init: { body: string }) => {
          if (url === "/api/sql") return Promise.resolve({ ok: true, json: async () => ({ rows: [] }) });
          posts.push((JSON.parse(init.body) as { args: { behavior: string } }).args.behavior);
          return new Promise((ok) => {
            release = () => ok({ ok: true, status: 200, json: async () => ({ id: "00000000-0000-4000-8000-00000000000" + posts.length }) });
          });
        },
      });
      const form = document.getElementById("chat") as unknown as HTMLFormElement;
      const text = form.querySelector("textarea") as unknown as HTMLTextAreaElement;
      const button = (b: string) => form.querySelector(`[data-behavior=${b}]`) as unknown as HTMLButtonElement;
      // Presses Enter with these modifiers and reports whether the chat kept its default (a newline).
      const key = (keys: Partial<{ shiftKey: boolean; altKey: boolean; metaKey: boolean; ctrlKey: boolean; repeat: boolean }> = {}): boolean => {
        const e = new dom.window.KeyboardEvent("keydown", { key: "Enter", cancelable: true, ...keys });
        text.dispatchEvent(e as unknown as Event);
        return e.defaultPrevented;
      };
      const settle = async () => { release(); await tick(0); await tick(0); };

      text.value = "go";
      expect(key()).toBe(true); // Enter is the chat's own
      expect(posts).toEqual(["steer"]);
      // while that send is in flight nothing sends again, by key or by button
      expect(key({ metaKey: true })).toBe(true); // ⌘ Enter still keeps its newline out
      key({ ctrlKey: true }); key({ altKey: true }); key();
      const submit = new dom.window.Event("submit", { cancelable: true }) as unknown as Event & { submitter: HTMLElement };
      Object.defineProperty(submit, "submitter", { value: button("interrupt") });
      form.dispatchEvent(submit);
      expect(posts).toEqual(["steer"]);
      await settle();
      expect(button("interrupt").disabled).toBe(false); // the buttons come back

      // a held key sends once
      text.value = "again";
      expect(key({ metaKey: true, repeat: true })).toBe(true);
      expect(posts).toEqual(["steer"]);

      // each key keeps its behaviour
      key({ metaKey: true }); expect(posts.at(-1)).toBe("interrupt"); await settle();
      text.value = "x"; key({ ctrlKey: true }); expect(posts.at(-1)).toBe("interrupt"); await settle();
      text.value = "x"; key({ altKey: true }); expect(posts.at(-1)).toBe("queue"); await settle();
      text.value = "x"; expect(key({ shiftKey: true })).toBe(false); // Shift Enter is a new line
      expect(posts.length).toBe(4);

      // a disabled button's behaviour does not send
      button("interrupt").disabled = true;
      key({ metaKey: true });
      expect(posts.length).toBe(4);
    } finally {
      await dom.cleanup();
    }
  });
});

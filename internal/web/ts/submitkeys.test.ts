import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { installDom, loadTSModule, type DomEnv } from "./testutil/dom.ts";

let dom: DomEnv;
let log: string[];

beforeEach(async () => {
  log = [];
  dom = installDom({
    html: `<body>
      <form id="f">
        <button id="dictate" type="button">Dictate</button>
        <button id="save" type="submit">Save</button>
        <button id="cancel" type="submit">Cancel</button>
        <div><textarea id="area"></textarea></div>
        <input id="inp" type="text" />
        <div id="notbox"></div>
        <div id="editable" contenteditable=""></div>
      </form>
      <form id="bare">
        <input id="bare-inp" type="text" />
      </form>
      <main id="page" data-submit="#send">
        <div><textarea id="reply"></textarea></div>
        <form id="inner">
          <button id="ok" type="submit">OK</button>
          <textarea id="inner-area"></textarea>
        </form>
      </main>
      <button id="send" type="button">Send</button>
      <div id="lost" data-submit="#nothing"><textarea id="lost-area"></textarea></div>
      <div><input id="orphan" type="search" /></div>
    </body>`,
  });

  // Intercept form.requestSubmit and button.click on happy-dom elements to log invocations.
  for (const id of ["f", "bare", "inner"]) {
    const form = dom.document.getElementById(id) as unknown as HTMLFormElement;
    form.requestSubmit = (submitter?: HTMLElement | null) => {
      log.push(`submit ${form.id} via ${submitter ? submitter.id : "none"}`);
    };
  }
  const sendBtn = dom.document.getElementById("send") as unknown as HTMLButtonElement;
  sendBtn.addEventListener("click", () => {
    log.push(`click ${sendBtn.id}`);
  });

  await loadTSModule("submitkeys.ts");
});

afterEach(async () => {
  await dom.cleanup();
});

function press(target: Element, init: KeyboardEventInit = {}): { log: string[]; prevented: boolean } {
  log.length = 0;
  const ev = new KeyboardEvent("keydown", {
    key: "Enter",
    bubbles: true,
    cancelable: true,
    ...init,
  });
  target.dispatchEvent(ev);
  return { log: log.slice(), prevented: ev.defaultPrevented };
}

describe("submitkeys.ts", () => {
  test("submits nearest form via first submit button on Ctrl/Cmd+Enter", () => {
    const area = dom.document.getElementById("area") as unknown as Element;
    const inp = dom.document.getElementById("inp") as unknown as Element;
    const save = dom.document.getElementById("save") as unknown as HTMLButtonElement;
    const bareInp = dom.document.getElementById("bare-inp") as unknown as Element;

    expect(press(area, { ctrlKey: true })).toEqual({ log: ["submit f via save"], prevented: true });
    expect(press(area, { metaKey: true })).toEqual({ log: ["submit f via save"], prevented: true });
    expect(press(inp, { metaKey: true })).toEqual({ log: ["submit f via save"], prevented: true });
    expect(press(area)).toEqual({ log: [], prevented: false });
    expect(press(area, { metaKey: true, shiftKey: true })).toEqual({ log: [], prevented: false });
    expect(press(area, { ctrlKey: true, altKey: true })).toEqual({ log: [], prevented: false });
    expect(press(area, { key: "a", metaKey: true })).toEqual({ log: [], prevented: false });
    expect(press(area, { metaKey: true, isComposing: true })).toEqual({ log: [], prevented: false });
    expect(press(area, { metaKey: true, repeat: true }).log).toEqual([]);

    // A box's own handler calling preventDefault wins.
    const preventOnce = (e: Event) => e.preventDefault();
    area.addEventListener("keydown", preventOnce, { once: true });
    expect(press(area, { metaKey: true }).log).toEqual([]);

    // Disabled default submit button does not send.
    save.disabled = true;
    expect(press(area, { metaKey: true }).log).toEqual([]);
    save.disabled = false;

    // A form with no submit button calls requestSubmit(undefined).
    expect(press(bareInp, { ctrlKey: true }).log).toEqual(["submit bare via none"]);
  });

  test("clicks [data-submit] target outside a form, preferring nearest ancestor", () => {
    const reply = dom.document.getElementById("reply") as unknown as Element;
    const send = dom.document.getElementById("send") as unknown as HTMLButtonElement;
    const innerArea = dom.document.getElementById("inner-area") as unknown as Element;
    const lostArea = dom.document.getElementById("lost-area") as unknown as Element;

    expect(press(reply, { metaKey: true })).toEqual({ log: ["click send"], prevented: true });
    send.disabled = true;
    expect(press(reply, { metaKey: true }).log).toEqual([]);
    send.disabled = false;
    expect(press(innerArea, { metaKey: true }).log).toEqual(["submit inner via ok"]);
    expect(press(lostArea, { metaKey: true }).log).toEqual([]);
  });

  test("ignores non-textbox elements and orphan inputs, handles contenteditable", () => {
    const orphan = dom.document.getElementById("orphan") as unknown as Element;
    const notbox = dom.document.getElementById("notbox") as unknown as Element;
    const editable = dom.document.getElementById("editable") as unknown as Element;

    expect(press(orphan, { metaKey: true })).toEqual({ log: [], prevented: false });
    expect(press(notbox, { metaKey: true })).toEqual({ log: [], prevented: false });
    expect(press(editable, { metaKey: true }).log).toEqual(["submit f via save"]);
  });
});

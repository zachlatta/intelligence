import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, test } from "bun:test";
import { installDom, loadWebScript, tick } from "./testutil/dom.ts";

interface DictationOpts {
  text: HTMLTextAreaElement;
  tokenPath: string;
  mic: HTMLButtonElement;
  row: HTMLElement;
  label: () => string;
  send: () => void;
  warn: (m: string) => void;
  insertOnly?: boolean;
  large?: boolean;
}

function getDictation(): (opts: DictationOpts) => void {
  const fn = (window as unknown as { dictation?: (opts: DictationOpts) => void }).dictation;
  if (!fn) throw new Error("window.dictation not registered");
  return fn;
}

describe("dictation.js", () => {
  test("fallback on pre-Begin rejection, turn joining, and no fallback after Begin", async () => {
    const dom = installDom({
      html: `<body><div id="row"><textarea id="text"></textarea><button id="mic" type="button">Mic</button></div></body>`,
    });

    try {
      URL.createObjectURL = () => "blob:tap";
      URL.revokeObjectURL = () => {};

      let workletPort: { onmessage?: (ev: { data: Float32Array }) => void } = {};
      const g = globalThis as Record<string, unknown>;
      const w = dom.window as unknown as Record<string, unknown>;
      class FakeAudioContext {
        sampleRate = 16000;
        state = "running";
        audioWorklet = { addModule: async () => {} };
        destination = {};
        createMediaStreamSource() {
          return { connect() {} };
        }
        close() {
          return Promise.resolve();
        }
      }
      g.AudioContext = FakeAudioContext;
      w.AudioContext = FakeAudioContext;
      g.AudioWorkletNode = class {
        port: { onmessage?: (ev: { data: Float32Array }) => void } = {};
        constructor() {
          workletPort = this.port;
        }
        connect() {}
      };
      Object.defineProperty(globalThis, "navigator", {
        configurable: true,
        value: {
          mediaDevices: {
            getUserMedia: async () => ({ getTracks: () => [{ stop() {} }] }),
          },
        },
      });

      interface FakeSocket {
        url: string;
        readyState: number;
        sent: unknown[];
        onopen?: () => void;
        onmessage?: (ev: { data: string }) => void;
        onclose?: (ev: { code: number; reason: string }) => void;
        open(): void;
        message(obj: Record<string, unknown>): void;
        closeWith(code: number, reason: string): void;
      }
      const sockets: FakeSocket[] = [];
      class FakeWS implements FakeSocket {
        static OPEN = 1;
        url: string;
        readyState = 0;
        sent: unknown[] = [];
        onopen?: () => void;
        onmessage?: (ev: { data: string }) => void;
        onclose?: (ev: { code: number; reason: string }) => void;
        constructor(u: string) {
          this.url = u;
          sockets.push(this);
        }
        send(d: unknown) {
          this.sent.push(d);
        }
        close() {
          this.readyState = 3;
        }
        open() {
          this.readyState = 1;
          this.onopen?.();
        }
        message(obj: Record<string, unknown>) {
          this.onmessage?.({ data: JSON.stringify(obj) });
        }
        closeWith(code: number, reason: string) {
          this.readyState = 3;
          this.onclose?.({ code, reason });
        }
      }
      g.WebSocket = FakeWS;

      let tokenCount = 0;
      g.fetch = async () => ({
        ok: true,
        status: 200,
        json: async () => ({
          token: "tok-" + ++tokenCount,
          url: "wss://streaming.assemblyai.com/v3/ws?speech_model=assemblyai-stt-3-7-realtime-agent&mode=manual",
          fallbackUrl: "wss://streaming.assemblyai.com/v3/ws?speech_model=universal-3-6-pro&mode=max_accuracy",
        }),
      });

      loadWebScript("dictation.js");

      const warnings: string[] = [];
      const text = dom.document.getElementById("text") as unknown as HTMLTextAreaElement;
      const mic = dom.document.getElementById("mic") as unknown as HTMLButtonElement;
      const row = dom.document.getElementById("row") as unknown as HTMLElement;

      getDictation()({
        text,
        tokenPath: "/api/dictation/token",
        mic,
        row,
        label: () => "Send",
        send: () => {},
        warn: (m) => warnings.push(m),
        insertOnly: true,
      });

      // 1. Model rejection before Begin triggers seamless fallback with replayed audio chunks.
      mic.click();
      await tick(15);
      expect(sockets).toHaveLength(1);
      expect(sockets[0]!.url).toContain("assemblyai-stt-3-7-realtime-agent");

      // Emit 50ms of audio (800 samples at 16 kHz) before/at open.
      workletPort.onmessage?.({ data: new Float32Array(800).fill(0.1) });
      sockets[0]!.open();
      expect(sockets[0]!.sent).toHaveLength(1);

      // Primary rejects model/mode before Begin.
      sockets[0]!.closeWith(3006, "Invalid model");
      await tick(15);
      expect(warnings).toHaveLength(0);
      expect(sockets).toHaveLength(2);
      expect(sockets[1]!.url).toContain("universal-3-6-pro");
      expect(sockets[1]!.url).toContain("token=tok-2");

      sockets[1]!.open();
      expect(sockets[1]!.sent).toHaveLength(1);
      sockets[1]!.message({ type: "Begin" });

      // Live preview + stray period stripping across turn split + normal sentence boundary + empty final.
      sockets[1]!.message({ type: "Turn", turn_order: 0, transcript: "Intelligence, Factory Task, PDW, Outliner, Paseo." });
      expect(text.value).toBe("Intelligence, Factory Task, PDW, Outliner, Paseo.");
      sockets[1]!.message({ type: "Turn", turn_order: 1, transcript: "and Hackatime." });
      expect(text.value).toBe("Intelligence, Factory Task, PDW, Outliner, Paseo and Hackatime.");
      sockets[1]!.message({ type: "Turn", turn_order: 2, transcript: "Next sentence." });
      expect(text.value).toBe("Intelligence, Factory Task, PDW, Outliner, Paseo and Hackatime. Next sentence.");
      sockets[1]!.message({ type: "Turn", turn_order: 3, transcript: "" });
      expect(text.value).toBe("Intelligence, Factory Task, PDW, Outliner, Paseo and Hackatime. Next sentence.");

      // Stopping sends ForceEndpoint and Terminate.
      mic.click();
      await tick(15);
      expect(sockets[1]!.sent).toContain(JSON.stringify({ type: "ForceEndpoint" }));
      expect(sockets[1]!.sent).toContain(JSON.stringify({ type: "Terminate" }));
      sockets[1]!.message({ type: "Termination" });
      await tick(15);
      expect(warnings).toHaveLength(0);

      // 2. Unexpected close AFTER Begin does not fall back; it warns and stops cleanly.
      const startLen = sockets.length;
      mic.click();
      await tick(15);
      expect(sockets).toHaveLength(startLen + 1);
      sockets[startLen]!.open();
      sockets[startLen]!.message({ type: "Begin" });
      sockets[startLen]!.closeWith(1006, "dropped");
      await tick(15);
      expect(sockets).toHaveLength(startLen + 1);
      expect(warnings).toHaveLength(1);
    } finally {
      await dom.cleanup();
    }
  });

  test("insertOnly uses Done append mode, hides Edit, and never calls send", async () => {
    const runCase = async (insertOnly: boolean) => {
      const dom = installDom({
        html: `<body><div id="row"><textarea id="text"></textarea><button id="mic" type="button">Mic</button></div></body>`,
      });
      try {
        const g = globalThis as Record<string, unknown>;
        g.fetch = () => new Promise(() => {});
        Object.defineProperty(globalThis, "navigator", {
          configurable: true,
          value: { mediaDevices: { getUserMedia: () => new Promise(() => {}) } },
        });
        loadWebScript("dictation.js");

        let sent = 0;
        const text = dom.document.getElementById("text") as unknown as HTMLTextAreaElement;
        const mic = dom.document.getElementById("mic") as unknown as HTMLButtonElement;
        const row = dom.document.getElementById("row") as unknown as HTMLElement;

        getDictation()({
          text,
          tokenPath: "/api/dictation/token",
          mic,
          row,
          label: () => "Save",
          send: () => {
            sent++;
          },
          warn: () => {},
          insertOnly,
        });
        mic.click();
        await tick(5);

        const bar = row.nextElementSibling as HTMLElement;
        const sendBtn = bar.querySelector("[data-act=send]") as HTMLElement;
        const editBtn = bar.querySelector("[data-act=edit]") as HTMLElement;
        return {
          sendLabel: sendBtn.firstChild?.textContent ?? "",
          editHidden: editBtn.hidden,
          sent,
        };
      } finally {
        await dom.cleanup();
      }
    };

    const ins = await runCase(true);
    expect(ins.sendLabel).toBe("Done");
    expect(ins.editHidden).toBe(true);
    expect(ins.sent).toBe(0);

    const normal = await runCase(false);
    expect(normal.sendLabel).toBe("Save");
    expect(normal.editHidden).toBe(false);
  });

  test("missing mediaDevices warns cleanly and dictation.js parses", async () => {
    const dictationSrc = readFileSync(fileURLToPath(new URL("../dictation.js", import.meta.url)), "utf8");
    expect(() => new Function(dictationSrc)).not.toThrow();

    const dom = installDom({
      html: `<body><div id="row"><textarea id="text"></textarea><button id="mic" type="button">Mic</button></div></body>`,
    });
    try {
      const g = globalThis as Record<string, unknown>;
      g.fetch = () => new Promise(() => {});
      Object.defineProperty(globalThis, "navigator", { configurable: true, value: {} });
      loadWebScript("dictation.js");

      let warned = "";
      const text = dom.document.getElementById("text") as unknown as HTMLTextAreaElement;
      const mic = dom.document.getElementById("mic") as unknown as HTMLButtonElement;
      const row = dom.document.getElementById("row") as unknown as HTMLElement;

      getDictation()({
        text,
        tokenPath: "/api/dictation/token",
        mic,
        row,
        label: () => "Send",
        send: () => {},
        warn: (m) => {
          warned = m;
        },
      });
      mic.click();
      await tick(10);
      expect(warned.toLowerCase()).toContain("microphone");
    } finally {
      await dom.cleanup();
    }
  });
});

// The large bar: a composer-wide action bar with Cancel, a timer and level meter, and
// Edit and Send, that always offers both, even when the box already held a draft.
describe("dictation.js large bar", () => {
  interface Sock {
    url: string;
    readyState: number;
    sent: unknown[];
    onopen?: () => void;
    onmessage?: (ev: { data: string }) => void;
    onclose?: (ev: { code: number; reason: string }) => void;
    open(): void;
    message(obj: Record<string, unknown>): void;
    closeWith(code: number, reason: string): void;
  }

  async function setup(opts: { draft?: string; getUserMedia?: () => Promise<unknown>; level?: number } = {}) {
    const dom = installDom({
      html: `<body><div id="box"><textarea id="text"></textarea><div id="row"><button id="mic" type="button">Mic</button></div></div></body>`,
    });
    URL.createObjectURL = () => "blob:tap";
    URL.revokeObjectURL = () => {};
    const g = globalThis as Record<string, unknown>;
    const w = dom.window as unknown as Record<string, unknown>;
    const level = opts.level ?? 0;
    class FakeAudioContext {
      sampleRate = 16000;
      state = "running";
      audioWorklet = { addModule: async () => {} };
      destination = {};
      createMediaStreamSource() {
        return { connect() {} };
      }
      createAnalyser() {
        return {
          fftSize: 0,
          getByteTimeDomainData(a: Uint8Array) {
            for (let i = 0; i < a.length; i++) a[i] = 128 + (i % 2 ? level : -level);
          },
        };
      }
      close() {
        return Promise.resolve();
      }
    }
    g.AudioContext = FakeAudioContext;
    w.AudioContext = FakeAudioContext;
    g.AudioWorkletNode = class {
      port = {};
      connect() {}
    };
    let mediaCalls = 0;
    const gum = opts.getUserMedia ?? (async () => ({ getTracks: () => [{ stop() {} }] }));
    Object.defineProperty(globalThis, "navigator", {
      configurable: true,
      value: { mediaDevices: { getUserMedia: () => { mediaCalls++; return gum(); } } },
    });
    const sockets: Sock[] = [];
    class FakeWS implements Sock {
      static OPEN = 1;
      url: string;
      readyState = 0;
      sent: unknown[] = [];
      onopen?: () => void;
      onmessage?: (ev: { data: string }) => void;
      onclose?: (ev: { code: number; reason: string }) => void;
      constructor(u: string) {
        this.url = u;
        sockets.push(this);
      }
      send(d: unknown) {
        this.sent.push(d);
      }
      close() {
        this.readyState = 3;
      }
      open() {
        this.readyState = 1;
        this.onopen?.();
      }
      message(obj: Record<string, unknown>) {
        this.onmessage?.({ data: JSON.stringify(obj) });
      }
      closeWith(code: number, reason: string) {
        this.readyState = 3;
        this.onclose?.({ code, reason });
      }
    }
    g.WebSocket = FakeWS;
    g.fetch = async () => ({ ok: true, status: 200, json: async () => ({ token: "t", url: "wss://x/?a=1" }) });
    loadWebScript("dictation.js");

    const text = dom.document.getElementById("text") as unknown as HTMLTextAreaElement;
    const mic = dom.document.getElementById("mic") as unknown as HTMLButtonElement;
    const row = dom.document.getElementById("row") as unknown as HTMLElement;
    text.value = opts.draft ?? "";
    text.setSelectionRange(text.value.length, text.value.length);
    const warnings: string[] = [];
    let sent = 0;
    getDictation()({
      text, tokenPath: "/t", mic, row, label: () => "Send",
      send: () => { sent++; }, warn: (m) => warnings.push(m), large: true,
    });
    const bar = () => row.nextElementSibling as HTMLElement;
    const btn = (act: string) => bar().querySelector(`[data-act=${act}]`) as HTMLButtonElement;
    return { dom, text, mic, row, bar, btn, sockets, warnings, sent: () => sent, mediaCalls: () => mediaCalls };
  }

  test("keeps live text visible, offers Edit and Send over a draft, and sends it all at once", async () => {
    const t = await setup({ draft: "Fix the build" });
    try {
      t.mic.click();
      await tick(15);
      const bar = t.bar();
      expect(bar.classList.contains("large")).toBe(true);
      expect(bar.hidden).toBe(false);
      expect(t.row.hidden).toBe(true);
      expect(t.text.hidden).toBe(false);
      expect(t.text.readOnly).toBe(true);
      expect(t.btn("cancel").getAttribute("aria-label")).toBe("Cancel dictation");
      expect(t.btn("edit").hidden).toBe(false);
      expect(t.btn("send").hidden).toBe(false);
      expect(t.btn("send").getAttribute("aria-label")).toBe("Send");
      expect(bar.querySelector(".dtime")?.textContent).toBe("00:00");
      expect(bar.querySelector(".dmeter")).not.toBeNull();

      t.sockets[0]!.open();
      expect(bar.dataset.state).toBe("listening");
      t.sockets[0]!.message({ type: "Begin" });
      t.sockets[0]!.message({ type: "Turn", turn_order: 0, transcript: "and run the tests." });
      expect(t.text.value).toBe("Fix the build and run the tests.");

      t.btn("send").click();
      await tick(5);
      expect(bar.dataset.state).toBe("finishing");
      expect(t.btn("send").disabled).toBe(true);
      expect(bar.querySelector(".dspin")).not.toBeNull();
      t.sockets[0]!.message({ type: "Termination" });
      await tick(10);
      expect(t.sent()).toBe(1);
      expect(t.text.value).toBe("Fix the build and run the tests.");
      expect(bar.hidden).toBe(true);
      expect(t.row.hidden).toBe(false);
      expect(t.text.readOnly).toBe(false);
    } finally {
      await t.dom.cleanup();
    }
  });

  test("Edit keeps the words to edit; Cancel restores the prior draft; Enter sends", async () => {
    const t = await setup({ draft: "Draft" });
    try {
      t.mic.click();
      await tick(15);
      t.sockets[0]!.open();
      t.sockets[0]!.message({ type: "Turn", turn_order: 0, transcript: "more words" });
      t.btn("edit").click();
      await tick(5);
      t.sockets[0]!.message({ type: "Termination" });
      await tick(10);
      expect(t.sent()).toBe(0);
      expect(t.text.value).toBe("Draft more words");
      expect(t.text.readOnly).toBe(false);
      expect(t.dom.document.activeElement).toBe(t.text as unknown as Element);

      t.mic.click();
      await tick(15);
      t.sockets[1]!.open();
      t.sockets[1]!.message({ type: "Turn", turn_order: 0, transcript: "oops" });
      expect(t.text.value).toBe("Draft more words oops");
      t.btn("cancel").click();
      await tick(10);
      expect(t.text.value).toBe("Draft more words");
      expect(t.bar().hidden).toBe(true);
      expect(t.sent()).toBe(0);

      t.mic.click();
      await tick(15);
      t.sockets[2]!.open();
      t.dom.document.dispatchEvent(new t.dom.window.KeyboardEvent("keydown", { key: "Enter", bubbles: true }));
      await tick(5);
      t.sockets[2]!.message({ type: "Termination" });
      await tick(10);
      // nothing new heard, but the box holds a draft: Send sends it
      expect(t.sent()).toBe(1);
    } finally {
      await t.dom.cleanup();
    }
  });

  test("a failure keeps the bar open with Retry and Cancel, and keeps the draft", async () => {
    let fail = true;
    const t = await setup({
      draft: "Keep me",
      getUserMedia: async () => {
        if (fail) throw Object.assign(new Error("denied"), { name: "NotAllowedError" });
        return { getTracks: () => [{ stop() {} }] };
      },
    });
    try {
      t.mic.click();
      await tick(15);
      const bar = t.bar();
      expect(bar.hidden).toBe(false);
      expect(bar.dataset.state).toBe("failed");
      expect(t.btn("retry").hidden).toBe(false);
      expect(t.btn("cancel").hidden).toBe(false);
      expect(t.btn("send").hidden).toBe(true);
      expect(t.text.value).toBe("Keep me");
      expect(t.warnings[0]).toContain("microphone");
      expect(bar.querySelector(".dtext")?.textContent?.toLowerCase()).toContain("microphone");

      fail = false;
      t.btn("retry").click();
      await tick(15);
      expect(t.mediaCalls()).toBe(2);
      expect(bar.dataset.state).not.toBe("failed");
      t.sockets[0]!.open();
      t.sockets[0]!.message({ type: "Begin" });
      t.sockets[0]!.message({ type: "Turn", turn_order: 0, transcript: "partial words" });
      t.sockets[0]!.closeWith(1006, "dropped");
      await tick(10);
      expect(bar.dataset.state).toBe("failed");
      expect(t.text.value).toBe("Keep me partial words");

      t.btn("cancel").click();
      await tick(5);
      expect(bar.hidden).toBe(true);
      expect(t.row.hidden).toBe(false);
      expect(t.text.value).toBe("Keep me partial words");
      expect(t.text.readOnly).toBe(false);
      expect(t.sent()).toBe(0);
    } finally {
      await t.dom.cleanup();
    }
  });

  test("the timer counts mm:ss and the meter follows the microphone level", async () => {
    const t = await setup({ level: 60 });
    const realNow = Date.now;
    try {
      t.mic.click();
      await tick(15);
      t.sockets[0]!.open();
      const start = realNow();
      Date.now = () => start + 65_000;
      await tick(300);
      expect(t.bar().querySelector(".dtime")?.textContent).toBe("01:05");
      const lvl = parseFloat(t.bar().style.getPropertyValue("--level") || "0");
      expect(lvl).toBeGreaterThan(0.1);
    } finally {
      Date.now = realNow;
      await t.dom.cleanup();
    }
  });

  test("without large, the small bar keeps its append mode", async () => {
    const dom = installDom({ html: `<body><div id="row"><textarea id="text"></textarea><button id="mic" type="button">Mic</button></div></body>` });
    try {
      (globalThis as Record<string, unknown>).fetch = () => new Promise(() => {});
      Object.defineProperty(globalThis, "navigator", { configurable: true, value: { mediaDevices: { getUserMedia: () => new Promise(() => {}) } } });
      loadWebScript("dictation.js");
      const text = dom.document.getElementById("text") as unknown as HTMLTextAreaElement;
      const mic = dom.document.getElementById("mic") as unknown as HTMLButtonElement;
      const row = dom.document.getElementById("row") as unknown as HTMLElement;
      text.value = "x";
      getDictation()({ text, tokenPath: "/t", mic, row, label: () => "Send", send: () => {}, warn: () => {} });
      mic.click();
      await tick(5);
      const bar = row.nextElementSibling as HTMLElement;
      expect(bar.classList.contains("large")).toBe(false);
      expect((bar.querySelector("[data-act=edit]") as HTMLElement).hidden).toBe(true);
      expect(bar.querySelector(".dmeter")).toBeNull();
    } finally {
      await dom.cleanup();
    }
  });

  test("focus behavior on send, cancel, edit, done, and empty send", async () => {
    // 1. Send with transcribed text: does not focus text, and blurs it if already focused.
    const tSend = await setup();
    try {
      let focusCalls = 0;
      let blurCalls = 0;
      const origFocus = tSend.text.focus.bind(tSend.text);
      const origBlur = tSend.text.blur.bind(tSend.text);
      tSend.text.focus = () => { focusCalls++; origFocus(); };
      tSend.text.blur = () => { blurCalls++; origBlur(); };

      // Case A: text is focused before send -> must blur and never call focus().
      origFocus();
      expect(tSend.dom.document.activeElement).toBe(tSend.text as unknown as Element);
      tSend.mic.click();
      await tick(15);
      tSend.sockets[0]!.open();
      tSend.sockets[0]!.message({ type: "Begin" });
      tSend.sockets[0]!.message({ type: "Turn", turn_order: 0, transcript: "hello bot" });
      tSend.btn("send").click();
      await tick(5);
      tSend.sockets[0]!.message({ type: "Termination" });
      await tick(10);
      expect(tSend.sent()).toBe(1);
      expect(focusCalls).toBe(0);
      expect(blurCalls).toBe(1);
      expect(tSend.dom.document.activeElement).not.toBe(tSend.text as unknown as Element);

      // Case B: text is NOT focused before send -> must not focus or blur.
      tSend.text.value = "";
      tSend.mic.click();
      await tick(15);
      tSend.sockets[1]!.open();
      tSend.sockets[1]!.message({ type: "Begin" });
      tSend.sockets[1]!.message({ type: "Turn", turn_order: 0, transcript: "second note" });
      tSend.btn("send").click();
      await tick(5);
      tSend.sockets[1]!.message({ type: "Termination" });
      await tick(10);
      expect(tSend.sent()).toBe(2);
      expect(focusCalls).toBe(0);
      expect(blurCalls).toBe(1);
      expect(tSend.dom.document.activeElement).not.toBe(tSend.text as unknown as Element);

      // Case C: cancel restores original text without focusing, and blurs if focused.
      tSend.text.value = "prior draft";
      origFocus();
      expect(tSend.dom.document.activeElement).toBe(tSend.text as unknown as Element);
      tSend.mic.click();
      await tick(15);
      tSend.sockets[2]!.open();
      tSend.sockets[2]!.message({ type: "Turn", turn_order: 0, transcript: "discard me" });
      tSend.btn("cancel").click();
      await tick(10);
      expect(tSend.text.value).toBe("prior draft");
      expect(tSend.sent()).toBe(2);
      expect(focusCalls).toBe(0);
      expect(blurCalls).toBe(2);
      expect(tSend.dom.document.activeElement).not.toBe(tSend.text as unknown as Element);

      // Case D: edit still focuses text so the user can edit.
      tSend.mic.click();
      await tick(15);
      tSend.sockets[3]!.open();
      tSend.sockets[3]!.message({ type: "Turn", turn_order: 0, transcript: "keep editing" });
      tSend.btn("edit").click();
      await tick(5);
      tSend.sockets[3]!.message({ type: "Termination" });
      await tick(10);
      expect(tSend.sent()).toBe(2);
      expect(focusCalls).toBe(1);
      expect(tSend.dom.document.activeElement).toBe(tSend.text as unknown as Element);

      // Case E: send when nothing was heard still focuses text and warns.
      tSend.text.value = "";
      origBlur();
      tSend.mic.click();
      await tick(15);
      tSend.sockets[4]!.open();
      tSend.btn("send").click();
      await tick(5);
      tSend.sockets[4]!.message({ type: "Termination" });
      await tick(10);
      expect(tSend.sent()).toBe(2);
      expect(tSend.warnings).toContain("Dictation: heard nothing");
      expect(focusCalls).toBe(2);
      expect(tSend.dom.document.activeElement).toBe(tSend.text as unknown as Element);
    } finally {
      await tSend.dom.cleanup();
    }

    // 2. Done (insertOnly / append mode): still focuses text so the user can keep editing.
    const dom = installDom({
      html: `<body><div id="row"><textarea id="text"></textarea><button id="mic" type="button">Mic</button></div></body>`,
    });
    try {
      URL.createObjectURL = () => "blob:tap";
      URL.revokeObjectURL = () => {};
      const g = globalThis as Record<string, unknown>;
      const w = dom.window as unknown as Record<string, unknown>;
      class FakeAudioContext {
        sampleRate = 16000;
        state = "running";
        audioWorklet = { addModule: async () => {} };
        destination = {};
        createMediaStreamSource() { return { connect() {} }; }
        close() { return Promise.resolve(); }
      }
      g.AudioContext = FakeAudioContext;
      w.AudioContext = FakeAudioContext;
      g.AudioWorkletNode = class { port = {}; connect() {} };
      Object.defineProperty(globalThis, "navigator", {
        configurable: true,
        value: { mediaDevices: { getUserMedia: async () => ({ getTracks: () => [{ stop() {} }] }) } },
      });
      const sockets: Sock[] = [];
      class FakeWS implements Sock {
        static OPEN = 1;
        url: string;
        readyState = 0;
        sent: unknown[] = [];
        onopen?: () => void;
        onmessage?: (ev: { data: string }) => void;
        onclose?: (ev: { code: number; reason: string }) => void;
        constructor(u: string) { this.url = u; sockets.push(this); }
        send(d: unknown) { this.sent.push(d); }
        close() { this.readyState = 3; }
        open() { this.readyState = 1; this.onopen?.(); }
        message(obj: Record<string, unknown>) { this.onmessage?.({ data: JSON.stringify(obj) }); }
        closeWith(code: number, reason: string) { this.readyState = 3; this.onclose?.({ code, reason }); }
      }
      g.WebSocket = FakeWS;
      g.fetch = async () => ({ ok: true, status: 200, json: async () => ({ token: "t", url: "wss://x/?a=1" }) });
      loadWebScript("dictation.js");

      const text = dom.document.getElementById("text") as unknown as HTMLTextAreaElement;
      const mic = dom.document.getElementById("mic") as unknown as HTMLButtonElement;
      const row = dom.document.getElementById("row") as unknown as HTMLElement;
      let sent = 0;
      getDictation()({
        text, tokenPath: "/t", mic, row, label: () => "Send",
        send: () => { sent++; }, warn: () => {}, insertOnly: true,
      });
      mic.click();
      await tick(15);
      sockets[0]!.open();
      sockets[0]!.message({ type: "Turn", turn_order: 0, transcript: "appended" });
      const bar = row.nextElementSibling as HTMLElement;
      (bar.querySelector("[data-act=send]") as HTMLButtonElement).click();
      await tick(5);
      sockets[0]!.message({ type: "Termination" });
      await tick(10);
      expect(sent).toBe(0);
      expect(text.value).toBe("appended");
      expect(dom.document.activeElement).toBe(text as unknown as Element);
    } finally {
      await dom.cleanup();
    }
  });
});

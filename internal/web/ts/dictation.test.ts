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
      sockets[1]!.message({ type: "Turn", turn_order: 0, transcript: "Grimm, Factory Task, PDW, Outliner, Paseo." });
      expect(text.value).toBe("Grimm, Factory Task, PDW, Outliner, Paseo.");
      sockets[1]!.message({ type: "Turn", turn_order: 1, transcript: "and Hackatime." });
      expect(text.value).toBe("Grimm, Factory Task, PDW, Outliner, Paseo and Hackatime.");
      sockets[1]!.message({ type: "Turn", turn_order: 2, transcript: "Next sentence." });
      expect(text.value).toBe("Grimm, Factory Task, PDW, Outliner, Paseo and Hackatime. Next sentence.");
      sockets[1]!.message({ type: "Turn", turn_order: 3, transcript: "" });
      expect(text.value).toBe("Grimm, Factory Task, PDW, Outliner, Paseo and Hackatime. Next sentence.");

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

  test("missing mediaDevices warns cleanly and grimm.js parses", async () => {
    // Verify grimm.js and dictation.js parse cleanly.
    const dictationSrc = readFileSync(fileURLToPath(new URL("../dictation.js", import.meta.url)), "utf8");
    const grimmSrc = readFileSync(fileURLToPath(new URL("../dist/grimm.js", import.meta.url)), "utf8");
    expect(() => new Function(dictationSrc)).not.toThrow();
    expect(() => new Function(grimmSrc)).not.toThrow();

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
